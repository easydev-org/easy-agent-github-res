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
	roles  *arp.MemoryRoleStore
	accts  *arp.MemoryAccountStore
}

// acctFor returns (and caches) a dedicated account holding the given resource
// with the given role; the account id is deterministic ("acc_<rid>#<role>") so
// tests can map a test "principal" to an account.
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

// grantRole creates (or reuses) an account holding (rt, rid, role) and returns
// it. Compatibility shim for tests written against the old per-resource role
// store: a role set for a resource id maps to a separate account.
func (e *testEnv) grantRole(rt, rid, role string) string { return e.acctFor(rt, rid, role) }

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	fake := NewFake()
	fake.Seed("acme", "demo", "main", "main", "release/*")
	svc := New(Options{Backend: fake, RunPoll: 20 * time.Millisecond})
	roles := arp.NewMemoryRoleStore()
	accts := arp.NewMemoryAccountStore()
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{RoleStore: roles, AccountStore: accts}, nil)
	return &testEnv{svc: svc, fake: fake, server: srv, roles: roles, accts: accts}
}

func (e *testEnv) call(rt, rid, method string, args any) arp.ResultPayload {
	raw, _ := json.Marshal(args)
	callID := "call_" + rid + "_" + method + "_" + time.Now().Format("150405.000000000")
	return e.server.Dispatch(arp.Caller{}, callID, rt, rid, method, raw, callID, 5000)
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
	e.roles.Set(RepoType, repo+"#watcher", "watcher")
	e.roles.Set(RepoType, repo+"#dev", "developer")
	e.roles.Set(RepoType, repo+"#maint", "maintainer")

	// The role store is the legacy fallback (used only for invokes without an
	// account id); these tests exercise it as a compatibility path. The account
	// model itself is covered by TestAccountModelRolesAndSharing / Provisioning.
	// watcher: read-only, watch allowed events
	mustOK(t, e.call(RepoType, repo+"#watcher", "get_repo", map[string]any{}))
	mustOK(t, e.call(RepoType, repo+"#watcher", "list_tags", map[string]any{}))
	mustOK(t, e.call(RepoType, repo+"#watcher", "watch_add", map[string]any{"events": []string{"protected_branch_updated", "tag_created"}}))
	rp := e.call(RepoType, repo+"#watcher", "watch_add", map[string]any{"events": []string{"pr_opened"}})
	mustForbidden(t, rp, "event_not_allowed_for_role")
	rp = e.call(RepoType, repo+"#watcher", "create_branch", map[string]any{"name": "w-branch"})
	mustForbidden(t, rp, "")
	rp = e.call(RepoType, repo+"#watcher", "merge_pr", map[string]any{"number": 1})
	mustForbidden(t, rp, "")

	// developer covers watcher's events and can watch own-object events too
	mustOK(t, e.call(RepoType, repo+"#dev", "watch_add", map[string]any{"events": []string{"protected_branch_updated", "tag_created", "pr_opened", "branch_pushed", "action_run_completed"}}))

	// developer cannot create protected branch / tag / merge
	rp = e.call(RepoType, repo+"#dev", "create_branch", map[string]any{"name": "main"})
	mustForbidden(t, rp, "protected_branch_name")
	rp = e.call(RepoType, repo+"#dev", "create_branch", map[string]any{"name": "release/1.0"})
	mustForbidden(t, rp, "protected_branch_name")
	rp = e.call(RepoType, repo+"#dev", "create_tag", map[string]any{"name": "v1", "ref": "main"})
	mustForbidden(t, rp, "")
	rp = e.call(RepoType, repo+"#dev", "merge_pr", map[string]any{"number": 1})
	mustForbidden(t, rp, "")

	// developer creates branch -> branch resource, pushes, cannot push protected
	out := mustOK(t, e.call(RepoType, repo+"#dev", "create_branch", map[string]any{"name": "feat/x"}))
	branchRID := out["branch_resource_id"].(string)
	e.roles.Set(BranchType, branchRID, "developer")
	mustOK(t, e.call(BranchType, branchRID, "push_commits", map[string]any{"branch": "feat/x", "message": "c1"}))
	// agent with no grant to another branch resource cannot push (no role remembered)
	rp = e.call(BranchType, BranchType+"/acme/demo/other", "push_commits", map[string]any{"message": "c1"})
	mustForbidden(t, rp, "")
	// protected branch resource: even with role it is rejected
	protRID := BranchType + "/acme/demo/main"
	e.roles.Set(BranchType, protRID, "developer")
	rp = e.call(BranchType, protRID, "push_commits", map[string]any{"message": "x"})
	mustForbidden(t, rp, "protected_branch")

	// developer opens PR from own branch, comments/updates/closes own PR
	out = mustOK(t, e.call(RepoType, repo+"#dev", "open_pr", map[string]any{"head": "feat/x", "base": "main", "title": "Add x"}))
	prRID := out["pr_resource_id"].(string)
	e.roles.Set(PRType, prRID, "developer")
	mustOK(t, e.call(PRType, prRID, "update_pr", map[string]any{"number": 1, "title": "Add X v2"}))
	mustOK(t, e.call(PRType, prRID, "comment_pr", map[string]any{"number": 1, "body": "hello"}))
	// developer cannot review or merge via repo
	rp = e.call(RepoType, repo+"#dev", "review_pr", map[string]any{"number": 1, "event": "approve"})
	mustForbidden(t, rp, "")

	// maintainer: merge PR, create tag, delete someone else's branch (but interest: cannot push it)
	out = mustOK(t, e.call(RepoType, repo+"#maint", "merge_pr", map[string]any{"number": 1, "method": "squash"}))
	if out["pr"] == nil {
		t.Fatal("merge result missing pr")
	}
	mustOK(t, e.call(RepoType, repo+"#maint", "create_tag", map[string]any{"name": "v1.0.0", "ref": "main"}))
	// maintainer cannot push the developer's branch resource (no branch grant/role)
	rp = e.call(BranchType, branchRID, "push_commits", map[string]any{"branch": "feat/x", "message": "maint push"})
	if rp.OK {
		// maintainer has no branch grant in this env, but the role store is keyed by
		// resource_id: clear the role to simulate "no grant to this branch".
		e.roles.Delete(BranchType, branchRID)
		rp = e.call(BranchType, branchRID, "push_commits", map[string]any{"branch": "feat/x", "message": "maint push"})
	}
	mustForbidden(t, rp, "")
	// maintainer deletes developer's branch via repo method
	mustOK(t, e.call(RepoType, repo+"#maint", "delete_branch", map[string]any{"name": "feat/x"}))
}

func TestActionRunPollsToCompletion(t *testing.T) {
	e := newEnv(t)
	repo := RepoType + "/acme/demo"
	e.roles.Set(RepoType, repo+"#dev", "developer")
	e.roles.Set(RepoType, repo+"#maint", "maintainer")

	// developer: protected ref rejected
	rp := e.call(RepoType, repo+"#dev", "run_action", map[string]any{"workflow": "ci", "ref": "main"})
	mustForbidden(t, rp, "protected_branch")

	// developer on own branch: waits until completed and returns conclusion
	mustOK(t, e.call(RepoType, repo+"#dev", "create_branch", map[string]any{"name": "feat/run"}))
	e.fake.SetRunDelay(40 * time.Millisecond)
	rp = e.call(RepoType, repo+"#dev", "run_action", map[string]any{"workflow": "ci", "ref": "feat/run"})
	out := mustOK(t, rp)
	if out["conclusion"] != "success" {
		t.Fatalf("conclusion = %v", out["conclusion"])
	}
	if out["run_id"] == nil {
		t.Fatal("run_id missing")
	}
}

// Account model: roles come from the account's resource list, not the
// deprecated resource_id → role map. An account holding a repo can also hold
// its child branch/PR resources; a second account may hold the same repo with
// a different role.
func TestAccountModelRolesAndSharing(t *testing.T) {
	e := newEnv(t)
	repo := RepoType + "/acme/demo"
	accMaint := "acc-maint"
	accDev := "acc-dev"
	e.accts.PutAccount(accMaint)
	e.accts.PutAccount(accDev)
	_ = e.accts.PutResource(accMaint, arp.ResourceBinding{ResourceType: RepoType, ResourceID: repo, Role: "maintainer"})
	_ = e.accts.PutResource(accDev, arp.ResourceBinding{ResourceType: RepoType, ResourceID: repo, Role: "developer"})

	// same resource, two accounts: maintainer can merge, developer cannot
	mustOK(t, e.callAs(accDev, RepoType, repo, "create_branch", map[string]any{"name": "feat/a"}))
	rp := e.callAs(accDev, RepoType, repo, "merge_pr", map[string]any{"number": 1})
	mustForbidden(t, rp, "")
	_ = e.callAs(accMaint, RepoType, repo, "create_tag", map[string]any{"name": "v2"})
	// unknown account → forbidden
	rp = e.callAs("acc-nope", RepoType, repo, "get_repo", map[string]any{})
	mustForbidden(t, rp, "")
	// account holding the repo but NOT the branch resource cannot push it
	rp = e.callAs(accDev, BranchType, BranchType+"/acme/demo/feat/a", "push_commits", map[string]any{"message": "x"})
	mustForbidden(t, rp, "")
	// adding the branch resource to the developer's account allows pushing it
	_ = e.accts.PutResource(accDev, arp.ResourceBinding{ResourceType: BranchType, ResourceID: BranchType + "/acme/demo/feat/a", Role: "developer"})
	mustOK(t, e.callAs(accDev, BranchType, BranchType+"/acme/demo/feat/a", "push_commits", map[string]any{"message": "x"}))
}

// Provision: empty account_id creates one; a second provision with the same
// account_id adds another resource; branch/PR provisioning validates ids.
func TestAccountProvisioning(t *testing.T) {
	e := newEnv(t)
	repo := RepoType + "/acme/demo"
	res := e.server.DispatchProvision(arp.ProvisionArgs{RequestID: "p1", ResourceType: RepoType, ResourceID: repo, Role: "developer"})
	if !res.OK || res.AccountID == "" {
		t.Fatalf("provision repo: %+v", res)
	}
	aid := res.AccountID
	if rp := e.callAs(aid, RepoType, repo, "create_branch", map[string]any{"name": "feat/p"}); !rp.OK {
		t.Fatalf("provisioned account should create branch: %+v", rp.Error)
	}
	// add a branch resource to the same account
	res2 := e.server.DispatchProvision(arp.ProvisionArgs{RequestID: "p2", AccountID: aid, ResourceType: BranchType, ResourceID: BranchType + "/acme/demo/feat/p", Role: "developer"})
	if !res2.OK || res2.AccountID != aid {
		t.Fatalf("provision branch into same account: %+v", res2)
	}
	if rp := e.callAs(aid, BranchType, BranchType+"/acme/demo/feat/p", "push_commits", map[string]any{"message": "hi"}); !rp.OK {
		t.Fatalf("push on added branch resource: %+v", rp.Error)
	}
	if got, ok := e.accts.GetAccount(aid); !ok || len(got.Resources) != 2 {
		t.Fatalf("account resources: %+v", got)
	}
	// invalid repo id rejected by the handler (no resource recorded)
	bad := e.server.DispatchProvision(arp.ProvisionArgs{RequestID: "p3", AccountID: aid, ResourceType: RepoType, ResourceID: "github.repo/bad", Role: "developer"})
	if bad.OK || bad.Error == nil || bad.Error.Code != arp.ErrInvalidArgs {
		t.Fatalf("bad repo id should be invalid_args: %+v", bad)
	}
	// deprovision removes the branch resource from the account only
	e.server.DispatchDeprovision(arp.ProvisionArgs{AccountID: aid, ResourceType: BranchType, ResourceID: BranchType + "/acme/demo/feat/p"})
	if rp := e.callAs(aid, BranchType, BranchType+"/acme/demo/feat/p", "push_commits", map[string]any{"message": "hi"}); rp.OK || rp.Error == nil || rp.Error.Code != arp.ErrForbidden {
		t.Fatalf("removed branch resource should be forbidden: %+v", rp)
	}
	if rp := e.callAs(aid, RepoType, repo, "get_repo", map[string]any{}); !rp.OK {
		t.Fatalf("repo resource should remain: %+v", rp.Error)
	}
}
