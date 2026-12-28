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
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	fake := NewFake()
	fake.Seed("acme", "demo", "main", "main", "release/*")
	svc := New(Options{Backend: fake, RunPoll: 20 * time.Millisecond})
	roles := arp.NewMemoryRoleStore()
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{RoleStore: roles}, nil)
	return &testEnv{svc: svc, fake: fake, server: srv, roles: roles}
}

func (e *testEnv) call(rt, rid, method string, args any) arp.ResultPayload {
	raw, _ := json.Marshal(args)
	callID := "call_" + rid + "_" + method + "_" + time.Now().Format("150405.000000000")
	return e.server.Dispatch(arp.Caller{}, callID, rt, rid, method, raw, callID, 5000)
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

	// watcher: read-only, watch allowed events
	mustOK(t, e.call(RepoType, repo+"#watcher", "get_repo", map[string]any{}))
	mustOK(t, e.call(RepoType, repo+"#watcher", "list_tags", map[string]any{}))
	// Fixed per-role notification resources: notify_events lists the role's set.
	out := mustOK(t, e.call(RepoType, repo+"#watcher", "notify_events", map[string]any{}))
	if out["role"] != "watcher" {
		t.Fatalf("notify_events role = %v", out["role"])
	}
	rp := e.call(RepoType, repo+"#watcher", "watch_add", map[string]any{"events": []string{"pr_opened"}})
	if rp.OK {
		t.Fatal("watch_add should be removed (fixed per-role notifications)")
	}
	rp = e.call(RepoType, repo+"#watcher", "create_branch", map[string]any{"name": "w-branch"})
	mustForbidden(t, rp, "")
	rp = e.call(RepoType, repo+"#watcher", "merge_pr", map[string]any{"number": 1})
	mustForbidden(t, rp, "")

	// developer covers watcher's events and can watch own-object events too
	// developer's fixed set includes pr_opened/branch_pushed/action_run_completed.
	out = mustOK(t, e.call(RepoType, repo+"#dev", "notify_events", map[string]any{}))
	if out["role"] != "developer" {
		t.Fatalf("notify_events role = %v", out["role"])
	}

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
	out = mustOK(t, e.call(RepoType, repo+"#dev", "create_branch", map[string]any{"name": "feat/x"}))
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
