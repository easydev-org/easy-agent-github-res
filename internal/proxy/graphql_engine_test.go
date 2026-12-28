package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func gqlHasErrors(out map[string]any) bool {
	errs, _ := out["errors"].([]any)
	return len(errs) > 0
}

func gqlRaw(t *testing.T, e *testEnv, tok, body string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest("POST", e.http.URL+"/api/graphql", strings.NewReader(body))
	req.Header.Set("Authorization", "token "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

func TestGraphQLStandardSemantics(t *testing.T) {
	e := newTestEnv(t)
	alice := e.subaccount("acme", "alice", "maintainer")
	e.api(alice, "POST", "/orgs/acme/repos", map[string]any{"name": "demo", "default_branch": "main"})
	e.api(alice, "POST", "/repos/acme/demo/issues", map[string]any{"title": "first", "body": "b"})

	// standard validation: unknown field rejected by the engine
	out := gqlRaw(t, e, alice, `{"query":"{ viewer { nonexistentField } }"}`)
	if out["data"] != nil {
		t.Fatalf("unknown field should fail: %v", out)
	}
	errs, _ := out["errors"].([]any)
	if len(errs) == 0 || !strings.Contains(errs[0].(map[string]any)["message"].(string), "Cannot query field") {
		t.Fatalf("unexpected errors: %v", out)
	}
	// unknown argument rejected
	out = gqlRaw(t, e, alice, `{"query":"{ repository(owner:\"acme\", name:\"demo\") { issues(nope: 1) { totalCount } } }"}`)
	if out["data"] != nil {
		t.Fatalf("unknown arg should fail: %v", out)
	}
	// variables, aliases, fragments
	out = gqlRaw(t, e, alice, `{"query":"fragment I on Issue { number title } query Q($o:String!,$r:String!){ repository(owner:$o,name:$r){ first: issues(first:1){ nodes { ...I } } } }","variables":{"o":"acme","r":"demo"}}`)
	if gqlHasErrors(out) {
		t.Fatalf("fragment/alias query failed: %v", out)
	}
	first := out["data"].(map[string]any)["repository"].(map[string]any)["first"].(map[string]any)
	nodes := first["nodes"].([]any)
	if len(nodes) != 1 || nodes[0].(map[string]any)["title"] != "first" {
		t.Fatalf("alias/fragment result = %v", first)
	}
	// introspection returns the real schema
	out = gqlRaw(t, e, alice, `{"query":"{ __type(name:\"Repository\"){ name fields { name } } }"}`)
	tp := out["data"].(map[string]any)["__type"].(map[string]any)
	if tp["name"] != "Repository" || len(tp["fields"].([]any)) < 50 {
		t.Fatalf("introspection: %v", out)
	}
	// viewer exposes only the local subaccount identity
	out = gqlRaw(t, e, alice, `{"query":"{ viewer { login } }"}`)
	if got := out["data"].(map[string]any)["viewer"].(map[string]any)["login"]; got != "alice" {
		t.Fatalf("viewer = %v", got)
	}
}

func TestGraphQLExternalWritesRejected(t *testing.T) {
	e := newTestEnv(t)
	alice := e.subaccount("acme", "alice", "maintainer")
	// seed an external (mirror) repo with an issue and a PR directly in the store
	e.st.SeedSource("upstream", "ro", "main", "", "mirror")
	e.st.DB.Exec(`INSERT INTO issues(owner,name,number,title,body,state,author) VALUES('upstream','ro',1,'ext','','open','bob')`)
	e.st.DB.Exec(`INSERT INTO prs(owner,name,number,title,body,state,head,base,author) VALUES('upstream','ro',1,'ext pr','','open','feat','main','bob')`)
	muts := []struct {
		name string
		q    string
		vars map[string]any
	}{
		{"createIssue", `mutation($input:CreateIssueInput!){createIssue(input:$input){issue{number}}}`, map[string]any{"input": map[string]any{"repositoryId": "R_upstream_ro", "title": "x"}}},
		{"closeIssue", `mutation($input:CloseIssueInput!){closeIssue(input:$input){issue{number}}}`, map[string]any{"input": map[string]any{"issueId": "I_dXBzdHJlYW0vcm8_1"}}},
		{"deleteIssue", `mutation($input:DeleteIssueInput!){deleteIssue(input:$input){repository{id}}}`, map[string]any{"input": map[string]any{"issueId": "I_dXBzdHJlYW0vcm8_1"}}},
		{"addComment", `mutation($input:AddCommentInput!){addComment(input:$input){commentEdge{node{url}}}}`, map[string]any{"input": map[string]any{"subjectId": "I_dXBzdHJlYW0vcm8_1", "body": "x"}}},
		{"createPullRequest", `mutation($input:CreatePullRequestInput!){createPullRequest(input:$input){pullRequest{number}}}`, map[string]any{"input": map[string]any{"repositoryId": "R_upstream_ro", "headRefName": "feat", "baseRefName": "main", "title": "x"}}},
		{"mergePullRequest", `mutation($input:MergePullRequestInput!){mergePullRequest(input:$input){pullRequest{number}}}`, map[string]any{"input": map[string]any{"pullRequestId": "PR_dXBzdHJlYW0vcm8_1"}}},
		{"createLabel", `mutation($input:CreateLabelInput!){createLabel(input:$input){label{name}}}`, map[string]any{"input": map[string]any{"repositoryId": "R_upstream_ro", "name": "x", "color": "ff0000"}}},
		{"createRelease", `mutation($input:CreateReleaseInput!){createRelease(input:$input){release{id}}}`, map[string]any{"input": map[string]any{"repositoryId": "R_upstream_ro", "tagName": "v1"}}},
		{"deleteRepository", `mutation($input:DeleteRepositoryInput!){deleteRepository(input:$input){clientMutationId}}`, map[string]any{"input": map[string]any{"repositoryId": "R_upstream_ro"}}},
		{"createLinkedBranch", `mutation($input:CreateLinkedBranchInput!){createLinkedBranch(input:$input){linkedBranch{id}}}`, map[string]any{"input": map[string]any{"repositoryId": "R_upstream_ro", "issueId": "I_dXBzdHJlYW0vcm8_1", "name": "x", "oid": "main"}}},
	}
	for _, m := range muts {
		body, _ := json.Marshal(map[string]any{"query": m.q, "variables": m.vars})
		out := gqlRaw(t, e, alice, string(body))
		if out["data"] != nil {
			if _, ok := out["data"].(map[string]any)[m.name]; ok {
				// payload may exist with nil fields; errors must still be reported
			}
		}
		errs, _ := out["errors"].([]any)
		if len(errs) == 0 {
			t.Fatalf("%s on external repo should fail: %v", m.name, out)
		}
	}
	// store still has the original issue and no new labels/releases
	if _, err := e.st.GetLabel("upstream", "ro", "x"); err == nil {
		t.Fatal("label should not exist on external repo")
	}
	// reads still work
	out := gqlRaw(t, e, alice, `{"query":"{ repository(owner:\"upstream\", name:\"ro\") { issues(first:5) { totalCount nodes { number title } } } }"}`)
	if gqlHasErrors(out) {
		t.Fatalf("external read failed: %v", out)
	}
}

func TestGraphQLRepoPermissions(t *testing.T) {
	e := newTestEnv(t)
	maint := e.subaccount("acme", "alice", "maintainer")
	dev := e.subaccount("acme", "bob", "developer")
	watch := e.subaccount("acme", "carol", "watcher")
	e.st.Seed("acme", "demo", "main", "")
	e.st.CreateBranch("acme", "demo", "feat", "")
	e.api(dev, "POST", "/repos/acme/demo/pulls", map[string]any{"title": "p1", "head": "feat", "base": "main"})
	q := `mutation($input:MergePullRequestInput!){mergePullRequest(input:$input){pullRequest{number state}}}`
	body, _ := json.Marshal(map[string]any{"query": q, "variables": map[string]any{"input": map[string]any{"pullRequestId": "PR_YWNtZS9kZW1v_1"}}})
	// watcher and developer cannot merge; maintainer can
	for _, tok := range []string{watch, dev} {
		out := gqlRaw(t, e, tok, string(body))
		if errs, _ := out["errors"].([]any); len(errs) == 0 {
			t.Fatalf("merge by non-maintainer should fail: %v", out)
		}
	}
	out := gqlRaw(t, e, maint, string(body))
	if gqlHasErrors(out) {
		t.Fatalf("maintainer merge failed: %v", out)
	}
	pr := out["data"].(map[string]any)["mergePullRequest"].(map[string]any)["pullRequest"].(map[string]any)
	if pr["state"] != "MERGED" {
		t.Fatalf("pr state = %v", pr)
	}
}
