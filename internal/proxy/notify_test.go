package proxy

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/easydev-org/easy-agent-core/arp"
	"github.com/easydev-org/easy-agent-github-res/resources/github/githubres"
)

// runDispatcher runs a dispatcher against the store and returns delivered
// events rendered as "eventType@resourceId" (role filters appended as
// "[role1,role2]" when set).
func runDispatcher(t *testing.T, st *Store) (*EventDispatcher, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	d := NewEventDispatcher(st, func(_ context.Context, rt, rid, evType string, payload any, roles []string) error {
		mu.Lock()
		key := evType + "@" + rid
		if len(roles) > 0 {
			key += "[" + strings.Join(roles, ",") + "]"
		}
		got = append(got, key)
		mu.Unlock()
		return nil
	}, 20*time.Millisecond, nil)
	d.Start(context.Background())
	return d, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

// TestWatcherNotifications verifies the unified event pipeline: changes are
// recorded into the events table (by the poller or write paths) and delivered
// to ARP exactly once by the dispatcher, normalized onto the repo resource.
func TestWatcherNotifications(t *testing.T) {
	e := newTestEnv(t)
	e.subaccount("acme", "alice", "maintainer")
	e.st.Seed("acme", "demo", "main", "", "main")

	be := NewBackend(e.st)
	svc := githubres.New(githubres.Options{Backend: be, PollEvery: 20 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.PollerStart(ctx)
	d, delivered := runDispatcher(t, e.st)
	defer d.Stop()
	time.Sleep(80 * time.Millisecond) // baseline snapshot

	// 1. update protected main via PushCommitsAs
	if _, err := e.st.PushCommitsAs("acme", "demo", "main", "update main", []FileChange{{Path: "a.txt", Content: "1"}}, "alice"); err != nil {
		t.Fatal(err)
	}
	// 2. create a new tag
	if _, err := e.st.CreateTagAs("acme", "demo", "v1.0.0", "main", "", "alice"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	svc.PollerStop()

	evs := delivered()
	got := map[string]int{}
	for _, ev := range evs {
		got[ev]++
	}
	// No role receives protected_branch_updated: protection only changes through
	// maintainer's own merge (self-caused, audit log only).
	for _, ev := range evs {
		if strings.HasPrefix(ev, "protected_branch_updated@") {
			t.Fatalf("must not receive protected_branch_updated: %v", evs)
		}
	}
	// Tags go to the repo resource filtered to watcher+developer accounts (the
	// maintainer's own tag creation is not echoed back).
	if got["tag_created@github.repo/acme/demo[watcher,developer]"] != 1 {
		t.Fatalf("want one tag_created to watcher+developer accounts, got %v", evs)
	}
	// notify_events lists the fixed role set for the account's role; watch_*
	// methods no longer exist.
	accts := arp.NewMemoryAccountStore()
	accts.PutAccount("acc-w")
	_ = accts.PutResource("acc-w", arp.ResourceBinding{ResourceType: "github.repo", ResourceID: "github.repo/acme/demo", Role: "watcher"})
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{AccountStore: accts}, nil)
	rp := srv.DispatchAccount(arp.Caller{}, "c2", "acc-w", "github.repo", "github.repo/acme/demo", "notify_events", []byte(`{}`), "c2", 5000)
	if !rp.OK {
		t.Fatalf("notify_events failed: %v", rp.Error)
	}
	var res map[string]any
	_ = json.Unmarshal(rp.Result, &res)
	evlist, _ := res["events"].([]any)
	set := map[string]bool{}
	for _, e := range evlist {
		set[e.(string)] = true
	}
	if !set["tag_created"] || set["tag_pushed"] || set["protected_branch_updated"] || set["pr_opened"] || set["branch_pushed"] {
		t.Fatalf("watcher fixed event set wrong: %v", evlist)
	}
	rp = srv.DispatchAccount(arp.Caller{}, "c3", "acc-w", "github.repo", "github.repo/acme/demo", "watch_add", []byte(`{"events":["pr_opened"]}`), "c3", 5000)
	if rp.OK {
		t.Fatal("watch_add should be gone")
	}
}

// TestUnprotectedDefaultBranchEmitsBranchPushed: unprotected branch update
// emits branch_pushed (not protected_branch_updated) and it is delivered once.
func TestUnprotectedDefaultBranchEmitsBranchPushed(t *testing.T) {
	e := newTestEnv(t)
	e.subaccount("acme", "alice", "maintainer")
	e.st.Seed("acme", "plain", "main", "")
	svc := githubres.New(githubres.Options{Backend: NewBackend(e.st), PollEvery: 20 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.PollerStart(ctx)
	d, delivered := runDispatcher(t, e.st)
	defer d.Stop()
	time.Sleep(80 * time.Millisecond)
	if _, err := e.st.PushCommitsAs("acme", "plain", "main", "move", []FileChange{{Path: "x", Content: "1"}}, "alice"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	svc.PollerStop()
	evs := delivered()
	got := map[string]int{}
	for _, ev := range evs {
		got[ev]++
	}
	// Branch events go to the branch resource (owner), not to repo role resources.
	if got["branch_pushed@github.branch/acme/plain/main"] != 1 {
		t.Fatalf("want one branch_pushed on branch resource, got %v", evs)
	}
	for _, ev := range evs {
		if strings.HasPrefix(ev, "branch_pushed@github.repo/") {
			t.Fatalf("raw branch_pushed must not fan out to repo resource: %v", evs)
		}
		if strings.HasPrefix(ev, "protected_branch_updated@") {
			t.Fatalf("unprotected branch emitted protected_branch_updated: %v", evs)
		}
	}
}

// TestEventsEndpointAndWebhookless covers the REST /events view for the same
// changes (used by non-ARP clients / debugging).
func TestPollerSeesHTTPCreatedRepo(t *testing.T) {
	e := newTestEnv(t)
	alice := e.subaccount("acme", "alice", "maintainer")
	// create repo via REST/GitHub-style API (installs default branch owned by alice)
	e.api(alice, "POST", "/orgs/acme/repos", map[string]any{"name": "viahttp"})
	be := NewBackend(e.st)
	svc := githubres.New(githubres.Options{Backend: be, PollEvery: 20 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.PollerStart(ctx)
	d, delivered := runDispatcher(t, e.st)
	defer d.Stop()
	time.Sleep(80 * time.Millisecond)
	if _, err := e.st.CreateTagAs("acme", "viahttp", "v2.0.0", "main", "", "alice"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	svc.PollerStop()
	evs := delivered()
	found := false
	for _, ev := range evs {
		if strings.HasPrefix(ev, "tag_created@github.repo/acme/viahttp") {
			found = true
		}
	}
	if !found {
		t.Fatalf("poller did not see HTTP-created repo: %v", evs)
	}
}

// TestUnifiedEventsNoDuplicatesAndCoverage verifies:
//   - a REST/GraphQL write emits exactly one ARP event (no poller duplicate),
//   - issue / review / reopen / release events are delivered too (previously
//     missing or only on ARP paths),
//   - PR events are normalized onto the repo resource,
//   - the dispatcher resumes from its persisted cursor.
func TestUnifiedEventsNoDuplicatesAndCoverage(t *testing.T) {
	e := newTestEnv(t)
	alice := e.subaccount("acme", "alice", "maintainer")
	bob := e.subaccount("acme", "bob", "developer")
	e.api(alice, "POST", "/orgs/acme/repos", map[string]any{"name": "demo", "default_branch": "main"})

	svc := githubres.New(githubres.Options{Backend: NewBackend(e.st), PollEvery: 20 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.PollerStart(ctx)
	d, delivered := runDispatcher(t, e.st)
	time.Sleep(80 * time.Millisecond) // baseline; repo_created also dispatched

	// issue create/comment/close/reopen/delete via REST
	code, out := e.api(bob, "POST", "/repos/acme/demo/issues", map[string]any{"title": "i1", "body": "b"})
	if code != 201 {
		t.Fatalf("issue create: %d %v", code, out)
	}
	if code, _ := e.api(bob, "POST", "/repos/acme/demo/issues/1/comments", map[string]any{"body": "c"}); code != 201 {
		t.Fatalf("issue comment: %d", code)
	}
	if code, _ := e.api(bob, "PATCH", "/repos/acme/demo/issues/1", map[string]any{"state": "closed"}); code != 200 {
		t.Fatalf("issue close: %d", code)
	}
	if code, _ := e.api(bob, "PATCH", "/repos/acme/demo/issues/1", map[string]any{"state": "open"}); code != 200 {
		t.Fatalf("issue reopen: %d", code)
	}
	// PR create / comment / review / merge via REST
	e.st.CreateBranch("acme", "demo", "feat", "")
	e.st.SetBranchOwner("acme", "demo", "feat", "bob")
	if _, err := e.st.PushCommitsAs("acme", "demo", "feat", "f", []FileChange{{Path: "f", Content: "1"}}, "bob"); err != nil {
		t.Fatal(err)
	}
	if code, out := e.api(bob, "POST", "/repos/acme/demo/pulls", map[string]any{"title": "p", "head": "feat", "base": "main"}); code != 201 {
		t.Fatalf("pr create: %d %v", code, out)
	}
	if code, _ := e.api(bob, "POST", "/repos/acme/demo/pulls/1/comments", map[string]any{"body": "c"}); code != 201 {
		t.Fatalf("pr comment: %d", code)
	}
	if code, _ := e.api(alice, "POST", "/repos/acme/demo/pulls/1/reviews", map[string]any{"event": "APPROVE", "body": "ok"}); code != 200 {
		t.Fatalf("pr review: %d", code)
	}
	if code, out := e.api(alice, "PUT", "/repos/acme/demo/pulls/1/merge", map[string]any{}); code != 200 {
		t.Fatalf("pr merge: %d %v", code, out)
	}
	// release via REST
	if code, _ := e.api(alice, "POST", "/repos/acme/demo/releases", map[string]any{"tag_name": "v1", "body": "notes"}); code != 201 {
		t.Fatalf("release: %d", code)
	}
	time.Sleep(300 * time.Millisecond)
	svc.PollerStop()
	d.Stop()

	counts := map[string]int{}
	for _, ev := range delivered() {
		counts[ev]++
	}
	// maintainer only gets actionable inbound work: new PR + new/updated issue.
	// Self-caused actions (own comment/review/merge/close/release/tag) are audit-only.
	for _, evType := range []string{"issue_opened", "pr_opened"} {
		key := evType + "@github.repo/acme/demo[maintainer]"
		if counts[key] != 1 {
			t.Errorf("event %s count = %d, want 1 (all=%v)", key, counts[key], counts)
		}
	}
	for _, evType := range []string{"issue_commented", "issue_closed", "issue_reopened",
		"pr_commented", "pr_review_submitted", "pr_merged", "release_published"} {
		for _, suffix := range []string{"[maintainer]", "[watcher,developer]", "[developer,watcher]"} {
			key := evType + "@github.repo/acme/demo" + suffix
			if counts[key] != 0 {
				t.Errorf("unexpected repo-wide %s: %v", key, counts)
			}
		}
	}
	// the release's tag goes to the watcher+developer role filter (not maintainer)
	if counts["tag_created@github.repo/acme/demo[watcher,developer]"] != 1 {
		t.Errorf("tag_created to watcher+developer = %d, want 1 (all=%v)", counts["tag_created@github.repo/acme/demo[watcher,developer]"], counts)
	}
	if counts["tag_created@github.repo/acme/demo[maintainer]"] != 0 {
		t.Errorf("maintainer must not get self-caused tag_created: %v", counts)
	}
	for _, evType := range []string{"issue_opened", "issue_updated", "pr_opened", "pr_updated"} {
		for _, suffix := range []string{"[developer]", "[watcher,developer]", "[developer,watcher]"} {
			if counts[evType+"@github.repo/acme/demo"+suffix] != 0 {
				t.Errorf("developer must not get %s: %v", evType, counts)
			}
		}
	}
	// developer no longer gets repo-wide PR/issue interaction broadcasts;
	// these are delivered through the PR/issue object resource.
	for _, evType := range []string{"issue_commented", "issue_closed", "issue_reopened",
		"pr_commented", "pr_review_submitted", "pr_merged"} {
		for _, suffix := range []string{"[developer]", "[watcher,developer]", "[developer,watcher]"} {
			key := evType + "@github.repo/acme/demo" + suffix
			if counts[key] != 0 {
				t.Errorf("developer must not get repo-wide %s: %v", key, counts)
			}
		}
	}
	// object resources receive the PR/issue interaction events once each.
	for _, key := range []string{"pr_commented@github.pr/acme/demo/1", "pr_review_submitted@github.pr/acme/demo/1",
		"pr_merged@github.pr/acme/demo/1", "issue_commented@github.issue/acme/demo/1",
		"issue_closed@github.issue/acme/demo/1", "issue_reopened@github.issue/acme/demo/1"} {
		if counts[key] != 1 {
			t.Errorf("event %s count = %d, want 1 (all=%v)", key, counts[key], counts)
		}
	}
	// release_published is self-caused by maintainer: audit-only, no role fan-out.
	for _, suffix := range []string{"[maintainer]", "[developer]", "[watcher,developer]", "[developer,watcher]"} {
		if counts["release_published@github.repo/acme/demo"+suffix] != 0 {
			t.Errorf("release_published should not fan out to roles: %v", counts)
		}
	}
	// bob authored issue #1 and PR #1; alice commented/reviewed/merged -> bob is mentioned.
	// user_mentioned is published only on the PR/issue object resource (no agent/role fan-out).
	if counts["user_mentioned@github.pr/acme/demo/1"] != 2 {
		t.Errorf("expected 2 user_mentioned on PR #1 object resource: %v", counts)
	}
	for _, suffix := range []string{"[developer]", "[maintainer]", "[watcher,developer]", "[developer,watcher]"} {
		if counts["user_mentioned@github.repo/acme/demo"+suffix] != 0 {
			t.Errorf("user_mentioned must not fan out to repo role resources: %v", counts)
		}
	}
}

// TestEventDispatcherResumesCursor: a new dispatcher resumes from the persisted
// cursor and does not replay old events.
func TestEventDispatcherResumesCursor(t *testing.T) {
	e := newTestEnv(t)
	st := e.st
	st.emitEvent("github.repo", "github.repo/acme/r", "repo_created", map[string]any{"actor": "a"})
	st.emitEvent("github.repo", "github.repo/acme/r", "tag_created", map[string]any{"tag": "v1"})
	var got []string
	d := NewEventDispatcher(st, func(_ context.Context, rt, rid, ev string, _ any, _ []string) error {
		got = append(got, ev)
		return nil
	}, 20*time.Millisecond, nil)
	d.Drain(context.Background())
	// repo_created -> audit-only; tag_created -> one target (repo resource with
	// a role filter) => 1 delivery.
	if len(got) != 1 || got[0] != "tag_created" {
		t.Fatalf("first drain got %v", got)
	}
	// new dispatcher (simulating restart) reads cursor and ignores old events
	got = nil
	d2 := NewEventDispatcher(st, func(_ context.Context, rt, rid, ev string, _ any, _ []string) error {
		got = append(got, ev)
		return nil
	}, 20*time.Millisecond, nil)
	d2.Drain(context.Background())
	if len(got) != 0 {
		t.Fatalf("restart replayed events: %v", got)
	}
	st.emitEvent("github.repo", "github.repo/acme/r", "tag_created", map[string]any{"tag": "v2"})
	d2.Drain(context.Background())
	if len(got) != 1 || got[0] != "tag_created" {
		t.Fatalf("after new event got %v", got)
	}
}

// TestRoleNotificationSets asserts the fixed per-role event sets are independent
// (maintainer's superset is in permissions, not in notifications).
func TestRoleNotificationSets(t *testing.T) {
	w := RoleEventSet("watcher")
	d := RoleEventSet("developer")
	m := RoleEventSet("maintainer")
	// watcher: tags only (latest release signal)
	if !w["tag_created"] {
		t.Fatal("watcher missing tag_created")
	}
	for _, k := range []string{"protected_branch_updated", "branch_protection_changed", "pr_opened"} {
		if w[k] {
			t.Fatalf("watcher must not have %s", k)
		}
	}
	// developer: tag_created + interaction events; no *_opened/*_updated, no
	// protected-branch/tag_pushed baselines, no repo metadata/admin/branch events.
	if !d["tag_created"] {
		t.Fatal("developer must get tag_created")
	}
	for _, k := range []string{"pr_commented", "issue_commented"} {
		if w[k] {
			t.Fatalf("watcher must not have %s", k)
		}
		if !d[k] {
			t.Fatalf("developer missing %s", k)
		}
	}
	for _, k := range []string{"protected_branch_updated", "tag_pushed", "branch_protection_changed",
		"pr_opened", "pr_updated", "issue_opened", "issue_updated",
		"repo_renamed", "mirror_created", "upstream_pushed", "user_mentioned",
		"branch_created", "branch_pushed", "branch_deleted", "tag_deleted",
		"release_published", "label_created", "repo_deleted", "hook_rejected", "action_run_completed"} {
		if d[k] {
			t.Fatalf("developer must not have %s", k)
		}
	}
	// maintainer: only actionable inbound work from others.
	for _, k := range []string{"pr_opened", "issue_opened", "issue_updated"} {
		if !m[k] {
			t.Fatalf("maintainer missing %s", k)
		}
	}
	for _, k := range []string{"protected_branch_updated", "branch_protection_changed", "tag_created", "tag_deleted",
		"release_published", "release_deleted", "label_created", "label_updated", "label_deleted",
		"repo_created", "repo_deleted", "hook_rejected", "repo_renamed", "mirror_created", "upstream_pushed",
		"pr_commented", "pr_review_submitted", "pr_merged", "issue_commented",
		"branch_created", "branch_pushed", "branch_deleted", "action_run_completed", "action_run_queued"} {
		if m[k] {
			t.Fatalf("maintainer must not have %s", k)
		}
	}
	// subaccount authors/actors are enriched in events and user_mentioned fired for others' interactions
	if !IsMentionEvent("pr_commented") || IsMentionEvent("tag_pushed") {
		t.Fatal("IsMentionEvent wrong")
	}
	aud := ExtractAudience(map[string]any{"author": "bob", "actor": "alice", "number": 1})
	if !aud.Mention() || aud.Author != "bob" || aud.Actor != "alice" {
		t.Fatalf("audience = %+v", aud)
	}
	self := ExtractAudience(map[string]any{"author": "bob", "actor": "bob", "number": 1})
	if self.Mention() {
		t.Fatal("self interaction should not mention")
	}
}

// TestActionRunRouting: action runs route by object (PR / branch / protected).
func TestActionRunRouting(t *testing.T) {
	e := newTestEnv(t)
	e.st.Seed("acme", "demo", "main", "", "main")
	// Protection lookup is normally installed by NewEventDispatcher.
	_ = NewEventDispatcher(e.st, nil, 0, nil)
	prTargets := EventTargets("github.repo", "github.repo/acme/demo", "action_run_completed",
		map[string]any{"run_id": 1, "ref": "feat/x", "pr_number": 3})
	if len(prTargets) != 1 || prTargets[0].RT != "github.pr" || prTargets[0].RID != "github.pr/acme/demo/3" {
		t.Fatalf("PR action target = %+v", prTargets)
	}
	brTargets := EventTargets("github.repo", "github.repo/acme/demo", "action_run_completed",
		map[string]any{"run_id": 1, "ref": "feat/x"})
	if len(brTargets) != 1 || brTargets[0].RT != "github.branch" || brTargets[0].RID != "github.branch/acme/demo/feat/x" {
		t.Fatalf("branch action target = %+v", brTargets)
	}
	protTargets := EventTargets("github.repo", "github.repo/acme/demo", "action_run_completed",
		map[string]any{"run_id": 1, "ref": "main"})
	if len(protTargets) != 1 || protTargets[0].RID != "github.repo/acme/demo" || len(protTargets[0].Roles) != 1 || protTargets[0].Roles[0] != "maintainer" {
		t.Fatalf("protected branch action target = %+v", protTargets)
	}
}
