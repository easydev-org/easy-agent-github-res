package proxy

// Read-through external GitHub repositories.
//
// Policy:
//   - External repositories are READ-ONLY for every subaccount and tourist,
//     regardless of role or whitelist. No pushes, branches, tags, PRs, issues,
//     comments, reviews, tags, workflows or watches.
//   - They are never forks: there is no fork relationship in either direction.
//     To modify an external repo, create a new local repo via the proxy and
//     push whatever you want into it.
//   - Search and clone go through the proxy's outbound worker (the only
//     component that talks to GitHub). Cloning checks the upstream for updates
//     on read (fetch/prune before serving refs).
//   - Only public upstream repositories can be mirrored (prevents a server
//     token from exposing private GitHub repos to local users).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// externalCloneEnv builds the environment for outbound git commands.
func (o *Outbound) externalCloneEnv() []string {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if o != nil && o.proxyURL != "" {
		env = append(env, "HTTPS_PROXY="+o.proxyURL, "HTTP_PROXY="+o.proxyURL)
	}
	return env
}

// authCloneURL injects the GitHub token into an https clone URL.
func authCloneURL(raw, token string) string {
	if token == "" || !strings.HasPrefix(raw, "https://") {
		return raw
	}
	return "https://x-access-token:" + token + "@" + strings.TrimPrefix(raw, "https://")
}

// runGitCtx runs git in dir with a context and optional outbound environment.
func runGitCtx(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// EnsureExternal mirrors (or refreshes) an external GitHub repository into the
// local store on demand. When refresh is true and the repo is already mirrored,
// it fetches from upstream and prunes deleted refs before returning.
func (s *Server) EnsureExternal(ctx context.Context, owner, name string, refresh bool) (Repo, error) {
	if !validRepoSegment(owner) || !validRepoSegment(name) {
		return Repo{}, fmt.Errorf("invalid repository name %s/%s", owner, name)
	}
	if r, err := s.st.Repo2(owner, name); err == nil {
		if !s.st.RepoIsExternal(owner, name) {
			return r, nil
		}
		if refresh {
			if err := s.refreshExternal(ctx, owner, name); err != nil {
				// Serve the cached copy if refresh fails, but surface the error via event.
				s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "mirror_refresh_failed", map[string]any{"error": err.Error()})
			}
		}
		return r, nil
	}
	// Mirror under a per-repo lock so concurrent clones fetch once.
	lk := s.mirrorLock(owner + "/" + name)
	lk.Lock()
	defer lk.Unlock()
	if r, err := s.st.Repo2(owner, name); err == nil {
		return r, nil
	}
	if s.out == nil {
		return Repo{}, fmt.Errorf("external repository %s/%s is not mirrored (outbound GitHub client not configured)", owner, name)
	}
	meta, status, err := s.out.RepoMeta(ctx, owner, name)
	if err != nil {
		return Repo{}, fmt.Errorf("external repository %s/%s not available: %v", owner, name, err)
	}
	if status == 404 || (meta.Private) {
		// Never expose private repositories through the shared server token.
		return Repo{}, fmt.Errorf("external repository %s/%s not found", owner, name)
	}
	if meta.Archived {
		// archived public repos are still readable; no special handling
	}
	dir := s.st.RepoDir(owner, name)
	if err := os.MkdirAll(dir[:len(dir)-len(name+".git")], 0755); err != nil {
		return Repo{}, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return Repo{}, err
	}
	defaultBranch := meta.DefaultBranch
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	env := s.out.externalCloneEnv()
	if _, err := runGitCtx(ctx, s.st.Dir, env, "init", "--bare", "--initial-branch="+defaultBranch, dir); err != nil {
		return Repo{}, err
	}
	if _, err := runGitCtx(ctx, dir, env, "symbolic-ref", "HEAD", "refs/heads/"+defaultBranch); err != nil {
		return Repo{}, err
	}
	cloneURL := meta.CloneURL
	if cloneURL == "" {
		cloneURL = "https://github.com/" + owner + "/" + name + ".git"
	}
	if err := s.fetchExternal(ctx, owner, name, dir, cloneURL, env); err != nil {
		_ = os.RemoveAll(dir)
		return Repo{}, err
	}
	// Configure export without push access.
	for _, kv := range [][2]string{{"http.uploadpack", "true"}, {"http.receivepack", "false"}} {
		_, _ = runGitCtx(ctx, dir, env, "config", kv[0], kv[1])
	}
	upstream := "https://github.com/" + owner + "/" + name
	if _, err := s.st.DB.Exec(`INSERT INTO repos(owner,name,default_branch,description,source,upstream_url)
		VALUES(?,?,?,?, 'mirror', ?)`, owner, name, defaultBranch, meta.Description, upstream); err != nil {
		_ = os.RemoveAll(dir)
		return Repo{}, err
	}
	_, _ = s.st.DB.Exec(`DELETE FROM repos_external_meta WHERE owner=? AND name=?`, owner, name)
	s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "mirror_created",
		map[string]any{"upstream": upstream, "default_branch": defaultBranch})
	return s.st.Repo2(owner, name)
}

// refreshExternal fetches the latest refs from upstream (check-on-read).
func (s *Server) refreshExternal(ctx context.Context, owner, name string) error {
	if s.out == nil {
		return fmt.Errorf("outbound GitHub client not configured")
	}
	lk := s.mirrorLock(owner + "/" + name)
	lk.Lock()
	defer lk.Unlock()
	dir := s.st.RepoDir(owner, name)
	env := s.out.externalCloneEnv()
	cloneURL := "https://github.com/" + owner + "/" + name + ".git"
	// Allow tests / operators to pin a different source via upstream_clone_url.
	var override string
	_ = s.st.DB.QueryRow(`SELECT clone_url FROM repos_external_meta WHERE owner=? AND name=?`, owner, name).Scan(&override)
	if override != "" {
		cloneURL = override
	}
	return s.fetchExternal(ctx, owner, name, dir, cloneURL, env)
}

func (s *Server) fetchExternal(ctx context.Context, owner, name, dir, cloneURL string, env []string) error {
	tok := s.out.token
	if tok != "" {
		var override string
		_ = s.st.DB.QueryRow(`SELECT clone_url FROM repos_external_meta WHERE owner=? AND name=?`, owner, name).Scan(&override)
		if override == "" {
			cloneURL = authCloneURL(cloneURL, tok)
		}
	}
	tctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// Fetch branches and tags; never fetch pull-request refs or other refs that
	// would create a fork/pull relationship.
	_, err := runGitCtx(tctx, dir, env, "fetch", "--prune", "--force", cloneURL,
		"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
	if err != nil {
		return fmt.Errorf("fetch external %s/%s: %w", owner, name, err)
	}
	return nil
}

// isExternal reports whether owner/name is a mirrored external repository.
func (s *Server) isExternal(owner, name string) bool {
	return s.st.RepoIsExternal(owner, name)
}

// rejectExternalWrite is used by write paths. External repos are read-only.
func (s *Server) rejectExternalWrite(w responseWriter, owner, name string) bool {
	if s.isExternal(owner, name) {
		writeErr(w, 403, "external repository "+owner+"/"+name+" is read-only; create a new local repository via the proxy to make changes")
		return true
	}
	return false
}

// searchCacheGet returns a cached upstream search response if fresh.
func (s *Store) searchCacheGet(key string, ttl time.Duration) ([]byte, bool) {
	if ttl <= 0 {
		return nil, false
	}
	var raw, fetched string
	if err := s.DB.QueryRow(`SELECT response_json, fetched_at FROM search_cache WHERE key=?`, key).Scan(&raw, &fetched); err != nil {
		return nil, false
	}
	t, err := time.Parse(time.RFC3339, fetched)
	if err != nil || time.Since(t) > ttl {
		return nil, false
	}
	return []byte(raw), true
}

func (s *Store) searchCachePut(key string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = s.DB.Exec(`INSERT INTO search_cache(key,response_json,fetched_at) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET response_json=excluded.response_json, fetched_at=excluded.fetched_at`,
		key, string(b), nowRFC())
}

// validRepoSegment validates a GitHub owner/repo path segment.
func validRepoSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." || len(seg) > 100 {
		return false
	}
	for _, r := range seg {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

// refreshExternalThrottled refreshes an external mirror at most once per
// interval, so rapid git operations (clone = info/refs + upload-pack) do not
// hammer GitHub.
func (s *Server) refreshExternalThrottled(ctx context.Context, owner, name string, interval time.Duration) {
	key := "mirror:" + owner + "/" + name
	var last string
	_ = s.st.DB.QueryRow(`SELECT last_synced_at FROM sync_cursors WHERE key=?`, key).Scan(&last)
	if t, err := time.Parse(time.RFC3339, last); err == nil && time.Since(t) < interval {
		return
	}
	if err := s.refreshExternal(ctx, owner, name); err != nil {
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "mirror_refresh_failed", map[string]any{"error": err.Error()})
		return
	}
	now := nowRFC()
	_, _ = s.st.DB.Exec(`INSERT INTO sync_cursors(key,cursor,last_synced_at) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET cursor=excluded.cursor, last_synced_at=excluded.last_synced_at`, key, now, now)
}
