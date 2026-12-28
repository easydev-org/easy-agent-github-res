package proxy

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cgi"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/graphql-go/graphql"
)

// Server is the local-only HTTP API (REST subset + Git Smart HTTP + admin).
type Server struct {
	st              *Store
	adminToken      string
	host            string // advertised host for clone URLs
	mu              sync.Mutex
	locks           map[string]*sync.Mutex
	out             *Outbound // shared outbound GitHub client (nil = no read-through/search)
	gqlOnce         sync.Once
	gqlSchemaCached *graphql.Schema
	gqlErr          error
	reqTotal        int64
	errTotal        int64
}

func NewServer(st *Store, adminToken, host string) *Server {
	if host == "" {
		host = "http://127.0.0.1:8095"
	}
	host = strings.TrimRight(host, "/")
	st.Host = host
	return &Server{st: st, adminToken: adminToken, host: host, locks: map[string]*sync.Mutex{}}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "service": "github-proxy"})
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.st.DB.PingContext(r.Context()); err != nil {
			writeJSON(w, 503, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})
	mux.HandleFunc("/metrics", s.metrics)
	mux.HandleFunc("/api/graphql", s.graphql)
	mux.HandleFunc("/api/v3/", s.api)
	mux.HandleFunc("/admin/", s.admin)
	mux.HandleFunc("/", s.gitHTTP)
	return s.withAccessLog(s.withRequestID(mux))
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}
func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = 200
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// withRequestID assigns X-Request-Id (echoing a client-supplied one when safe).
func (s *Server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" || len(id) > 64 || strings.ContainsAny(id, "\r\n") {
			id = NewToken()[:16]
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(contextWithReqID(r.Context(), id)))
	})
}

// withAccessLog logs one structured line per request (never logs credentials or bodies).
func (s *Server) withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			return
		}
		path := r.URL.Path
		if strings.Contains(path, "/hooks/") || strings.HasPrefix(path, "/admin/hook/") {
			// hook scripts embed the admin token; keep the path only
		}
		slog.Info("http", "method", r.Method, "path", path, "status", rec.status,
			"bytes", rec.bytes, "ms", time.Since(start).Milliseconds(), "request_id", reqIDFrom(r.Context()), "remote", clientIP(r))
		atomic.AddInt64(&s.reqTotal, 1)
		if rec.status >= 400 {
			atomic.AddInt64(&s.errTotal, 1)
		}
	})
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// metrics exposes Prometheus text-format counters/gauges (no auth, no sensitive labels).
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	var runs, repos, pending, outbox, accounts, subaccounts int
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM action_runs`).Scan(&runs)
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM repos WHERE source NOT IN ('mirror','upstream')`).Scan(&repos)
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM action_runs WHERE status!='completed'`).Scan(&pending)
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM outbox WHERE done_at=''`).Scan(&outbox)
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM accounts`).Scan(&accounts)
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM subaccounts`).Scan(&subaccounts)
	fmt.Fprintf(w, "github_proxy_requests_total %d\n", atomic.LoadInt64(&s.reqTotal))
	fmt.Fprintf(w, "github_proxy_errors_total %d\n", atomic.LoadInt64(&s.errTotal))
	fmt.Fprintf(w, "github_proxy_repos %d\n", repos)
	fmt.Fprintf(w, "github_proxy_runs_total %d\n", runs)
	fmt.Fprintf(w, "github_proxy_runs_pending %d\n", pending)
	fmt.Fprintf(w, "github_proxy_outbox_pending %d\n", outbox)
	fmt.Fprintf(w, "github_proxy_accounts %d\n", accounts)
	fmt.Fprintf(w, "github_proxy_subaccounts %d\n", subaccounts)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"message": msg, "documentation_url": s_doc})
}

const s_doc = "https://docs.github.com/rest"

// auth resolves the caller's subaccount from the Authorization header.
func (s *Server) auth(r *http.Request) (*Subaccount, error) {
	tok := ""
	if a := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(a), "token ") {
		tok = strings.TrimSpace(a[6:])
	} else if strings.HasPrefix(strings.ToLower(a), "bearer ") {
		tok = strings.TrimSpace(a[7:])
	} else if t := r.URL.Query().Get("token"); t != "" {
		tok = t
	} else if t := r.Header.Get("X-Token"); t != "" {
		tok = t
	}
	return s.st.SubaccountByToken(tok)
}

// roleLevel returns 30/20/10/5 for maintainer/developer/watcher/tourist.
func roleLevel(role string) int {
	switch role {
	case "maintainer":
		return 30
	case "developer":
		return 20
	case "watcher":
		return 10
	case "tourist":
		return 5
	}
	return 0
}

// effectiveRole applies the whitelist policy: maintainer/developer privileges
// are only granted on repos created via the proxy or on whitelisted repos/orgs.
// All other repos are downgraded to watcher (read-only).
func (s *Server) effectiveRole(sub *Subaccount, owner, name string) string {
	if sub == nil {
		return "tourist"
	}
	// External (mirrored) repositories are read-only for everyone, regardless
	// of role or whitelist: no pushes, PRs, issues, workflows or watches.
	// Anonymous callers stay tourist; everyone else is capped at watcher.
	if s.st.RepoIsExternal(owner, name) {
		if roleLevel(sub.Role) > 10 {
			return "watcher"
		}
		return sub.Role
	}
	if roleLevel(sub.Role) >= 20 && !s.st.RepoWhitelisted(owner, name) {
		return "watcher"
	}
	return sub.Role
}

// repoSub returns a copy of sub with the effective role for owner/name.
func (s *Server) repoSub(sub *Subaccount, owner, name string) *Subaccount {
	if sub == nil {
		return &Subaccount{Login: "anonymous", Role: "tourist"}
	}
	cp := *sub
	cp.Role = s.effectiveRole(sub, owner, name)
	return &cp
}

func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	sub, err := s.auth(r)
	if err != nil {
		provided := r.Header.Get("Authorization") != "" || r.Header.Get("X-Token") != "" || r.URL.Query().Get("token") != ""
		if r.Method == http.MethodGet && !provided {
			// anonymous "tourist": read-only visibility into public proxy repos
			sub = &Subaccount{Login: "anonymous", Role: "tourist", Account: "", Scope: ""}
		} else {
			writeErr(w, 401, err.Error())
			return
		}
	}
	p := strings.TrimPrefix(r.URL.Path, "/api/v3")
	p = strings.TrimRight(p, "/")
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	switch {
	case p == "" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"current_user_url": s.host + "/api/v3/user"})
	case p == "/user" && r.Method == http.MethodGet:
		s.hUser(w, sub)
	case p == "/users" && r.Method == http.MethodGet:
		writeJSON(w, 200, []map[string]any{})
	case len(parts) == 2 && parts[0] == "orgs" && r.Method == http.MethodGet:
		var n int
		_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM subaccounts WHERE account=?`, parts[1]).Scan(&n)
		if n == 0 {
			writeErr(w, 404, "unsupported by github-proxy: unknown organization "+parts[1])
			return
		}
		writeJSON(w, 200, map[string]any{"login": parts[1], "id": 1, "type": "Organization", "name": parts[1]})
	case p == "/auth/token" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"token": cfgToken(r)})
	case p == "/rate_limit":
		writeJSON(w, 200, map[string]any{"resources": map[string]any{"core": map[string]any{"limit": 5000, "remaining": 5000}}})
	case len(parts) == 3 && parts[0] == "orgs" && parts[2] == "repos":
		s.hOrgRepos(w, r, sub, parts[1])
	case len(parts) == 1 && parts[0] == "users" && r.Method == http.MethodGet:
		writeErr(w, 404, "not found")
	case len(parts) == 2 && parts[0] == "users" && r.Method == http.MethodGet:
		s.hUserLookup(w, sub, parts[1])
	case len(parts) == 2 && parts[0] == "users" && parts[1] == "repos":
		s.hOrgRepos(w, r, sub, sub.Account)
	case len(parts) == 2 && parts[0] == "user" && parts[1] == "repos":
		s.hOrgRepos(w, r, sub, sub.Account)
	case len(parts) >= 3 && parts[0] == "repos":
		s.hRepo(w, r, sub, parts[1], parts[2], parts[3:])
	case len(parts) >= 2 && parts[0] == "search":
		s.hSearch(w, r, sub, parts[1])
	default:
		writeErr(w, 404, "unsupported by github-proxy: "+r.Method+" "+p)
	}
}

// hUser returns the calling subaccount. The parent GitHub account name and any
// real credentials are never exposed: only the local subaccount identity is.
func (s *Server) hUser(w http.ResponseWriter, sub *Subaccount) {
	writeJSON(w, 200, map[string]any{
		"login": sub.Login, "id": sub.ID, "type": "User",
		"name": sub.Login, "role": sub.Role, "scope": sub.Scope,
		"site_admin": false,
	})
}

func (s *Server) hOrgRepos(w http.ResponseWriter, r *http.Request, sub *Subaccount, org string) {
	if r.Method == http.MethodGet {
		rows, err := s.st.DB.Query(`SELECT owner,name,default_branch,description FROM repos WHERE owner=? AND source NOT IN ('mirror','upstream') ORDER BY name`, org)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		defer rows.Close()
		var out []map[string]any
		for rows.Next() {
			var owner, name, db, desc string
			if err := rows.Scan(&owner, &name, &db, &desc); err != nil {
				continue
			}
			hi, hw, hp := s.st.RepoFlags(owner, name)
			out = append(out, map[string]any{
				"id": name, "name": name, "full_name": owner + "/" + name, "owner": map[string]any{"login": owner},
				"default_branch": db, "description": desc, "private": false,
				"homepage": s.st.RepoHomepage(owner, name), "has_issues": hi, "has_wiki": hw, "has_projects": hp,
				"html_url": s.host + "/" + owner + "/" + name, "clone_url": s.host + "/" + owner + "/" + name + ".git",
			})
		}
		if out == nil {
			out = []map[string]any{}
		}
		writeJSON(w, 200, out)
		return
	}
	if r.Method == http.MethodPost {
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required to create repos")
			return
		}
		if org != sub.Account && !s.st.OrgWhitelisted(org) {
			writeErr(w, 403, "not allowed to create repositories under "+org)
			return
		}
		var body struct {
			Name          string   `json:"name"`
			Description   string   `json:"description"`
			DefaultBranch string   `json:"default_branch"`
			Protected     []string `json:"protected"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || body.Name == "" {
			writeErr(w, 422, "name is required")
			return
		}
		if body.DefaultBranch == "" {
			body.DefaultBranch = "main"
		}
		if err := s.st.SeedSourceAs(org, body.Name, body.DefaultBranch, body.Description, "local", sub.Login, body.Protected...); err != nil {
			writeErr(w, 422, err.Error())
			return
		}
		s.st.emitEvent("github.repo", "github.repo/"+org+"/"+body.Name, "repo_created", map[string]any{"actor": sub.Login})
		writeJSON(w, 201, map[string]any{
			"id": body.Name, "name": body.Name, "full_name": org + "/" + body.Name,
			"owner": map[string]any{"login": org}, "default_branch": body.DefaultBranch,
			"description": body.Description, "private": false,
			"html_url": s.host + "/" + org + "/" + body.Name, "clone_url": s.host + "/" + org + "/" + body.Name + ".git",
			"is_fork": false, "read_only": false, "source": "local",
		})
		return
	}
	writeErr(w, 405, "method not allowed")
}

func (s *Server) repoEvent(owner, name, ev string, payload any) {
	s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, ev, payload)
}

// resolveRepo returns local repo metadata, or mirrors an external GitHub
// repository on read (check-on-read: refreshes from upstream if available).
func (s *Server) resolveRepo(r *http.Request, owner, name string) (Repo, error) {
	if _, err := s.st.Repo2(owner, name); err == nil {
		return s.st.Repo2(owner, name)
	}
	if !validRepoSegment(owner) || !validRepoSegment(name) {
		return Repo{}, fmt.Errorf("repo %s/%s not found", owner, name)
	}
	// only mirror on plain read requests (GET/HEAD); writes to an unknown repo
	// are never treated as external
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return Repo{}, fmt.Errorf("repo %s/%s not found", owner, name)
	}
	meta, err := s.EnsureExternal(r.Context(), owner, name, true)
	if err != nil {
		return Repo{}, err
	}
	return meta, nil
}

func (s *Server) hRepo(w http.ResponseWriter, r *http.Request, sub *Subaccount, owner, name string, rest []string) {
	repo, err := s.resolveRepo(r, owner, name)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	// whitelist policy: non-whitelisted repos only allow watcher/tourist.
	// (repos created via the proxy or listed in the whitelist keep their role)
	sub = s.repoSub(sub, owner, name)
	// scope policy: a token scoped to specific repos/orgs cannot even read others.
	if sub.Role != "tourist" && !SubaccountHasRepoAccess(sub.Scope, owner, name) {
		writeErr(w, 404, "repository not found")
		return
	}
	// External repositories: reads only, any write is rejected explicitly.
	if s.isExternal(owner, name) && r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, 403, "external repository "+owner+"/"+name+" is read-only; create a new local repository via the proxy to make changes")
		return
	}
	if len(rest) == 0 {
		if r.Method == http.MethodPatch {
			if roleLevel(sub.Role) < 30 {
				writeErr(w, 403, "maintainer role required (and repo must be whitelisted)")
				return
			}
			// Strict field allowlist: gh repo edit only supports a small subset of
			// repository settings; anything else is rejected explicitly (never
			// silently ignored or forwarded).
			allowed := map[string]bool{
				"name": true, "description": true, "default_branch": true,
			}
			var raw map[string]any
			if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
				writeErr(w, 400, "invalid json: "+err.Error())
				return
			}
			for k := range raw {
				if !allowed[k] {
					writeErr(w, 422, "unsupported by github-proxy: repository field "+strconv.Quote(k)+" cannot be edited (supported: name, description, default_branch)")
					return
				}
			}
			var b struct {
				Name          string  `json:"name"`
				Description   *string `json:"description"`
				DefaultBranch *string `json:"default_branch"`
			}
			_ = json.NewDecoder(bytes.NewReader(mustMarshal(raw))).Decode(&b)
			updated, err := s.st.UpdateRepo(owner, name, RepoUpdate{
				Name: b.Name, Description: b.Description, DefaultBranch: b.DefaultBranch,
			}, sub.Login)
			if err != nil {
				writeErr(w, 422, err.Error())
				return
			}
			hi, hw, hp := s.st.RepoFlags(owner, updated.Name)
			writeJSON(w, 200, map[string]any{
				"id": updated.Name, "name": updated.Name, "full_name": owner + "/" + updated.Name,
				"owner": map[string]any{"login": owner}, "default_branch": updated.DefaultBranch,
				"description": updated.Description, "homepage": s.st.RepoHomepage(owner, updated.Name),
				"private": false, "has_issues": hi, "has_wiki": hw, "has_projects": hp,
				"html_url": s.host + "/" + owner + "/" + updated.Name, "clone_url": s.host + "/" + owner + "/" + updated.Name + ".git",
				"is_fork": false, "read_only": false, "source": "local",
			})
			return
		}
		if r.Method == http.MethodDelete {
			if roleLevel(sub.Role) < 30 {
				writeErr(w, 403, "maintainer role required (and repo must be whitelisted)")
				return
			}
			s.st.DeleteRepo(owner, name)
			s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "repo_deleted", map[string]any{"actor": sub.Login})
			w.WriteHeader(204)
			return
		}
		if r.Method == http.MethodGet {
			writeJSON(w, 200, map[string]any{
				"id": name, "name": name, "full_name": owner + "/" + name, "owner": map[string]any{"login": owner},
				"default_branch": repo.DefaultBranch, "description": repo.Description, "homepage": s.st.RepoHomepage(owner, name),
				"private": false, "has_issues": repoFlag(s, owner, name, 0), "has_wiki": repoFlag(s, owner, name, 1), "has_projects": repoFlag(s, owner, name, 2),
				"html_url": s.host + "/" + owner + "/" + name, "clone_url": s.host + "/" + owner + "/" + name + ".git",
				"whitelisted": s.st.RepoWhitelisted(owner, name), "effective_role": sub.Role,
				"read_only": s.isExternal(owner, name), "is_fork": false, "fork": false,
				"source": func() string {
					if s.isExternal(owner, name) {
						return "mirror"
					}
					return "local"
				}(),
				"permissions": map[string]any{"admin": sub.Role == "maintainer" && !s.isExternal(owner, name), "push": roleLevel(sub.Role) >= 20 && !s.isExternal(owner, name), "pull": true},
			})
			return
		}
		writeErr(w, 405, "method not allowed")
		return
	}
	sub2 := rest[0]
	switch sub2 {
	case "branches":
		s.hBranches(w, r, sub, owner, name, rest[1:])
	case "tags":
		tags, _ := s.st.Tags(owner, name)
		writeJSON(w, 200, tags)
	case "readme":
		repo2, _ := s.st.Repo2(owner, name)
		b64, err := s.st.ReadFile(owner, name, repo2.DefaultBranch, "README.md")
		if err != nil {
			writeErr(w, 404, "readme not found")
			return
		}
		data, _ := base64.StdEncoding.DecodeString(b64)
		writeJSON(w, 200, map[string]any{"name": "README.md", "path": "README.md", "encoding": "base64", "content": b64, "size": len(data),
			"html_url": s.host + "/" + owner + "/" + name + "#readme"})
	case "contents":
		s.hContents(w, r, sub, owner, name, strings.Join(rest[1:], "/"))
	case "git":
		s.hGit(w, r, sub, owner, name, rest[1:])
	case "labels":
		s.hLabels(w, r, sub, owner, name, rest[1:])
	case "releases":
		if len(rest) >= 3 && rest[1] == "assets" {
			s.hReleaseAsset(w, r, owner, name, atoi64(rest[2]))
			return
		}
		s.hReleases(w, r, sub, owner, name, rest[1:])
	case "pulls":
		s.hPulls(w, r, sub, owner, name, rest[1:])
	case "issues":
		s.hIssues(w, r, sub, owner, name, rest[1:])
	case "actions":
		s.hActions(w, r, sub, owner, name, rest[1:])
	case "events":
		evs, _, _ := s.st.Events(0, "github.repo/"+owner+"/"+name, 100)
		writeJSON(w, 200, evs)
	case "protection":
		prot, _ := s.st.Protected(owner, name)
		var out []map[string]any
		for _, p := range prot {
			out = append(out, map[string]any{"branch": p.Branch, "rules": p.Rules})
		}
		if out == nil {
			out = []map[string]any{}
		}
		writeJSON(w, 200, out)
	default:
		writeErr(w, 404, "unsupported by github-proxy: "+sub2)
	}
}

func (s *Server) hBranches(w http.ResponseWriter, r *http.Request, sub *Subaccount, owner, name string, rest []string) {
	if len(rest) == 0 && r.Method == http.MethodGet {
		brs, err := s.st.Branches(owner, name)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		var out []map[string]any
		for _, b := range brs {
			// developer sees own branches + protected + default
			own := s.st.BranchOwner(owner, name, b.Name)
			if lv := roleLevel(sub.Role); lv >= 20 && lv < 30 && own != "" && own != sub.Login {
				continue
			}
			out = append(out, map[string]any{"name": b.Name, "commit": map[string]any{"sha": b.SHA},
				"protected": s.st.repoProtected(owner, name)[b.Name] != nil})
		}
		if out == nil {
			out = []map[string]any{}
		}
		writeJSON(w, 200, out)
		return
	}
	if len(rest) == 1 && r.Method == http.MethodGet {
		brs, _ := s.st.Branches(owner, name)
		for _, b := range brs {
			if b.Name == rest[0] {
				writeJSON(w, 200, map[string]any{"name": b.Name, "commit": map[string]any{"sha": b.SHA},
					"protected": s.st.repoProtected(owner, name)[b.Name] != nil})
				return
			}
		}
		writeErr(w, 404, "branch not found")
		return
	}
	if len(rest) == 1 && r.Method == http.MethodDelete {
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required")
			return
		}
		b := rest[0]
		if s.st.repoProtected(owner, name)[b] != nil {
			writeErr(w, 422, "protected branch cannot be deleted")
			return
		}
		own := s.st.BranchOwner(owner, name, b)
		if sub.Role != "maintainer" && own != "" && own != sub.Login {
			writeErr(w, 403, "developer can only delete own branches")
			return
		}
		if err := s.st.DeleteBranch(owner, name, b); err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		s.repoEvent(owner, name, "branch_deleted", map[string]any{"branch": b, "actor": sub.Login})
		w.WriteHeader(204)
		return
	}
	writeErr(w, 405, "method not allowed")
}

func (s *Server) hContents(w http.ResponseWriter, r *http.Request, sub *Subaccount, owner, name, p string) {
	if r.Method != http.MethodGet {
		writeErr(w, 405, "read-only in v1")
		return
	}
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		repo, _ := s.st.Repo2(owner, name)
		ref = repo.DefaultBranch
	}
	if p == "" {
		// list directory: use git ls-tree
		dir := s.st.RepoDir(owner, name)
		out, err := gitOut(dir, "ls-tree", "--name-only", ref)
		if err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		var items []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if line == "" {
				continue
			}
			items = append(items, map[string]any{"name": line, "path": line, "type": "file"})
		}
		if items == nil {
			items = []map[string]any{}
		}
		writeJSON(w, 200, items)
		return
	}
	b64, err := s.st.ReadFile(owner, name, ref, p)
	if err != nil && r.URL.Query().Get("ref") == "" {
		// fall back to any branch containing the file (e.g. new workflow file
		// not yet on the default branch)
		if brs, _ := s.st.Branches(owner, name); len(brs) > 0 {
			for _, b := range brs {
				if b2, e2 := s.st.ReadFile(owner, name, b.Name, p); e2 == nil {
					b64, err = b2, nil
					break
				}
			}
		}
	}
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	data, _ := base64.StdEncoding.DecodeString(b64)
	writeJSON(w, 200, map[string]any{"name": filepath.Base(p), "path": p, "encoding": "base64", "content": b64, "size": len(data)})
}

func gitOut(dir string, args ...string) (string, error) {
	return git(dir, "local", args...)
}

func (s *Server) hGit(w http.ResponseWriter, r *http.Request, sub *Subaccount, owner, name string, rest []string) {
	// /git/ref/heads/<branch>, /git/refs/heads/<branch>
	if len(rest) >= 3 && (rest[0] == "ref" || rest[0] == "refs") {
		branch := strings.Join(rest[2:], "/")
		dir := s.st.RepoDir(owner, name)
		switch r.Method {
		case http.MethodGet:
			sha := RefSHA(dir, "refs/heads/"+branch)
			if sha == "" {
				writeErr(w, 404, "ref not found")
				return
			}
			writeJSON(w, 200, map[string]any{"ref": "refs/heads/" + branch, "object": map[string]any{"sha": sha, "type": "commit"}})
		case http.MethodPost: // create ref
			if roleLevel(sub.Role) < 20 {
				writeErr(w, 403, "developer role required")
				return
			}
			var body struct {
				Ref string `json:"ref"`
				SHA string `json:"sha"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			br := strings.TrimPrefix(body.Ref, "refs/heads/")
			if br == body.Ref || br == "" {
				// creating git/refs with ref path
				br = strings.Join(rest[2:], "/")
			}
			if s.st.repoProtected(owner, name)[br] != nil {
				writeErr(w, 422, "protected branch name")
				return
			}
			if err := s.st.CreateBranch(owner, name, br, body.SHA); err != nil {
				writeErr(w, 422, err.Error())
				return
			}
			s.st.SetBranchOwner(owner, name, br, sub.Login)
			s.repoEvent(owner, name, "branch_created", map[string]any{"branch": br, "actor": sub.Login})
			sha := RefSHA(dir, "refs/heads/"+br)
			writeJSON(w, 201, map[string]any{"ref": "refs/heads/" + br, "object": map[string]any{"sha": sha, "type": "commit"}})
		case http.MethodPatch:
			// not needed
			writeErr(w, 501, "not implemented")
		case http.MethodDelete:
			if roleLevel(sub.Role) < 20 {
				writeErr(w, 403, "developer role required")
				return
			}
			if s.st.repoProtected(owner, name)[branch] != nil {
				writeErr(w, 422, "protected branch")
				return
			}
			own := s.st.BranchOwner(owner, name, branch)
			if sub.Role != "maintainer" && own != "" && own != sub.Login {
				writeErr(w, 403, "not branch owner")
				return
			}
			if err := s.st.DeleteBranch(owner, name, branch); err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			s.repoEvent(owner, name, "branch_deleted", map[string]any{"branch": branch, "actor": sub.Login})
			w.WriteHeader(204)
		}
		return
	}
	writeErr(w, 404, "not found")
}

func (s *Server) hPulls(w http.ResponseWriter, r *http.Request, sub *Subaccount, owner, name string, rest []string) {
	if len(rest) == 0 {
		if r.Method == http.MethodGet {
			prs, err := s.st.PRs(owner, name)
			if err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			state := r.URL.Query().Get("state")
			var out []map[string]any
			for _, p := range prs {
				if state != "" && state != "all" && p.State != state {
					continue
				}
				if lv := roleLevel(sub.Role); lv >= 20 && lv < 30 && p.Author != "" && p.Author != sub.Login && p.Author != "branch:"+sub.Login {
					// developer sees own PRs
					if s.st.BranchOwner(owner, name, p.Head) != sub.Login {
						continue
					}
				}
				out = append(out, prJSON(owner, name, p))
			}
			if out == nil {
				out = []map[string]any{}
			}
			writeJSON(w, 200, out)
			return
		}
		if r.Method == http.MethodPost {
			if roleLevel(sub.Role) < 20 {
				writeErr(w, 403, "developer role required")
				return
			}
			var body struct {
				Title string `json:"title"`
				Body  string `json:"body"`
				Head  string `json:"head"`
				Base  string `json:"base"`
				Draft bool   `json:"draft"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || body.Head == "" || body.Base == "" {
				writeErr(w, 422, "head and base are required")
				return
			}
			if body.Title == "" {
				body.Title = body.Head
			}
			own := s.st.BranchOwner(owner, name, body.Head)
			if sub.Role != "maintainer" && own != "" && own != sub.Login {
				writeErr(w, 403, "developer may only open PRs from own branches")
				return
			}
			pr, err := s.st.CreatePRAs(owner, name, NewPR{Head: body.Head, Base: body.Base, Title: body.Title, Body: body.Body, Draft: body.Draft}, sub.Login)
			if err != nil {
				writeErr(w, 422, err.Error())
				return
			}
			s.repoEvent(owner, name, "pr_opened", map[string]any{"number": pr.Number, "title": pr.Title, "head": pr.Head, "base": pr.Base, "actor": sub.Login})
			writeJSON(w, 201, prJSON(owner, name, pr))
			return
		}
		writeErr(w, 405, "method not allowed")
		return
	}
	n, err := strconv.Atoi(rest[0])
	if err != nil {
		writeErr(w, 404, "bad pr number")
		return
	}
	if len(rest) == 1 {
		switch r.Method {
		case http.MethodGet:
			if acc := r.Header.Get("Accept"); strings.Contains(acc, "vnd.github.v3.diff") || strings.Contains(acc, "vnd.github.v3.patch") {
				prs, _ := s.st.PRs(owner, name)
				for _, p := range prs {
					if p.Number == n {
						out, err := gitOut(s.st.RepoDir(owner, name), "diff", p.Base+"..."+p.Head)
						if err != nil {
							writeErr(w, 500, err.Error())
							return
						}
						w.Header().Set("Content-Type", "text/x-patch")
						_, _ = io.WriteString(w, out)
						return
					}
				}
			}
			prs, _ := s.st.PRs(owner, name)
			for _, p := range prs {
				if p.Number == n {
					cm, _ := s.st.Comments(owner, name, n)
					rv, _ := s.st.Reviews(owner, name, n)
					out := prJSON(owner, name, p)
					out["comments"] = cm
					out["reviews"] = rv
					writeJSON(w, 200, out)
					return
				}
			}
			writeErr(w, 404, "pr not found")
		case http.MethodPatch:
			if roleLevel(sub.Role) < 20 {
				writeErr(w, 403, "developer role required")
				return
			}
			var body struct {
				Title string `json:"title"`
				Body  string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			pr, err := s.st.UpdatePR(owner, name, n, body.Title, body.Body)
			if err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			s.repoEvent(owner, name, "pr_updated", map[string]any{"number": n, "title": pr.Title, "actor": sub.Login})
			writeJSON(w, 200, prJSON(owner, name, pr))
		}
		return
	}
	sub2 := rest[1]
	switch sub2 {
	case "comments":
		if r.Method == http.MethodGet {
			cm, _ := s.st.Comments(owner, name, n)
			if cm == nil {
				cm = []Comment{}
			}
			writeJSON(w, 200, cm)
			return
		}
		if r.Method == http.MethodPost {
			if roleLevel(sub.Role) < 20 {
				writeErr(w, 403, "developer role required")
				return
			}
			var body struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Body == "" {
				writeErr(w, 422, "body is required")
				return
			}
			c, err := s.st.CommentPRAs(owner, name, n, body.Body, sub.Login)
			if err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			s.repoEvent(owner, name, "pr_commented", map[string]any{"number": n, "comment_id": c.ID, "body": c.Body, "actor": sub.Login})
			writeJSON(w, 201, map[string]any{"id": c.ID, "body": c.Body})
			return
		}
	case "reviews":
		if r.Method == http.MethodGet {
			rv, _ := s.st.Reviews(owner, name, n)
			if rv == nil {
				rv = []Review{}
			}
			writeJSON(w, 200, rv)
			return
		}
		if r.Method == http.MethodPost {
			if roleLevel(sub.Role) < 30 {
				writeErr(w, 403, "maintainer role required for review")
				return
			}
			var body struct {
				Event string `json:"event"`
				Body  string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Event == "" {
				body.Event = "COMMENT"
			}
			ev := strings.ToLower(body.Event)
			if err := s.st.ReviewPRAs(owner, name, n, ev, body.Body, sub.Login); err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			s.repoEvent(owner, name, "pr_review_submitted", map[string]any{"number": n, "state": ev, "body": body.Body, "actor": sub.Login})
			writeJSON(w, 200, map[string]any{"state": ev, "body": body.Body})
			return
		}
	case "merge":
		if r.Method != http.MethodPut && r.Method != http.MethodPost {
			writeErr(w, 405, "method not allowed")
			return
		}
		if roleLevel(sub.Role) < 30 {
			writeErr(w, 403, "maintainer role required to merge")
			return
		}
		var body struct {
			MergeMethod string `json:"merge_method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.MergeMethod == "" {
			body.MergeMethod = "merge"
		}
		pr, err := s.st.MergePRAs(owner, name, n, body.MergeMethod, sub.Login)
		if err != nil {
			writeErr(w, 409, err.Error())
			return
		}
		s.repoEvent(owner, name, "pr_merged", map[string]any{"number": n, "merged": true, "merge_sha": pr.MergeSHA, "base": pr.Base, "head": pr.Head, "actor": sub.Login})
		writeJSON(w, 200, map[string]any{"merged": true, "sha": pr.MergeSHA, "message": "Pull Request successfully merged"})
	case "close":
		if r.Method != http.MethodPost && r.Method != http.MethodPatch {
			writeErr(w, 405, "method not allowed")
			return
		}
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required")
			return
		}
		pr, err := s.st.ClosePR(owner, name, n)
		if err != nil {
			writeErr(w, 409, err.Error())
			return
		}
		s.repoEvent(owner, name, "pr_closed", map[string]any{"number": n, "merged": false, "actor": sub.Login})
		writeJSON(w, 200, prJSON(owner, name, pr))
	case "checks":
		// checks summary = action runs for the PR head branch; local cache only
		prs, _ := s.st.PRs(owner, name)
		headRef := ""
		for _, p := range prs {
			if p.Number == n {
				headRef = p.Head
				break
			}
		}
		runs, _ := s.st.Runs(owner, name)
		var out []map[string]any
		for _, run := range runs {
			br := strings.TrimPrefix(run.Ref, "refs/heads/")
			if run.Ref == "refs/pull/"+strconv.Itoa(n)+"/head" || run.Ref == "pull/"+strconv.Itoa(n) || (headRef != "" && br == headRef) {
				out = append(out, map[string]any{"name": run.Workflow, "status": run.Status, "conclusion": run.Conclusion, "run_id": run.ID})
			}
		}
		if out == nil {
			out = []map[string]any{}
		}
		writeJSON(w, 200, out)
	case "diff":
		prs, _ := s.st.PRs(owner, name)
		for _, p := range prs {
			if p.Number == n {
				out, err := gitOut(s.st.RepoDir(owner, name), "diff", p.Base+"..."+p.Head)
				if err != nil {
					writeErr(w, 500, err.Error())
					return
				}
				w.Header().Set("Content-Type", "text/x-patch")
				_, _ = io.WriteString(w, out)
				return
			}
		}
		writeErr(w, 404, "pr not found")
	case "reopen":
		if r.Method != http.MethodPost && r.Method != http.MethodPatch {
			writeErr(w, 405, "method not allowed")
			return
		}
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required")
			return
		}
		p, err := s.st.prGet(owner, name, n)
		if err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		if p.State == "closed" {
			_, _ = s.st.DB.Exec(`UPDATE prs SET state='open', updated_at=? WHERE owner=? AND name=? AND number=?`, nowRFC(), owner, name, n)
			p.State = "open"
		}
		s.repoEvent(owner, name, "pr_reopened", map[string]any{"number": n, "actor": sub.Login})
		writeJSON(w, 200, prJSON(owner, name, p))
	case "files", "commits":
		writeJSON(w, 200, []any{})
	default:
		writeErr(w, 404, "not found: "+sub2)
	}
}

func prJSON(owner, name string, p PR) map[string]any {
	return map[string]any{
		"number": p.Number, "title": p.Title, "body": p.Body, "state": p.State,
		"draft": p.Draft, "mergeable": p.Mergeable,
		"head": map[string]any{"ref": p.Head}, "base": map[string]any{"ref": p.Base},
		"user":             map[string]any{"login": p.Author},
		"merged":           p.State == "merged",
		"merged_by":        map[string]any{"login": p.MergedBy},
		"merge_commit_sha": p.MergeSHA,
		"comments":         p.Comments,
	}
}

func (s *Server) hIssues(w http.ResponseWriter, r *http.Request, sub *Subaccount, owner, name string, rest []string) {
	if len(rest) == 0 {
		if r.Method == http.MethodGet {
			rows, _ := s.st.DB.Query(`SELECT number,title,body,state,author FROM issues WHERE owner=? AND name=? ORDER BY number`, owner, name)
			defer rows.Close()
			var out []map[string]any
			for rows.Next() {
				var n int
				var title, body, state, author string
				_ = rows.Scan(&n, &title, &body, &state, &author)
				out = append(out, map[string]any{"number": n, "title": title, "body": body, "state": state, "user": map[string]any{"login": author}})
			}
			if out == nil {
				out = []map[string]any{}
			}
			writeJSON(w, 200, out)
			return
		}
		if r.Method == http.MethodPost {
			if roleLevel(sub.Role) < 20 {
				writeErr(w, 403, "developer role required")
				return
			}
			var body struct {
				Title  string   `json:"title"`
				Body   string   `json:"body"`
				Labels []string `json:"labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Title == "" {
				writeErr(w, 422, "title is required")
				return
			}
			n, _ := s.st.nextCounter(owner, name, "issue")
			_, err := s.st.DB.Exec(`INSERT INTO issues(owner,name,number,title,body,author,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
				owner, name, n, body.Title, body.Body, sub.Login, nowRFC(), nowRFC())
			if err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			if len(body.Labels) > 0 {
				s.st.SetIssueLabels(owner, name, n, body.Labels)
			}
			s.repoEvent(owner, name, "issue_opened", map[string]any{"number": n, "title": body.Title, "actor": sub.Login})
			writeJSON(w, 201, map[string]any{"number": n, "title": body.Title, "body": body.Body, "state": "open", "user": map[string]any{"login": sub.Login}})
			return
		}
	}
	n, _ := strconv.Atoi(rest[0])
	if len(rest) == 1 && r.Method == http.MethodGet {
		var title, body, state, author string
		err := s.st.DB.QueryRow(`SELECT title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, owner, name, n).Scan(&title, &body, &state, &author)
		if err != nil {
			writeErr(w, 404, "issue not found")
			return
		}
		writeJSON(w, 200, map[string]any{"number": n, "title": title, "body": body, "state": state, "user": map[string]any{"login": author}})
		return
	}
	if len(rest) == 1 && r.Method == http.MethodDelete {
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required")
			return
		}
		if err := s.st.DeleteIssue(owner, name, n, sub.Login); err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		w.WriteHeader(204)
		return
	}
	if len(rest) == 1 && r.Method == http.MethodPatch {
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required")
			return
		}
		var body struct {
			State  string   `json:"state"`
			Title  string   `json:"title"`
			Body   string   `json:"body"`
			Labels []string `json:"labels"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.State != "" {
			_, _ = s.st.DB.Exec(`UPDATE issues SET state=?, updated_at=? WHERE owner=? AND name=? AND number=?`, body.State, nowRFC(), owner, name, n)
			ev := "issue_updated"
			if body.State == "closed" {
				ev = "issue_closed"
			} else if body.State == "open" {
				ev = "issue_reopened"
			}
			s.repoEvent(owner, name, ev, map[string]any{"number": n, "state": body.State, "actor": sub.Login})
		}
		if body.Title != "" {
			_, _ = s.st.DB.Exec(`UPDATE issues SET title=?, updated_at=? WHERE owner=? AND name=? AND number=?`, body.Title, nowRFC(), owner, name, n)
		}
		if body.Body != "" {
			_, _ = s.st.DB.Exec(`UPDATE issues SET body=?, updated_at=? WHERE owner=? AND name=? AND number=?`, body.Body, nowRFC(), owner, name, n)
		}
		if body.Labels != nil {
			s.st.SetIssueLabels(owner, name, n, body.Labels)
		}
		writeJSON(w, 200, map[string]any{"number": n, "state": body.State})
		return
	}
	if len(rest) == 2 && rest[1] == "comments" {
		if r.Method == http.MethodGet {
			rows, _ := s.st.DB.Query(`SELECT id,author,body FROM issue_comments WHERE owner=? AND name=? AND issue_number=? ORDER BY id`, owner, name, n)
			defer rows.Close()
			var out []map[string]any
			for rows.Next() {
				var id int64
				var author, body string
				_ = rows.Scan(&id, &author, &body)
				out = append(out, map[string]any{"id": id, "body": body, "user": map[string]any{"login": author}})
			}
			if out == nil {
				out = []map[string]any{}
			}
			writeJSON(w, 200, out)
			return
		}
		if r.Method == http.MethodPost {
			if roleLevel(sub.Role) < 20 {
				writeErr(w, 403, "developer role required")
				return
			}
			var body struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			res, _ := s.st.DB.Exec(`INSERT INTO issue_comments(owner,name,issue_number,author,body,created_at) VALUES(?,?,?,?,?,?)`, owner, name, n, sub.Login, body.Body, nowRFC())
			cid, _ := res.LastInsertId()
			s.repoEvent(owner, name, "issue_commented", map[string]any{"number": n, "comment_id": cid, "body": body.Body, "actor": sub.Login})
			writeJSON(w, 201, map[string]any{"id": cid, "body": body.Body, "user": map[string]any{"login": sub.Login}})
			return
		}
	}
	writeErr(w, 404, "not found")
}

// workflowFiles returns the workflow file names on a branch (empty if none).
func workflowFiles(dir, branch string) []string {
	out, err := git(dir, "local", "ls-tree", "--name-only", branch+":.github/workflows")
	if err != nil {
		return nil
	}
	var files []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && (strings.HasSuffix(line, ".yml") || strings.HasSuffix(line, ".yaml")) {
			files = append(files, line)
		}
	}
	return files
}

// resolveWorkflow resolves a workflow reference (file name, stem, numeric id
// as shown by GitHub's API, or "0") to a file name and stable id. It searches
// the default branch first, then any branch/tag containing workflows.
func (s *Server) resolveWorkflow(owner, name, ref string) (file string, id int, ok bool) {
	repo, err := s.st.Repo2(owner, name)
	if err != nil {
		return "", 0, false
	}
	dir := s.st.RepoDir(owner, name)
	var branches []string
	if ref != "" {
		branches = append(branches, ref)
	}
	branches = append(branches, repo.DefaultBranch)
	if brs, _ := s.st.Branches(owner, name); len(brs) > 0 {
		for _, b := range brs {
			if b.Name != repo.DefaultBranch && b.Name != ref {
				branches = append(branches, b.Name)
			}
		}
	}
	for _, br := range branches {
		files := workflowFiles(dir, br)
		for i, f := range files {
			stem := strings.TrimSuffix(strings.TrimSuffix(f, ".yml"), ".yaml")
			if f == ref || stem == ref || strconv.Itoa(i+1) == ref || (ref == "0" && i == 0) {
				return f, i + 1, true
			}
		}
	}
	return "", 0, false
}

func (s *Server) hActions(w http.ResponseWriter, r *http.Request, sub *Subaccount, owner, name string, rest []string) {
	if len(rest) == 0 {
		writeErr(w, 404, "not found")
		return
	}
	switch rest[0] {
	case "runs":
		if len(rest) == 1 && r.Method == http.MethodGet {
			runs, err := s.st.Runs(owner, name)
			if err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			var out []map[string]any
			for _, run := range runs {
				out = append(out, runJSON(run))
			}
			if out == nil {
				out = []map[string]any{}
			}
			writeJSON(w, 200, map[string]any{"total_count": len(out), "workflow_runs": out})
			return
		}
		if len(rest) >= 2 {
			id, err := strconv.ParseInt(rest[1], 10, 64)
			if err != nil {
				writeErr(w, 404, "bad run id")
				return
			}
			// Run ids are local proxy ids only (GitHub run ids are not accepted).
			if len(rest) == 2 && r.Method == http.MethodGet {
				runs, _ := s.st.Runs(owner, name)
				for _, run := range runs {
					if run.ID == id {
						out := runJSON(run)
						rows, _ := s.st.DB.Query(`SELECT id,name,status,conclusion,runner_name,steps_json FROM action_jobs WHERE run_id=?`, id)
						var jobs []map[string]any
						for rows.Next() {
							var jid int64
							var jn, js, jc, rn, st string
							_ = rows.Scan(&jid, &jn, &js, &jc, &rn, &st)
							jobs = append(jobs, map[string]any{"id": jid, "name": jn, "status": js, "conclusion": jc, "runner_name": rn})
						}
						rows.Close()
						out["jobs"] = jobs
						if maps := s.st.RunMappings(id); len(maps) > 0 {
							out["upstream_runs"] = maps
						}
						writeJSON(w, 200, out)
						return
					}
				}
				writeErr(w, 404, "run not found")
				return
			}
			if len(rest) == 3 && rest[2] == "artifacts" && r.Method == http.MethodGet {
				writeJSON(w, 200, map[string]any{"total_count": 0, "artifacts": []any{}})
				return
			}
			if len(rest) == 3 && rest[2] == "timing" && r.Method == http.MethodGet {
				writeJSON(w, 200, map[string]any{"run_duration_ms": 1000, "billable": map[string]any{}})
				return
			}
			if len(rest) == 3 && rest[2] == "logs" && r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "zip") {
				s.serveRunLogsZip(w, r, owner, name, id)
				return
			}
			if len(rest) == 3 && rest[2] == "cancel" && r.Method == http.MethodPost {
				if roleLevel(sub.Role) < 20 {
					writeErr(w, 403, "developer role required")
					return
				}
				if err := s.st.CancelRun(owner, name, id); err != nil {
					writeErr(w, 404, err.Error())
					return
				}
				writeJSON(w, 202, map[string]any{"ok": true})
				return
			}
			if len(rest) == 3 && rest[2] == "logs" && r.Method == http.MethodGet {
				s.serveRunLogs(w, r, owner, name, id)
				return
			}
			if len(rest) == 3 && rest[2] == "rerun" && r.Method == http.MethodPost {
				if roleLevel(sub.Role) < 20 {
					writeErr(w, 403, "developer role required")
					return
				}
				runs, _ := s.st.Runs(owner, name)
				for _, run := range runs {
					if run.ID == id {
						_, _ = s.st.DB.Exec(`UPDATE action_runs SET status='queued', conclusion='', sync_state='pending_dispatch', attempt=attempt+1 WHERE id=?`, id)
						_, _ = s.st.DB.Exec(`INSERT INTO outbox(kind,payload_json,created_at) VALUES('dispatch',?,?)`,
							fmt.Sprintf(`{"run_id":%d,"owner":%q,"name":%q,"workflow":%q,"ref":%q}`, id, owner, name, run.Workflow, run.Ref), nowRFC())
						writeJSON(w, 201, map[string]any{"ok": true})
						return
					}
				}
				writeErr(w, 404, "run not found")
				return
			}
		}
	case "workflows":
		if len(rest) == 1 && r.Method == http.MethodGet {
			dir := s.st.RepoDir(owner, name)
			repo2, _ := s.st.Repo2(owner, name)
			files := workflowFiles(dir, repo2.DefaultBranch)
			if len(files) == 0 {
				if brs, _ := s.st.Branches(owner, name); len(brs) > 0 {
					for _, b := range brs {
						if f := workflowFiles(dir, b.Name); len(f) > 0 {
							files = f
							break
						}
					}
				}
			}
			var wfs []map[string]any
			for i, line := range files {
				wfs = append(wfs, map[string]any{"id": i + 1, "name": strings.TrimSuffix(strings.TrimSuffix(line, ".yml"), ".yaml"),
					"path": ".github/workflows/" + line, "state": "active"})
			}
			if wfs == nil {
				wfs = []map[string]any{}
			}
			writeJSON(w, 200, map[string]any{"total_count": len(wfs), "workflows": wfs})
			return
		}
		if len(rest) == 3 && rest[2] == "runs" && r.Method == http.MethodGet {
			runs, err := s.st.Runs(owner, name)
			if err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			wfFilter := rest[1]
			var out []map[string]any
			for _, run := range runs {
				if wfFilter != "" && strconv.FormatInt(run.ID, 10) != wfFilter && run.Workflow != wfFilter &&
					strings.TrimSuffix(strings.TrimSuffix(run.Workflow, ".yml"), ".yaml") != strings.TrimSuffix(strings.TrimSuffix(wfFilter, ".yml"), ".yaml") {
					continue
				}
				out = append(out, runJSON(run))
			}
			if out == nil {
				out = []map[string]any{}
			}
			writeJSON(w, 200, map[string]any{"total_count": len(out), "workflow_runs": out})
			return
		}
		if len(rest) == 2 && r.Method == http.MethodGet {
			repo2, err := s.st.Repo2(owner, name)
			if err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			wf, idNum, ok := s.resolveWorkflow(owner, name, rest[1])
			if !ok {
				writeErr(w, 404, "workflow not found: "+rest[1])
				return
			}
			data := []byte{}
			ref := r.URL.Query().Get("ref")
			if ref != "" {
				if b64, serr := s.st.ReadFile(owner, name, ref, ".github/workflows/"+wf); serr == nil {
					data, _ = base64.StdEncoding.DecodeString(b64)
				}
			}
			if len(data) == 0 {
				if b64, serr := s.st.ReadFile(owner, name, repo2.DefaultBranch, ".github/workflows/"+wf); serr == nil {
					data, _ = base64.StdEncoding.DecodeString(b64)
				}
			}
			writeJSON(w, 200, map[string]any{"id": idNum, "name": strings.TrimSuffix(strings.TrimSuffix(wf, ".yml"), ".yaml"),
				"path": ".github/workflows/" + wf, "state": "active", "content": string(data),
				"html_url": s.host + "/" + owner + "/" + name + "/actions/workflows/" + wf, "badge_url": ""})
			return
		}
		if len(rest) >= 2 && rest[len(rest)-1] == "dispatches" && r.Method == http.MethodPost {
			if roleLevel(sub.Role) < 20 {
				writeErr(w, 403, "developer role required")
				return
			}
			wf, _, ok := s.resolveWorkflow(owner, name, rest[1])
			if !ok {
				writeErr(w, 404, "workflow not found: "+rest[1])
				return
			}
			var body struct {
				Ref    string            `json:"ref"`
				Inputs map[string]string `json:"inputs"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Ref == "" {
				repo, _ := s.st.Repo2(owner, name)
				body.Ref = repo.DefaultBranch
			}
			if strings.HasPrefix(body.Ref, "refs/heads/") {
				body.Ref = strings.TrimPrefix(body.Ref, "refs/heads/")
			}
			run, err := s.st.TriggerRunAs(owner, name, wf, body.Ref, body.Inputs, sub.Login)
			if err != nil {
				writeErr(w, 422, err.Error())
				return
			}
			s.repoEvent(owner, name, "action_run_queued", map[string]any{"run_id": run.ID, "workflow": wf, "ref": body.Ref, "actor": sub.Login})
			writeJSON(w, 201, map[string]any{"run_id": run.ID, "status": "queued"})
			return
		}
	case "dispatch":
		if r.Method == http.MethodPost {
			if roleLevel(sub.Role) < 20 {
				writeErr(w, 403, "developer role required")
				return
			}
			var body struct {
				EventType     string            `json:"event_type"`
				ClientPayload map[string]string `json:"client_payload"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			run, err := s.st.TriggerRunAs(owner, name, body.EventType, "main", body.ClientPayload, sub.Login)
			if err != nil {
				writeErr(w, 422, err.Error())
				return
			}
			writeJSON(w, 201, map[string]any{"run_id": run.ID})
			return
		}
	}
	writeErr(w, 404, "not found")
}

func runJSON(r ActionRun) map[string]any {
	branch := strings.TrimPrefix(r.Ref, "refs/heads/")
	attempt := r.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	upURL := ""
	if r.UpstreamRunID != 0 {
		upURL = fmt.Sprintf("https://github.com/actions/runs/%d", r.UpstreamRunID)
	}
	return map[string]any{
		"id": r.ID, "run_id": r.ID, "run_number": r.ID, "run_attempt": attempt,
		"upstream_run_id": r.UpstreamRunID, "upstream_run_url": upURL,
		"name": r.Workflow, "workflow_id": 1, "workflow": r.Workflow, "head_branch": branch, "head_sha": "",
		"status": r.Status, "conclusion": r.Conclusion, "html_url": r.URL, "duration_s": r.DurationS,
		"display_title": r.Workflow + " (" + r.Ref + ")",
		"event":         "workflow_dispatch", "actor": map[string]any{"login": ""}, "triggering_actor": map[string]any{"login": ""},
		"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z", "run_started_at": "2026-01-01T00:00:00Z",
		"jobs_url": "", "logs_url": "", "check_suite_id": 1, "check_suite_node_id": "",
		"head_commit":     map[string]any{"id": "", "message": r.Workflow},
		"repository":      map[string]any{"id": 1, "name": "", "full_name": "", "private": false},
		"head_repository": map[string]any{"id": 1, "name": "", "full_name": "", "private": false},
	}
}

func (s *Server) serveRunLogs(w http.ResponseWriter, r *http.Request, owner, name string, runID int64) {
	rows, err := s.st.DB.Query(`SELECT l.job_id,l.path,j.name FROM action_logs l LEFT JOIN action_jobs j ON j.id=l.job_id WHERE l.run_id=?`, runID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer rows.Close()
	for rows.Next() {
		var jobID int64
		var p, jn string
		_ = rows.Scan(&jobID, &p, &jn)
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Log-Source", "local-cache")
		fmt.Fprintf(w, "=== job %s ===\n%s", jn, data)
		return
	}
	writeErr(w, 404, "no cached logs for this run yet (sync pending)")
}

func (s *Server) hSearch(w http.ResponseWriter, r *http.Request, sub *Subaccount, kind string) {
	q := strings.ToLower(r.URL.Query().Get("q"))
	if kind != "repositories" {
		writeErr(w, 404, "unsupported by github-proxy: search/"+kind+" (only search/repositories is implemented)")
		return
	}
	rows, _ := s.st.DB.Query(`SELECT owner,name,default_branch,description,source FROM repos ORDER BY owner,name`)
	var items []map[string]any
	seen := map[string]bool{}
	for rows.Next() {
		var owner, name, db, desc, src string
		_ = rows.Scan(&owner, &name, &db, &desc, &src)
		full := owner + "/" + name
		if q != "" && !strings.Contains(strings.ToLower(full+" "+desc), q) {
			continue
		}
		items = append(items, map[string]any{"full_name": full, "name": name, "owner": map[string]any{"login": owner}, "description": desc, "default_branch": db})
		seen[strings.ToLower(full)] = true
	}
	rows.Close()
	// read-through: ask GitHub (through the outbound worker) when a client or
	// query is available; results are cached in SQLite with a TTL.
	if s.out != nil && r.URL.Query().Get("local") != "true" {
		cacheKey := "repos:" + strings.ToLower(q)
		var out map[string]any
		if raw, ok := s.st.searchCacheGet(cacheKey, 10*time.Minute); ok {
			_ = json.Unmarshal(raw, &out)
		} else {
			res, err := s.out.SearchRepos(r.Context(), q, 30)
			if err == nil {
				out = res
				s.st.searchCachePut(cacheKey, res)
			}
		}
		if out != nil {
			if list, ok := out["items"].([]any); ok {
				for _, it := range list {
					m, _ := it.(map[string]any)
					full, _ := m["full_name"].(string)
					if full == "" || seen[strings.ToLower(full)] {
						continue
					}
					if priv, _ := m["private"].(bool); priv {
						// only public upstream repositories may be mirrored
						continue
					}
					seen[strings.ToLower(full)] = true
					items = append(items, map[string]any{
						"full_name": full, "name": m["name"], "owner": m["owner"], "description": m["description"],
						"default_branch": m["default_branch"], "stargazers_count": m["stargazers_count"], "private": m["private"],
						"html_url": m["html_url"], "clone_url": m["clone_url"], "external": true,
					})
				}
			}
		}
	}
	if items == nil {
		items = []map[string]any{}
	}
	writeJSON(w, 200, map[string]any{"total_count": len(items), "items": items})
}

// --- admin API (operator only) ---

func (s *Server) admin(w http.ResponseWriter, r *http.Request) {
	if s.adminToken != "" {
		got := r.Header.Get("X-Admin-Token")
		if got == "" {
			got = r.URL.Query().Get("admin_token")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.adminToken)) != 1 {
			writeErr(w, 401, "admin token required")
			return
		}
	}
	p := strings.TrimPrefix(r.URL.Path, "/admin")
	switch {
	case strings.HasPrefix(p, "/subaccounts/") && len(p) > len("/subaccounts/"):
		login := strings.TrimPrefix(p, "/subaccounts/")
		switch r.Method {
		case http.MethodPatch:
			var b struct {
				Disabled *bool  `json:"disabled"`
				Role     string `json:"role"`
				Scope    string `json:"scope"`
			}
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b.Disabled != nil {
				if err := s.st.DisableSubaccount(login, *b.Disabled); err != nil {
					writeErr(w, 404, err.Error())
					return
				}
			}
			if b.Role != "" {
				if b.Role != "maintainer" && b.Role != "developer" && b.Role != "watcher" {
					writeErr(w, 422, "invalid role")
					return
				}
				_, _ = s.st.DB.Exec(`UPDATE subaccounts SET role=? WHERE login=?`, b.Role, login)
			}
			if b.Scope != "" {
				_, _ = s.st.DB.Exec(`UPDATE subaccounts SET scope=? WHERE login=?`, b.Scope, login)
			}
			sub, err := s.st.SubaccountByTokenOrLogin(login)
			if err != nil {
				writeErr(w, 404, "subaccount not found")
				return
			}
			writeJSON(w, 200, sub)
		case http.MethodDelete:
			if err := s.st.DeleteSubaccount(login); err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			writeJSON(w, 200, map[string]any{"ok": true})
		default:
			writeErr(w, 405, "method not allowed")
		}
	case p == "/rotate-token" && r.Method == http.MethodPost:
		var b struct {
			Login string `json:"login"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		tok, err := s.st.RotateSubaccountToken(b.Login)
		if err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"login": b.Login, "token": tok})
	case p == "/accounts" && r.Method == http.MethodPost:
		var b struct {
			Name        string `json:"name"`
			GithubToken string `json:"github_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b.Name == "" {
			writeErr(w, 422, "name required")
			return
		}
		if err := s.st.CreateAccount(b.Name, b.GithubToken); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 201, map[string]any{"ok": true})
	case p == "/subaccounts":
		switch r.Method {
		case http.MethodGet:
			subs, _ := s.st.ListSubaccounts(r.URL.Query().Get("account"))
			writeJSON(w, 200, subs)
		case http.MethodPost:
			var b struct {
				Account string `json:"account"`
				Login   string `json:"login"`
				Role    string `json:"role"`
				Scope   string `json:"scope"`
				Token   string `json:"token"`
			}
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b.Account == "" || b.Login == "" || b.Role == "" {
				writeErr(w, 422, "account, login, role required")
				return
			}
			_ = s.st.CreateAccount(b.Account, "")
			if err := s.st.CreateSubaccount(b.Account, b.Login, b.Role, b.Scope, b.Token); err != nil {
				writeErr(w, 409, err.Error())
				return
			}
			sub, _ := s.st.SubaccountByTokenOrLogin(b.Login)
			writeJSON(w, 201, sub)
		}
	case p == "/repos" && r.Method == http.MethodPost:
		var b struct {
			Owner         string   `json:"owner"`
			Name          string   `json:"name"`
			DefaultBranch string   `json:"default_branch"`
			Description   string   `json:"description"`
			Source        string   `json:"source"`
			Protected     []string `json:"protected"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b.Owner == "" || b.Name == "" {
			writeErr(w, 422, "owner and name required")
			return
		}
		if b.DefaultBranch == "" {
			b.DefaultBranch = "main"
		}
		if err := s.st.SeedSourceAs(b.Owner, b.Name, b.DefaultBranch, b.Description, b.Source, "admin", b.Protected...); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		// make sure a default admin subaccount can access? no: only explicit subaccounts.
		writeJSON(w, 201, map[string]any{"ok": true, "repo": b.Owner + "/" + b.Name})
	case p == "/whitelist":
		switch r.Method {
		case http.MethodGet:
			wl, _ := s.st.ListWhitelist()
			writeJSON(w, 200, wl)
		case http.MethodPost:
			var b struct {
				Kind  string `json:"kind"`
				Value string `json:"value"`
				Org   string `json:"org"`
				Repo  string `json:"repo"`
			}
			_ = json.NewDecoder(r.Body).Decode(&b)
			if b.Kind == "" {
				b.Kind = WhiteOrg
			}
			if b.Value == "" {
				if b.Kind == WhiteOrg {
					b.Value = b.Org
				} else {
					b.Value = b.Repo
				}
			}
			if err := s.st.AddWhitelist(b.Kind, b.Value); err != nil {
				writeErr(w, 422, err.Error())
				return
			}
			wl, _ := s.st.ListWhitelist()
			writeJSON(w, 201, wl)
		case http.MethodDelete:
			kind := r.URL.Query().Get("kind")
			if kind == "" {
				kind = WhiteOrg
			}
			val := r.URL.Query().Get("value")
			if val == "" {
				val = r.URL.Query().Get("org")
			}
			if val == "" {
				val = r.URL.Query().Get("repo")
			}
			if err := s.st.RemoveWhitelist(kind, val); err != nil {
				writeErr(w, 422, err.Error())
				return
			}
			wl, _ := s.st.ListWhitelist()
			writeJSON(w, 200, wl)
		default:
			writeErr(w, 405, "method not allowed")
		}
	case p == "/mirror-source" && r.Method == http.MethodPost:
		var b struct {
			Owner    string `json:"owner"`
			Name     string `json:"name"`
			CloneURL string `json:"clone_url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b.Owner == "" || b.Name == "" {
			writeErr(w, 422, "owner and name required")
			return
		}
		_, _ = s.st.DB.Exec(`INSERT INTO repos_external_meta(owner,name,clone_url) VALUES(?,?,?)
			ON CONFLICT(owner,name) DO UPDATE SET clone_url=excluded.clone_url`, b.Owner, b.Name, b.CloneURL)
		writeJSON(w, 200, map[string]any{"ok": true})
	case p == "/upstream" && r.Method == http.MethodPost:
		var b struct {
			Owner string `json:"owner"`
			Name  string `json:"name"`
			URL   string `json:"url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b.Owner == "" || b.Name == "" {
			writeErr(w, 422, "owner and name required")
			return
		}
		if _, err := s.st.Repo2(b.Owner, b.Name); err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		// upstream_url mirrors pushes from a LOCAL repo to its own GitHub repo;
		// it does not turn the repository into an external (read-only) mirror.
		if _, err := s.st.DB.Exec(`UPDATE repos SET upstream_url=? WHERE owner=? AND name=?`, strings.TrimSpace(b.URL), b.Owner, b.Name); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "upstream_url": b.URL})
	case p == "/repos" && r.Method == http.MethodDelete:
		owner, name := r.URL.Query().Get("owner"), r.URL.Query().Get("name")
		if owner == "" || name == "" {
			writeErr(w, 422, "owner and name required")
			return
		}
		if _, err := s.st.Repo2(owner, name); err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		s.st.DeleteRepo(owner, name)
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "repo_deleted", map[string]any{})
		writeJSON(w, 200, map[string]any{"ok": true})
	case p == "/events" && r.Method == http.MethodGet:
		var since int64
		if v := r.URL.Query().Get("since"); v != "" {
			since, _ = strconv.ParseInt(v, 10, 64)
		}
		evs, maxSeq, _ := s.st.Events(since, r.URL.Query().Get("resource_id"), 500)
		writeJSON(w, 200, map[string]any{"events": evs, "max_seq": maxSeq})
	case p == "/hook/pre-receive" && r.Method == http.MethodPost:
		var b struct {
			Owner  string `json:"owner"`
			Name   string `json:"name"`
			Ref    string `json:"ref"`
			OldSHA string `json:"old"`
			NewSHA string `json:"new"`
			Login  string `json:"login"`
			Role   string `json:"role"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if s.st.RepoIsExternal(b.Owner, b.Name) {
			writeJSON(w, 200, map[string]any{"ok": false, "reason": "external repository " + b.Owner + "/" + b.Name + " is read-only; create a new local repository via the proxy to make changes"})
			return
		}
		// whitelist policy: non-whitelisted repos can only be read (watcher/tourist)
		eff := b.Role
		if roleLevel(eff) >= 20 && !s.st.RepoWhitelisted(b.Owner, b.Name) {
			eff = "watcher"
		}
		if roleLevel(eff) < 20 {
			writeJSON(w, 200, map[string]any{"ok": false, "reason": "watcher/tourist is read-only on this repo (not whitelisted and not created via proxy)"})
			return
		}
		// tags: maintainer only (and only on whitelisted/local repos)
		if strings.HasPrefix(b.Ref, "refs/tags/") {
			if roleLevel(eff) < 30 {
				writeJSON(w, 200, map[string]any{"ok": false, "reason": "maintainer role required to write tags"})
				return
			}
			s.st.emitEvent("github.repo", "github.repo/"+b.Owner+"/"+b.Name, "tag_created",
				map[string]any{"tag": strings.TrimPrefix(b.Ref, "refs/tags/"), "sha": b.NewSHA, "actor": b.Login})
			writeJSON(w, 200, map[string]any{"ok": true})
			return
		}
		if !strings.HasPrefix(b.Ref, "refs/heads/") {
			writeJSON(w, 200, map[string]any{"ok": false, "reason": "only branch and tag refs may be pushed"})
			return
		}
		branch := strings.TrimPrefix(b.Ref, "refs/heads/")
		if s.st.repoProtected(b.Owner, b.Name)[branch] != nil {
			writeJSON(w, 200, map[string]any{"ok": false, "reason": "protected branch " + branch + " cannot be pushed directly; open a PR"})
			return
		}
		creating := strings.Trim(b.OldSHA, "0") == ""
		deleting := strings.Trim(b.NewSHA, "0") == ""
		ownerLogin := s.st.BranchOwner(b.Owner, b.Name, branch)
		if roleLevel(eff) < 30 && !creating {
			if ownerLogin == "" || ownerLogin != b.Login {
				writeJSON(w, 200, map[string]any{"ok": false, "reason": "only the branch owner or a maintainer can update/delete branch " + branch})
				return
			}
		}
		if creating && !deleting {
			s.st.SetBranchOwner(b.Owner, b.Name, branch, b.Login)
		}
		if deleting {
			_, _ = s.st.DB.Exec(`DELETE FROM branches_owner WHERE owner=? AND name=? AND branch=?`, b.Owner, b.Name, branch)
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	case p == "/hook/post-receive" && r.Method == http.MethodPost:
		var b struct {
			Owner  string `json:"owner"`
			Name   string `json:"name"`
			Ref    string `json:"ref"`
			OldSHA string `json:"old"`
			NewSHA string `json:"new"`
			Login  string `json:"login"`
			Role   string `json:"role"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b.Owner == "" || b.Name == "" || !strings.HasPrefix(b.Ref, "refs/") {
			writeJSON(w, 200, map[string]any{"ok": true})
			return
		}
		ev := "ref_updated"
		payload := map[string]any{"ref": b.Ref, "after_sha": b.NewSHA, "before_sha": b.OldSHA, "actor": b.Login}
		if strings.HasPrefix(b.Ref, "refs/heads/") {
			br := strings.TrimPrefix(b.Ref, "refs/heads/")
			ev = "branch_pushed"
			payload["branch"] = br
			if strings.Trim(b.OldSHA, "0") == "" && strings.Trim(b.NewSHA, "0") != "" {
				s.st.SetBranchOwner(b.Owner, b.Name, br, b.Login)
			}
			if strings.Trim(b.NewSHA, "0") == "" {
				_, _ = s.st.DB.Exec(`DELETE FROM branches_owner WHERE owner=? AND name=? AND branch=?`, b.Owner, b.Name, br)
			}
		} else if strings.HasPrefix(b.Ref, "refs/tags/") {
			ev = "tag_created"
			payload["tag"] = strings.TrimPrefix(b.Ref, "refs/tags/")
			payload["sha"] = b.NewSHA
		}
		s.st.emitEvent("github.repo", "github.repo/"+b.Owner+"/"+b.Name, ev, payload)
		var upstream string
		_ = s.st.DB.QueryRow(`SELECT upstream_url FROM repos WHERE owner=? AND name=?`, b.Owner, b.Name).Scan(&upstream)
		if upstream != "" && strings.HasPrefix(b.Ref, "refs/") {
			_, _ = s.st.DB.Exec(`INSERT INTO outbox(kind,payload_json,created_at) VALUES('push',?,?)`,
				fmt.Sprintf(`{"owner":%q,"name":%q,"ref":%q,"old":%q,"new":%q}`, b.Owner, b.Name, b.Ref, b.OldSHA, b.NewSHA), nowRFC())
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	default:
		writeErr(w, 404, "not found")
	}
}

func (s *Store) SubaccountByTokenOrLogin(login string) (*Subaccount, error) {
	var a Subaccount
	var dis int
	err := s.DB.QueryRow(`SELECT id,account,login,role,scope,token,disabled FROM subaccounts WHERE login=?`, login).
		Scan(&a.ID, &a.Account, &a.Login, &a.Role, &a.Scope, &a.Token, &dis)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// --- Git Smart HTTP via git http-backend ---

func (s *Server) gitHTTP(w http.ResponseWriter, r *http.Request) {
	// path: /<owner>/<repo>.git/<rest>
	path := strings.TrimPrefix(r.URL.Path, "/")
	idx := strings.Index(path, ".git/")
	if idx < 0 {
		if strings.HasSuffix(path, ".git") {
			idx = len(path) - 4
		} else {
			writeErr(w, 404, "not found")
			return
		}
	}
	repoPath := path[:idx] // owner/repo
	rest := path[idx:]     // .git/...
	parts := strings.SplitN(repoPath, "/", 2)
	if len(parts) != 2 {
		writeErr(w, 404, "not found")
		return
	}
	owner, name := parts[0], parts[1]
	receive := strings.HasSuffix(rest, "git-receive-pack") || strings.HasSuffix(rest, "git-receive-pack/")
	if _, err := s.st.Repo2(owner, name); err != nil {
		if receive {
			writeErr(w, 404, "repository not found")
			return
		}
		// check-on-read: mirror an external repository before serving refs
		if _, err := s.EnsureExternal(r.Context(), owner, name, true); err != nil {
			writeErr(w, 404, "repository not found")
			return
		}
	} else if !receive && s.isExternal(owner, name) && strings.Contains(rest, "info/refs") {
		// check-on-read: refresh an existing mirror from upstream before the
		// client fetches refs so clones always see the latest state.
		s.refreshExternalThrottled(r.Context(), owner, name, 2*time.Second)
	}
	sub, err := s.authGit(r)
	if err != nil {
		_, _, hasBasic := r.BasicAuth()
		provided := hasBasic || r.Header.Get("Authorization") != ""
		// anonymous "tourist": read-only Git access (clone/fetch) when no
		// credentials were sent; a bad/disabled token is rejected outright.
		if !receive && !provided {
			sub = &Subaccount{Login: "anonymous", Role: "tourist"}
		} else {
			w.Header().Set("WWW-Authenticate", `Basic realm="lgh"`)
			writeErr(w, 401, "authentication failed (username ignored, password=subaccount token)")
			return
		}
	}
	sub = s.repoSub(sub, owner, name)
	if sub.Role != "tourist" && !SubaccountHasRepoAccess(sub.Scope, owner, name) {
		writeErr(w, 404, "repository not found")
		return
	}
	if receive && s.isExternal(owner, name) {
		writeErr(w, 403, "external repository "+owner+"/"+name+" is read-only; create a new local repository via the proxy to make changes")
		return
	}
	// receive-pack requires developer+
	if receive {
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "read-only role (watcher/tourist) cannot push")
			return
		}
	}
	// Pre-receive hook runs inside git-http-backend and receives the pushing
	// identity via the per-request CGI environment (never process-global env).
	_ = InstallHook(s.st.RepoDir(owner, name), s.host+"/admin/hook", s.adminToken)
	// The hook has no server-side state: the per-request identity is passed
	// via CGI env vars to git-http-backend, so concurrent pushes cannot mix.
	h := &cgi.Handler{
		Path: gitHTTPBackendPath(),
		Env: []string{
			"GIT_PROJECT_ROOT=" + filepath.Join(s.st.Dir, "repos"),
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=" + sub.Login,
			"REMOTE_ADDR=127.0.0.1",
			"GH_PROXY_OWNER=" + owner,
			"GH_PROXY_NAME=" + name,
			"GH_PROXY_USER=" + sub.Login,
			"GH_PROXY_ROLE=" + sub.Role,
		},
		Args: []string{"http-backend"},
	}
	h.ServeHTTP(w, r)
}

func (s *Server) authGit(r *http.Request) (*Subaccount, error) {
	if u, p, ok := r.BasicAuth(); ok && p != "" {
		_ = u
		return s.st.SubaccountByToken(p)
	}
	return s.auth(r)
}

func gitHTTPBackendPath() string {
	for _, p := range []string{"/usr/lib/git-core/git-http-backend", "/usr/libexec/git-core/git-http-backend", "/usr/bin/git-http-backend"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "git-http-backend"
}

var _ = slog.Info
var _ = time.Now

func cfgToken(r *http.Request) string {
	a := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(a), "token ") {
		return strings.TrimSpace(a[6:])
	}
	if strings.HasPrefix(strings.ToLower(a), "bearer ") {
		return strings.TrimSpace(a[7:])
	}
	return ""
}

// hUserLookup serves GET /api/v3/users/<login> so tools like `gh repo create`
// can tell whether the target is a user or an organization. Accounts with
// subaccounts (or whitelisted orgs) are reported as Organization.
// hUserLookup serves GET /api/v3/users/<login>. Only grouping accounts (the
// local "org" names under which subaccounts live) are reported as
// Organization; any other login is reported as an opaque User. Upstream
// GitHub identities are never queried or leaked.
func (s *Server) hUserLookup(w http.ResponseWriter, sub *Subaccount, login string) {
	var cnt int
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM subaccounts WHERE account=?`, login).Scan(&cnt)
	if cnt > 0 {
		writeJSON(w, 200, map[string]any{"login": login, "id": 1, "type": "Organization", "name": login, "avatar_url": ""})
		return
	}
	writeJSON(w, 200, map[string]any{"login": login, "id": 2, "type": "User", "name": login, "avatar_url": ""})
}

// serveRunLogsZip serves cached logs as a GitHub-style zip archive for
// `gh run view --log`, while plain GET /logs returns text (lgh default).
func (s *Server) serveRunLogsZip(w http.ResponseWriter, r *http.Request, owner, name string, runID int64) {
	rows, err := s.st.DB.Query(`SELECT l.job_id,l.path,COALESCE(j.name,'job') FROM action_logs l LEFT JOIN action_jobs j ON j.id=l.job_id WHERE l.run_id=?`, runID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer rows.Close()
	type entry struct {
		name string
		data []byte
	}
	var entries []entry
	for rows.Next() {
		var jobID int64
		var p, jn string
		_ = rows.Scan(&jobID, &p, &jn)
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		entries = append(entries, entry{name: fmt.Sprintf("%s/%d_%s.txt", jn, jobID, jn), data: b})
	}
	if len(entries) == 0 {
		writeErr(w, 404, "no cached logs for this run yet (sync pending)")
		return
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		f, _ := zw.Create(e.name)
		_, _ = f.Write(e.data)
	}
	_ = zw.Close()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("X-Log-Source", "local-cache")
	_, _ = w.Write(buf.Bytes())
}

// SetOutbound configures the outbound GitHub client used for external repo
// read-through mirroring and search (normally the same client as the worker).
func (s *Server) SetOutbound(o *Outbound) { s.out = o }

func (s *Server) mirrorLock(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locks == nil {
		s.locks = map[string]*sync.Mutex{}
	}
	if l, ok := s.locks[key]; ok {
		return l
	}
	l := &sync.Mutex{}
	s.locks[key] = l
	return l
}

// responseWriter is the subset of http.ResponseWriter used by rejectExternalWrite.
type responseWriter = http.ResponseWriter

// isExternalPath reports whether a relative API path targets an external repo.
func (s *Server) isExternalPath(owner, name string) bool { return s.st.RepoIsExternal(owner, name) }

func mustMarshal(v any) []byte { b, _ := json.Marshal(v); return b }

func repoFlag(s *Server, owner, name string, which int) bool {
	hi, hw, hp := s.st.RepoFlags(owner, name)
	switch which {
	case 0:
		return hi
	case 1:
		return hw
	}
	return hp
}

type reqIDKey struct{}

func contextWithReqID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, reqIDKey{}, id)
}

func reqIDFrom(ctx context.Context) string {
	if ctx != nil {
		if v, ok := ctx.Value(reqIDKey{}).(string); ok {
			return v
		}
	}
	return ""
}
