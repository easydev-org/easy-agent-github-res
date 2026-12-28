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
// normalized ARP resource ids; payload is the event payload map.
type NotifyFunc func(ctx context.Context, resourceType, resourceID, eventType string, payload any) error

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
					if err := d.notify(ctx, t.RT, t.RID, evType, payload); err != nil {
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
								for _, k := range []string{"repo", "owner", "rname", "body", "title"} {
									if v, ok := pm[k]; ok {
										mp[k] = v
									}
								}
							}
							if err := d.notify(ctx, child.RT, child.RID, "user_mentioned", mp); err != nil {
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

// Role-bound notification model.
//
// Instead of per-agent event subscriptions, each repository has (up to) three
// fixed notification resource ids — one per role:
//
//	github.repo/<owner>/<repo>#maintainer
//	github.repo/<owner>/<repo>#developer
//	github.repo/<owner>/<repo>#watcher
//
// Agents hold a grant on the resource for their role and receive exactly that
// role's fixed event set. Every stored event is delivered to each role whose
// set contains the event (payload is the same; resource_id identifies the
// role). There is no watch_add / watch_remove.
//
// The three role sets are independent: maintainer's superset is in *permissions*,
// not in notification events. Each role only gets the events it is responsible
// for (plus its own object-resource grants for branch/PR/issue/action objects).
//
// Object-resource events (not repo role sets):
//   - github.branch/<o>/<r>/<branch>: branch_created/pushed/deleted, action runs
//     on non-protected branches (delivered to the branch grant holder/creator)
//   - github.pr/<o>/<r>/<n>: PR events and action runs for that PR
//   - github.issue/<o>/<r>/<n>: issue events
//   - user_mentioned: only on the PR/issue object resource, for the author
//   - action runs on protected branches/tags: maintainer (repo-level release ops)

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
		// Repository operator: PR review/merge + issue management + release/label/
		// repo lifecycle/security + protected/tag baselines + repo metadata.
		// Does NOT receive raw branch_* pushes or developer-branch action runs
		// (those belong to the branch/PR object resources).
		return map[string]bool{
			"protected_branch_updated":  true,
			"tag_created":               true,
			"branch_protection_changed": true,
			"tag_deleted":               true,
			"release_published":         true, "release_deleted": true,
			"label_created": true, "label_updated": true, "label_deleted": true,
			"repo_created": true, "repo_deleted": true, "hook_rejected": true,
			"repo_renamed": true, "mirror_created": true, "upstream_pushed": true,
			"pr_opened": true, "pr_updated": true, "pr_commented": true, "pr_review_submitted": true,
			"pr_merged": true, "pr_closed": true, "pr_reopened": true, "pr_checks_updated": true,
			"issue_opened": true, "issue_updated": true, "issue_commented": true,
			"issue_closed": true, "issue_reopened": true, "issue_deleted": true,
		}
	}
	return map[string]bool{}
}

// RoleResourceID returns the fixed notification resource id for (repo, role).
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

// EventTarget is one ARP resource an event is published to.
type EventTarget struct {
	RT  string
	RID string
}

// EventTargets returns all ARP resources an event should be published to.
//
// Routing model (no agents involved, only resources):
//   - repo role resources github.repo/<o>/<r>#maintainer|#developer|#watcher
//     receive every event in their fixed role set (repo-wide fan-out);
//   - the object's own resource — github.pr/<o>/<r>/<n> or
//     github.issue/<o>/<r>/<n> — receives the object's events; core delivers
//     it to whoever holds the grant on that resource (its author/opener).
//
// Events on child resources (stored with rt=github.repo in the events table)
// are still resolved to the child resource id from owner/name/number.
func EventTargets(rt, rid, evType string, payload any) []EventTarget {
	repoRID := repoResourceOf(rt, rid)
	if repoRID == "" {
		return nil
	}
	var out []EventTarget
	// External mirrors: read-only; only maintainer sees mirror metadata events.
	if m, ok := payload.(map[string]any); ok {
		if ro, _ := m["read_only"].(bool); ro {
			if RoleEventSet("maintainer")[evType] {
				return []EventTarget{{"github.repo", RoleResourceID(repoRID, "maintainer")}}
			}
			return nil
		}
	}
	// Branch lifecycle events belong to the branch resource itself (granted to
	// the branch creator/owner), never fanned out to repo role resources.
	// Maintainer does not get every developer branch push; protected branch
	// updates are separate repo-wide events.
	if strings.HasPrefix(evType, "branch_") {
		if child, ok := branchResourceID(repoRID, rid, payload); ok {
			return []EventTarget{child}
		}
		return nil
	}
	// Action runs are object-scoped: a PR run goes to the PR resource, a
	// non-protected branch run to that branch resource, and only protected
	// branch / tag runs go to the maintainer role resource.
	if strings.HasPrefix(evType, "action_run_") {
		return actionRunTargets(repoRID, payload)
	}
	// PR/issue interaction events are scoped to the object: the developer role
	// resource does NOT receive a repo-wide broadcast of every comment/close on
	// every PR/issue. The author/owner receives them via the object resource
	// grant; maintainer still gets the repo-level view for review/merge.
	objectScoped := isObjectScopedEvent(evType)
	for _, r := range RolesForEvent(evType) {
		if objectScoped && r == "developer" {
			continue
		}
		out = append(out, EventTarget{"github.repo", RoleResourceID(repoRID, r)})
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
		return EventTarget{"github.pr", "github.pr/" + owner + "/" + name + "/" + strconv.Itoa(num)}, true
	case strings.HasPrefix(evType, "issue_"):
		return EventTarget{"github.issue", "github.issue/" + owner + "/" + name + "/" + strconv.Itoa(num)}, true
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
		return []EventTarget{{"github.repo", RoleResourceID(repoRID, "maintainer")}}
	}
	if n := payloadInt(m["pr_number"]); n > 0 {
		return []EventTarget{{"github.pr", "github.pr/" + owner + "/" + name + "/" + strconv.Itoa(n)}}
	}
	ref, _ := m["ref"].(string)
	ref = strings.TrimPrefix(ref, "refs/heads/")
	ref = strings.TrimPrefix(ref, "refs/tags/")
	if ref == "" {
		return []EventTarget{{"github.repo", RoleResourceID(repoRID, "maintainer")}}
	}
	if isProtectedRef(owner, name, ref) {
		return []EventTarget{{"github.repo", RoleResourceID(repoRID, "maintainer")}}
	}
	return []EventTarget{{"github.branch", "github.branch/" + owner + "/" + name + "/" + ref}}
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
	return EventTarget{"github.branch", "github.branch/" + owner + "/" + name + "/" + branch}, true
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
