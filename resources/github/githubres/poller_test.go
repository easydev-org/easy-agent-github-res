package githubres

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestPollerEmitsProtectedBranchAndTagEvents(t *testing.T) {
	fake := NewFake()
	fake.Seed("acme", "demo", "main", "main", "release/*")
	svc := New(Options{Backend: fake, PollEvery: 20 * time.Millisecond})
	var mu sync.Mutex
	var got []string
	svc.SetNotifier(func(_ context.Context, rt, rid, evType string, payload any) error {
		mu.Lock()
		got = append(got, evType+"@"+rid)
		mu.Unlock()
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.PollerStart(ctx)
	time.Sleep(60 * time.Millisecond) // baseline tick (immediate)
	// mutate: push to protected branch, add tag, add protected protection change
	if _, err := fake.PushCommits("acme", "demo", "main", "x", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := fake.CreateTag("acme", "demo", "v9", "main", ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	svc.PollerStop()
	mu.Lock()
	defer mu.Unlock()
	want := map[string]bool{}
	for _, g := range got {
		want[g] = true
	}
	if !want["protected_branch_updated@github.repo/acme/demo"] {
		t.Fatalf("missing protected_branch_updated, got %v", got)
	}
	if !want["tag_created@github.repo/acme/demo"] {
		t.Fatalf("missing tag_created, got %v", got)
	}
}
