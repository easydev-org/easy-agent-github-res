// Package proxy implements the local-only github-proxy: a real on-disk store
// (bare git repositories + SQLite metadata), subaccount→role mapping, a REST
// subset compatible with lgh, Git Smart HTTP, and (later) an outbound sync
// worker. Nothing in lgh talks to GitHub; only the worker (if configured) does.
package proxy

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Store is the SQLite metadata database + bare git repositories under Dir.
type Store struct {
	Dir         string
	Host        string
	DB          *sql.DB
	mu          sync.Mutex
	EventsWaker func() // optional: wakes the ARP event dispatcher after an insert
}

const schema = `
CREATE TABLE IF NOT EXISTS repos (
  owner TEXT NOT NULL, name TEXT NOT NULL, default_branch TEXT NOT NULL DEFAULT 'main',
  description TEXT NOT NULL DEFAULT '', protected_json TEXT NOT NULL DEFAULT '[]',
  source TEXT NOT NULL DEFAULT 'local', upstream_url TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  PRIMARY KEY (owner, name)
);
CREATE TABLE IF NOT EXISTS branches_owner (
  owner TEXT NOT NULL, name TEXT NOT NULL, branch TEXT NOT NULL,
  principal TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (owner, name, branch)
);
CREATE TABLE IF NOT EXISTS prs (
  owner TEXT NOT NULL, name TEXT NOT NULL, number INTEGER NOT NULL,
  title TEXT NOT NULL, body TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT 'open',
  head TEXT NOT NULL, base TEXT NOT NULL, author TEXT NOT NULL DEFAULT '',
  draft INTEGER NOT NULL DEFAULT 0, mergeable INTEGER NOT NULL DEFAULT 1,
  merged_by TEXT NOT NULL DEFAULT '', merge_sha TEXT NOT NULL DEFAULT '',
  method TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT (datetime('now')),
  updated_at TEXT NOT NULL DEFAULT (datetime('now')),
  PRIMARY KEY (owner, name, number)
);
CREATE TABLE IF NOT EXISTS comments (
  id INTEGER PRIMARY KEY AUTOINCREMENT, owner TEXT NOT NULL, name TEXT NOT NULL,
  pr_number INTEGER NOT NULL, author TEXT NOT NULL DEFAULT '', body TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'comment', created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS reviews (
  id INTEGER PRIMARY KEY AUTOINCREMENT, owner TEXT NOT NULL, name TEXT NOT NULL,
  pr_number INTEGER NOT NULL, reviewer TEXT NOT NULL DEFAULT '', state TEXT NOT NULL,
  body TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS issues (
  owner TEXT NOT NULL, name TEXT NOT NULL, number INTEGER NOT NULL,
  title TEXT NOT NULL, body TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT 'open',
  author TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT (datetime('now')),
  updated_at TEXT NOT NULL DEFAULT (datetime('now')),
  PRIMARY KEY (owner, name, number)
);
CREATE TABLE IF NOT EXISTS issue_comments (
  id INTEGER PRIMARY KEY AUTOINCREMENT, owner TEXT NOT NULL, name TEXT NOT NULL,
  issue_number INTEGER NOT NULL, author TEXT NOT NULL DEFAULT '', body TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS action_runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT, owner TEXT NOT NULL, name TEXT NOT NULL,
  workflow TEXT NOT NULL, ref TEXT NOT NULL, head_sha TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'queued', conclusion TEXT NOT NULL DEFAULT '',
  url TEXT NOT NULL DEFAULT '', duration_s INTEGER NOT NULL DEFAULT 0,
  upstream_run_id INTEGER NOT NULL DEFAULT 0, attempt INTEGER NOT NULL DEFAULT 1,
  inputs_json TEXT NOT NULL DEFAULT '{}', actor TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  started_at TEXT NOT NULL DEFAULT '', completed_at TEXT NOT NULL DEFAULT '',
  sync_state TEXT NOT NULL DEFAULT 'pending_dispatch', last_synced_at TEXT NOT NULL DEFAULT '',
  sync_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_runs_repo ON action_runs(owner, name, id);
CREATE TABLE IF NOT EXISTS action_jobs (
  id INTEGER PRIMARY KEY AUTOINCREMENT, run_id INTEGER NOT NULL, upstream_job_id INTEGER NOT NULL DEFAULT 0,
  name TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'queued', conclusion TEXT NOT NULL DEFAULT '',
  runner_name TEXT NOT NULL DEFAULT '', started_at TEXT NOT NULL DEFAULT '',
  completed_at TEXT NOT NULL DEFAULT '', steps_json TEXT NOT NULL DEFAULT '[]'
);
CREATE TABLE IF NOT EXISTS action_logs (
  run_id INTEGER NOT NULL, job_id INTEGER NOT NULL, path TEXT NOT NULL,
  size INTEGER NOT NULL DEFAULT 0, sha256 TEXT NOT NULL DEFAULT '',
  fetched_at TEXT NOT NULL DEFAULT (datetime('now')), PRIMARY KEY (run_id, job_id)
);
CREATE TABLE IF NOT EXISTS accounts (
  id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE,
  github_token TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS subaccounts (
  id INTEGER PRIMARY KEY AUTOINCREMENT, account TEXT NOT NULL, login TEXT NOT NULL UNIQUE,
  role TEXT NOT NULL, scope TEXT NOT NULL DEFAULT '*', token TEXT NOT NULL UNIQUE,
  disabled INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS events (
  seq INTEGER PRIMARY KEY AUTOINCREMENT, resource_type TEXT NOT NULL, resource_id TEXT NOT NULL,
  event_type TEXT NOT NULL, payload_json TEXT NOT NULL DEFAULT '{}',
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS outbox (
  id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, payload_json TEXT NOT NULL DEFAULT '{}',
  attempts INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL DEFAULT (datetime('now')),
  done_at TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS sync_cursors (
  key TEXT PRIMARY KEY, cursor TEXT NOT NULL DEFAULT '', etag TEXT NOT NULL DEFAULT '',
  last_synced_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS counters (
  owner TEXT NOT NULL, name TEXT NOT NULL, kind TEXT NOT NULL, value INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (owner, name, kind)
);
CREATE TABLE IF NOT EXISTS whitelist (
  kind TEXT NOT NULL, value TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')),
  PRIMARY KEY (kind, value)
);
CREATE TABLE IF NOT EXISTS releases (
  id INTEGER PRIMARY KEY AUTOINCREMENT, owner TEXT NOT NULL, name TEXT NOT NULL,
  tag_name TEXT NOT NULL, title TEXT NOT NULL DEFAULT '', body TEXT NOT NULL DEFAULT '',
  draft INTEGER NOT NULL DEFAULT 0, prerelease INTEGER NOT NULL DEFAULT 0,
  target_commitish TEXT NOT NULL DEFAULT '', author TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT (datetime('now')), published_at TEXT NOT NULL DEFAULT '',
  UNIQUE(owner, name, tag_name)
);
CREATE TABLE IF NOT EXISTS release_assets (
  id INTEGER PRIMARY KEY AUTOINCREMENT, owner TEXT NOT NULL, name TEXT NOT NULL,
  release_id INTEGER NOT NULL, file_name TEXT NOT NULL, content_type TEXT NOT NULL DEFAULT 'application/octet-stream',
  size INTEGER NOT NULL DEFAULT 0, path TEXT NOT NULL DEFAULT '', download_count INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS labels (
  owner TEXT NOT NULL, name TEXT NOT NULL, label_name TEXT NOT NULL,
  color TEXT NOT NULL DEFAULT 'ededed', description TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  PRIMARY KEY (owner, name, label_name)
);
CREATE TABLE IF NOT EXISTS issue_labels (
  owner TEXT NOT NULL, name TEXT NOT NULL, issue_number INTEGER NOT NULL, label_name TEXT NOT NULL,
  PRIMARY KEY (owner, name, issue_number, label_name)
);
CREATE TABLE IF NOT EXISTS run_id_map (
  local_run_id INTEGER NOT NULL, upstream_run_id INTEGER NOT NULL,
  upstream_url TEXT NOT NULL DEFAULT '', attempt INTEGER NOT NULL DEFAULT 1,
  matched_by TEXT NOT NULL DEFAULT 'dispatch', created_at TEXT NOT NULL DEFAULT (datetime('now')),
  PRIMARY KEY (local_run_id, upstream_run_id, attempt)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_run_map_upstream ON run_id_map(upstream_run_id);
CREATE TABLE IF NOT EXISTS search_cache (
  key TEXT PRIMARY KEY, response_json TEXT NOT NULL, fetched_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS repos_external_meta (
  owner TEXT NOT NULL, name TEXT NOT NULL, clone_url TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (owner, name)
);
CREATE TABLE IF NOT EXISTS watches (
  resource_id TEXT NOT NULL, event_type TEXT NOT NULL,
  PRIMARY KEY (resource_id, event_type)
);
`

// Open opens (creating if needed) the store under dir and initializes the
// bare repository directory.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "repos"), 0755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "proxy.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// lightweight migrations for repos columns added after v0.0.1
	for _, col := range []struct{ name, def string }{
		{"homepage", "TEXT NOT NULL DEFAULT ''"},
		{"has_issues", "INTEGER NOT NULL DEFAULT 1"},
		{"has_wiki", "INTEGER NOT NULL DEFAULT 0"},
		{"has_projects", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var cnt int
		_ = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('repos') WHERE name=?`, col.name).Scan(&cnt)
		if cnt == 0 {
			if _, err := db.Exec(`ALTER TABLE repos ADD COLUMN ` + col.name + ` ` + col.def); err != nil {
				db.Close()
				return nil, fmt.Errorf("migrate repos.%s: %w", col.name, err)
			}
		}
	}
	for _, col := range []struct{ name, def string }{
		{"dispatch_started_at", "TEXT NOT NULL DEFAULT ''"},
	} {
		var cnt int
		_ = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('action_runs') WHERE name=?`, col.name).Scan(&cnt)
		if cnt == 0 {
			if _, err := db.Exec(`ALTER TABLE action_runs ADD COLUMN ` + col.name + ` ` + col.def); err != nil {
				db.Close()
				return nil, fmt.Errorf("migrate action_runs.%s: %w", col.name, err)
			}
		}
	}
	// The SQLite file can contain GitHub account tokens: keep it owner-only.
	_ = os.Chmod(filepath.Join(dir, "proxy.db"), 0600)
	return &Store{Dir: dir, DB: db}, nil
}

func (s *Store) Close() error { return s.DB.Close() }

// RepoDir returns the bare git repository path for owner/name.
func (s *Store) RepoDir(owner, name string) string {
	return filepath.Join(s.Dir, "repos", owner, name+".git")
}

func nowRFC() string { return time.Now().UTC().Format(time.RFC3339) }

// nextCounter atomically allocates the next number for (owner,name,kind).
func (s *Store) nextCounter(owner, name, kind string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var v int
	err = tx.QueryRow(`SELECT value FROM counters WHERE owner=? AND name=? AND kind=?`, owner, name, kind).Scan(&v)
	if err == sql.ErrNoRows {
		v = 0
	} else if err != nil {
		return 0, err
	}
	v++
	if _, err := tx.Exec(`INSERT INTO counters(owner,name,kind,value) VALUES(?,?,?,?)
		ON CONFLICT(owner,name,kind) DO UPDATE SET value=excluded.value`, owner, name, kind, v); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return v, nil
}

// emitEvent records an event in the events table (for lgh events / SSE and for
// the ARP notifier).
func (s *Store) emitEvent(rt, rid, ev string, payload any) {
	payload = s.enrichEventPayload(rt, rid, ev, payload)
	b, _ := json.Marshal(payload)
	_, _ = s.DB.Exec(`INSERT INTO events(resource_type,resource_id,event_type,payload_json) VALUES(?,?,?,?)`, rt, rid, ev, string(b))
	if s.EventsWaker != nil {
		s.EventsWaker()
	}
}

// enrichEventPayload adds "repo" (owner/name) and "author" (the PR/issue
// author, i.e. a local subaccount login) to interaction events so consumers
// can notify the author when someone else replies/reviews/changes state.
func (s *Store) enrichEventPayload(rt, rid, ev string, payload any) any {
	m, ok := payload.(map[string]any)
	if !ok {
		return payload
	}
	out := make(map[string]any, len(m)+2)
	for k, v := range m {
		out[k] = v
	}
	var owner, name string
	if strings.HasPrefix(rid, "github.repo/") {
		parts := strings.SplitN(strings.TrimPrefix(rid, "github.repo/"), "/", 2)
		if len(parts) == 2 {
			owner, name = parts[0], parts[1]
		}
	}
	if owner != "" {
		if _, ok := out["repo"]; !ok {
			out["repo"] = owner + "/" + name
			out["owner"] = owner
			out["rname"] = name
		}
	}
	if _, ok := out["author"]; !ok && owner != "" {
		if n, ok := out["number"].(int); ok {
			switch {
			case strings.HasPrefix(ev, "pr_"):
				var a string
				if s.DB.QueryRow(`SELECT author FROM prs WHERE owner=? AND name=? AND number=?`, owner, name, n).Scan(&a) == nil && a != "" {
					out["author"] = a
				}
			case strings.HasPrefix(ev, "issue_"):
				var a string
				if s.DB.QueryRow(`SELECT author FROM issues WHERE owner=? AND name=? AND number=?`, owner, name, n).Scan(&a) == nil && a != "" {
					out["author"] = a
				}
			}
		}
	}
	return out
}

// Subaccount is a local identity mapped to a parent GitHub account with a role.
type Subaccount struct {
	ID       int64  `json:"id"`
	Account  string `json:"account"`
	Login    string `json:"login"`
	Role     string `json:"role"`
	Scope    string `json:"scope"`
	Token    string `json:"token,omitempty"`
	Disabled bool   `json:"disabled"`
}

// CreateAccount registers (or returns) a parent account.
func (s *Store) CreateAccount(name, githubToken string) error {
	_, err := s.DB.Exec(`INSERT INTO accounts(name, github_token) VALUES(?,?)
		ON CONFLICT(name) DO UPDATE SET github_token=CASE WHEN excluded.github_token<>'' THEN excluded.github_token ELSE accounts.github_token END`, name, githubToken)
	return err
}

// CreateSubaccount creates a subaccount under account with role and a random token.
func (s *Store) CreateSubaccount(account, login, role, scope, token string) error {
	if role != "maintainer" && role != "developer" && role != "watcher" {
		return fmt.Errorf("invalid role %q (maintainer|developer|watcher)", role)
	}
	if scope == "" {
		scope = "*"
	}
	if token == "" {
		token = NewToken()
	}
	_, err := s.DB.Exec(`INSERT INTO subaccounts(account,login,role,scope,token) VALUES(?,?,?,?,?)`, account, login, role, scope, token)
	return err
}

// SubaccountByToken resolves a bearer/token header to a subaccount.
func (s *Store) SubaccountByToken(token string) (*Subaccount, error) {
	if token == "" {
		return nil, fmt.Errorf("missing token")
	}
	var a Subaccount
	var dis int
	err := s.DB.QueryRow(`SELECT id,account,login,role,scope,token,disabled FROM subaccounts WHERE token=?`, token).
		Scan(&a.ID, &a.Account, &a.Login, &a.Role, &a.Scope, &a.Token, &dis)
	if err != nil {
		return nil, fmt.Errorf("invalid token")
	}
	a.Disabled = dis != 0
	if a.Disabled {
		return nil, fmt.Errorf("subaccount disabled")
	}
	return &a, nil
}

// ListSubaccounts lists subaccounts for an account (or all if account=="").
func (s *Store) ListSubaccounts(account string) ([]Subaccount, error) {
	q := `SELECT id,account,login,role,scope,token,disabled FROM subaccounts`
	var args []any
	if account != "" {
		q += ` WHERE account=?`
		args = append(args, account)
	}
	q += ` ORDER BY id`
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Subaccount
	for rows.Next() {
		var a Subaccount
		var dis int
		if err := rows.Scan(&a.ID, &a.Account, &a.Login, &a.Role, &a.Scope, &a.Token, &dis); err != nil {
			return nil, err
		}
		a.Disabled = dis != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

// whitelist kinds
const (
	WhiteOrg  = "org"
	WhiteRepo = "repo"
)

// AddWhitelist adds an org or repo (owner/name) to the whitelist.
func (s *Store) AddWhitelist(kind, value string) error {
	if kind != WhiteOrg && kind != WhiteRepo {
		return fmt.Errorf("invalid whitelist kind %q (org|repo)", kind)
	}
	value = strings.Trim(strings.TrimSpace(value), "/")
	if value == "" {
		return fmt.Errorf("empty whitelist value")
	}
	if kind == WhiteRepo && !strings.Contains(value, "/") {
		return fmt.Errorf("repo whitelist value must be owner/name")
	}
	_, err := s.DB.Exec(`INSERT INTO whitelist(kind,value) VALUES(?,?) ON CONFLICT(kind,value) DO NOTHING`, kind, value)
	return err
}

// RemoveWhitelist removes an entry from the whitelist.
func (s *Store) RemoveWhitelist(kind, value string) error {
	_, err := s.DB.Exec(`DELETE FROM whitelist WHERE kind=? AND value=?`, kind, strings.Trim(strings.TrimSpace(value), "/"))
	return err
}

// ListWhitelist returns all whitelist entries as kind -> values.
func (s *Store) ListWhitelist() (map[string][]string, error) {
	rows, err := s.DB.Query(`SELECT kind,value FROM whitelist ORDER BY kind,value`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{WhiteOrg: {}, WhiteRepo: {}}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = append(out[k], v)
	}
	return out, rows.Err()
}

// RepoIsLocal reports whether owner/name was created via the proxy (source=local).
func (s *Store) RepoIsLocal(owner, name string) bool {
	var source string
	if err := s.DB.QueryRow(`SELECT source FROM repos WHERE owner=? AND name=?`, owner, name).Scan(&source); err != nil {
		return false
	}
	return source == "local"
}

// RepoWhitelisted reports whether maintainer/developer privileges are allowed
// on owner/name: true if the repo was created via the proxy, or its repo or
// org is explicitly whitelisted. Everything else is limited to watcher/tourist.
// OrgWhitelisted reports whether the org itself is on the whitelist.
func (s *Store) OrgWhitelisted(org string) bool {
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM whitelist WHERE kind='org' AND value=?`, org).Scan(&n)
	return n > 0
}

func (s *Store) RepoWhitelisted(owner, name string) bool {
	if s.RepoIsLocal(owner, name) {
		return true
	}
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM whitelist WHERE (kind='repo' AND value=?) OR (kind='org' AND value=?)`,
		owner+"/"+name, owner).Scan(&n)
	return n > 0
}

// DeleteRepo removes the bare repository and all metadata rows owned by it.
func (s *Store) DeleteRepo(owner, name string) {
	_ = os.RemoveAll(s.RepoDir(owner, name))
	s.DB.Exec(`DELETE FROM repos WHERE owner=? AND name=?`, owner, name)
	s.DB.Exec(`DELETE FROM branches_owner WHERE owner=? AND name=?`, owner, name)
	s.DB.Exec(`DELETE FROM comments WHERE owner=? AND name=?`, owner, name)
	s.DB.Exec(`DELETE FROM reviews WHERE owner=? AND name=?`, owner, name)
	s.DB.Exec(`DELETE FROM prs WHERE owner=? AND name=?`, owner, name)
	s.DB.Exec(`DELETE FROM issue_comments WHERE owner=? AND name=?`, owner, name)
	s.DB.Exec(`DELETE FROM issues WHERE owner=? AND name=?`, owner, name)
	s.DB.Exec(`DELETE FROM action_logs WHERE run_id IN (SELECT id FROM action_runs WHERE owner=? AND name=?)`, owner, name)
	s.DB.Exec(`DELETE FROM action_jobs WHERE run_id IN (SELECT id FROM action_runs WHERE owner=? AND name=?)`, owner, name)
	s.DB.Exec(`DELETE FROM action_runs WHERE owner=? AND name=?`, owner, name)
	s.DB.Exec(`DELETE FROM counters WHERE owner=? AND name=?`, owner, name)
	s.DB.Exec(`DELETE FROM watches WHERE resource_id=?`, "github.repo/"+owner+"/"+name)
}

// DisableSubaccount disables or re-enables a subaccount (token immediately
// stops working / starts working again).
func (s *Store) DisableSubaccount(login string, disabled bool) error {
	v := 0
	if disabled {
		v = 1
	}
	res, err := s.DB.Exec(`UPDATE subaccounts SET disabled=? WHERE login=?`, v, login)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("subaccount %q not found", login)
	}
	return nil
}

// RotateSubaccountToken issues a new token for a subaccount and returns it.
func (s *Store) RotateSubaccountToken(login string) (string, error) {
	tok := NewToken()
	res, err := s.DB.Exec(`UPDATE subaccounts SET token=? WHERE login=?`, tok, login)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", fmt.Errorf("subaccount %q not found", login)
	}
	return tok, nil
}

// DeleteSubaccount removes a subaccount; its token stops working immediately.
func (s *Store) DeleteSubaccount(login string) error {
	res, err := s.DB.Exec(`DELETE FROM subaccounts WHERE login=?`, login)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("subaccount %q not found", login)
	}
	return nil
}

// SubaccountHasRepoAccess applies the optional per-subaccount scope. A scope
// is a comma-separated list of patterns: "" or "*" = all repos; otherwise
// entries of the form "owner/name", "owner/*" or "repo:owner/name".
func SubaccountHasRepoAccess(scope, owner, name string) bool {
	scope = strings.TrimSpace(scope)
	if scope == "" || scope == "*" {
		return true
	}
	full := owner + "/" + name
	for _, raw := range strings.Split(scope, ",") {
		pat := strings.TrimSpace(raw)
		pat = strings.TrimPrefix(pat, "repo:")
		if pat == "" {
			continue
		}
		if pat == "*" || pat == full {
			return true
		}
		if strings.HasSuffix(pat, "/*") && strings.HasPrefix(full, strings.TrimSuffix(pat, "*")) {
			return true
		}
	}
	return false
}

// RepoIsExternal reports whether owner/name is a mirrored external repo.
func (s *Store) RepoIsExternal(owner, name string) bool {
	var source string
	if err := s.DB.QueryRow(`SELECT source FROM repos WHERE owner=? AND name=?`, owner, name).Scan(&source); err != nil {
		return false
	}
	return source == "mirror" || source == "upstream"
}

// checkWritable rejects writes to external (mirrored) repositories: they are
// strictly read-only for every role and anonymous/tourist callers.
func (s *Store) checkWritable(owner, name string) error {
	if s.RepoIsExternal(owner, name) {
		return fmt.Errorf("external repository %s/%s is read-only; create a new local repository via the proxy to make changes", owner, name)
	}
	return nil
}

// Run mapping helpers (local proxy run id <-> GitHub upstream run id).

// MapRun records (or refreshes) the mapping local run -> upstream run.
func (s *Store) MapRun(localID, upID int64, url, matchedBy string, attempt int) {
	if localID == 0 || upID == 0 {
		return
	}
	if attempt <= 0 {
		attempt = 1
	}
	if matchedBy == "" {
		matchedBy = "dispatch"
	}
	// An upstream run may only map to one local run: drop a stale mapping if the
	// same upstream id was previously attached to another local run.
	_, _ = s.DB.Exec(`DELETE FROM run_id_map WHERE upstream_run_id=? AND local_run_id<>?`, upID, localID)
	_, _ = s.DB.Exec(`INSERT INTO run_id_map(local_run_id,upstream_run_id,upstream_url,attempt,matched_by,created_at)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(local_run_id,upstream_run_id,attempt) DO UPDATE SET upstream_url=excluded.upstream_url, matched_by=excluded.matched_by`,
		localID, upID, url, attempt, matchedBy, nowRFC())
	_, _ = s.DB.Exec(`UPDATE action_runs SET upstream_run_id=?, url=CASE WHEN url='' THEN ? ELSE url END WHERE id=?`, upID, url, localID)
}

// LocalRunByUpstream resolves a GitHub run id to the local proxy run id.
func (s *Store) LocalRunByUpstream(owner, name string, upID int64) (int64, bool) {
	var localID int64
	err := s.DB.QueryRow(`SELECT m.local_run_id FROM run_id_map m JOIN action_runs r ON r.id=m.local_run_id
		WHERE m.upstream_run_id=? AND r.owner=? AND r.name=?`, upID, owner, name).Scan(&localID)
	if err != nil {
		return 0, false
	}
	return localID, true
}

// ResolveRun accepts either a local proxy run id or an upstream GitHub run id
// and returns the local run id (and true if it was an upstream id).
func (s *Store) ResolveRun(owner, name string, id int64) (localID int64, viaUpstream bool, ok bool) {
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM action_runs WHERE owner=? AND name=? AND id=?`, owner, name, id).Scan(&n)
	if n > 0 {
		return id, false, true
	}
	if lid, found := s.LocalRunByUpstream(owner, name, id); found {
		return lid, true, true
	}
	return 0, false, false
}

// RunMappings returns all historical mappings for a local run.
func (s *Store) RunMappings(localID int64) []map[string]any {
	rows, err := s.DB.Query(`SELECT upstream_run_id,upstream_url,attempt,matched_by,created_at FROM run_id_map WHERE local_run_id=? ORDER BY attempt, created_at`, localID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var uid int64
		var url, by, at string
		var attempt int
		if rows.Scan(&uid, &url, &attempt, &by, &at) == nil {
			out = append(out, map[string]any{"upstream_run_id": uid, "upstream_url": url, "attempt": attempt, "matched_by": by, "created_at": at})
		}
	}
	return out
}

// RecentEventExists reports whether an event matching (resourceID, eventType,
// match) was recorded within the given window. Used by the poller to avoid
// duplicating events that a write path already emitted.
func (s *Store) RecentEventExists(resourceID, eventType string, window time.Duration, match func(payload map[string]any) bool) bool {
	cutoff := time.Now().UTC().Add(-window).Format("2006-01-02 15:04:05")
	rows, err := s.DB.Query(`SELECT payload_json FROM events
		WHERE resource_id=? AND event_type=? AND created_at>=? ORDER BY seq DESC LIMIT 50`, resourceID, eventType, cutoff)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		var payload map[string]any
		if json.Unmarshal([]byte(raw), &payload) != nil {
			continue
		}
		if match == nil || match(payload) {
			return true
		}
	}
	return false
}
