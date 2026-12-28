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
				nrt := rt
				nrid := arpResourceID(rt, rid)
				if err := d.notify(ctx, nrt, nrid, evType, payload); err != nil {
					d.log.Warn("arp event dispatch failed", "seq", seq, "type", evType, "err", err)
					// stop here; retried on the next tick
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

// arpResourceID turns a stored (resource_type, resource_id) pair into the ARP
// resource id agents hold grants for:
//   - github.repo/<o>/<r>        -> github.repo/<o>/<r>
//   - github.pr/<o>/<r>/<n>      -> github.repo/<o>/<r> (events are emitted on
//     the repo resource so watchers/developers/maintainers with repo grants
//     receive them; payload carries the PR number)
//
// Child resource ids are still included in the payload ("resource_id"),
// and the dispatcher emits only ONE event per stored row (no duplicate on
// both repo and PR resources).
func ARPResourceID(rt, rid string) string {
	return arpResourceID(rt, rid)
}

func arpResourceID(rt, rid string) string {
	switch rt {
	case "github.repo":
		return rid
	case "github.pr", "github.issue", "github.branch":
		rest := strings.TrimPrefix(rid, rt+"/")
		parts := strings.Split(rest, "/")
		if len(parts) >= 2 {
			return "github.repo/" + parts[0] + "/" + parts[1]
		}
	}
	return rid
}

// ARPAllowedEvent reports whether an ARP role may subscribe to an event type
// (mirrors resources/github/githubres.allowedEvents).
func ARPAllowedEvent(role, evType string) bool {
	switch role {
	case "watcher":
		switch evType {
		case "protected_branch_updated", "tag_created", "tag_pushed", "branch_protection_changed":
			return true
		}
	case "developer":
		switch evType {
		case "protected_branch_updated", "tag_created", "tag_pushed", "tag_deleted", "branch_protection_changed",
			"pr_opened", "pr_updated", "pr_commented", "pr_review_submitted", "pr_merged", "pr_closed", "pr_reopened", "pr_checks_updated",
			"action_run_queued", "action_run_in_progress", "action_run_completed",
			"branch_pushed", "branch_created", "branch_deleted",
			"issue_opened", "issue_updated", "issue_commented", "issue_closed", "issue_reopened", "issue_deleted":
			return true
		}
	case "maintainer":
		if ARPAllowedEvent("developer", evType) {
			return true
		}
		switch evType {
		case "release_published", "release_deleted",
			"label_created", "label_updated", "label_deleted",
			"repo_updated", "repo_renamed", "repo_deleted",
			"mirror_created", "upstream_pushed":
			return true
		}
	}
	return false
}

// MarshalPayload is a small helper for building event payloads consistently.
func MarshalPayload(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
