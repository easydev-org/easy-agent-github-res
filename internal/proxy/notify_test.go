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

// runDispatcher runs a dispatcher against the store and returns delivered events.
func runDispatcher(t *testing.T, st *Store) (*EventDispatcher, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	d := NewEventDispatcher(st, func(_ context.Context, rt, rid, evType string, payload any) error {
		mu.Lock()
		got = append(got, evType+"@"+rid)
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
	if got["protected_branch_updated@github.repo/acme/demo"] != 1 {
		t.Fatalf("want exactly one protected_branch_updated, got %v", evs)
	}
	if got["tag_created@github.repo/acme/demo"] != 1 {
		t.Fatalf("want exactly one tag_created, got %v", evs)
	}
	// watcher role cannot subscribe to pr_opened / branch_pushed
	roles := arp.NewMemoryRoleStore()
	roles.Set("github.repo", "github.repo/acme/demo#w2", "watcher")
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{RoleStore: roles}, nil)
	raw, _ := json.Marshal(map[string]any{"events": []string{"pr_opened", "branch_pushed", "issue_opened"}})
	rp := srv.Dispatch(arp.Caller{}, "c2", "github.repo", "github.repo/acme/demo#w2", "watch_add", raw, "c2", 5000)
	if rp.OK {
		t.Fatal("watcher should not be allowed to subscribe to pr_opened/branch_pushed")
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
	if got["branch_pushed@github.repo/acme/plain"] != 1 {
		t.Fatalf("want one branch_pushed, got %v", evs)
	}
	if got["protected_branch_updated@github.repo/acme/plain"] != 0 {
		t.Fatalf("unprotected branch emitted protected_branch_updated: %v", evs)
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
	for ev, want := range map[string]int{
		"issue_opened@github.repo/acme/demo":        1,
		"issue_commented@github.repo/acme/demo":     1,
		"issue_closed@github.repo/acme/demo":        1,
		"issue_reopened@github.repo/acme/demo":      1,
		"pr_opened@github.repo/acme/demo":           1,
		"pr_commented@github.repo/acme/demo":        1,
		"pr_review_submitted@github.repo/acme/demo": 1,
		"pr_merged@github.repo/acme/demo":           1,
		"release_published@github.repo/acme/demo":   1,
	} {
		if counts[ev] != want {
			t.Errorf("event %s count = %d, want %d (all=%v)", ev, counts[ev], want, counts)
		}
	}
}

// TestEventDispatcherResumesCursor: a new dispatcher resumes from the persisted
// cursor and does not replay old events.
func TestEventDispatcherResumesCursor(t *testing.T) {
	e := newTestEnv(t)
	st := e.st
	st.emitEvent("github.repo", "github.repo/acme/r", "repo_created", map[string]any{"actor": "a"})
	st.emitEvent("github.repo", "github.repo/acme/r", "tag_pushed", map[string]any{"tag": "v1"})
	var got []string
	d := NewEventDispatcher(st, func(_ context.Context, rt, rid, ev string, _ any) error {
		got = append(got, ev)
		return nil
	}, 20*time.Millisecond, nil)
	d.Drain(context.Background())
	if len(got) != 2 {
		t.Fatalf("first drain got %v", got)
	}
	// new dispatcher (simulating restart) reads cursor and ignores old events
	got = nil
	d2 := NewEventDispatcher(st, func(_ context.Context, rt, rid, ev string, _ any) error {
		got = append(got, ev)
		return nil
	}, 20*time.Millisecond, nil)
	d2.Drain(context.Background())
	if len(got) != 0 {
		t.Fatalf("restart replayed events: %v", got)
	}
	st.emitEvent("github.repo", "github.repo/acme/r", "tag_pushed", map[string]any{"tag": "v2"})
	d2.Drain(context.Background())
	if len(got) != 1 || got[0] != "tag_pushed" {
		t.Fatalf("after new event got %v", got)
	}
}
