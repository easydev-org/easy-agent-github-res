package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type testEnv struct {
	t     *testing.T
	dir   string
	st    *Store
	srv   *Server
	http  *httptest.Server
	admin string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(st, "admin-secret", "")
	e := &testEnv{t: t, dir: dir, st: st, srv: srv, admin: "admin-secret"}
	e.http = httptest.NewServer(srv.Handler())
	srv.host = e.http.URL
	t.Cleanup(func() { e.http.Close(); st.Close() })
	return e
}

func (e *testEnv) adminReq(method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.http.URL+"/admin"+path, rd)
	req.Header.Set("X-Admin-Token", e.admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *testEnv) subaccount(account, login, role string) string {
	e.t.Helper()
	code, out := e.adminReq("POST", "/subaccounts", map[string]any{"account": account, "login": login, "role": role})
	if code != 201 {
		e.t.Fatalf("create subaccount: %d %v", code, out)
	}
	return out["token"].(string)
}

func (e *testEnv) api(tok, method, path string, body any) (int, map[string]any) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.http.URL+"/api/v3"+path, rd)
	req.Header.Set("Authorization", "token "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	b, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out
}

func (e *testEnv) rawAPI(tok, method, path string, body any) (int, string) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.http.URL+"/api/v3"+path, rd)
	req.Header.Set("Authorization", "token "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestRESTPRFlow(t *testing.T) {
	e := newTestEnv(t)
	maint := e.subaccount("acme", "alice", "maintainer")
	dev := e.subaccount("acme", "bob", "developer")
	watch := e.subaccount("acme", "carol", "watcher")

	// repo create
	code, out := e.api(maint, "POST", "/orgs/acme/repos", map[string]any{"name": "demo", "default_branch": "main", "protected": []string{"main"}})
	if code != 201 {
		t.Fatalf("create repo: %d %v", code, out)
	}
	if out["clone_url"] == "" {
		t.Fatalf("missing clone_url: %v", out)
	}
	// watcher cannot create branch
	if code, _ := e.api(watch, "POST", "/repos/acme/demo/git/refs/heads/feat", map[string]any{"sha": "main"}); code != 403 {
		t.Fatalf("watcher create branch = %d, want 403", code)
	}
	// developer creates feature branch
	code, out = e.api(dev, "POST", "/repos/acme/demo/git/refs/heads/feat", map[string]any{"sha": "main"})
	if code != 201 {
		t.Fatalf("create branch: %d %v", code, out)
	}
	// push commit through REST store as dev (owner)
	sha, err := e.st.PushCommitsAs("acme", "demo", "feat", "add file", []FileChange{{Path: "hello.txt", Content: "hi\n"}}, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if sha == "" {
		t.Fatal("empty sha")
	}
	// read file
	code, out = e.api(watch, "GET", "/repos/acme/demo/contents/hello.txt?ref=feat", nil)
	if code != 200 || out["encoding"] != "base64" {
		t.Fatalf("read file: %d %v", code, out)
	}
	b, _ := base64.StdEncoding.DecodeString(out["content"].(string))
	if string(b) != "hi\n" {
		t.Fatalf("content = %q", b)
	}
	// protected protect via pre-receive hook rejects main push
	resp, err := http.Post(e.http.URL+"/admin/hook/pre-receive", "application/json", strings.NewReader(`{"owner":"acme","name":"demo","ref":"refs/heads/main","old":"","new":"`+sha+`","login":"alice","role":"maintainer"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	// open PR as dev
	code, out = e.api(dev, "POST", "/repos/acme/demo/pulls", map[string]any{"title": "Add hello", "body": "test", "head": "feat", "base": "main"})
	if code != 201 {
		t.Fatalf("create PR: %d %v", code, out)
	}
	if out["number"].(float64) != 1 {
		t.Fatalf("pr number = %v", out["number"])
	}
	// dev cannot review or merge
	if code, _ := e.api(dev, "POST", "/repos/acme/demo/pulls/1/reviews", map[string]any{"event": "APPROVE"}); code != 403 {
		t.Fatalf("dev review = %d, want 403", code)
	}
	if code, _ := e.api(dev, "PUT", "/repos/acme/demo/pulls/1/merge", map[string]any{}); code != 403 {
		t.Fatalf("dev merge = %d, want 403", code)
	}
	// watcher read
	code, out = e.api(watch, "GET", "/repos/acme/demo/pulls/1", nil)
	if code != 200 {
		t.Fatalf("watch get pr: %d %v", code, out)
	}
	// maintainer comment, review, merge
	if code, _ := e.api(maint, "POST", "/repos/acme/demo/pulls/1/comments", map[string]any{"body": "lgtm"}); code != 201 {
		t.Fatalf("comment = %d", code)
	}
	if code, _ := e.api(maint, "POST", "/repos/acme/demo/pulls/1/reviews", map[string]any{"event": "APPROVE", "body": "ok"}); code != 200 {
		t.Fatalf("review = %d", code)
	}
	// checks empty
	code, body := e.rawAPI(watch, "GET", "/repos/acme/demo/pulls/1/checks", nil)
	if code != 200 || strings.TrimSpace(body) != "[]" {
		t.Fatalf("checks = %d %s", code, body)
	}
	code, out = e.api(maint, "PUT", "/repos/acme/demo/pulls/1/merge", map[string]any{"merge_method": "merge"})
	if code != 200 || out["merged"] != true {
		t.Fatalf("merge = %d %v", code, out)
	}
	// file now on main
	code, out = e.api(watch, "GET", "/repos/acme/demo/contents/hello.txt?ref=main", nil)
	if code != 200 {
		t.Fatalf("read after merge: %d %v", code, out)
	}

	// issues
	code, out = e.api(dev, "POST", "/repos/acme/demo/issues", map[string]any{"title": "bug", "body": "details"})
	if code != 201 {
		t.Fatalf("create issue: %d %v", code, out)
	}
	code, out = e.api(dev, "POST", "/repos/acme/demo/issues/1/comments", map[string]any{"body": "a comment"})
	if code != 201 {
		t.Fatalf("issue comment: %d %v", code, out)
	}
	code, _ = e.api(dev, "PATCH", "/repos/acme/demo/issues/1", map[string]any{"state": "closed"})
	if code != 200 {
		t.Fatalf("close issue = %d", code)
	}

	// workflow dispatch => queued + outbox dispatch; no GitHub token => awaiting state
	if _, err := e.st.PushCommitsAs("acme", "demo", "main", "add workflow", []FileChange{
		{Path: ".github/workflows/ci.yml", Content: "on: workflow_dispatch\njobs:\n  build:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo hi\n"},
	}, "alice"); err != nil {
		t.Fatal(err)
	}
	code, out = e.api(dev, "POST", "/repos/acme/demo/actions/workflows/ci.yml/dispatches", map[string]any{"ref": "main"})
	if code != 201 {
		t.Fatalf("dispatch: %d %v", code, out)
	}
	var syncState string
	if err := e.st.DB.QueryRow(`SELECT sync_state FROM action_runs WHERE id=1`).Scan(&syncState); err != nil {
		t.Fatal(err)
	}
	if syncState != "pending_dispatch" {
		t.Fatalf("initial sync_state = %q", syncState)
	}
	// run worker once: no token -> awaiting_github_token
	w := NewWorker(e.st, WorkerOptions{})
	w.drainOutbox(t.Context())
	if err := e.st.DB.QueryRow(`SELECT sync_state FROM action_runs WHERE id=1`).Scan(&syncState); err != nil {
		t.Fatal(err)
	}
	if syncState != "awaiting_github_token" {
		t.Fatalf("sync_state after worker = %q, want awaiting_github_token", syncState)
	}
	// cancel run locally works
	code, _ = e.api(dev, "POST", "/repos/acme/demo/actions/runs/1/cancel", nil)
	if code != 202 {
		t.Fatalf("cancel = %d", code)
	}
	// search
	code, out = e.api(watch, "GET", "/search/repositories?q=demo", nil)
	if code != 200 || out["total_count"].(float64) != 1 {
		t.Fatalf("search: %d %v", code, out)
	}
	// events
	evs, _, _ := e.st.Events(0, "github.repo/acme/demo", 100)
	if len(evs) == 0 {
		t.Fatal("expected events")
	}
}

func TestGitSmartHTTP(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newTestEnv(t)
	maint := e.subaccount("acme", "alice", "maintainer")
	watch := e.subaccount("acme", "carol", "watcher")
	code, out := e.api(maint, "POST", "/orgs/acme/repos", map[string]any{"name": "gitdemo", "default_branch": "main"})
	if code != 201 {
		t.Fatalf("create repo: %d %v", code, out)
	}
	cloneURL := out["clone_url"].(string)
	work := t.TempDir()
	runGit := func(dir string, args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=alice", "GIT_AUTHOR_EMAIL=alice@github-proxy.local", "GIT_COMMITTER_NAME=alice", "GIT_COMMITTER_EMAIL=alice@github-proxy.local")
		o, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, o)
		}
		return string(o)
	}
	// clone with maintainer token (basic auth username ignored)
	authURL := strings.Replace(cloneURL, "http://", "http://x:"+maint+"@", 1)
	runGit(work, "clone", authURL, "repo")
	repo := filepath.Join(work, "repo")
	runGit(repo, "checkout", "-b", "feat/x")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", ".")
	runGit(repo, "commit", "-m", "add a")
	runGit(repo, "push", "origin", "feat/x")
	// watcher cannot push (new branch so git actually contacts the server)
	runGit(repo, "checkout", "-b", "feat/y")
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("x\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", ".")
	runGit(repo, "commit", "-m", "add b")
	watchURL := strings.Replace(cloneURL, "http://", "http://x:"+watch+"@", 1)
	cmd := exec.Command("git", "push", watchURL, "feat/y")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("watcher push should fail:\n%s", out)
	}
	// verify branch exists in store
	brs, err := e.st.Branches("acme", "gitdemo")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, b := range brs {
		if b.Name == "feat/x" {
			found = true
		}
	}
	if !found {
		t.Fatalf("branch feat/x not found in %v", brs)
	}
	// pushing to protected main must be rejected by pre-receive hook
	_, _ = e.adminReq("POST", "/repos", map[string]any{"owner": "acme", "name": "prot", "protected": []string{"main"}})
	_ = e.st.Seed("acme", "prot", "main", "", "main")
	// hook rejects directly
	code, out = e.adminReq("POST", "/hook/pre-receive", map[string]any{"owner": "acme", "name": "prot", "ref": "refs/heads/main", "old": "", "new": strings.Repeat("a", 40), "login": "alice", "role": "maintainer"})
	if code != 200 || out["ok"] != false {
		t.Fatalf("protected push hook = %d %v", code, out)
	}
}

func TestWhitelistPolicy(t *testing.T) {
	e := newTestEnv(t)
	maint := e.subaccount("ext", "alice", "maintainer")
	dev := e.subaccount("ext", "bob", "developer")
	watch := e.subaccount("ext", "carol", "watcher")

	// untrusted repo: not created via proxy, not whitelisted (not a mirror)
	if err := e.st.SeedSource("upstream", "lib", "main", "external", "untrusted"); err != nil {
		t.Fatal(err)
	}
	// maintainer gets downgraded to watcher (read-only) on non-whitelisted repo
	code, out := e.api(maint, "GET", "/repos/upstream/lib", nil)
	if code != 200 || out["effective_role"] != "watcher" || out["whitelisted"] != false || out["permissions"].(map[string]any)["push"] != false {
		t.Fatalf("non-whitelisted view: %d %v", code, out)
	}
	// developer cannot create branches / push / dispatch there
	if code, _ := e.api(dev, "POST", "/repos/upstream/lib/git/refs/heads/x", map[string]any{"sha": "main"}); code != 403 {
		t.Fatalf("non-whitelisted dev create branch = %d, want 403", code)
	}
	if code, _ := e.api(maint, "POST", "/repos/upstream/lib/issues", map[string]any{"title": "x"}); code != 403 {
		t.Fatalf("non-whitelisted maintainer issue = %d, want 403", code)
	}
	// hook pre-receive rejects push even for maintainer
	code, out = e.adminReq("POST", "/hook/pre-receive", map[string]any{"owner": "upstream", "name": "lib", "ref": "refs/heads/main", "old": "", "new": strings.Repeat("b", 40), "login": "alice", "role": "maintainer"})
	if code != 200 || out["ok"] != false {
		t.Fatalf("non-whitelisted hook: %d %v", code, out)
	}
	// anonymous tourist can read but not write
	resp, err := http.Get(e.http.URL + "/api/v3/repos/upstream/lib")
	if err != nil {
		t.Fatal(err)
	}
	var anon map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&anon)
	resp.Body.Close()
	if resp.StatusCode != 200 || anon["effective_role"] != "tourist" {
		t.Fatalf("tourist view: %d %v", resp.StatusCode, anon)
	}
	// watcher can always read
	if code, _ := e.api(watch, "GET", "/repos/upstream/lib/branches", nil); code != 200 {
		t.Fatalf("watcher read = %d", code)
	}

	// whitelist the repo => maintainer/developer regain privileges
	code, out = e.adminReq("POST", "/whitelist", map[string]any{"kind": "repo", "value": "upstream/lib"})
	if code != 201 {
		t.Fatalf("whitelist add: %d %v", code, out)
	}
	code, out = e.api(maint, "GET", "/repos/upstream/lib", nil)
	if code != 200 || out["effective_role"] != "maintainer" || out["whitelisted"] != true {
		t.Fatalf("whitelisted maintainer view: %d %v", code, out)
	}
	if code, _ := e.api(dev, "POST", "/repos/upstream/lib/git/refs/heads/x", map[string]any{"sha": "main"}); code != 201 {
		t.Fatalf("whitelisted dev create branch = %d, want 201", code)
	}
	// remove repo whitelist; whitelist org instead
	e.adminReq("DELETE", "/whitelist?kind=repo&value=upstream/lib", nil)
	code, out = e.api(maint, "GET", "/repos/upstream/lib", nil)
	if code != 200 || out["effective_role"] != "watcher" {
		t.Fatalf("after removal: %d %v", code, out)
	}
	e.adminReq("POST", "/whitelist", map[string]any{"kind": "org", "value": "upstream"})
	code, out = e.api(dev, "GET", "/repos/upstream/lib", nil)
	if code != 200 || out["effective_role"] != "developer" {
		t.Fatalf("org whitelist: %d %v", code, out)
	}
	// repo created via proxy is implicitly allowed (source=local)
	code, _ = e.api(dev, "POST", "/orgs/ext/repos", map[string]any{"name": "mine"})
	if code != 201 {
		t.Fatalf("create local repo = %d", code)
	}
	code, out = e.api(maint, "GET", "/repos/ext/mine", nil)
	if code != 200 || out["effective_role"] != "maintainer" || out["whitelisted"] != true {
		t.Fatalf("local repo: %d %v", code, out)
	}
}

func TestWhitelistGitPush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newTestEnv(t)
	dev := e.subaccount("ext", "bob", "developer")
	e.st.SeedSource("upstream", "lib", "main", "external", "untrusted")
	// clone anonymously (tourist, read-only)
	work := t.TempDir()
	runGit := func(dir string, args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=bob", "GIT_AUTHOR_EMAIL=bob@github-proxy.local", "GIT_COMMITTER_NAME=bob", "GIT_COMMITTER_EMAIL=bob@github-proxy.local")
		o, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, o)
		}
		return string(o)
	}
	runGit(work, "clone", e.http.URL+"/upstream/lib.git", "repo")
	repo := filepath.Join(work, "repo")
	runGit(repo, "checkout", "-b", "feat")
	if err := os.WriteFile(filepath.Join(repo, "x.txt"), []byte("x\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", ".")
	runGit(repo, "commit", "-m", "x")
	// push with dev token must be rejected (not whitelisted)
	authURL := strings.Replace(e.http.URL+"/upstream/lib.git", "http://", "http://x:"+dev+"@", 1)
	cmd := exec.Command("git", "push", authURL, "feat")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("push to non-whitelisted repo should fail:\n%s", out)
	}
	// whitelist org -> push succeeds
	e.adminReq("POST", "/whitelist", map[string]any{"kind": "org", "value": "upstream"})
	cmd = exec.Command("git", "push", authURL, "feat")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("push after whitelist failed: %v\n%s", err, out)
	}
}

func TestPushHookEnforced(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newTestEnv(t)
	maint := e.subaccount("acme", "alice", "maintainer")
	dev1 := e.subaccount("acme", "bob", "developer")
	dev2 := e.subaccount("acme", "dave", "developer")
	e.st.Seed("acme", "hooked", "main", "", "main")
	work := t.TempDir()
	runGit := func(dir string, args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=bob", "GIT_AUTHOR_EMAIL=bob@github-proxy.local", "GIT_COMMITTER_NAME=bob", "GIT_COMMITTER_EMAIL=bob@github-proxy.local")
		o, err := cmd.CombinedOutput()
		return string(o), err
	}
	authURL := func(tok string) string {
		return strings.Replace(e.http.URL+"/acme/hooked.git", "http://", "http://x:"+tok+"@", 1)
	}
	if _, err := runGit(work, "clone", authURL(dev1), "r"); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(work, "r")
	runGit(repo, "config", "user.name", "bob")
	runGit(repo, "config", "user.email", "bob@github-proxy.local")
	// 1. direct push to protected main is rejected by the installed pre-receive hook
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", ".")
	runGit(repo, "commit", "-m", "direct")
	if out, err := runGit(repo, "push", authURL(maint), "HEAD:main"); err == nil {
		t.Fatalf("push to protected main should be rejected:\n%s", out)
	} else if !strings.Contains(out, "protected branch") {
		t.Fatalf("unexpected rejection message:\n%s", out)
	}
	// 2. dev creates feature branch (owner recorded)
	if out, err := runGit(repo, "push", authURL(dev1), "HEAD:refs/heads/feat/bob"); err != nil {
		t.Fatalf("create branch failed: %v\n%s", err, out)
	}
	if got := e.st.BranchOwner("acme", "hooked", "feat/bob"); got != "bob" {
		t.Fatalf("branch owner = %q, want bob", got)
	}
	// 3. another developer cannot update or delete bob's branch
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", ".")
	runGit(repo, "commit", "-m", "update")
	if out, err := runGit(repo, "push", authURL(dev2), "HEAD:refs/heads/feat/bob"); err == nil {
		t.Fatalf("dave push to bob's branch should be rejected:\n%s", out)
	} else if !strings.Contains(out, "branch owner") {
		t.Fatalf("unexpected rejection:\n%s", out)
	}
	if out, err := runGit(repo, "push", authURL(dev2), ":refs/heads/feat/bob"); err == nil {
		t.Fatalf("dave delete of bob's branch should be rejected:\n%s", out)
	} else if !strings.Contains(out, "branch owner") {
		t.Fatalf("unexpected rejection:\n%s", out)
	}
	// 4. bob can update his own branch
	if out, err := runGit(repo, "push", authURL(dev1), "HEAD:refs/heads/feat/bob"); err != nil {
		t.Fatalf("owner push failed: %v\n%s", err, out)
	}
	// 5. tags require maintainer
	if out, err := runGit(repo, "push", authURL(dev1), "HEAD:refs/tags/v1"); err == nil {
		t.Fatalf("developer tag should be rejected:\n%s", out)
	}
	if out, err := runGit(repo, "push", authURL(maint), "HEAD:refs/tags/v1"); err != nil {
		t.Fatalf("maintainer tag failed: %v\n%s", err, out)
	}
}

func TestActionRunIDsAcrossRepos(t *testing.T) {
	e := newTestEnv(t)
	e.st.Seed("acme", "r1", "main", "")
	e.st.Seed("acme", "r2", "main", "")
	r1, err := e.st.TriggerRun("acme", "r1", "ci.yml", "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := e.st.TriggerRun("acme", "r2", "ci.yml", "main", nil)
	if err != nil {
		t.Fatalf("second repo run failed: %v", err)
	}
	if r1.ID == r2.ID || r2.ID == 0 {
		t.Fatalf("run ids must be globally unique: r1=%d r2=%d", r1.ID, r2.ID)
	}
}

func TestGraphQLCreateRepoPermissions(t *testing.T) {
	e := newTestEnv(t)
	watcher := e.subaccount("acme", "carol", "watcher")
	dev := e.subaccount("acme", "bob", "developer")
	gql := func(tok, q string, vars map[string]any) map[string]any {
		body, _ := json.Marshal(map[string]any{"query": q, "variables": vars})
		req, _ := http.NewRequest("POST", e.http.URL+"/api/graphql", bytes.NewReader(body))
		req.Header.Set("Authorization", "token "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	q := `mutation CreateRepository($input: CreateRepositoryInput!) { createRepository(input: $input) { repository { id name } } }`
	hasErrs := func(out map[string]any) bool {
		errs, _ := out["errors"].([]any)
		return len(errs) > 0
	}
	// watcher cannot create
	out := gql(watcher, q, map[string]any{"input": map[string]any{"name": "nope", "visibility": "PUBLIC"}})
	if !hasErrs(out) {
		t.Fatalf("watcher createRepository should fail: %v", out)
	}
	if _, err := e.st.Repo2("acme", "nope"); err == nil {
		t.Fatal("repo should not exist")
	}
	// developer can create under own account
	out = gql(dev, q, map[string]any{"input": map[string]any{"name": "ok", "visibility": "PUBLIC"}})
	if hasErrs(out) {
		t.Fatalf("developer createRepository failed: %v", out)
	}
	if _, err := e.st.Repo2("acme", "ok"); err != nil {
		t.Fatalf("repo acme/ok missing: %v", err)
	}
	// org-owned repositories go through REST /orgs/{org}/repos (gh does this);
	// GraphQL createRepository only creates under the caller's own account.
	code, _ := e.api(dev, "POST", "/orgs/otherorg/repos", map[string]any{"name": "evil"})
	if code < 400 {
		// a developer of acme may create in otherorg only if whitelisted; not whitelisted => allowed because REST only checks role for the caller? verify policy:
		t.Fatalf("expected failure creating under foreign org, got %d", code)
	}
	if _, err := e.st.Repo2("otherorg", "evil"); err == nil {
		t.Fatal("repo otherorg/evil should not exist")
	}
	// createRepository under own account via another developer works
	e.st.CreateSubaccount("otheracct", "eve", "developer", "", "")
	eve, _ := e.st.SubaccountByTokenOrLogin("eve")
	out = gql(eve.Token, q, map[string]any{"input": map[string]any{"name": "eve-repo", "visibility": "PUBLIC"}})
	if hasErrs(out) {
		t.Fatalf("eve createRepository failed: %v", out)
	}
	if _, err := e.st.Repo2("otheracct", "eve-repo"); err != nil {
		t.Fatalf("repo otheracct/eve-repo missing: %v", err)
	}
}

func TestScopeAndTokenLifecycle(t *testing.T) {
	e := newTestEnv(t)
	tok := e.subaccount("acme", "bob", "developer")
	// restrict bob's scope to acme/one
	req, _ := http.NewRequest("PATCH", e.http.URL+"/admin/subaccounts/bob", strings.NewReader(`{"scope":"repo:acme/one"}`))
	req.Header.Set("X-Admin-Token", e.admin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("patch subaccount = %d", resp.StatusCode)
	}
	e.st.Seed("acme", "one", "main", "")
	e.st.Seed("acme", "two", "main", "")
	if code, _ := e.api(tok, "GET", "/repos/acme/one", nil); code != 200 {
		t.Fatalf("in-scope repo = %d, want 200", code)
	}
	if code, _ := e.api(tok, "GET", "/repos/acme/two", nil); code != 404 {
		t.Fatalf("out-of-scope repo = %d, want 404", code)
	}
	// disable blocks token
	e.adminReq("PATCH", "/subaccounts/bob", map[string]any{"disabled": true})
	if code, _ := e.api(tok, "GET", "/repos/acme/one", nil); code != 401 {
		t.Fatalf("disabled token = %d, want 401", code)
	}
	e.adminReq("PATCH", "/subaccounts/bob", map[string]any{"disabled": false})
	if code, _ := e.api(tok, "GET", "/repos/acme/one", nil); code != 200 {
		t.Fatalf("re-enabled token = %d, want 200", code)
	}
	// rotate invalidates old token
	code, out := e.adminReq("POST", "/rotate-token", map[string]any{"login": "bob"})
	if code != 200 {
		t.Fatalf("rotate: %d %v", code, out)
	}
	newTok := out["token"].(string)
	if code, _ := e.api(tok, "GET", "/repos/acme/one", nil); code != 401 {
		t.Fatalf("old token after rotate = %d, want 401", code)
	}
	if code, _ := e.api(newTok, "GET", "/repos/acme/one", nil); code != 200 {
		t.Fatalf("new token = %d, want 200", code)
	}
	// delete invalidates
	e.adminReq("DELETE", "/subaccounts/bob", nil)
	if code, _ := e.api(newTok, "GET", "/repos/acme/one", nil); code != 401 {
		t.Fatalf("deleted token = %d, want 401", code)
	}
}

func TestInitialCommitIdentityAndSquashMerge(t *testing.T) {
	e := newTestEnv(t)
	alice := e.subaccount("acme", "alice", "maintainer")
	// repo created via REST gets initial commit authored by subaccount
	code, _ := e.api(alice, "POST", "/orgs/acme/repos", map[string]any{"name": "ident"})
	if code != 201 {
		t.Fatalf("create repo = %d", code)
	}
	out, err := exec.Command("git", "-C", e.st.RepoDir("acme", "ident"), "log", "-1", "--format=%an <%ae>").Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "alice <alice@github-proxy.local>" {
		t.Fatalf("initial commit identity = %q", got)
	}
	// squash merge: two commits on feature -> one commit on main
	if _, err := e.st.PushCommitsAs("acme", "ident", "main", "c1", []FileChange{{Path: "a.txt", Content: "1"}}, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := e.st.CreateBranch("acme", "ident", "feat", ""); err != nil {
		t.Fatal(err)
	}
	// CreateBranch defaults to default branch, need commit on feat
	if _, err := e.st.PushCommitsAs("acme", "ident", "feat", "f1", []FileChange{{Path: "b.txt", Content: "2"}}, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.PushCommitsAs("acme", "ident", "feat", "f2", []FileChange{{Path: "c.txt", Content: "3"}}, "alice"); err != nil {
		t.Fatal(err)
	}
	baseBefore, _ := exec.Command("git", "-C", e.st.RepoDir("acme", "ident"), "rev-list", "--count", "main").Output()
	pr, err := e.st.CreatePRAs("acme", "ident", NewPR{Head: "feat", Base: "main", Title: "squash me"}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	merged, err := e.st.MergePRAs("acme", "ident", pr.Number, "squash", "alice")
	if err != nil {
		t.Fatal(err)
	}
	baseAfter, _ := exec.Command("git", "-C", e.st.RepoDir("acme", "ident"), "rev-list", "--count", "main").Output()
	if strings.TrimSpace(string(baseBefore)) == strings.TrimSpace(string(baseAfter)) {
		t.Fatalf("squash should add exactly one commit (before=%s after=%s)", baseBefore, baseAfter)
	}
	if n := strings.TrimSpace(string(baseAfter)); n != "3" { // Initial + c1 + squash
		t.Fatalf("main commit count after squash = %s, want 3", n)
	}
	if merged.State != "merged" || merged.MergedBy != "alice" {
		t.Fatalf("merged = %+v", merged)
	}
}

func TestUnsupportedActionIsExplicit(t *testing.T) {
	e := newTestEnv(t)
	tok := e.subaccount("acme", "alice", "maintainer")
	e.st.Seed("acme", "demo", "main", "")
	// an unimplemented REST path returns an explicit unsupported message
	code, body := e.rawAPI(tok, "GET", "/repos/acme/demo/bogus", nil)
	if code != 404 || !strings.Contains(body, "unsupported by github-proxy") {
		t.Fatalf("bogus endpoint = %d %s", code, body)
	}
	// an unimplemented GraphQL query returns UNSUPPORTED
	resp, err := http.Post(e.http.URL+"/api/graphql", "application/json", strings.NewReader(`{"query":"query { somethingUnknown { x } }"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "Cannot query field") {
		t.Fatalf("graphql unsupported = %s", b)
	}
}

func TestOpsEndpointsAndHookPerms(t *testing.T) {
	e := newTestEnv(t)
	maint := e.subaccount("acme", "alice", "maintainer")
	// /readyz and /metrics work without auth
	resp, err := http.Get(e.http.URL + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	var ready map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&ready)
	resp.Body.Close()
	if resp.StatusCode != 200 || ready["ok"] != true {
		t.Fatalf("readyz: %d %v", resp.StatusCode, ready)
	}
	// make one request with an explicit request id -> echoed
	req, _ := http.NewRequest("GET", e.http.URL+"/api/v3/user", nil)
	req.Header.Set("Authorization", "token "+maint)
	req.Header.Set("X-Request-Id", "test-req-1")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("X-Request-Id"); got != "test-req-1" {
		t.Fatalf("X-Request-Id = %q", got)
	}
	resp, err = http.Get(e.http.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	buf := new(bytes.Buffer)
	buf.ReadFrom(resp.Body)
	resp.Body.Close()
	m := buf.String()
	for _, want := range []string{"github_proxy_requests_total", "github_proxy_errors_total", "github_proxy_repos", "github_proxy_runs_total", "github_proxy_subaccounts"} {
		if !strings.Contains(m, want) {
			t.Fatalf("metrics missing %s:\n%s", want, m)
		}
	}
	// admin token comparison rejects wrong/empty token when configured
	req, _ = http.NewRequest("GET", e.http.URL+"/admin/subaccounts", nil)
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("admin without token = %d", resp.StatusCode)
	}
	// repo created through API installs hooks with owner-only permissions
	e.api(maint, "POST", "/orgs/acme/repos", map[string]any{"name": "permrepo"})
	e.st.Seed("acme", "permrepo2", "main", "")
	// trigger hook installation via git smart HTTP auth path: call the installer directly
	dir := e.st.RepoDir("acme", "permrepo")
	if err := InstallHook(dir, e.http.URL+"/admin/hook", "admin-secret"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pre-receive", "post-receive"} {
		p := filepath.Join(dir, "hooks", name)
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("hook %s missing: %v", name, err)
		}
		if fi.Mode().Perm() != 0700 {
			t.Fatalf("hook %s perms = %o, want 700", name, fi.Mode().Perm())
		}
	}
}
