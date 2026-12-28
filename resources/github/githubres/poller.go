package githubres

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

// Poller compares backend snapshots and emits ARP events. It polls protected
// branches, tags, protection rules, branches, PRs and action runs on an
// interval (no webhooks). Events carry only resource_id + payload; the core
// routes them to Agents holding grants for the resource.
type Poller struct {
	svc        *Service
	be         Backend
	every      time.Duration
	runPoll    time.Duration
	runMaxWait time.Duration
	notify     Notifier
	log        *slog.Logger

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewPoller(svc *Service, every time.Duration, log *slog.Logger) *Poller {
	return &Poller{svc: svc, every: every, runPoll: 800 * time.Millisecond, runMaxWait: 30 * time.Minute, log: log}
}

func (p *Poller) SetBackend(be Backend) { p.be = be }

func (p *Poller) Start(ctx context.Context) {
	c, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		// establish the baseline immediately, then poll on the interval
		p.tick()
		t := time.NewTicker(p.every)
		defer t.Stop()
		for {
			select {
			case <-c.Done():
				return
			case <-t.C:
				p.tick()
			}
		}
	}()
}

func (p *Poller) Stop() {
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
}

// tick once: take snapshots of all repos, diff against lastSnapshot, emit events.
func (p *Poller) tick() {
	if p.be == nil {
		return
	}
	snaps, err := p.svc.SnapshotAll()
	if err != nil {
		return
	}
	for key, snap := range snaps {
		parts := strings.SplitN(key, "/", 2)
		if len(parts) != 2 {
			continue
		}
		owner, name := parts[0], parts[1]
		prefix := RepoType + "/" + key
		rs := p.svc.states(owner, name)
		p.svc.mu.Lock()
		prev := rs.lastSnapshot
		init := rs.initialized
		rs.lastSnapshot = snap
		rs.initialized = true
		p.svc.mu.Unlock()
		// events go to the repo resource id; core fans out to its grant holders.
		// Also emit branch-specific events on per-branch resource ids so we can
		// target branch owners (if such grants exist).
		if !init {
			continue // first observation establishes the baseline, no history replay
		}
		p.diffBranch(owner, name, prefix, prev.Branches, snap.Branches, prev.Protected, snap.Protected)
		p.diffTags(prefix, prev.Tags, snap.Tags)
		p.diffProtection(prefix, prev.Protected, snap.Protected)
		p.diffPRs(prefix, prev.PRs, snap.PRs)
		p.diffRuns(prefix, prev.Runs, snap.Runs)
	}
}

func (p *Poller) emit(ctx context.Context, rt, rid, evType string, payload any) {
	if p.notify == nil {
		return
	}
	if err := p.notify(ctx, rt, rid, evType, payload); err != nil {
		p.log.Warn("poller emit", "type", evType, "err", err)
	}
}

func (p *Poller) diffBranch(owner, name, prefix string, prev, cur map[string]string, prevProt, curProt map[string][]string) {
	for b, sha := range cur {
		old, existed := prev[b]
		protected := false
		if _, ok := curProt[b]; ok {
			protected = true
		}
		branchRID := BranchType + "/" + owner + "/" + name + "/" + b
		if !existed {
			if !protected {
				p.emit(context.Background(), RepoType, prefix, "branch_created", map[string]any{"branch": b, "sha": sha})
				p.emit(context.Background(), BranchType, branchRID, "branch_created", map[string]any{"branch": b, "sha": sha})
			}
			continue
		}
		if old == sha {
			continue
		}
		if protected {
			p.emit(context.Background(), RepoType, prefix, "protected_branch_updated", map[string]any{
				"branch": b, "before_sha": old, "after_sha": sha, "forced": false})
		} else {
			payload := map[string]any{"branch": b, "before_sha": old, "after_sha": sha}
			p.emit(context.Background(), RepoType, prefix, "branch_pushed", payload)
			p.emit(context.Background(), BranchType, branchRID, "branch_pushed", payload)
		}
	}
	for b, old := range prev {
		if _, ok := cur[b]; ok {
			continue
		}
		if _, wasProt := prevProt[b]; wasProt {
			// protected branches don't get deleted in our model
			continue
		}
		p.emit(context.Background(), RepoType, prefix, "branch_deleted", map[string]any{"branch": b, "sha": old})
		p.emit(context.Background(), BranchType, BranchType+"/"+owner+"/"+name+"/"+b, "branch_deleted", map[string]any{"branch": b})
	}
}

func (p *Poller) diffTags(prefix string, prev, cur map[string]string) {
	for t, sha := range cur {
		if old, ok := prev[t]; !ok || old != sha {
			p.emit(context.Background(), RepoType, prefix, "tag_created", map[string]any{"tag": t, "sha": sha})
		}
	}
	for t := range prev {
		if _, ok := cur[t]; !ok {
			p.emit(context.Background(), RepoType, prefix, "tag_deleted", map[string]any{"tag": t})
		}
	}
}

func sameRules(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x := append([]string(nil), a...)
	y := append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

func (p *Poller) diffProtection(prefix string, prev, cur map[string][]string) {
	for b, rules := range cur {
		old, ok := prev[b]
		if !ok {
			p.emit(context.Background(), RepoType, prefix, "branch_protection_changed", map[string]any{"branch": b, "before": nil, "after": rules})
			continue
		}
		if !sameRules(old, rules) {
			p.emit(context.Background(), RepoType, prefix, "branch_protection_changed", map[string]any{"branch": b, "before": old, "after": rules})
		}
	}
	for b, old := range prev {
		if _, ok := cur[b]; !ok {
			p.emit(context.Background(), RepoType, prefix, "branch_protection_changed", map[string]any{"branch": b, "before": old, "after": nil})
		}
	}
}

func (p *Poller) diffPRs(prefix string, prev, cur map[int]PR) {
	for n, pr := range cur {
		prRID := PRType + "/" + strings.TrimPrefix(prefix, RepoType+"/") + "/" + itoa(n)
		old, existed := prev[n]
		if !existed {
			p.emit(context.Background(), RepoType, prefix, "pr_opened", map[string]any{"number": n, "title": pr.Title, "head": pr.Head, "base": pr.Base, "draft": pr.Draft})
			p.emit(context.Background(), PRType, prRID, "pr_opened", map[string]any{"number": n, "title": pr.Title})
			continue
		}
		if old.Title != pr.Title || old.Body != pr.Body {
			p.emit(context.Background(), RepoType, prefix, "pr_updated", map[string]any{"number": n, "title": pr.Title})
			p.emit(context.Background(), PRType, prRID, "pr_updated", map[string]any{"number": n, "title": pr.Title})
		}
		if old.State != pr.State {
			if pr.State == "merged" {
				p.emit(context.Background(), RepoType, prefix, "pr_merged", map[string]any{"number": n, "merged": true, "merge_sha": pr.MergeSHA, "base": pr.Base, "head": pr.Head})
				p.emit(context.Background(), PRType, prRID, "pr_merged", map[string]any{"number": n, "merged": true})
			} else {
				p.emit(context.Background(), RepoType, prefix, "pr_closed", map[string]any{"number": n, "merged": false})
				p.emit(context.Background(), PRType, prRID, "pr_closed", map[string]any{"number": n})
			}
		}
		if old.Comments != pr.Comments {
			p.emit(context.Background(), RepoType, prefix, "pr_commented", map[string]any{"number": n, "comments": pr.Comments})
			p.emit(context.Background(), PRType, prRID, "pr_commented", map[string]any{"number": n})
		}
	}
}

func (p *Poller) diffRuns(prefix string, prev, cur map[int64]ActionRun) {
	for id, r := range cur {
		old, existed := prev[id]
		if !existed || old.Status != r.Status || old.Conclusion != r.Conclusion {
			ev := "action_run_queued"
			switch r.Status {
			case "in_progress":
				ev = "action_run_in_progress"
			case "completed":
				ev = "action_run_completed"
			}
			p.emit(context.Background(), RepoType, prefix, ev, map[string]any{
				"run_id": r.ID, "workflow": r.Workflow, "ref": r.Ref, "status": r.Status,
				"conclusion": r.Conclusion, "html_url": r.URL, "duration_s": r.DurationS})
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
