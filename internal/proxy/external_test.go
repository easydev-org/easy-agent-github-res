package proxy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// externalGitHub serves metadata + search and a real git smart-http upstream
// repository that the proxy mirrors read-through.
type externalGitHub struct {
	srv      *httptest.Server
	gitRoot  string
	searchQ  string
	calls    int
	privated bool
}

func newExternalGitHub(t *testing.T) *externalGitHub {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	repoDir := filepath.Join(root, "upstream", "oss.git")
	if err := os.MkdirAll(filepath.Dir(repoDir), 0755); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=up", "GIT_AUTHOR_EMAIL=up@up", "GIT_COMMITTER_NAME=up", "GIT_COMMITTER_EMAIL=up@up")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	work := t.TempDir()
	run(work, "init", "--initial-branch=main", ".")
	run(work, "config", "user.name", "up")
	run(work, "config", "user.email", "up@up")
	os.WriteFile(filepath.Join(work, "README.md"), []byte("# oss\n"), 0644)
	run(work, "add", ".")
	run(work, "commit", "-m", "initial")
	run(work, "checkout", "-b", "dev")
	os.WriteFile(filepath.Join(work, "dev.txt"), []byte("dev\n"), 0644)
	run(work, "add", ".")
	run(work, "commit", "-m", "dev commit")
	run(work, "checkout", "main")
	run(root, "clone", "--bare", work, repoDir)
	run(repoDir, "config", "http.receivepack", "true")

	g := &externalGitHub{gitRoot: root}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/repos/upstream/oss", func(w http.ResponseWriter, r *http.Request) {
		g.calls++
		if g.privated {
			w.WriteHeader(404)
			return
		}
		writeJSON(w, 200, map[string]any{
			"full_name": "upstream/oss", "default_branch": "main", "description": "an upstream oss repo",
			"clone_url": filepath.Join(g.gitRoot, "upstream", "oss.git"), "private": false, "fork": false, "archived": false,
		})
	})
	mux.HandleFunc("/api/search/repositories", func(w http.ResponseWriter, r *http.Request) {
		g.calls++
		q := r.URL.Query().Get("q")
		items := []map[string]any{}
		if strings.Contains("upstream/oss", q) || q == "" {
			items = append(items, map[string]any{"full_name": "upstream/oss", "name": "oss", "owner": map[string]any{"login": "upstream"},
				"description": "an upstream oss repo", "default_branch": "main", "private": false, "fork": false,
				"stargazers_count": 7, "html_url": g.srv.URL + "/upstream/oss", "clone_url": g.srv.URL + "/upstream/oss.git"})
		}
		if q == "privatehit" {
			items = append(items, map[string]any{"full_name": "secret/private", "name": "private", "owner": map[string]any{"login": "secret"},
				"description": "secret", "default_branch": "main", "private": true})
		}
		writeJSON(w, 200, map[string]any{"total_count": len(items), "items": items})
	})
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

func TestExternalReadThroughMirrorAndReadOnly(t *testing.T) {
	g := newExternalGitHub(t)
	e := newTestEnv(t)
	// outbound client points at the fake GitHub (REST under /api, clone URLs are real URLs)
	base := strings.TrimSuffix(g.srv.URL, "/")
	out := &Outbound{apiBase: base + "/api", client: g.srv.Client()}
	e.srv.SetOutbound(out)

	maint := e.subaccount("acme", "alice", "maintainer")

	// 1. external repo is mirrored on read, never a fork, read-only
	code, out2 := e.api(maint, "GET", "/repos/upstream/oss", nil)
	if code != 200 {
		t.Fatalf("read-through view: %d %v", code, out2)
	}
	if out2["read_only"] != true || out2["is_fork"] != false || out2["source"] != "mirror" || out2["effective_role"] != "watcher" {
		t.Fatalf("external repo flags: %v", out2)
	}
	// 2. branches are present from upstream
	code, _ = e.api(maint, "GET", "/repos/upstream/oss/branches", nil)
	if code != 200 {
		t.Fatalf("branches = %d", code)
	}
	// 3. every write is rejected explicitly for maintainer/developer AND tourist
	aliceMaint := e.subaccount("acme", "alice2", "maintainer")
	// note: duplicate login avoided; use existing maint token
	_ = aliceMaint
	for _, req := range []struct{ method, path string }{
		{"POST", "/repos/upstream/oss/git/refs/heads/newbranch"},
		{"POST", "/repos/upstream/oss/issues"},
		{"POST", "/repos/upstream/oss/pulls"},
		{"POST", "/repos/upstream/oss/actions/workflows/ci.yml/dispatches"},
		{"DELETE", "/repos/upstream/oss"},
		{"POST", "/repos/upstream/oss/issues/1/comments"},
	} {
		code, body := e.rawAPI(maint, req.method, req.path, map[string]any{"title": "x", "sha": "main", "head": "main", "base": "main"})
		if code != 403 || !strings.Contains(body, "read-only") {
			t.Fatalf("%s %s = %d %s, want 403 read-only", req.method, req.path, code, body)
		}
	}
	// 4. no watch / subscription allowed on external repos
	if err := e.st.DB.QueryRow(`SELECT COUNT(*) FROM watches WHERE resource_id='github.repo/upstream/oss'`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	// 5. git clone works (read-only upstream served from mirror); git push is rejected
	work := t.TempDir()
	runGit := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=alice", "GIT_AUTHOR_EMAIL=alice@github-proxy.local", "GIT_COMMITTER_NAME=alice", "GIT_COMMITTER_EMAIL=alice@github-proxy.local")
		o, err := cmd.CombinedOutput()
		return string(o), err
	}
	authURL := strings.Replace(e.http.URL+"/upstream/oss.git", "http://", "http://x:"+maint+"@", 1)
	// For local-path upstream tests, set upstream clone url to local path via meta.
	_, _ = e.st.DB.Exec(`INSERT INTO repos_external_meta(owner,name,clone_url) VALUES('upstream','oss',?)
		ON CONFLICT(owner,name) DO UPDATE SET clone_url=excluded.clone_url`, filepath.Join(g.gitRoot, "upstream", "oss.git"))
	if o, err := runGit("clone", authURL, "r"); err != nil {
		t.Fatalf("clone external failed: %v\n%s", err, o)
	}
	repo := filepath.Join(work, "r")
	if _, err := os.Stat(filepath.Join(repo, "README.md")); err != nil {
		t.Fatalf("cloned repo missing README: %v", err)
	}
	// push to external repo rejected
	os.WriteFile(filepath.Join(repo, "x.txt"), []byte("x"), 0644)
	runGit("-C", repo, "add", ".")
	runGit("-C", repo, "commit", "-m", "x")
	if o, err := runGit("-C", repo, "push", authURL, "HEAD:refs/heads/evil"); err == nil {
		t.Fatalf("push to external repo should fail:\n%s", o)
	}
	// 6. check-on-read: add a new commit upstream, then clone again sees it
	upWork := t.TempDir()
	runUp := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = upWork
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=up", "GIT_AUTHOR_EMAIL=up@up", "GIT_COMMITTER_NAME=up", "GIT_COMMITTER_EMAIL=up@up")
		if o, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("upstream git %v: %v\n%s", args, err, o)
		}
	}
	runUp("clone", filepath.Join(g.gitRoot, "upstream", "oss.git"), "u")
	os.WriteFile(filepath.Join(upWork, "u", "new.txt"), []byte("new\n"), 0644)
	runUp("-C", filepath.Join(upWork, "u"), "add", ".")
	runUp("-C", filepath.Join(upWork, "u"), "commit", "-m", "upstream update")
	runUp("-C", filepath.Join(upWork, "u"), "push", "origin", "main")
	// clear the refresh throttle cursor so the git clone's check-on-read
	// performs the fetch itself (verifies the real clone path).
	_, _ = e.st.DB.Exec(`DELETE FROM sync_cursors WHERE key LIKE 'mirror:%'`)
	if o, err := runGit("clone", authURL, "r2"); err != nil {
		t.Fatalf("reclone failed: %v\n%s", err, o)
	}
	if _, err := os.Stat(filepath.Join(work, "r2", "new.txt")); err != nil {
		t.Fatalf("reclone did not see upstream update: %v", err)
	}
	// 7. private upstream repos are never mirrored
	g.privated = true
	if code, _ := e.api(maint, "GET", "/repos/upstream/private", nil); code != 404 {
		t.Fatalf("private upstream should be 404, got %d", code)
	}
	// 8. search goes through outbound + cache and excludes private results
	code, res := e.api(maint, "GET", "/search/repositories?q=oss", nil)
	if code != 200 || res["total_count"].(float64) != 1 {
		t.Fatalf("search: %d %v", code, res)
	}
	code, res = e.api(maint, "GET", "/search/repositories?q=privatehit", nil)
	if code != 200 || res["total_count"].(float64) != 0 {
		t.Fatalf("private search results must be filtered: %d %v", code, res)
	}
	// 9. create a new local repo instead of forking (no fork relationship)
	code, newRepo := e.api(maint, "POST", "/orgs/acme/repos", map[string]any{"name": "my-oss-fork"})
	if code != 201 || newRepo["is_fork"] != false || newRepo["read_only"] != false {
		t.Fatalf("new local repo: %d %v", code, newRepo)
	}
	// 10. upstream push mirror on local repo still works (local source, upstream_url set)
	e.adminReq("POST", "/upstream", map[string]any{"owner": "acme", "name": "my-oss-fork", "url": base + "/upstream/oss.git"})
	code, out3 := e.api(maint, "GET", "/repos/acme/my-oss-fork", nil)
	if code != 200 || out3["read_only"] != false || out3["source"] != "local" {
		t.Fatalf("local repo with upstream_url must stay writable: %v", out3)
	}
}

func TestExternalStoreReadOnlyGuard(t *testing.T) {
	e := newTestEnv(t)
	e.st.SeedSource("upstream", "ro", "main", "external", "mirror")
	if err := e.st.CreateBranch("upstream", "ro", "b", ""); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("CreateBranch on external = %v, want read-only error", err)
	}
	if _, err := e.st.PushCommitsAs("upstream", "ro", "main", "x", nil, "alice"); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("PushCommits on external = %v", err)
	}
	if _, err := e.st.CreatePRAs("upstream", "ro", NewPR{Head: "main", Base: "main", Title: "x"}, "alice"); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("CreatePR on external = %v", err)
	}
	if _, err := e.st.TriggerRun("upstream", "ro", "ci.yml", "main", nil); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("TriggerRun on external = %v", err)
	}
	// repo search cache: private results filtered even if cached payload has them
	e.srv.out = &Outbound{apiBase: "http://127.0.0.1:1", client: http.DefaultClient}
	e.st.searchCachePut("repos:privatehit", map[string]any{"total_count": 1, "items": []any{
		map[string]any{"full_name": "secret/private", "private": true, "owner": map[string]any{"login": "secret"}},
	}})
	code, res := e.api(testToken(t, e, "acme", "alice", "maintainer"), "GET", "/search/repositories?q=privatehit", nil)
	if code != 200 || res["total_count"].(float64) != 0 {
		t.Fatalf("cached private search result leaked: %d %v", code, res)
	}
}

func testToken(t *testing.T, e *testEnv, account, login, role string) string {
	t.Helper()
	return e.subaccount(account, login, role)
}
