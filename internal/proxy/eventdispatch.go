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
// Sets are cumulative: maintainer ⊃ developer ⊃ watcher.

// RoleEventSet returns the fixed events a role receives.
func RoleEventSet(role string) map[string]bool {
	watcher := map[string]bool{
		"protected_branch_updated": true, "tag_created": true, "tag_pushed": true,
		"branch_protection_changed": true,
	}
	developer := map[string]bool{}
	for k := range watcher {
		developer[k] = true
	}
	// Developer only cares about work objects (PR / issue / action runs) and
	// repo metadata; raw branch pushes and tag deletions are maintainer-only
	// noise (branch changes surface through PRs).
	for _, k := range []string{
		"pr_opened", "pr_updated", "pr_commented", "pr_review_submitted", "pr_merged", "pr_closed", "pr_reopened", "pr_checks_updated",
		"action_run_queued", "action_run_in_progress", "action_run_completed", "action_run_discovered",
		"issue_opened", "issue_updated", "issue_commented", "issue_closed", "issue_reopened", "issue_deleted",
		"repo_updated", "repo_renamed", "mirror_created", "upstream_pushed", "user_mentioned",
	} {
		developer[k] = true
	}
	maintainer := map[string]bool{}
	for k := range developer {
		maintainer[k] = true
	}
	for _, k := range []string{
		"branch_created", "branch_pushed", "branch_deleted", "tag_deleted",
		"release_published", "release_deleted", "label_created", "label_updated", "label_deleted",
		"repo_created", "repo_deleted", "hook_rejected",
	} {
		maintainer[k] = true
	}
	switch role {
	case "watcher":
		return watcher
	case "developer":
		return developer
	case "maintainer":
		return maintainer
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
	for _, r := range RolesForEvent(evType) {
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
