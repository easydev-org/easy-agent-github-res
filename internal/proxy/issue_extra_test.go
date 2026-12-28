package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func gqlDo(t *testing.T, e *testEnv, tok, q string, vars map[string]any) map[string]any {
	t.Helper()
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

func TestIssueDeleteStatusDevelop(t *testing.T) {
	e := newTestEnv(t)
	alice := e.subaccount("acme", "alice", "maintainer")
	bob := e.subaccount("acme", "bob", "developer")
	carol := e.subaccount("acme", "carol", "watcher")
	e.api(alice, "POST", "/orgs/acme/repos", map[string]any{"name": "demo", "default_branch": "main"})
	e.api(bob, "POST", "/repos/acme/demo/issues", map[string]any{"title": "mine", "body": "b"})
	e.api(alice, "POST", "/repos/acme/demo/issues", map[string]any{"title": "hers", "body": "b"})

	qStatus := `fragment issue on Issue{number,title,url,state,updatedAt,labels(first:100){nodes{id,name,description,color},totalCount}} query IssueStatus($owner: String!, $repo: String!, $viewer: String!, $per_page: Int = 10) { repository(owner: $owner, name: $repo) { hasIssuesEnabled assigned: issues(filterBy: {assignee: $viewer, states: OPEN}, first: $per_page) { totalCount nodes { ...issue } } mentioned: issues(filterBy: {mentioned: $viewer, states: OPEN}, first: $per_page) { totalCount nodes { ...issue } } authored: issues(filterBy: {createdBy: $viewer, states: OPEN}, first: $per_page) { totalCount nodes { ...issue } } } }`
	out := gqlDo(t, e, bob, qStatus, map[string]any{"owner": "acme", "repo": "demo", "viewer": "bob"})
	repo := out["data"].(map[string]any)["repository"].(map[string]any)
	authored := repo["authored"].(map[string]any)
	if authored["totalCount"].(float64) != 1 {
		t.Fatalf("bob authored issues = %v, want 1", authored)
	}
	if n := len(repo["assigned"].(map[string]any)["nodes"].([]any)); n != 0 {
		t.Fatalf("assigned should be empty, got %d", n)
	}

	qDev := `mutation CreateLinkedBranch($input:CreateLinkedBranchInput!){createLinkedBranch(input: $input){linkedBranch{id,ref{name}}}}`
	out = gqlDo(t, e, bob, qDev, map[string]any{"input": map[string]any{
		"issueId": "I_YWNtZS9kZW1v_1", "repositoryId": "R_acme_demo", "name": "feat-x", "oid": "main",
	}})
	if errs, _ := out["errors"].([]any); len(errs) > 0 {
		t.Fatalf("createLinkedBranch failed: %v", out)
	}
	if e.st.BranchOwner("acme", "demo", "feat-x") != "bob" {
		t.Fatalf("branch owner = %q, want bob", e.st.BranchOwner("acme", "demo", "feat-x"))
	}
	out = gqlDo(t, e, carol, qDev, map[string]any{"input": map[string]any{
		"issueId": "I_YWNtZS9kZW1v_1", "repositoryId": "R_acme_demo", "name": "feat-y", "oid": "main",
	}})
	if errs, _ := out["errors"].([]any); len(errs) == 0 {
		t.Fatal("watcher createLinkedBranch should fail")
	}

	qDel := `mutation IssueDelete($input:DeleteIssueInput!){deleteIssue(input: $input){repository{id}}}`
	out = gqlDo(t, e, carol, qDel, map[string]any{"input": map[string]any{"issueId": "I_YWNtZS9kZW1v_1"}})
	if errs, _ := out["errors"].([]any); len(errs) == 0 {
		t.Fatal("watcher deleteIssue should fail")
	}
	out = gqlDo(t, e, bob, qDel, map[string]any{"input": map[string]any{"issueId": "I_YWNtZS9kZW1v_1"}})
	if errs, _ := out["errors"].([]any); len(errs) > 0 {
		t.Fatalf("deleteIssue failed: %v", out)
	}
	if code, _ := e.api(alice, "GET", "/repos/acme/demo/issues/1", nil); code != 404 {
		t.Fatalf("deleted issue still visible: %d", code)
	}
	if code, _ := e.api(carol, "DELETE", "/repos/acme/demo/issues/2", nil); code != 403 {
		t.Fatalf("watcher REST delete = %d", code)
	}
	if code, _ := e.api(bob, "DELETE", "/repos/acme/demo/issues/2", nil); code != 204 {
		t.Fatalf("REST delete = %d", code)
	}
	e.st.SeedSource("upstream", "ro", "main", "", "mirror")
	e.st.DB.Exec(`INSERT INTO issues(owner,name,number,title,body,state,author) VALUES('upstream','ro',1,'x','','open','bob')`)
	if _, body := e.rawAPI(bob, "DELETE", "/repos/upstream/ro/issues/1", nil); !strings.Contains(body, "read-only") {
		t.Fatalf("external REST delete = %s", body)
	}
	out = gqlDo(t, e, bob, qDel, map[string]any{"input": map[string]any{"issueId": "I_dXBzdHJlYW0vcm8_1"}})
	errs, _ := out["errors"].([]any)
	if len(errs) == 0 || !strings.Contains(strings.ToLower(errs[0].(map[string]any)["message"].(string)), "read-only") {
		t.Fatalf("external deleteIssue = %v", out)
	}
}

func TestPRAditAndGraphQLSearch(t *testing.T) {
	e := newTestEnv(t)
	alice := e.subaccount("acme", "alice", "maintainer")
	bob := e.subaccount("acme", "bob", "developer")
	carol := e.subaccount("acme", "carol", "watcher")
	e.api(alice, "POST", "/orgs/acme/repos", map[string]any{"name": "demo", "default_branch": "main"})
	e.st.CreateBranch("acme", "demo", "feat", "")
	e.st.CreateBranch("acme", "demo", "release", "")
	e.api(bob, "POST", "/repos/acme/demo/pulls", map[string]any{"title": "old", "body": "b", "head": "feat", "base": "main"})
	// pr edit (updatePullRequest mutation) by developer
	q := `mutation UpdatePullRequest($input:UpdatePullRequestInput!){updatePullRequest(input:$input){pullRequest{id,number,state,title,body}}}`
	out := gqlDo(t, e, bob, q, map[string]any{"input": map[string]any{"pullRequestId": "PR_YWNtZS9kZW1v_1", "title": "new", "body": "new body", "baseRefName": "release"}})
	if errs, _ := out["errors"].([]any); len(errs) > 0 {
		t.Fatalf("updatePullRequest failed: %v", out)
	}
	code, pr := e.api(alice, "GET", "/repos/acme/demo/pulls/1", nil)
	if code != 200 || pr["title"] != "new" || pr["body"] != "new body" || pr["base"].(map[string]any)["ref"] != "release" {
		t.Fatalf("pr after edit: %d %v", code, pr)
	}
	// watcher cannot edit
	out = gqlDo(t, e, carol, q, map[string]any{"input": map[string]any{"pullRequestId": "PR_YWNtZS9kZW1v_1", "title": "x"}})
	if errs, _ := out["errors"].([]any); len(errs) == 0 {
		t.Fatal("watcher updatePullRequest should fail")
	}
	// base to non-existent branch rejected
	out = gqlDo(t, e, bob, q, map[string]any{"input": map[string]any{"pullRequestId": "PR_YWNtZS9kZW1v_1", "baseRefName": "nope"}})
	if errs, _ := out["errors"].([]any); len(errs) == 0 {
		t.Fatal("updatePullRequest with missing base should fail")
	}

	// GraphQL search: label filter on issues
	e.api(bob, "POST", "/repos/acme/demo/issues", map[string]any{"title": "labeled", "body": "b", "labels": []string{"bug"}})
	e.api(bob, "POST", "/repos/acme/demo/issues", map[string]any{"title": "unlabeled", "body": "b"})
	qSearch := `fragment issue on Issue {number,title,url,state,updatedAt,labels(first:100){nodes{id,name,description,color},totalCount}} query IssueSearch($repo: String!, $owner: String!, $type: SearchType!, $limit: Int, $after: String, $query: String!) { repository(name: $repo, owner: $owner) { hasIssuesEnabled } search(type: $type, last: $limit, after: $after, query: $query) { issueCount nodes { ...issue } pageInfo { hasNextPage endCursor } } }`
	out = gqlDo(t, e, alice, qSearch, map[string]any{"owner": "acme", "repo": "demo", "type": "ISSUE", "query": "label:bug repo:acme/demo state:open type:issue"})
	search := out["data"].(map[string]any)["search"].(map[string]any)
	if search["issueCount"].(float64) != 1 {
		t.Fatalf("label search issueCount = %v, want 1", search["issueCount"])
	}
	nodes := search["nodes"].([]any)
	if len(nodes) != 1 || nodes[0].(map[string]any)["title"] != "labeled" {
		t.Fatalf("label search nodes = %v", nodes)
	}
	// no label match -> 0
	out = gqlDo(t, e, alice, qSearch, map[string]any{"owner": "acme", "repo": "demo", "type": "ISSUE", "query": "label:nope repo:acme/demo state:open type:issue"})
	if n := out["data"].(map[string]any)["search"].(map[string]any)["issueCount"].(float64); n != 0 {
		t.Fatalf("missing label search = %v, want 0", n)
	}
	// PR search finds the PR (state open)
	out = gqlDo(t, e, alice, qSearch, map[string]any{"owner": "acme", "repo": "demo", "type": "ISSUE", "query": "repo:acme/demo state:open type:pr"})
	if n := out["data"].(map[string]any)["search"].(map[string]any)["issueCount"].(float64); n != 1 {
		t.Fatalf("PR search = %v, want 1", n)
	}
	// REST search/issues is explicitly unsupported
	code, body := e.rawAPI(alice, "GET", "/search/issues?q=x", nil)
	if code != 404 || !strings.Contains(body, "unsupported by github-proxy: search/issues") {
		t.Fatalf("REST search/issues = %d %s", code, body)
	}
}
