package proxy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPostReceiveEventsAndQueuedUpstreamPush(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newTestEnv(t)
	maint := e.subaccount("acme", "alice", "maintainer")
	dev := e.subaccount("acme", "bob", "developer")
	e.st.SeedSourceAs("acme", "demo", "main", "", "mirror", "acme")
	// grant dev access to this repo
	e.adminReq("POST", "/whitelist", map[string]any{"kind": "repo", "value": "acme/demo"})
	e.adminReq("POST", "/upstream", map[string]any{"owner": "acme", "name": "demo", "url": "https://github.com/acme/demo"})

	work := t.TempDir()
	runGit := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=bob", "GIT_AUTHOR_EMAIL=bob@github-proxy.local", "GIT_COMMITTER_NAME=bob", "GIT_COMMITTER_EMAIL=bob@github-proxy.local")
		o, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, o)
		}
		return string(o)
	}
	authURL := strings.Replace(e.http.URL+"/acme/demo.git", "http://", "http://x:"+dev+"@", 1)
	runGit("clone", authURL, "r")
	repo := filepath.Join(work, "r")
	runGit("-C", repo, "checkout", "-b", "feat/bob")
	if err := os.WriteFile(filepath.Join(repo, "x.txt"), []byte("x\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit("-C", repo, "add", ".")
	runGit("-C", repo, "commit", "-m", "bob commit")
	runGit("-C", repo, "push", authURL, "HEAD:refs/heads/feat/bob")
	// post-receive recorded branch_pushed event attributed to bob
	evs, _, _ := e.st.Events(0, "github.repo/acme/demo", 100)
	found := false
	for _, ev := range evs {
		if ev["event_type"] == "branch_pushed" {
			p := ev["payload"].(map[string]any)
			if p["branch"] == "feat/bob" && p["actor"] == "bob" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("branch_pushed event for bob not found: %v", evs)
	}
	// owner recorded by post-receive
	if got := e.st.BranchOwner("acme", "demo", "feat/bob"); got != "bob" {
		t.Fatalf("branch owner = %q", got)
	}
	// upstream push queued in outbox since upstream_url set
	var n int
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM outbox WHERE kind='push'`).Scan(&n)
	if n == 0 {
		t.Fatal("expected push outbox entry for upstream repo")
	}
	_ = maint
}
