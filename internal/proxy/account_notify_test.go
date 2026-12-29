package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/easydev-org/easy-agent-core/arp"
	"github.com/easydev-org/easy-agent-github-res/resources/github/githubres"
)

// TestAccountScopedEventDelivery verifies the account-model event pipeline:
// the dispatcher publishes each event to the accounts holding the target
// resource with a role in the event's role filter (repo-level events) or to
// every account holding the object resource (branch/PR/issue events), and the
// SDK's NotifyEvent fills account_ids for core to map account_id → agent_id.
func TestAccountScopedEventDelivery(t *testing.T) {
	e := newTestEnv(t)
	alice := e.subaccount("acme", "alice", "maintainer")
	bob := e.subaccount("acme", "bob", "developer")
	carol := e.subaccount("acme", "carol", "watcher")
	e.api(alice, "POST", "/orgs/acme/repos", map[string]any{"name": "demo", "default_branch": "main"})

	accts := NewARPAccountStore(e.st)
	// three accounts on the repo with different roles, plus one with no repo
	accts.PutAccount("acc-m")
	_ = accts.PutResource("acc-m", arp.ResourceBinding{ResourceType: "github.repo", ResourceID: "github.repo/acme/demo", Role: "maintainer"})
	accts.PutAccount("acc-d")
	_ = accts.PutResource("acc-d", arp.ResourceBinding{ResourceType: "github.repo", ResourceID: "github.repo/acme/demo", Role: "developer"})
	accts.PutAccount("acc-w")
	_ = accts.PutResource("acc-w", arp.ResourceBinding{ResourceType: "github.repo", ResourceID: "github.repo/acme/demo", Role: "watcher"})
	accts.PutAccount("acc-none")

	svc := githubres.New(githubres.Options{Backend: NewBackend(e.st), PollEvery: 20 * time.Millisecond})
	var mu = make(chan string, 100)
	srv := arp.NewLocalServer(svc.ARP(), arp.Options{AccountStore: accts}, func(kind string, env arp.Envelope, payload any) {
		if kind != "event" {
			return
		}
		ep, ok := payload.(arp.EventPayload)
		if !ok {
			return
		}
		mu <- ep.EventType + "|" + ep.ResourceID + "|" + joinIDs(ep.AccountIDs)
	})

	// dispatcher with role-filtered account targeting (same logic as main.go)
	disp := NewEventDispatcher(e.st, func(c context.Context, rt, rid, evType string, payload any, roles []string) error {
		targets := accts.AccountsForResourceWithRoles(rt, rid, roles)
		if len(targets) == 0 {
			return nil
		}
		return srv.NotifyEvent(c, rt, rid, evType, payload, targets...)
	}, 20*time.Millisecond, nil)
	disp.Start(context.Background())
	defer disp.Stop()

	// bob (developer) creates a branch + PR via REST
	e.api(bob, "POST", "/repos/acme/demo/git/refs", map[string]any{"ref": "refs/heads/feat", "sha": ""})
	// fall back to Store branch creation if REST ref API differs
	if e.st.BranchOwner("acme", "demo", "feat") == "" {
		_ = e.st.CreateBranch("acme", "demo", "feat", "")
		e.st.SetBranchOwner("acme", "demo", "feat", "bob")
	}
	_, _ = e.st.PushCommitsAs("acme", "demo", "feat", "f", []FileChange{{Path: "a", Content: "1"}}, "bob")
	// give the PR object resource to bob's account (core does this automatically
	// when open_pr returns pr_resource_id; simulate that)
	code, out := e.api(bob, "POST", "/repos/acme/demo/pulls", map[string]any{"title": "p", "head": "feat", "base": "main"})
	if code != 201 {
		t.Fatalf("pr create: %d %v", code, out)
	}
	accts.PutAccount("acc-bob")
	_ = accts.PutResource("acc-bob", arp.ResourceBinding{ResourceType: "github.pr", ResourceID: "github.pr/acme/demo/1", Role: "developer"})
	// maintainer merges (alice)
	if code, _ := e.api(alice, "PUT", "/repos/acme/demo/pulls/1/merge", map[string]any{}); code != 200 {
		t.Fatalf("merge: %d", code)
	}
	time.Sleep(300 * time.Millisecond)

	got := map[string][]string{}
	for {
		select {
		case s := <-mu:
			var evType, rid, ids string
			split3(s, &evType, &rid, &ids)
			got[evType+"@"+rid] = append(got[evType+"@"+rid], ids)
		default:
			goto done
		}
	}
done:
	// pr_opened goes to repo resource filtered to maintainer accounts only (acc-m)
	if ids := got["pr_opened@github.repo/acme/demo"]; len(ids) != 1 || ids[0] != "acc-m" {
		t.Errorf("pr_opened repo targets = %v (all=%v)", ids, got)
	}
	// pr_opened also on the PR object resource to accounts holding it (acc-bob)
	if ids := got["pr_opened@github.pr/acme/demo/1"]; len(ids) != 1 || ids[0] != "acc-bob" {
		t.Errorf("pr_opened object targets = %v", ids)
	}
	// pr_merged (self-caused by maintainer) is object-scoped only (acc-bob),
	// no repo-wide fan-out to maintainer/developer/watcher accounts
	if ids := got["pr_merged@github.repo/acme/demo"]; len(ids) != 0 {
		t.Errorf("pr_merged must not go to repo resource: %v", ids)
	}
	if ids := got["pr_merged@github.pr/acme/demo/1"]; len(ids) != 1 || ids[0] != "acc-bob" {
		t.Errorf("pr_merged object targets = %v", ids)
	}
	// branch events go to the branch resource only (no accounts hold it here)
	for k, v := range got {
		if len(v) == 0 {
			t.Errorf("event %s delivered with empty account_ids", k)
		}
	}
	// tag/release: a git push of refs/tags/v1.0.0 (post-receive hook) emits
	// tag_created -> it must go to the watcher+developer role filter
	hb, _ := json.Marshal(map[string]any{
		"owner": "acme", "name": "demo", "ref": "refs/tags/v1.0.0", "old": "0000000000000000000000000000000000000000",
		"new": "1111111111111111111111111111111111111111", "login": "alice", "role": "maintainer"})
	hreq, _ := http.NewRequest("POST", e.http.URL+"/admin/hook/post-receive", bytes.NewReader(hb))
	hreq.Header.Set("X-Admin-Token", e.admin)
	resp, err := http.DefaultClient.Do(hreq)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("post-receive hook: %v %v", err, resp)
	}
	resp.Body.Close()
	time.Sleep(300 * time.Millisecond)
	got2 := map[string][]string{}
	for {
		select {
		case s := <-mu:
			var evType, rid, ids string
			split3(s, &evType, &rid, &ids)
			got2[evType+"@"+rid] = append(got2[evType+"@"+rid], ids)
		default:
			goto done2
		}
	}
done2:
	ids := got2["tag_created@github.repo/acme/demo"]
	if len(ids) != 1 {
		t.Fatalf("tag_created deliveries = %v", ids)
	}
	set := map[string]bool{}
	for _, id := range splitComma(ids[0]) {
		set[id] = true
	}
	if !set["acc-d"] || !set["acc-w"] || set["acc-m"] || set["acc-none"] {
		t.Fatalf("tag_created accounts = %v (want developer+watcher, not maintainer/none)", set)
	}
	_ = carol
}

func joinIDs(ids []string) string {
	out := ""
	for i, id := range ids {
		if i > 0 {
			out += ","
		}
		out += id
	}
	return out
}

func splitComma(s string) []string {
	var out []string
	cur := ""
	for i := 0; i < len(s); i++ {
		if s[i] == ',' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(s[i])
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func split3(s string, a, b, c *string) {
	parts := [3]string{}
	idx := 0
	cur := ""
	for i := 0; i < len(s); i++ {
		if s[i] == '|' && idx < 2 {
			parts[idx] = cur
			idx++
			cur = ""
			continue
		}
		cur += string(s[i])
	}
	parts[idx] = cur
	*a, *b, *c = parts[0], parts[1], parts[2]
}

var _ = json.Marshal
