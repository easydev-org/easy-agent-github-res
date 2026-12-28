package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Worker drains the outbox and talks to the real GitHub REST API. It is the
// ONLY component that ever contacts github.com. When no GitHub token is
// configured the worker still marks runs as "awaiting upstream" (no network).
type Worker struct {
	st       *Store
	token    string // fallback GitHub token if account has none
	apiBase  string
	poll     time.Duration
	interval time.Duration
	client   *http.Client
	proxyURL string
	log      *slog.Logger
	out      *Outbound
}

// Outbound is the shared GitHub REST + git client used by the worker and by
// read-through mirroring (the only code that contacts GitHub).
type Outbound struct {
	token    string
	apiBase  string
	proxyURL string
	client   *http.Client
}

// RepoMeta is the subset of GitHub repository metadata the proxy needs.
type RepoMeta struct {
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Description   string `json:"description"`
	CloneURL      string `json:"clone_url"`
	Private       bool   `json:"private"`
	Archived      bool   `json:"archived"`
	Fork          bool   `json:"fork"`
}

// RepoMeta fetches repository metadata from GitHub. Returns (meta, status, err).
func (o *Outbound) RepoMeta(ctx context.Context, owner, name string) (RepoMeta, int, error) {
	if o == nil {
		return RepoMeta{}, 0, fmt.Errorf("outbound GitHub client not configured")
	}
	var m RepoMeta
	url := fmt.Sprintf("%s/repos/%s/%s", o.apiBase, owner, name)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	o.auth(req)
	resp, err := o.client.Do(req)
	if err != nil {
		return m, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return m, resp.StatusCode, fmt.Errorf("github status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return m, 0, err
	}
	return m, resp.StatusCode, nil
}

func (o *Outbound) auth(req *http.Request) {
	if o.token != "" {
		req.Header.Set("Authorization", "Bearer "+o.token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "easy-agent-github-proxy")
}

// SearchRepos calls GitHub's repository search API.
func (o *Outbound) SearchRepos(ctx context.Context, q string, perPage int) (map[string]any, error) {
	if o == nil {
		return nil, fmt.Errorf("outbound GitHub client not configured")
	}
	if perPage <= 0 || perPage > 100 {
		perPage = 30
	}
	url := fmt.Sprintf("%s/search/repositories?q=%s&per_page=%d", o.apiBase, urlQuery(q), perPage)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	o.auth(req)
	resp, err := o.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("github search status %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

type WorkerOptions struct {
	Token   string
	APIBase string // default https://api.github.com
	Proxy   string // optional HTTP(S) proxy URL for outbound GitHub traffic (e.g. http://mihomo.infra.svc:7890); default: HTTPS_PROXY env
	Poll    time.Duration
	Every   time.Duration
	Log     *slog.Logger
}

func NewWorker(st *Store, opt WorkerOptions) *Worker {
	if opt.APIBase == "" {
		opt.APIBase = "https://api.github.com"
	}
	if opt.Poll <= 0 {
		opt.Poll = 5 * time.Second
	}
	if opt.Every <= 0 {
		opt.Every = 1 * time.Second
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	out := NewOutbound(opt)
	return &Worker{st: st, token: opt.Token, apiBase: strings.TrimRight(opt.APIBase, "/"), poll: opt.Poll,
		interval: opt.Every, client: out.client, proxyURL: opt.Proxy, log: opt.Log, out: out}
}

// NewOutbound builds the shared outbound GitHub REST client.
func NewOutbound(opt WorkerOptions) *Outbound {
	apiBase := opt.APIBase
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if opt.Proxy != "" {
		if pu, err := url.Parse(opt.Proxy); err == nil {
			tr.Proxy = http.ProxyURL(pu)
		} else {
			opt.Log.Warn("invalid github proxy URL; falling back to env proxy", "proxy", opt.Proxy, "err", err)
		}
	} else {
		tr.Proxy = http.ProxyFromEnvironment
	}
	return &Outbound{token: opt.Token, apiBase: strings.TrimRight(apiBase, "/"), proxyURL: opt.Proxy,
		client: &http.Client{Timeout: 30 * time.Second, Transport: tr}}
}

// NewWorkerWithOutbound builds a worker using an existing outbound client.
func NewWorkerWithOutbound(st *Store, out *Outbound, poll time.Duration, log *slog.Logger) *Worker {
	if poll <= 0 {
		poll = 5 * time.Second
	}
	if log == nil {
		log = slog.Default()
	}
	w := NewWorker(st, WorkerOptions{Poll: poll, Log: log})
	w.out = out
	w.client = out.client
	w.proxyURL = out.proxyURL
	w.apiBase = out.apiBase
	w.token = out.token
	return w
}

func (w *Worker) Run(ctx context.Context) {
	// Process anything already queued before the first tick.
	w.RequeueAwaitingRuns()
	w.drainOutbox(ctx)
	t := time.NewTicker(w.interval)
	defer t.Stop()
	lastPoll := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.RequeueAwaitingRuns()
			w.drainOutbox(ctx)
			if w.token != "" && time.Since(lastPoll) >= w.poll {
				w.discoverUpstreamRuns(ctx)
				w.syncRuns(ctx)
				lastPoll = time.Now()
			}
		}
	}
}

type outboxRow struct {
	ID      int64
	Kind    string
	Payload string
}

func (w *Worker) drainOutbox(ctx context.Context) {
	rows, err := w.st.DB.Query(`SELECT id,kind,payload_json FROM outbox WHERE done_at='' AND attempts<5 ORDER BY id LIMIT 20`)
	if err != nil {
		return
	}
	var items []outboxRow
	for rows.Next() {
		var it outboxRow
		if err := rows.Scan(&it.ID, &it.Kind, &it.Payload); err == nil {
			items = append(items, it)
		}
	}
	rows.Close()
	for _, it := range items {
		var err error
		switch it.Kind {
		case "dispatch":
			err = w.dispatch(ctx, it.Payload)
		case "cancel":
			err = w.cancel(ctx, it.Payload)
		case "push":
			err = w.pushToUpstream(ctx, it.Payload)
		default:
			err = nil
		}
		if err != nil {
			_, _ = w.st.DB.Exec(`UPDATE outbox SET attempts=attempts+1, error=? WHERE id=?`, err.Error(), it.ID)
			w.log.Warn("outbox item failed", "kind", it.Kind, "err", err)
		} else {
			_, _ = w.st.DB.Exec(`UPDATE outbox SET done_at=?, error='' WHERE id=?`, nowRFC(), it.ID)
		}
	}
}

func (w *Worker) accountToken(owner string) string {
	var tok string
	_ = w.st.DB.QueryRow(`SELECT github_token FROM accounts WHERE name=?`, owner).Scan(&tok)
	if tok == "" {
		tok = w.token
	}
	return tok
}

type dispatchPayload struct {
	RunID    int64  `json:"run_id"`
	Owner    string `json:"owner"`
	Name     string `json:"name"`
	Workflow string `json:"workflow"`
	Ref      string `json:"ref"`
}

func (w *Worker) dispatch(ctx context.Context, payload string) error {
	var p dispatchPayload
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return err
	}
	var inputs string
	var actor string
	if err := w.st.DB.QueryRow(`SELECT inputs_json, actor FROM action_runs WHERE id=?`, p.RunID).Scan(&inputs, &actor); err != nil {
		return nil // run gone
	}
	tok := w.accountToken(p.Owner)
	var upstreamURL string
	if tok != "" {
		wf := strings.TrimSuffix(p.Workflow, ".yml")
		wf = strings.TrimSuffix(wf, ".yaml")
		body := map[string]any{"ref": p.Ref}
		var in map[string]string
		_ = json.Unmarshal([]byte(inputs), &in)
		if len(in) > 0 {
			body["inputs"] = in
		}
		b, _ := json.Marshal(body)
		url := fmt.Sprintf("%s/repos/%s/%s/actions/workflows/%s/dispatches", w.apiBase, p.Owner, p.Name, wf)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
		w.setGH(req, tok)
		req.Header.Set("Accept", "application/vnd.github+json")
		resp, err := w.client.Do(req)
		if err != nil {
			return err
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("github dispatch %s: status %d", url, resp.StatusCode)
		}
		// workflow_dispatch returns 204 with no run id; find the created run on next poll.
		upstreamURL = fmt.Sprintf("https://github.com/%s/%s/actions", p.Owner, p.Name)
		_, _ = w.st.DB.Exec(`UPDATE action_runs SET sync_state='dispatched', sync_error='', url=?, dispatch_started_at=?, last_synced_at=? WHERE id=?`,
			upstreamURL, time.Now().UTC().Add(-2*time.Second).Format(time.RFC3339), nowRFC(), p.RunID)
	} else {
		_, _ = w.st.DB.Exec(`UPDATE action_runs SET sync_state='awaiting_github_token', sync_error='no github token configured; workflow not dispatched' WHERE id=?`, p.RunID)
	}
	return nil
}

func (w *Worker) cancel(ctx context.Context, payload string) error {
	var p struct {
		RunID int64  `json:"run_id"`
		Owner string `json:"owner"`
		Name  string `json:"name"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return err
	}
	var upID int64
	_ = w.st.DB.QueryRow(`SELECT upstream_run_id FROM action_runs WHERE id=?`, p.RunID).Scan(&upID)
	tok := w.accountToken(p.Owner)
	if tok == "" || upID == 0 {
		return nil
	}
	url := fmt.Sprintf("%s/repos/%s/%s/actions/runs/%d/cancel", w.apiBase, p.Owner, p.Name, upID)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	w.setGH(req, tok)
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}

func (w *Worker) setGH(req *http.Request, tok string) {
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "easy-agent-github-proxy")
}

// syncRuns polls GitHub for runs that were dispatched and updates local cache
// (status, jobs, conclusion, logs).
func (w *Worker) syncRuns(ctx context.Context) {
	rows, err := w.st.DB.Query(`SELECT id,owner,name,workflow,ref,upstream_run_id,dispatch_started_at FROM action_runs
		WHERE sync_state IN ('dispatched','pending_dispatch') AND status NOT IN ('completed') ORDER BY id LIMIT 50`)
	if err != nil {
		return
	}
	type runRow struct {
		id                   int64
		owner, name, wf, ref string
		upID                 int64
		started              string
	}
	var runs []runRow
	for rows.Next() {
		var r runRow
		if rows.Scan(&r.id, &r.owner, &r.name, &r.wf, &r.ref, &r.upID, &r.started) == nil {
			runs = append(runs, r)
		}
	}
	rows.Close()
	for _, r := range runs {
		tok := w.accountToken(r.owner)
		if tok == "" {
			continue
		}
		if r.upID == 0 {
			// Match an unclaimed workflow_dispatch run created after dispatch.
			since := time.Time{}
			if t, err := time.Parse(time.RFC3339, r.started); err == nil {
				since = t
			}
			upID, upURL, matchedBy := w.findRun(ctx, tok, r.owner, r.name, r.wf, strings.TrimPrefix(r.ref, "refs/heads/"), since, r.id)
			if upID == 0 {
				_, _ = w.st.DB.Exec(`UPDATE action_runs SET sync_error=? WHERE id=? AND sync_error=''`,
					"waiting for GitHub to create the run (still queued upstream)", r.id)
				continue
			}
			var attempt int
			_ = w.st.DB.QueryRow(`SELECT attempt FROM action_runs WHERE id=?`, r.id).Scan(&attempt)
			w.st.MapRun(r.id, upID, upURL, matchedBy, attempt)
			r.upID = upID
		}
		w.fetchRun(ctx, tok, r.owner, r.name, r.id, r.upID)
	}
}

// findRun locates the GitHub run created by a workflow_dispatch. It only
// considers runs created at/after `since` that are not already mapped to a
// different local run, preferring exact workflow path + branch + head SHAs.
// Returns (run id, html url, match kind).
func (w *Worker) findRun(ctx context.Context, tok, owner, name, wf, branch string, since time.Time, localID int64) (int64, string, string) {
	url := fmt.Sprintf("%s/repos/%s/%s/actions/runs?event=workflow_dispatch&per_page=30", w.apiBase, owner, name)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	w.setGH(req, tok)
	resp, err := w.client.Do(req)
	if err != nil {
		return 0, "", ""
	}
	defer resp.Body.Close()
	var out struct {
		WorkflowRuns []struct {
			ID         int64  `json:"id"`
			Path       string `json:"path"`
			HeadBranch string `json:"head_branch"`
			HeadSHA    string `json:"head_sha"`
			HTMLURL    string `json:"html_url"`
			CreatedAt  string `json:"created_at"`
		} `json:"workflow_runs"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	stem := strings.TrimSuffix(strings.TrimSuffix(wf, ".yml"), ".yaml")
	want := ".github/workflows/" + stem
	if strings.Contains(wf, "/") {
		want = strings.TrimSuffix(strings.TrimSuffix(wf, ".yml"), ".yaml")
	}
	var headSHA string
	_ = w.st.DB.QueryRow(`SELECT head_sha FROM action_runs WHERE id=?`, localID).Scan(&headSHA)
	candidates := make([]struct {
		id, prio int64
		url, by  string
	}, 0)
	for _, r := range out.WorkflowRuns {
		rp := strings.TrimSuffix(strings.TrimSuffix(r.Path, ".yml"), ".yaml")
		if rp != want {
			continue
		}
		if branch != "" && r.HeadBranch != branch {
			continue
		}
		if !since.IsZero() {
			if ct, err := time.Parse(time.RFC3339, r.CreatedAt); err == nil && ct.Before(since) {
				continue
			}
		}
		// The upstream run must not already be mapped to another local run.
		var mappedLocal int64
		_ = w.st.DB.QueryRow(`SELECT local_run_id FROM run_id_map WHERE upstream_run_id=?`, r.ID).Scan(&mappedLocal)
		if mappedLocal != 0 && mappedLocal != localID {
			continue
		}
		prio := int64(1)
		if headSHA != "" && r.HeadSHA == headSHA {
			prio = 2
		}
		candidates = append(candidates, struct {
			id, prio int64
			url, by  string
		}{r.ID, prio, r.HTMLURL, map[string]string{"1": "heuristic", "2": "sha"}[fmt.Sprint(prio)]})
	}
	if len(candidates) == 0 {
		return 0, "", ""
	}
	// newest matching (highest prio, then highest id)
	best := candidates[0]
	for _, c := range candidates[1:] {
		if c.prio > best.prio || (c.prio == best.prio && c.id > best.id) {
			best = c
		}
	}
	return best.id, best.url, best.by
}

func (w *Worker) fetchRun(ctx context.Context, tok, owner, name string, localID, upID int64) {
	url := fmt.Sprintf("%s/repos/%s/%s/actions/runs/%d", w.apiBase, owner, name, upID)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	w.setGH(req, tok)
	resp, err := w.client.Do(req)
	if err != nil {
		_, _ = w.st.DB.Exec(`UPDATE action_runs SET sync_error=? WHERE id=?`, err.Error(), localID)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = w.st.DB.Exec(`UPDATE action_runs SET sync_error=? WHERE id=?`, fmt.Sprintf("github status %d", resp.StatusCode), localID)
		return
	}
	var r struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		HTMLURL    string `json:"html_url"`
		RunStarted string `json:"run_started_at"`
		UpdatedAt  string `json:"updated_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return
	}
	concl := r.Conclusion
	if concl == "" {
		concl = ""
	}
	var dur int
	if r.RunStarted != "" && r.UpdatedAt != "" {
		if a, e1 := time.Parse(time.RFC3339, r.RunStarted); e1 == nil {
			if b, e2 := time.Parse(time.RFC3339, r.UpdatedAt); e2 == nil {
				dur = int(b.Sub(a).Seconds())
			}
		}
	}
	_, _ = w.st.DB.Exec(`UPDATE action_runs SET status=?, conclusion=?, url=?, duration_s=?, last_synced_at=?, sync_error='' WHERE id=?`,
		r.Status, concl, r.HTMLURL, dur, nowRFC(), localID)
	_, _ = w.st.DB.Exec(`UPDATE run_id_map SET upstream_url=? WHERE local_run_id=? AND upstream_run_id=?`, r.HTMLURL, localID, upID)
	w.fetchJobs(ctx, tok, owner, name, localID, upID)
	if r.Status == "completed" {
		w.fetchLogs(ctx, tok, owner, name, localID, upID)
		_, _ = w.st.DB.Exec(`UPDATE action_runs SET sync_state='synced' WHERE id=?`, localID)
		w.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "action_run_completed",
			map[string]any{"run_id": localID, "status": r.Status, "conclusion": concl})
	}
}

func (w *Worker) fetchJobs(ctx context.Context, tok, owner, name string, localID, upID int64) {
	url := fmt.Sprintf("%s/repos/%s/%s/actions/runs/%d/jobs", w.apiBase, owner, name, upID)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	w.setGH(req, tok)
	resp, err := w.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var out struct {
		Jobs []struct {
			ID          int64  `json:"id"`
			Name        string `json:"name"`
			Status      string `json:"status"`
			Conclusion  string `json:"conclusion"`
			StartedAt   string `json:"started_at"`
			CompletedAt string `json:"completed_at"`
			RunnerName  string `json:"runner_name"`
			Steps       []any  `json:"steps"`
		} `json:"jobs"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return
	}
	for _, j := range out.Jobs {
		steps, _ := json.Marshal(j.Steps)
		var existing int64
		_ = w.st.DB.QueryRow(`SELECT id FROM action_jobs WHERE run_id=? AND upstream_job_id=?`, localID, j.ID).Scan(&existing)
		if existing > 0 {
			_, _ = w.st.DB.Exec(`UPDATE action_jobs SET name=?,status=?,conclusion=?,runner_name=?,started_at=?,completed_at=?,steps_json=? WHERE id=?`,
				j.Name, j.Status, j.Conclusion, j.RunnerName, j.StartedAt, j.CompletedAt, string(steps), existing)
		} else {
			_, _ = w.st.DB.Exec(`INSERT INTO action_jobs(run_id,upstream_job_id,name,status,conclusion,runner_name,started_at,completed_at,steps_json) VALUES(?,?,?,?,?,?,?,?,?)`,
				localID, j.ID, j.Name, j.Status, j.Conclusion, j.RunnerName, j.StartedAt, j.CompletedAt, string(steps))
		}
	}
}

func (w *Worker) fetchLogs(ctx context.Context, tok, owner, name string, localID, upID int64) {
	rows, err := w.st.DB.Query(`SELECT id,upstream_job_id FROM action_jobs WHERE run_id=? AND upstream_job_id>0`, localID)
	if err != nil {
		return
	}
	type job struct{ id, up int64 }
	var jobs []job
	for rows.Next() {
		var j job
		if rows.Scan(&j.id, &j.up) == nil {
			jobs = append(jobs, j)
		}
	}
	rows.Close()
	for _, j := range jobs {
		var have int
		_ = w.st.DB.QueryRow(`SELECT COUNT(*) FROM action_logs WHERE run_id=? AND job_id=?`, localID, j.id).Scan(&have)
		if have > 0 {
			continue
		}
		url := fmt.Sprintf("%s/repos/%s/%s/actions/jobs/%d/logs", w.apiBase, owner, name, j.up)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		w.setGH(req, tok)
		resp, err := w.client.Do(req)
		if err != nil {
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			continue
		}
		p := filepath.Join(w.st.Dir, "logs", fmt.Sprintf("run-%d-job-%d.log", localID, j.id))
		if err := os.WriteFile(p, data, 0644); err != nil {
			continue
		}
		sum := sha256.Sum256(data)
		_, _ = w.st.DB.Exec(`INSERT INTO action_logs(run_id,job_id,path,size,sha256,fetched_at) VALUES(?,?,?,?,?,?)
			ON CONFLICT(run_id,job_id) DO UPDATE SET path=excluded.path,size=excluded.size,sha256=excluded.sha256,fetched_at=excluded.fetched_at`,
			localID, j.id, p, len(data), hex.EncodeToString(sum[:]), nowRFC())
	}
}

// pushToUpstream mirrors a ref update (and the commit graph behind it) to the
// configured upstream GitHub repository. It is queued by post-receive when
// repos.upstream_url is set, so pushes on the proxy trigger real GitHub
// workflows (push event) on the mirrored repo.
func (w *Worker) pushToUpstream(ctx context.Context, payload string) error {
	var p struct {
		Owner string `json:"owner"`
		Name  string `json:"name"`
		Ref   string `json:"ref"`
		Old   string `json:"old"`
		New   string `json:"new"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return err
	}
	var upstream string
	_ = w.st.DB.QueryRow(`SELECT upstream_url FROM repos WHERE owner=? AND name=?`, p.Owner, p.Name).Scan(&upstream)
	if upstream == "" || !strings.HasPrefix(p.Ref, "refs/heads/") {
		return nil
	}
	tok := w.accountToken(p.Owner)
	if tok == "" {
		return fmt.Errorf("no github token for account %q; cannot mirror push to upstream", p.Owner)
	}
	// "https://github.com/<owner>/<repo>" -> "https://x-access-token:<tok>@github.com/<owner>/<repo>.git"
	u := strings.TrimSuffix(strings.TrimSpace(upstream), "/")
	if !strings.HasSuffix(u, ".git") {
		u += ".git"
	}
	authURL := u
	if strings.HasPrefix(u, "https://") {
		authURL = "https://x-access-token:" + tok + "@" + strings.TrimPrefix(u, "https://")
	}
	ref := p.Ref
	args := []string{"push", authURL, p.New + ":" + ref}
	if strings.Trim(p.New, "0") == "" {
		args = []string{"push", authURL, ":" + ref}
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = w.st.RepoDir(p.Owner, p.Name)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if w.proxyURL != "" {
		cmd.Env = append(cmd.Env, "HTTPS_PROXY="+w.proxyURL, "HTTP_PROXY="+w.proxyURL)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mirror push %s: %v: %s", ref, err, strings.TrimSpace(string(out)))
	}
	w.st.emitEvent("github.repo", "github.repo/"+p.Owner+"/"+p.Name, "upstream_pushed",
		map[string]any{"ref": ref, "sha": p.New})
	return nil
}

// RequeueAwaitingRuns moves runs that were queued while no GitHub token was
// configured back into the dispatch queue once a token is available.
func (w *Worker) RequeueAwaitingRuns() {
	// Only accounts with a real token can dispatch.
	rows, err := w.st.DB.Query(`SELECT id,owner,name,workflow,ref FROM action_runs WHERE sync_state='awaiting_github_token'`)
	if err != nil {
		return
	}
	type row struct {
		id                   int64
		owner, name, wf, ref string
	}
	var list []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.id, &r.owner, &r.name, &r.wf, &r.ref) == nil {
			list = append(list, r)
		}
	}
	rows.Close()
	for _, r := range list {
		if w.accountToken(r.owner) == "" {
			continue
		}
		_, _ = w.st.DB.Exec(`UPDATE action_runs SET sync_state='pending_dispatch', sync_error='' WHERE id=?`, r.id)
		_, _ = w.st.DB.Exec(`INSERT INTO outbox(kind,payload_json,created_at) VALUES('dispatch',?,?)`,
			fmt.Sprintf(`{"run_id":%d,"owner":%q,"name":%q,"workflow":%q,"ref":%q}`, r.id, r.owner, r.name, r.wf, r.ref), nowRFC())
	}
}

func urlQuery(s string) string {
	r := strings.NewReplacer(" ", "+", "&", "%26", "#", "%23", "?", "%3F", "%", "%25")
	return r.Replace(s)
}

// discoverUpstreamRuns polls GitHub for runs that were not created by the
// proxy (push, pull_request, schedule, workflow_dispatch performed elsewhere)
// and ingests them as local runs mapped to their upstream id. Discovery is
// incremental per repo using sync_cursors key "runs:<owner>/<name>" and runs
// for repos that have an upstream GitHub counterpart configured.
func (w *Worker) discoverUpstreamRuns(ctx context.Context) {
	rows, err := w.st.DB.Query(`SELECT owner,name,COALESCE(upstream_url,'') FROM repos
		WHERE source='local' AND upstream_url<>''`)
	if err != nil {
		return
	}
	type repoRow struct{ owner, name, upstream string }
	var repos []repoRow
	for rows.Next() {
		var r repoRow
		if rows.Scan(&r.owner, &r.name, &r.upstream) == nil {
			repos = append(repos, r)
		}
	}
	rows.Close()
	for _, rp := range repos {
		tok := w.accountToken(rp.owner)
		if tok == "" {
			continue
		}
		w.discoverRepoRuns(ctx, tok, rp.owner, rp.name)
	}
}

func (w *Worker) discoverRepoRuns(ctx context.Context, tok, owner, name string) {
	cursorKey := "runs:" + owner + "/" + name
	var cursor string
	_ = w.st.DB.QueryRow(`SELECT cursor FROM sync_cursors WHERE key=?`, cursorKey).Scan(&cursor)
	url := fmt.Sprintf("%s/repos/%s/%s/actions/runs?per_page=50", w.apiBase, owner, name)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	w.setGH(req, tok)
	resp, err := w.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return
	}
	var out struct {
		WorkflowRuns []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Path       string `json:"path"`
			HeadBranch string `json:"head_branch"`
			HeadSHA    string `json:"head_sha"`
			Event      string `json:"event"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
			CreatedAt  string `json:"created_at"`
			RunAttempt int    `json:"run_attempt"`
			RunNumber  int    `json:"run_number"`
		} `json:"workflow_runs"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return
	}
	// Process oldest -> newest so local ids follow GitHub creation order.
	// Note: `cursor` is only advanced after the whole batch (comparing against
	// the previous cursor), otherwise newer items would hide older ones.
	prevCursor := cursor
	maxCreated := cursor
	for i := len(out.WorkflowRuns) - 1; i >= 0; i-- {
		ur := out.WorkflowRuns[i]
		if ur.ID == 0 {
			continue
		}
		if prevCursor != "" && ur.CreatedAt <= prevCursor {
			continue
		}
		if ur.CreatedAt > maxCreated {
			maxCreated = ur.CreatedAt
		}
		// Already mapped to a local run? Just refresh it.
		var localID int64
		_ = w.st.DB.QueryRow(`SELECT local_run_id FROM run_id_map WHERE upstream_run_id=?`, ur.ID).Scan(&localID)
		if localID == 0 {
			// A local run dispatched by us might not have been matched yet.
			var pending int64
			_ = w.st.DB.QueryRow(`SELECT id FROM action_runs WHERE owner=? AND name=? AND upstream_run_id=0 AND sync_state='dispatched' AND workflow=? ORDER BY id LIMIT 1`,
				owner, name, ur.Path).Scan(&pending)
			if pending != 0 && pending > 0 {
				w.st.MapRun(pending, ur.ID, ur.HTMLURL, "discovery", 1)
				localID = pending
			} else {
				wf := strings.TrimPrefix(ur.Path, ".github/workflows/")
				if wf == "" {
					wf = ur.Name
				}
				res, e := w.st.DB.Exec(`INSERT INTO action_runs(owner,name,workflow,ref,head_sha,status,conclusion,url,actor,created_at,sync_state,attempt,upstream_run_id,started_at)
					VALUES(?,?,?,?,?,?,?,?,?,?, 'synced',?,?,?)`,
					owner, name, wf, ur.HeadBranch, ur.HeadSHA, ur.Status, ur.Conclusion, ur.HTMLURL, "github:"+ur.Event, ur.CreatedAt, ur.RunAttempt, ur.ID, ur.CreatedAt)
				if e != nil {
					continue
				}
				localID, _ = res.LastInsertId()
				w.st.DB.Exec(`INSERT INTO run_id_map(local_run_id,upstream_run_id,upstream_url,attempt,matched_by,created_at) VALUES(?,?,?,?, 'discovery', ?)
					ON CONFLICT(local_run_id,upstream_run_id,attempt) DO NOTHING`, localID, ur.ID, ur.HTMLURL, ur.RunAttempt, nowRFC())
				w.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "action_run_discovered",
					map[string]any{"run_id": localID, "upstream_run_id": ur.ID, "event": ur.Event, "workflow": wf})
			}
		}
		if localID != 0 && ur.Status != "completed" {
			w.fetchRun(ctx, tok, owner, name, localID, ur.ID)
		} else if localID != 0 {
			// completed: make sure jobs/logs are cached once
			var hasLogs int
			_ = w.st.DB.QueryRow(`SELECT COUNT(*) FROM action_logs WHERE run_id=?`, localID).Scan(&hasLogs)
			if hasLogs == 0 {
				w.fetchRun(ctx, tok, owner, name, localID, ur.ID)
			}
		}
	}
	cursor = maxCreated
	if cursor != "" {
		_, _ = w.st.DB.Exec(`INSERT INTO sync_cursors(key,cursor,last_synced_at) VALUES(?,?,?)
			ON CONFLICT(key) DO UPDATE SET cursor=excluded.cursor, last_synced_at=excluded.last_synced_at`, cursorKey, cursor, nowRFC())
	}
}
