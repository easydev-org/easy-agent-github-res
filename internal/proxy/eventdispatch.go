package proxy

// Unified ARP event dispatch.
//
// Every state change in the proxy is recorded once in the `events` table
// (via Store.emitEvent). A single dispatcher tails that table by seq and
// publishes each new row to ARP via NotifyEvent. This replaces the earlier
// "double track" where ARP methods notified immediately AND the poller diffed
// snapshots (causing duplicates and inconsistent payloads).
//
// External changes that don't go through an application write path (direct
// git pushes not covered by the post-receive hook, tag changes, protection
// changes) are still discovered by the poller — but the poller now records
// them into the same `events` table instead of calling NotifyEvent directly.
//
// The dispatcher can be woken immediately after an event is emitted in the
// same process (low latency) and also polls on a short interval so events
// written by another process are delivered.

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NotifyFunc publishes one ARP event. resourceType/resourceID are the
// normalized ARP resource ids; payload is the event payload map. roles, when
// non-empty, restricts delivery to accounts holding that resource with one of
// those roles (per-role event sets under the account model); empty means every
// account holding the resource.
type NotifyFunc func(ctx context.Context, resourceType, resourceID, eventType string, payload any, roles []string) error

// EventDispatcher tails the events table and publishes to ARP.
type EventDispatcher struct {
	st      *Store
	notify  NotifyFunc
	every   time.Duration
	log     *slog.Logger
	cursor  int64
	mu      sync.Mutex
	wake    chan struct{}
	cancel  context.CancelFunc
	stopped chan struct{}
}

// NewEventDispatcher creates a dispatcher. notify may be nil (dispatcher still
// advances its cursor; handy for tests / no-NATS mode).
func NewEventDispatcher(st *Store, notify NotifyFunc, every time.Duration, log *slog.Logger) *EventDispatcher {
	if every <= 0 {
		every = 500 * time.Millisecond
	}
	if log == nil {
		log = slog.Default()
	}
	d := &EventDispatcher{st: st, notify: notify, every: every, log: log, wake: make(chan struct{}, 1)}
	if st != nil {
		isProtectedRef = func(owner, name, ref string) bool {
			ps, err := st.Protected(owner, name)
			if err != nil {
				return false
			}
			for _, p := range ps {
				if p.Branch == ref || (strings.HasSuffix(p.Branch, "*") && strings.HasPrefix(ref, strings.TrimSuffix(p.Branch, "*"))) {
					return true
				}
			}
			// tags are release refs for routing purposes
			if _, err := st.DB.Exec(`SELECT 1`); err == nil {
				var isTag int
				_ = st.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE event_type='tag_created' AND payload_json LIKE ?`, `%"tag":"`+ref+`"%`).Scan(&isTag)
				if isTag > 0 {
					return true
				}
			}
			return false
		}
	}
	// Resume from the persisted cursor so a restart does not replay old events.
	var cur string
	_ = st.DB.QueryRow(`SELECT cursor FROM sync_cursors WHERE key='arp-events'`).Scan(&cur)
	if cur != "" {
		if v, err := strconv.ParseInt(cur, 10, 64); err == nil && v >= 0 {
			d.cursor = v
		}
	}
	return d
}

// Cursor returns the last delivered seq (for tests).
func (d *EventDispatcher) Cursor() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cursor
}

// Wake asks the dispatcher to drain immediately.
func (d *EventDispatcher) Wake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Start runs the dispatch loop until ctx is cancelled.
func (d *EventDispatcher) Start(ctx context.Context) {
	c, cancel := context.WithCancel(ctx)
	d.cancel = cancel
	d.stopped = make(chan struct{})
	go func() {
		defer close(d.stopped)
		d.Drain(context.Background())
		t := time.NewTicker(d.every)
		defer t.Stop()
		for {
			select {
			case <-c.Done():
				return
			case <-t.C:
				d.Drain(context.Background())
			case <-d.wake:
				d.Drain(context.Background())
			}
		}
	}()
}

// Stop stops the loop and waits for it to finish.
func (d *EventDispatcher) Stop() {
	if d.cancel != nil {
		d.cancel()
	}
	if d.stopped != nil {
		<-d.stopped
	}
}

// Drain delivers all events with seq > cursor, in order, advancing and
// persisting the cursor after each event (at-least-once; DedupKey lets the
// core deduplicate on retry).
func (d *EventDispatcher) Drain(ctx context.Context) {
	for {
		evs, maxSeq, err := d.st.Events(d.cursor, "", 200)
		if err != nil {
			return
		}
		if len(evs) == 0 {
			return
		}
		for _, ev := range evs {
			seq := int64(ev["seq"].(int64))
			rt, _ := ev["resource_type"].(string)
			rid, _ := ev["resource_id"].(string)
			evType, _ := ev["event_type"].(string)
			payload := ev["payload"]
			if d.notify != nil {
				targets := EventTargets(rt, rid, evType, payload)
				failed := false
				for _, t := range targets {
					if err := d.notify(ctx, t.RT, t.RID, evType, payload, t.Roles); err != nil {
						d.log.Warn("arp event dispatch failed", "seq", seq, "type", evType, "target", t.RID, "err", err)
						failed = true
						break
					}
				}
				// Directed "someone interacted with my PR/issue" event: published
				// only on the PR/issue resource so core delivers it to the grant
				// holder (the author). No agent ids are involved here.
				if !failed && IsMentionEvent(evType) {
					aud := ExtractAudience(payload)
					if aud.Mention() {
						if child, ok := objectResourceID(repoResourceOf(rt, rid), evType, payload); ok {
							mp := map[string]any{"mentioned": aud.Author, "actor": aud.Actor, "number": aud.Number,
								"source_event_type": evType}
							if pm, ok := payload.(map[string]any); ok {
								for _, k := range []string{"repo", "owner", "rname", "body", "title", "state", "review_state"} {
									if v, ok := pm[k]; ok {
										mp[k] = v
									}
								}
							}
							if err := d.notify(ctx, child.RT, child.RID, "user_mentioned", mp, nil); err != nil {
								d.log.Warn("arp mention dispatch failed", "seq", seq, "target", child.RID, "err", err)
								failed = true
							}
						}
					}
				}
				if failed {
					return
				}
			}
			d.mu.Lock()
			d.cursor = seq
			d.mu.Unlock()
			_, _ = d.st.DB.Exec(`INSERT INTO sync_cursors(key,cursor,last_synced_at) VALUES('arp-events',?,?)
				ON CONFLICT(key) DO UPDATE SET cursor=excluded.cursor, last_synced_at=excluded.last_synced_at`,
				strconv.FormatInt(seq, 10), nowRFC())
		}
		if maxSeq <= d.cursor {
			return
		}
	}
}

// ---- ARP resource id + event normalization ----

// Role-bound notification model (account model).
//
// Events are routed to ARP resources; core binds each (agent, service) to one
// account and the provider's AccountStore knows which accounts hold a
// resource and with which role. There are no per-agent subscriptions
// (watch_add/remove were removed).
//
// Repo-level events go to the repo resource github.repo/<owner>/<repo> with a
// role filter (the event's role set): only accounts holding the repo with one
// of those roles receive it. The three role sets are independent: maintainer's
// superset is in *permissions*, not in notification events.
//
// Object-resource events (no role filter — every account holding the object
// resource receives them):
//   - github.branch/<o>/<r>/<branch>: branch_created/pushed/deleted, action runs
//     on non-protected branches (held by the branch creator's account)
//   - github.pr/<o>/<r>/<n>: PR events and action runs for that PR
//   - github.issue/<o>/<r>/<n>: issue events
//   - user_mentioned: only on the PR/issue object resource, for the author
//   - action runs on protected branches/tags: repo resource with role maintainer

// RoleEventSet returns the fixed events delivered to a role resource.
func RoleEventSet(role string) map[string]bool {
	switch role {
	case "watcher":
		// Read-only observer: only cares about the latest release (tags).
		return map[string]bool{
			"tag_created": true,
		}
	case "developer":
		// Collaborator: releases (tag_created) plus interactions on existing
		// work objects (comments/reviews/state changes). New PR/issue creation
		// and metadata edits are not broadcast repo-wide; the author gets
		// user_mentioned on the object resource when someone interacts.
		return map[string]bool{
			"tag_created":  true,
			"pr_commented": true, "pr_review_submitted": true,
			"pr_merged": true, "pr_closed": true, "pr_reopened": true, "pr_checks_updated": true,
			"issue_commented": true,
			"issue_closed":    true, "issue_reopened": true, "issue_deleted": true,
		}
	case "maintainer":
		// Maintainer only needs actionable inbound work from others: a new PR
		// to review/merge, and new/updated issues to triage. Everything the
		// maintainer does itself (merge, tag, release, label, repo edit,
		// protection changes) is self-caused and is NOT echoed back as a
		// notification; it stays in the events audit log instead.
		return map[string]bool{
			"pr_opened":     true,
			"issue_opened":  true,
			"issue_updated": true,
		}
	}
	return map[string]bool{}
}

// RoleResourceID returns the legacy role-suffixed id. Kept only for parsing
// tolerance; event routing uses the plain repo resource with a role filter.
func RoleResourceID(repoResourceID, role string) string {
	return repoResourceID + "#" + role
}

// RolesForEvent returns every role that should receive the event.
func RolesForEvent(evType string) []string {
	var out []string
	for _, r := range []string{"watcher", "developer", "maintainer"} {
		if RoleEventSet(r)[evType] {
			out = append(out, r)
		}
	}
	return out
}

// EventTarget is one ARP resource an event is published to. Roles, when
// non-empty, restricts delivery to accounts holding the resource with one of
// those roles.
type EventTarget struct {
	RT    string
	RID   string
	Roles []string
}

// EventTargets returns all ARP resources an event should be published to.
//
// Routing model (no agents involved, only resources/accounts):
//   - repo-level events go to the repo resource github.repo/<o>/<r> with the
//     event's role set as filter; only accounts holding the repo with one of
//     those roles receive the event;
//   - the object's own resource — github.pr/<o>/<r>/<n> or
//     github.issue/<o>/<r>/<n> — receives the object's events; every account
//     holding that object resource receives them (no role filter);
//   - branch lifecycle events go to the branch resource (held by the creator).
//
// Events on child resources (stored with rt=github.repo in the events table)
// are still resolved to the child resource id from owner/name/number.
func EventTargets(rt, rid, evType string, payload any) []EventTarget {
	repoRID := repoResourceOf(rt, rid)
	if repoRID == "" {
		return nil
	}
	var out []EventTarget
	// External mirrors: read-only; only maintainer accounts see mirror events.
	if m, ok := payload.(map[string]any); ok {
		if ro, _ := m["read_only"].(bool); ro {
			if RoleEventSet("maintainer")[evType] {
				return []EventTarget{{"github.repo", repoRID, []string{"maintainer"}}}
			}
			return nil
		}
	}
	// Branch lifecycle events belong to the branch resource itself (held by
	// the branch creator's account), never fanned out to repo role filters.
	if strings.HasPrefix(evType, "branch_") {
		if child, ok := branchResourceID(repoRID, rid, payload); ok {
			return []EventTarget{child}
		}
		return nil
	}
	// Action runs are object-scoped: a PR run goes to the PR resource, a
	// non-protected branch run to that branch resource, and only protected
	// branch / tag runs go to the repo resource with the maintainer role.
	if strings.HasPrefix(evType, "action_run_") {
		return actionRunTargets(repoRID, payload)
	}
	// PR/issue interaction events are scoped to the object: no repo-wide
	// developer broadcast. The author receives them via the object resource
	// (held by the author's account); maintainer accounts still get the
	// repo-level view for review/merge.
	objectScoped := isObjectScopedEvent(evType)
	var roles []string
	for _, r := range RolesForEvent(evType) {
		if objectScoped && r == "developer" {
			continue
		}
		roles = append(roles, r)
	}
	if len(roles) > 0 {
		out = append(out, EventTarget{"github.repo", repoRID, roles})
	}
	// Object-scoped resource (PR / issue): events carry its number.
	if child, ok := objectResourceID(repoRID, evType, payload); ok {
		out = append(out, child)
	}
	return out
}

// objectResourceID maps a repo event to the per-object resource (PR or issue)
// it belongs to.
func objectResourceID(repoRID, evType string, payload any) (EventTarget, bool) {
	rest := strings.TrimPrefix(repoRID, "github.repo/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		return EventTarget{}, false
	}
	owner, name := parts[0], parts[1]
	m, _ := payload.(map[string]any)
	num := 0
	if m != nil {
		switch v := m["number"].(type) {
		case float64:
			num = int(v)
		case int:
			num = v
		case int64:
			num = int(v)
		}
	}
	if num <= 0 {
		return EventTarget{}, false
	}
	switch {
	case strings.HasPrefix(evType, "pr_"):
		return EventTarget{"github.pr", "github.pr/" + owner + "/" + name + "/" + strconv.Itoa(num), nil}, true
	case strings.HasPrefix(evType, "issue_"):
		return EventTarget{"github.issue", "github.issue/" + owner + "/" + name + "/" + strconv.Itoa(num), nil}, true
	}
	return EventTarget{}, false
}

// isObjectScopedEvent reports whether an event belongs to a single PR/issue
// and is delivered through that object resource rather than a repo-wide
// developer broadcast.
func isObjectScopedEvent(evType string) bool {
	switch evType {
	case "pr_commented", "pr_review_submitted", "pr_merged", "pr_closed", "pr_reopened", "pr_checks_updated",
		"issue_commented", "issue_closed", "issue_reopened", "issue_deleted":
		return true
	}
	return false
}

// actionRunTargets routes an action_run_* event by ref/PR/protection.
func actionRunTargets(repoRID string, payload any) []EventTarget {
	rest := strings.TrimPrefix(repoRID, "github.repo/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		return nil
	}
	owner, name := parts[0], parts[1]
	m, _ := payload.(map[string]any)
	if m == nil {
		return []EventTarget{{"github.repo", repoRID, []string{"maintainer"}}}
	}
	if n := payloadInt(m["pr_number"]); n > 0 {
		return []EventTarget{{"github.pr", "github.pr/" + owner + "/" + name + "/" + strconv.Itoa(n), nil}}
	}
	ref, _ := m["ref"].(string)
	ref = strings.TrimPrefix(ref, "refs/heads/")
	ref = strings.TrimPrefix(ref, "refs/tags/")
	if ref == "" {
		return []EventTarget{{"github.repo", repoRID, []string{"maintainer"}}}
	}
	if isProtectedRef(owner, name, ref) {
		return []EventTarget{{"github.repo", repoRID, []string{"maintainer"}}}
	}
	return []EventTarget{{"github.branch", "github.branch/" + owner + "/" + name + "/" + ref, nil}}
}

// isProtectedRef reports whether ref is a protected branch or tag for the repo.
// It is set by the dispatcher (backed by Store.Protected) so eventdispatch.go
// stays free of store internals.
var isProtectedRef = func(owner, name, ref string) bool { return false }

func payloadInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	}
	return 0
}

// branchResourceID maps a branch_* event to github.branch/<o>/<r>/<branch>.
func branchResourceID(repoRID, rid string, payload any) (EventTarget, bool) {
	rest := strings.TrimPrefix(repoRID, "github.repo/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		return EventTarget{}, false
	}
	owner, name := parts[0], parts[1]
	branch := ""
	if strings.HasPrefix(rid, "github.branch/") {
		// rid already carries the branch: github.branch/<o>/<r>/<branch>
		restB := strings.TrimPrefix(rid, "github.branch/"+owner+"/"+name+"/")
		if restB != rid && restB != "" {
			branch = restB
		}
	}
	if branch == "" {
		if m, ok := payload.(map[string]any); ok {
			if v, ok := m["branch"].(string); ok {
				branch = v
			}
		}
	}
	if branch == "" {
		return EventTarget{}, false
	}
	return EventTarget{"github.branch", "github.branch/" + owner + "/" + name + "/" + branch, nil}, true
}

func repoResourceOf(rt, rid string) string {
	switch rt {
	case "github.repo":
		base := rid
		if i := strings.Index(base, "#"); i >= 0 {
			base = base[:i]
		}
		return base
	case "github.pr", "github.issue", "github.branch":
		rest := strings.TrimPrefix(rid, rt+"/")
		parts := strings.Split(rest, "/")
		if len(parts) >= 2 {
			return "github.repo/" + parts[0] + "/" + parts[1]
		}
	}
	return ""
}

// EventAudience describes who an event is about (local subaccount logins).
type EventAudience struct {
	Author    string `json:"author,omitempty"`
	Actor     string `json:"actor,omitempty"`
	Mentioned string `json:"mentioned,omitempty"`
	Number    int    `json:"number,omitempty"`
}

// ExtractAudience reads author/actor/mentioned from an event payload.
func ExtractAudience(payload any) EventAudience {
	m, ok := payload.(map[string]any)
	if !ok {
		return EventAudience{}
	}
	var a EventAudience
	if v, ok := m["author"].(string); ok {
		a.Author = v
	}
	if v, ok := m["actor"].(string); ok {
		a.Actor = v
	}
	if v, ok := m["mentioned"].(string); ok {
		a.Mentioned = v
	}
	switch v := m["number"].(type) {
	case float64:
		a.Number = int(v)
	case int:
		a.Number = v
	case int64:
		a.Number = int(v)
	}
	return a
}

// Mention is true when another subaccount interacts with something authored by
// someone else.
func (a EventAudience) Mention() bool {
	if a.Mentioned != "" && a.Mentioned != a.Actor {
		return true
	}
	return a.Author != "" && a.Actor != "" && a.Author != a.Actor
}

// IsMentionEvent lists interaction events that notify the PR/issue author when
// someone else acts on it.
func IsMentionEvent(evType string) bool {
	switch evType {
	case "pr_commented", "pr_review_submitted", "pr_merged", "pr_closed", "pr_reopened",
		"issue_commented", "issue_closed", "issue_reopened":
		return true
	}
	return false
}

// MarshalPayload is a small helper for building event payloads consistently.
func MarshalPayload(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
