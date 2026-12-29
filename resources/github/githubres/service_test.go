package githubres

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/easydev-org/easy-agent-core/arp"
)

type testEnv struct {
	svc    *Service
	fake   *Fake
	server *arp.Server
	accts  *arp.MemoryAccountStore
}

// acctFor returns (and caches) a dedicated account holding (rt, rid) with the
// given role. Account ids are deterministic ("acc_<rid>#<role>") so tests can
// map a test principal to an account.
func (e *testEnv) acctFor(rt, rid, role string) string {
	aid := "acc_" + rid + "#" + role
	if _, ok := e.accts.GetAccount(aid); !ok {
		e.accts.PutAccount(aid)
		if rt != "" && rid != "" && role != "" {
			if err := e.accts.PutResource(aid, arp.ResourceBinding{ResourceType: rt, ResourceID: rid, Role: role}); err != nil {
				panic(err)
			}
		}
	}
	return aid
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	fake := NewFake()
	fake.Seed("acme", "demo", "main", "main", "release/*")
	svc := New(Options{Backend: fake, RunPoll: 20 * time.Millisecond})
	accts := arp.NewMemoryAccountStore()
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{AccountStore: accts}, nil)
	return &testEnv{svc: svc, fake: fake, server: srv, accts: accts}
}

// callAs invokes as an account (role resolved from the account's resource list).
func (e *testEnv) callAs(accountID, rt, rid, method string, args any) arp.ResultPayload {
	raw, _ := json.Marshal(args)
	callID := "call_" + accountID + "_" + rid + "_" + method + "_" + time.Now().Format("150405.000000000")
	return e.server.DispatchAccount(arp.Caller{}, callID, accountID, rt, rid, method, raw, callID, 5000)
}

func mustOK(t *testing.T, rp arp.ResultPayload) map[string]any {
	t.Helper()
	if !rp.OK {
		t.Fatalf("expected ok, got error: %+v details=%v", rp.Error, func() any {
			if rp.Error != nil {
				return rp.Error.Details
			}
			return nil
		}())
	}
	var out map[string]any
	_ = json.Unmarshal(rp.Result, &out)
	return out
}

func mustForbidden(t *testing.T, rp arp.ResultPayload, reason string) {
	t.Helper()
	if rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("expected forbidden(%s), got ok=%v err=%+v", reason, rp.OK, rp.Error)
	}
	if reason != "" {
		if r, _ := rp.Error.Details["reason"].(string); r != reason {
			t.Fatalf("expected reason %q, got %v", reason, rp.Error.Details)
		}
	}
}

func TestRolesAndMethodPermissions(t *testing.T) {
	e := newEnv(t)
	repo := RepoType + "/acme/demo"
	accW := e.acctFor(RepoType, repo, "watcher")
	accD := e.acctFor(RepoType, repo, "developer")
	accM := e.acctFor(RepoType, repo, "maintainer")

	// watcher: read-only metadata/tags + notify_events for its role
	mustOK(t, e.callAs(accW, RepoType, repo, "get_repo", map[string]any{}))
	mustOK(t, e.callAs(accW, RepoType, repo, "list_tags", map[string]any{}))
	out := mustOK(t, e.callAs(accW, RepoType, repo, "notify_events", map[string]any{}))
	if out["role"] != "watcher" {
		t.Fatalf("notify_events role = %v", out["role"])
	}
	rp := e.callAs(accW, RepoType, repo, "watch_add", map[string]any{"events": []string{"pr_opened"}})
	if rp.OK {
		t.Fatal("watch_add should be removed (account/role-driven notifications)")
	}
	rp = e.callAs(accW, RepoType, repo, "create_branch", map[string]any{"name": "w-branch"})
	mustForbidden(t, rp, "")
	rp = e.callAs(accW, RepoType, repo, "merge_pr", map[string]any{"number": 1})
	mustForbidden(t, rp, "")

	// developer: role set via notify_events
	out = mustOK(t, e.callAs(accD, RepoType, repo, "notify_events", map[string]any{}))
	if out["role"] != "developer" {
		t.Fatalf("notify_events role = %v", out["role"])
	}

	// developer cannot create protected branch / tag / merge
	rp = e.callAs(accD, RepoType, repo, "create_branch", map[string]any{"name": "main"})
	mustForbidden(t, rp, "protected_branch_name")
	rp = e.callAs(accD, RepoType, repo, "create_branch", map[string]any{"name": "release/1.0"})
	mustForbidden(t, rp, "protected_branch_name")
	rp = e.callAs(accD, RepoType, repo, "create_tag", map[string]any{"name": "v1", "ref": "main"})
	mustForbidden(t, rp, "")
	rp = e.callAs(accD, RepoType, repo, "merge_pr", map[string]any{"number": 1})
	mustForbidden(t, rp, "")

	// developer creates branch -> branch resource added to the developer account
	out = mustOK(t, e.callAs(accD, RepoType, repo, "create_branch", map[string]any{"name": "feat/x"}))
	branchRID := out["branch_resource_id"].(string)
	_ = e.accts.PutResource(accD, arp.ResourceBinding{ResourceType: BranchType, ResourceID: branchRID, Role: "developer"})
	mustOK(t, e.callAs(accD, BranchType, branchRID, "push_commits", map[string]any{"branch": "feat/x", "message": "c1"}))
	// an account without the branch resource cannot push
	rp = e.callAs(accW, BranchType, BranchType+"/acme/demo/other", "push_commits", map[string]any{"message": "c1"})
	mustForbidden(t, rp, "")
	// protected branch resource: even with role it is rejected
	protRID := BranchType + "/acme/demo/main"
	_ = e.accts.PutResource(accD, arp.ResourceBinding{ResourceType: BranchType, ResourceID: protRID, Role: "developer"})
	rp = e.callAs(accD, BranchType, protRID, "push_commits", map[string]any{"message": "x"})
	mustForbidden(t, rp, "protected_branch")

	// developer opens PR from own branch, comments/updates own PR
	out = mustOK(t, e.callAs(accD, RepoType, repo, "open_pr", map[string]any{"head": "feat/x", "base": "main", "title": "Add x"}))
	prRID := out["pr_resource_id"].(string)
	_ = e.accts.PutResource(accD, arp.ResourceBinding{ResourceType: PRType, ResourceID: prRID, Role: "developer"})
	mustOK(t, e.callAs(accD, PRType, prRID, "update_pr", map[string]any{"number": 1, "title": "Add X v2"}))
	mustOK(t, e.callAs(accD, PRType, prRID, "comment_pr", map[string]any{"number": 1, "body": "hello"}))
	// developer cannot review or merge via repo
	rp = e.callAs(accD, RepoType, repo, "review_pr", map[string]any{"number": 1, "event": "approve"})
	mustForbidden(t, rp, "")

	// maintainer: merge PR, create tag, delete someone else's branch; cannot push the developer's branch
	out = mustOK(t, e.callAs(accM, RepoType, repo, "merge_pr", map[string]any{"number": 1, "method": "squash"}))
	if out["pr"] == nil {
		t.Fatal("merge result missing pr")
	}
	mustOK(t, e.callAs(accM, RepoType, repo, "create_tag", map[string]any{"name": "v1.0.0", "ref": "main"}))
	// maintainer account does not hold the developer's branch resource
	rp = e.callAs(accM, BranchType, branchRID, "push_commits", map[string]any{"branch": "feat/x", "message": "maint push"})
	mustForbidden(t, rp, "")
	mustOK(t, e.callAs(accM, RepoType, repo, "delete_branch", map[string]any{"name": "feat/x"}))
}

func TestActionRunPollsToCompletion(t *testing.T) {
	e := newEnv(t)
	repo := RepoType + "/acme/demo"
	accD := e.acctFor(RepoType, repo, "developer")
	accM := e.acctFor(RepoType, repo, "maintainer")

	// developer: protected ref rejected
	rp := e.callAs(accD, RepoType, repo, "run_action", map[string]any{"workflow": "ci", "ref": "main"})
	mustForbidden(t, rp, "protected_branch")

	// developer on own branch: waits until completed and returns conclusion
	mustOK(t, e.callAs(accD, RepoType, repo, "create_branch", map[string]any{"name": "feat/run"}))
	e.fake.SetRunDelay(40 * time.Millisecond)
	rp = e.callAs(accD, RepoType, repo, "run_action", map[string]any{"workflow": "ci", "ref": "feat/run"})
	out := mustOK(t, rp)
	if out["conclusion"] != "success" {
		t.Fatalf("conclusion = %v", out["conclusion"])
	}
	if out["run_id"] == nil {
		t.Fatal("run_id missing")
	}
	// maintainer can run actions on protected refs
	rp = e.callAs(accM, RepoType, repo, "run_action", map[string]any{"workflow": "ci", "ref": "main"})
	if out := mustOK(t, rp); out["conclusion"] != "success" {
		t.Fatalf("maintainer protected run conclusion = %v", out["conclusion"])
	}
}

// Account model: two accounts share the same repo with the same role; branch
// ownership, PR ownership and run filtering are per account (no cross-account
// leakage), and one account can be given a different role on the same repo.
func TestAccountModelSharingAndOwnership(t *testing.T) {
	e := newEnv(t)
	repo := RepoType + "/acme/demo"
	acc1, acc2 := "acc-dev-1", "acc-dev-2"
	for _, a := range []string{acc1, acc2} {
		e.accts.PutAccount(a)
		_ = e.accts.PutResource(a, arp.ResourceBinding{ResourceType: RepoType, ResourceID: repo, Role: "developer"})
	}
	accM := e.acctFor(RepoType, repo, "maintainer")

	// acc1 creates branch feat/x; acc2 must NOT see it as its own
	out := mustOK(t, e.callAs(acc1, RepoType, repo, "create_branch", map[string]any{"name": "feat/x"}))
	branchRID := out["branch_resource_id"].(string)
	_ = e.accts.PutResource(acc1, arp.ResourceBinding{ResourceType: BranchType, ResourceID: branchRID, Role: "developer"})

	out2 := mustOK(t, e.callAs(acc2, RepoType, repo, "list_branches", map[string]any{}))
	for _, b := range out2["branches"].([]any) {
		if b.(map[string]any)["name"] == "feat/x" {
			t.Fatalf("acc2 must not see acc1's branch as its own: %v", out2)
		}
	}
	// acc2 cannot open a PR from acc1's branch
	rp := e.callAs(acc2, RepoType, repo, "open_pr", map[string]any{"head": "feat/x", "base": "main", "title": "hijack"})
	mustForbidden(t, rp, "not_branch_owner")
	// acc2 cannot delete acc1's branch; maintainer can
	rp = e.callAs(acc2, RepoType, repo, "delete_branch", map[string]any{"name": "feat/x"})
	mustForbidden(t, rp, "not_branch_owner")

	// acc1 opens PR; acc2 cannot see it in list_prs (not own) but can read the
	// PR resource if granted; acc2 cannot update/comment it without the PR resource
	out = mustOK(t, e.callAs(acc1, RepoType, repo, "open_pr", map[string]any{"head": "feat/x", "base": "main", "title": "Add x"}))
	prRID := out["pr_resource_id"].(string)
	_ = e.accts.PutResource(acc1, arp.ResourceBinding{ResourceType: PRType, ResourceID: prRID, Role: "developer"})
	out2 = mustOK(t, e.callAs(acc2, RepoType, repo, "list_prs", map[string]any{}))
	if prs, _ := out2["prs"].([]any); len(prs) != 0 {
		t.Fatalf("acc2 must not see acc1's PR: %v", out2)
	}
	rp = e.callAs(acc2, PRType, prRID, "comment_pr", map[string]any{"number": 1, "body": "x"})
	mustForbidden(t, rp, "")
	// sharing a PR resource: adding it to acc2's account lets acc2 comment
	_ = e.accts.PutResource(acc2, arp.ResourceBinding{ResourceType: PRType, ResourceID: prRID, Role: "developer"})
	mustOK(t, e.callAs(acc2, PRType, prRID, "comment_pr", map[string]any{"number": 1, "body": "shared"}))

	// acc1 triggers a run on feat/x: acc2 (same repo, different account) does
	// not see it in list_action_runs; acc1 does
	mustOK(t, e.callAs(acc1, RepoType, repo, "run_action", map[string]any{"workflow": "ci", "ref": "feat/x"}))
	out1 := mustOK(t, e.callAs(acc1, RepoType, repo, "list_action_runs", map[string]any{}))
	if runs, _ := out1["runs"].([]any); len(runs) == 0 {
		t.Fatalf("acc1 should see its run: %v", out1)
	}
	out2 = mustOK(t, e.callAs(acc2, RepoType, repo, "list_action_runs", map[string]any{}))
	if runs, _ := out2["runs"].([]any); len(runs) != 0 {
		t.Fatalf("acc2 must not see acc1's run: %v", out2)
	}

	// same repo, different roles on separate accounts (sharing)
	accW := e.acctFor(RepoType, repo, "watcher")
	mustOK(t, e.callAs(accW, RepoType, repo, "get_repo", map[string]any{}))
	rp = e.callAs(accW, RepoType, repo, "create_branch", map[string]any{"name": "w-b"})
	mustForbidden(t, rp, "")
	mustOK(t, e.callAs(accM, RepoType, repo, "delete_branch", map[string]any{"name": "feat/x"}))

	// unknown account / no account -> forbidden
	rp = e.callAs("acc-nope", RepoType, repo, "get_repo", map[string]any{})
	mustForbidden(t, rp, "")
	raw := []byte(`{}`)
	rp = e.server.Dispatch(arp.Caller{}, "c-noacct", RepoType, repo, "get_repo", raw, "", 0)
	mustForbidden(t, rp, "")
}

// Issue resource: create via backend, get/comment/close/reopen as the account
// holding github.issue/<o>/<r>/<n>; provision validates ids and supports
// account-only registration.
func TestIssueResourceAndProvisioning(t *testing.T) {
	e := newEnv(t)
	repo := RepoType + "/acme/demo"
	accD := e.acctFor(RepoType, repo, "developer")

	// create issue via Fake (the REST/GraphQL path does this in the proxy)
	it, err := e.fake.CreateIssue("acme", "demo", "bug", "body")
	if err != nil {
		t.Fatal(err)
	}
	issueRID := IssueType + "/acme/demo/" + itoa(it.Number)
	// before the issue resource is on the account, access is forbidden
	rp := e.callAs(accD, IssueType, issueRID, "get_issue", map[string]any{})
	mustForbidden(t, rp, "")

	// provision into the account (as core does after create_issue)
	res := e.server.DispatchProvision(arp.ProvisionArgs{RequestID: "pi", AccountID: accD, ResourceType: IssueType, ResourceID: issueRID, Role: "developer"})
	if !res.OK || res.AccountID != accD {
		t.Fatalf("provision issue: %+v", res)
	}
	mustOK(t, e.callAs(accD, IssueType, issueRID, "get_issue", map[string]any{}))
	out := mustOK(t, e.callAs(accD, IssueType, issueRID, "comment_issue", map[string]any{"body": "hi"}))
	if out["comment"] == nil {
		t.Fatalf("comment result: %v", out)
	}
	out = mustOK(t, e.callAs(accD, IssueType, issueRID, "close_issue", map[string]any{}))
	if iss := out["issue"].(map[string]any); iss["state"] != "closed" {
		t.Fatalf("issue state: %v", iss)
	}
	out = mustOK(t, e.callAs(accD, IssueType, issueRID, "reopen_issue", map[string]any{}))
	if iss := out["issue"].(map[string]any); iss["state"] != "open" {
		t.Fatalf("issue state: %v", iss)
	}

	// provisioning: empty account_id creates one; repo/issue id validation
	pr := e.server.DispatchProvision(arp.ProvisionArgs{RequestID: "p1", ResourceType: RepoType, ResourceID: repo, Role: "developer"})
	if !pr.OK || pr.AccountID == "" {
		t.Fatalf("provision repo: %+v", pr)
	}
	// account-only registration (empty resource id)
	reg := e.server.DispatchProvision(arp.ProvisionArgs{RequestID: "reg", AccountID: "acc-empty"})
	if !reg.OK || reg.AccountID != "acc-empty" {
		t.Fatalf("register account: %+v", reg)
	}
	bad := e.server.DispatchProvision(arp.ProvisionArgs{RequestID: "bad", ResourceType: RepoType, ResourceID: "github.repo/bad", Role: "developer"})
	if bad.OK || bad.Error == nil || bad.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("bad repo id should be invalid_args: %+v", bad)
	}
	badIssue := e.server.DispatchProvision(arp.ProvisionArgs{RequestID: "bad2", ResourceType: IssueType, ResourceID: "github.issue/acme/demo/x", Role: "developer"})
	if badIssue.OK || badIssue.Error == nil || badIssue.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("bad issue id should be invalid_args: %+v", badIssue)
	}
	// deprovision removes the issue resource from the account only
	e.server.DispatchDeprovision(arp.ProvisionArgs{AccountID: accD, ResourceType: IssueType, ResourceID: issueRID})
	mustForbidden(t, e.callAs(accD, IssueType, issueRID, "get_issue", map[string]any{}), "")
	mustOK(t, e.callAs(accD, RepoType, repo, "get_repo", map[string]any{}))
}
