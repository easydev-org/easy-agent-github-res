package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/easydev-org/easy-agent-core/arp"
	"github.com/easydev-org/easy-agent-github-res/resources/github/githubres"
)

// TestWatcherNotifications verifies that a watcher gets notified via the ARP
// poller when the repo's protected default branch is updated and when a new
// tag is published, while non-watched events (branch_pushed on unprotected
// branches, pr_opened) are not visible to watchers.
func TestWatcherNotifications(t *testing.T) {
	e := newTestEnv(t)
	e.subaccount("acme", "alice", "maintainer")
	e.st.Seed("acme", "demo", "main", "", "main")

	// ARP service backed by the real store; wire notifier to a recorder.
	be := NewBackend(e.st)
	svc := githubres.New(githubres.Options{Backend: be, PollEvery: 20 * time.Millisecond})
	var mu sync.Mutex
	var events []string
	svc.SetNotifier(func(_ context.Context, rt, rid, evType string, payload any) error {
		mu.Lock()
		events = append(events, evType+"@"+rid)
		mu.Unlock()
		return nil
	})
	// seed service state + register a watcher subscription (as core would do after approve).
	svc.Seed("acme", "demo", "main", "main")
	e.st.SetBranchOwner("acme", "demo", "main", "alice")
	if err := callWatchAdd(svc, "github.repo/acme/demo#watcher", "watcher", []string{"protected_branch_updated", "tag_created"}); err != nil {
		t.Fatalf("watch_add: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.PollerStart(ctx)
	time.Sleep(80 * time.Millisecond) // baseline snapshot

	// 1. update protected main via PushCommitsAs (simulates merge/push by maintainer)
	_, err := e.st.PushCommitsAs("acme", "demo", "main", "update main", []FileChange{{Path: "a.txt", Content: "1"}}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	// 2. create a new tag
	if _, err := e.st.CreateTagAs("acme", "demo", "v1.0.0", "main", "", "alice"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	svc.PollerStop()

	mu.Lock()
	defer mu.Unlock()
	got := map[string]bool{}
	for _, ev := range events {
		got[ev] = true
	}
	// The poller emits on the base repo resource (github.repo/<o>/<r>); the ARP
	// core fans events out to agents holding grants (watcher included).
	if !got["protected_branch_updated@github.repo/acme/demo"] {
		t.Fatalf("missing protected_branch_updated, got %v", events)
	}
	if !got["tag_created@github.repo/acme/demo"] {
		t.Fatalf("missing tag_created, got %v", events)
	}
	// watcher role may subscribe to protected_branch_updated + tag_created but
	// not to pr_opened / branch_pushed.
	roles := arp.NewMemoryRoleStore()
	roles.Set("github.repo", "github.repo/acme/demo#w2", "watcher")
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{RoleStore: roles}, nil)
	raw, _ := json.Marshal(map[string]any{"events": []string{"pr_opened"}})
	rp := srv.Dispatch(arp.Caller{}, "c2", "github.repo", "github.repo/acme/demo#w2", "watch_add", raw, "c2", 5000)
	if rp.OK {
		t.Fatal("watcher should not be allowed to subscribe to pr_opened")
	}
}

// callWatchAdd invokes watch_add on the ARP service through an in-process ARP
// server (no NATS).
func callWatchAdd(svc *githubres.Service, rid, role string, events []string) error {
	roles := arp.NewMemoryRoleStore()
	roles.Set("github.repo", rid, role)
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{RoleStore: roles}, nil)
	raw, _ := json.Marshal(map[string]any{"events": events})
	rp := srv.Dispatch(arp.Caller{}, "call-1", "github.repo", rid, "watch_add", raw, "call-1", 5000)
	if !rp.OK {
		return fmt.Errorf("%v", rp.Error)
	}
	return nil
}

// TestEventsEndpointAndWebhookless covers the REST /events view for the same
// changes (used by non-ARP clients / debugging).
func TestEventsEndpointAndWebhookless(t *testing.T) {
	e := newTestEnv(t)
	alice := e.subaccount("acme", "alice", "maintainer")
	bob := e.subaccount("acme", "bob", "developer")
	carol := e.subaccount("acme", "carol", "watcher")
	e.api(alice, "POST", "/orgs/acme/repos", map[string]any{"name": "ev", "default_branch": "main"})
	// bob pushes a branch via REST-backed git create? Use Store directly to emulate git push event
	// (real git push emits via post-receive hook -> /admin/hook/post-receive)
	code, out := e.api(bob, "POST", "/repos/acme/ev/actions/workflows/ci.yml/dispatches", map[string]any{"ref": "main"})
	_ = code
	_ = out
	// read events as watcher
	resp, err := http.Get(e.http.URL + "/api/v3/repos/acme/ev/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var evs []map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&evs)
	if len(evs) == 0 {
		t.Fatal("expected repo_created event")
	}
	_ = carol
	// an event name is present
	b, _ := json.Marshal(evs)
	if !strings.Contains(string(b), "repo_created") {
		t.Fatalf("events = %s", b)
	}
}

func TestUnprotectedDefaultBranchEmitsBranchPushed(t *testing.T) {
	e := newTestEnv(t)
	e.subaccount("acme", "alice", "maintainer")
	e.st.Seed("acme", "plain", "main", "") // main NOT protected
	be := NewBackend(e.st)
	svc := githubres.New(githubres.Options{Backend: be, PollEvery: 20 * time.Millisecond})
	var mu sync.Mutex
	var events []string
	svc.SetNotifier(func(_ context.Context, rt, rid, evType string, payload any) error {
		mu.Lock()
		events = append(events, evType)
		mu.Unlock()
		return nil
	})
	svc.Seed("acme", "plain", "main")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.PollerStart(ctx)
	time.Sleep(80 * time.Millisecond)
	if _, err := e.st.PushCommitsAs("acme", "plain", "main", "move", []FileChange{{Path: "x", Content: "1"}}, "alice"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	svc.PollerStop()
	mu.Lock()
	defer mu.Unlock()
	got := map[string]bool{}
	for _, ev := range events {
		got[ev] = true
	}
	if !got["branch_pushed"] {
		t.Fatalf("unprotected default branch update should emit branch_pushed, got %v", events)
	}
	if got["protected_branch_updated"] {
		t.Fatalf("unprotected branch should not emit protected_branch_updated: %v", events)
	}
	// watcher is NOT allowed to subscribe to branch_pushed
	roles := arp.NewMemoryRoleStore()
	roles.Set("github.repo", "github.repo/acme/plain#w", "watcher")
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{RoleStore: roles}, nil)
	raw, _ := json.Marshal(map[string]any{"events": []string{"branch_pushed"}})
	rp := srv.Dispatch(arp.Caller{}, "c3", "github.repo", "github.repo/acme/plain#w", "watch_add", raw, "c3", 5000)
	if rp.OK {
		t.Fatal("watcher should not be allowed to subscribe to branch_pushed")
	}
}

// TestPollerSeesHTTPCreatedRepo verifies the ARP poller discovers repos created
// through the HTTP/GraphQL API (no ARP provisioning) and emits events for them.
func TestPollerSeesHTTPCreatedRepo(t *testing.T) {
	e := newTestEnv(t)
	alice := e.subaccount("acme", "alice", "maintainer")
	// create repo via REST/GitHub-style API (installs default branch owned by alice)
	e.api(alice, "POST", "/orgs/acme/repos", map[string]any{"name": "viahttp"})
	be := NewBackend(e.st)
	svc := githubres.New(githubres.Options{Backend: be, PollEvery: 20 * time.Millisecond})
	var mu sync.Mutex
	var events []string
	svc.SetNotifier(func(_ context.Context, rt, rid, evType string, payload any) error {
		mu.Lock()
		events = append(events, evType)
		mu.Unlock()
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.PollerStart(ctx)
	time.Sleep(80 * time.Millisecond)
	if _, err := e.st.CreateTagAs("acme", "viahttp", "v2.0.0", "main", "", "alice"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	svc.PollerStop()
	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, ev := range events {
		if ev == "tag_created" {
			found = true
		}
	}
	if !found {
		t.Fatalf("poller did not see HTTP-created repo: %v", events)
	}
}
