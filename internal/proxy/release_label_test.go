package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestReleasesAndAssets(t *testing.T) {
	e := newTestEnv(t)
	tok := e.subaccount("acme", "alice", "maintainer")
	dev := e.subaccount("acme", "bob", "developer")
	watch := e.subaccount("acme", "carol", "watcher")
	e.api(tok, "POST", "/orgs/acme/repos", map[string]any{"name": "rel", "default_branch": "main"})
	// watcher cannot create releases
	if code, _ := e.api(watch, "POST", "/repos/acme/rel/releases", map[string]any{"tag_name": "v1"}); code != 403 {
		t.Fatalf("watcher create release = %d", code)
	}
	// developer creates release (auto-creates tag)
	code, rel := e.api(dev, "POST", "/repos/acme/rel/releases", map[string]any{"tag_name": "v1.0", "name": "v1.0", "body": "notes", "prerelease": true})
	if code != 201 {
		t.Fatalf("create release: %d %v", code, rel)
	}
	if rel["tag_name"] != "v1.0" || rel["draft"] != false || rel["prerelease"] != true || rel["author"].(map[string]any)["login"] != "bob" {
		t.Fatalf("release json: %v", rel)
	}
	// tag exists in git
	if out, _ := exec.Command("git", "-C", e.st.RepoDir("acme", "rel"), "rev-parse", "refs/tags/v1.0").Output(); strings.TrimSpace(string(out)) == "" {
		t.Fatal("tag v1.0 not created")
	}
	// list / get by tag / get by id
	code, body := e.rawAPI(watch, "GET", "/repos/acme/rel/releases", nil)
	if code != 200 || !strings.Contains(body, "v1.0") {
		t.Fatalf("list releases: %d %s", code, body)
	}
	if code, _ := e.api(watch, "GET", "/repos/acme/rel/releases/tags/v1.0", nil); code != 200 {
		t.Fatalf("get by tag = %d", code)
	}
	relID := int64(rel["id"].(float64))
	// upload asset
	req, _ := http.NewRequest("POST", e.http.URL+"/api/v3/repos/acme/rel/releases/"+itoa(relID)+"/assets/upload?name=app.bin", bytes.NewReader([]byte("BINARYDATA")))
	req.Header.Set("Authorization", "token "+dev)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var asset map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&asset)
	resp.Body.Close()
	if resp.StatusCode != 201 || asset["name"] != "app.bin" {
		t.Fatalf("upload asset: %d %v", resp.StatusCode, asset)
	}
	// download asset
	assetURL := asset["browser_download_url"].(string)
	req, _ = http.NewRequest("GET", assetURL, nil)
	req.Header.Set("Authorization", "token "+watch)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(resp.StatusCode)
	_ = b
	buf := new(bytes.Buffer)
	buf.ReadFrom(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || buf.String() != "BINARYDATA" {
		t.Fatalf("download asset: %d %q", resp.StatusCode, buf.String())
	}
	// edit release
	code, rel2 := e.api(dev, "PATCH", "/repos/acme/rel/releases/"+itoa(relID), map[string]any{"body": "new notes", "prerelease": false})
	if code != 200 || rel2["body"] != "new notes" || rel2["prerelease"] != false {
		t.Fatalf("edit release: %d %v", code, rel2)
	}
	// watcher cannot delete
	if code, _ := e.api(watch, "DELETE", "/repos/acme/rel/releases/"+itoa(relID), nil); code != 403 {
		t.Fatalf("watcher delete = %d", code)
	}
	code, _ = e.api(dev, "DELETE", "/repos/acme/rel/releases/"+itoa(relID), nil)
	if code != 204 {
		t.Fatalf("delete release = %d", code)
	}
	// external repo: release create rejected
	e.st.SeedSource("upstream", "ro", "main", "", "mirror")
	if code, body := e.rawAPI(dev, "POST", "/repos/upstream/ro/releases", map[string]any{"tag_name": "v1"}); code != 403 || !strings.Contains(body, "read-only") {
		t.Fatalf("external release create: %d %s", code, body)
	}
}

func TestLabelsAndIssueLabels(t *testing.T) {
	e := newTestEnv(t)
	dev := e.subaccount("acme", "bob", "developer")
	watch := e.subaccount("acme", "carol", "watcher")
	e.api(dev, "POST", "/orgs/acme/repos", map[string]any{"name": "lab", "default_branch": "main"})
	// default labels seeded
	code, body := e.rawAPI(watch, "GET", "/repos/acme/lab/labels", nil)
	if code != 200 || !strings.Contains(body, `"bug"`) {
		t.Fatalf("default labels: %d %s", code, body)
	}
	// watcher cannot create
	if code, _ := e.api(watch, "POST", "/repos/acme/lab/labels", map[string]any{"name": "x"}); code != 403 {
		t.Fatalf("watcher create label = %d", code)
	}
	// developer creates, edits (rename), deletes
	code, l := e.api(dev, "POST", "/repos/acme/lab/labels", map[string]any{"name": "prio", "color": "ff0000", "description": "high"})
	if code != 201 || l["name"] != "prio" {
		t.Fatalf("create label: %d %v", code, l)
	}
	code, l = e.api(dev, "PATCH", "/repos/acme/lab/labels/prio", map[string]any{"new_name": "priority", "color": "00ff00"})
	if code != 200 || l["name"] != "priority" || l["color"] != "00ff00" {
		t.Fatalf("edit label: %d %v", code, l)
	}
	if code, _ := e.api(dev, "GET", "/repos/acme/lab/labels/prio", nil); code != 404 {
		t.Fatalf("old label name should 404, got %d", code)
	}
	if code, _ := e.api(dev, "DELETE", "/repos/acme/lab/labels/priority", nil); code != 204 {
		t.Fatalf("delete label = %d", code)
	}
	// external repo label create rejected
	e.st.SeedSource("upstream", "ro", "main", "", "mirror")
	if code, body := e.rawAPI(dev, "POST", "/repos/upstream/ro/labels", map[string]any{"name": "x"}); code != 403 || !strings.Contains(body, "read-only") {
		t.Fatalf("external label create: %d %s", code, body)
	}
}

func TestRepoEditAndRename(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	e := newTestEnv(t)
	maint := e.subaccount("acme", "alice", "maintainer")
	dev := e.subaccount("acme", "bob", "developer")
	e.api(maint, "POST", "/orgs/acme/repos", map[string]any{"name": "oldname", "default_branch": "main", "description": "before"})
	// create a second branch + an issue + a label to verify cascade on rename
	e.st.CreateBranch("acme", "oldname", "devbranch", "") // default branch start
	code, _ := e.api(dev, "POST", "/repos/acme/oldname/issues", map[string]any{"title": "keep me", "body": "x"})
	if code != 201 {
		t.Fatalf("issue create = %d", code)
	}
	e.api(dev, "POST", "/repos/acme/oldname/labels", map[string]any{"name": "keep", "color": "123456"})
	// developer cannot edit/rename (maintainer only)
	if code, _ := e.api(dev, "PATCH", "/repos/acme/oldname", map[string]any{"description": "x"}); code != 403 {
		t.Fatalf("dev PATCH = %d", code)
	}
	// edit description + default branch
	code, out := e.api(maint, "PATCH", "/repos/acme/oldname", map[string]any{"description": "after", "default_branch": "devbranch"})
	if code != 200 || out["description"] != "after" || out["default_branch"] != "devbranch" {
		t.Fatalf("edit: %d %v", code, out)
	}
	// disallowed fields must be rejected (never silently ignored)
	for _, field := range []map[string]any{
		{"homepage": "https://example.com"},
		{"has_issues": false},
		{"has_wiki": true},
		{"has_projects": true},
		{"visibility": "private"},
		{"archived": true},
	} {
		code, body := e.rawAPI(maint, "PATCH", "/repos/acme/oldname", field)
		if code != 422 || !strings.Contains(body, "unsupported by github-proxy: repository field") {
			t.Fatalf("PATCH %v = %d %s, want 422 unsupported", field, code, body)
		}
	}
	if got, _ := exec.Command("git", "-C", e.st.RepoDir("acme", "oldname"), "symbolic-ref", "HEAD").Output(); strings.TrimSpace(string(got)) != "refs/heads/devbranch" {
		t.Fatalf("HEAD after default branch change = %q", got)
	}
	// rename
	code, out = e.api(maint, "PATCH", "/repos/acme/oldname", map[string]any{"name": "newname"})
	if code != 200 || out["name"] != "newname" {
		t.Fatalf("rename: %d %v", code, out)
	}
	// old path gone, new path works (git + metadata)
	if code, _ := e.api(maint, "GET", "/repos/acme/oldname", nil); code != 404 {
		t.Fatalf("old repo still reachable: %d", code)
	}
	if _, err := os.Stat(e.st.RepoDir("acme", "newname")); err != nil {
		t.Fatalf("git dir not moved: %v", err)
	}
	if code, _ := e.api(maint, "GET", "/repos/acme/newname/issues/1", nil); code != 200 {
		t.Fatalf("issue not found after rename: %d", code)
	}
	code, body := e.rawAPI(maint, "GET", "/repos/acme/newname/labels/keep", nil)
	if code != 200 || !strings.Contains(body, "keep") {
		t.Fatalf("label not found after rename: %d %s", code, body)
	}
	if e.st.BranchOwner("acme", "newname", "devbranch") != "" {
		// default branch created at seed has no owner; branch created earlier is under new name
	}
	// rename to existing name is rejected
	e.api(maint, "POST", "/orgs/acme/repos", map[string]any{"name": "exists"})
	if code, _ := e.api(maint, "PATCH", "/repos/acme/newname", map[string]any{"name": "exists"}); code != 422 {
		t.Fatalf("rename to existing = %d, want 422", code)
	}
	// external repo cannot be edited/renamed
	e.st.SeedSource("upstream", "ro", "main", "", "mirror")
	if code, body := e.rawAPI(maint, "PATCH", "/repos/upstream/ro", map[string]any{"description": "x"}); code != 403 || !strings.Contains(body, "read-only") {
		t.Fatalf("external edit: %d %s", code, body)
	}
}

func itoa(v int64) string {
	return strings.TrimSpace(strings.ReplaceAll(string(mustJSON(v)), "\n", ""))
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }
