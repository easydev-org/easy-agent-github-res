package proxy

import (
	"fmt"
	"time"

	"github.com/easydev-org/easy-agent-github-res/resources/github/githubres"
)

// Backend adapts the on-disk Store to the githubres.Backend interface so the
// existing ARP resource service (roles, methods, poller) operates on real data.
type Backend struct {
	Store *Store
}

// NewBackend wraps st as a githubres.Backend.
func NewBackend(st *Store) githubres.Backend { return &Backend{Store: st} }

// IsExternal implements the optional externalRepository interface checked by
// the ARP service before registering watch subscriptions.
func (b *Backend) IsExternal(owner, name string) bool { return b.Store.RepoIsExternal(owner, name) }

// EmitEvent records an event in the unified events table (eventSink interface).
func (b *Backend) EmitEvent(rt, rid, ev string, payload any) {
	b.Store.emitEvent(rt, rid, ev, payload)
}

// RecentEventExists implements the dedup interface used by the poller.
func (b *Backend) RecentEventExists(resourceID, eventType string, window time.Duration, match func(map[string]any) bool) bool {
	return b.Store.RecentEventExists(resourceID, eventType, window, match)
}

// ListRepos implements the optional repoLister interface so the ARP poller
// also diffs repos created through HTTP/GraphQL (not just ARP-provisioned ones).
func (b *Backend) ListRepos() []string {
	rows, err := b.Store.DB.Query(`SELECT owner,name FROM repos WHERE source NOT IN ('mirror','upstream') ORDER BY owner,name`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var o, n string
		if rows.Scan(&o, &n) == nil {
			out = append(out, o+"/"+n)
		}
	}
	return out
}

func (b *Backend) Repo(owner, name string) (githubres.Repo, error) {
	r, err := b.Store.Repo2(owner, name)
	return githubres.Repo{Owner: r.Owner, Name: r.Name, DefaultBranch: r.DefaultBranch, Description: r.Description}, err
}

func (b *Backend) Branches(owner, name string) ([]githubres.Branch, error) {
	bs, err := b.Store.Branches(owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]githubres.Branch, 0, len(bs))
	for _, x := range bs {
		out = append(out, githubres.Branch{Name: x.Name, SHA: x.SHA})
	}
	return out, nil
}

func (b *Backend) Tags(owner, name string) ([]githubres.Tag, error) {
	ts, err := b.Store.Tags(owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]githubres.Tag, 0, len(ts))
	for _, x := range ts {
		out = append(out, githubres.Tag{Name: x.Name, SHA: x.SHA})
	}
	return out, nil
}

func (b *Backend) Protected(owner, name string) ([]githubres.Protection, error) {
	ps, err := b.Store.Protected(owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]githubres.Protection, 0, len(ps))
	for _, x := range ps {
		out = append(out, githubres.Protection{Branch: x.Branch, Rules: x.Rules})
	}
	return out, nil
}

func (b *Backend) CreateBranch(owner, name, branch, fromSHA string) error {
	return b.Store.CreateBranch(owner, name, branch, fromSHA)
}

func (b *Backend) PushCommits(owner, name, branch, message string, files []githubres.FileChange) (string, error) {
	fs := make([]FileChange, 0, len(files))
	for _, f := range files {
		fs = append(fs, FileChange{Path: f.Path, Content: f.Content, ContentBase64: f.ContentBase64, Delete: f.Delete})
	}
	return b.Store.PushCommits(owner, name, branch, message, fs)
}

func (b *Backend) DeleteBranch(owner, name, branch string) error {
	return b.Store.DeleteBranch(owner, name, branch)
}

func (b *Backend) ReadFile(owner, name, branch, path string) (string, error) {
	return b.Store.ReadFile(owner, name, branch, path)
}

func (b *Backend) PRs(owner, name string) ([]githubres.PR, error) {
	ps, err := b.Store.PRs(owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]githubres.PR, 0, len(ps))
	for _, x := range ps {
		out = append(out, toGPR(x))
	}
	return out, nil
}

func toGPR(p PR) githubres.PR {
	return githubres.PR{Number: p.Number, Title: p.Title, Body: p.Body, State: p.State, Head: p.Head, Base: p.Base,
		Author: p.Author, Draft: p.Draft, Mergeable: p.Mergeable, MergedBy: p.MergedBy, MergeSHA: p.MergeSHA, Comments: p.Comments}
}

func (b *Backend) CreatePR(owner, name string, p githubres.NewPR) (githubres.PR, error) {
	pr, err := b.Store.CreatePR(owner, name, NewPR{Head: p.Head, Base: p.Base, Title: p.Title, Body: p.Body, Draft: p.Draft})
	return toGPR(pr), err
}

func (b *Backend) UpdatePR(owner, name string, number int, title, body string) (githubres.PR, error) {
	pr, err := b.Store.UpdatePR(owner, name, number, title, body)
	return toGPR(pr), err
}

func (b *Backend) CommentPR(owner, name string, number int, body string) (githubres.Comment, error) {
	c, err := b.Store.CommentPR(owner, name, number, body)
	return githubres.Comment{ID: c.ID, Author: c.Author, Body: c.Body, Kind: c.Kind}, err
}

func (b *Backend) ClosePR(owner, name string, number int) (githubres.PR, error) {
	pr, err := b.Store.ClosePR(owner, name, number)
	return toGPR(pr), err
}

func (b *Backend) ReviewPR(owner, name string, number int, event, body string) error {
	return b.Store.ReviewPR(owner, name, number, event, body)
}

func (b *Backend) MergePR(owner, name string, number int, method string) (githubres.PR, error) {
	pr, err := b.Store.MergePR(owner, name, number, method)
	return toGPR(pr), err
}

func (b *Backend) CreateTag(owner, name, tag, ref, message string) (githubres.Tag, error) {
	t, err := b.Store.CreateTag(owner, name, tag, ref, message)
	return githubres.Tag{Name: t.Name, SHA: t.SHA}, err
}

func (b *Backend) DeleteTag(owner, name, tag string) error {
	return b.Store.DeleteTag(owner, name, tag)
}

func (b *Backend) Runs(owner, name string) ([]githubres.ActionRun, error) {
	rs, err := b.Store.Runs(owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]githubres.ActionRun, 0, len(rs))
	for _, r := range rs {
		out = append(out, githubres.ActionRun{ID: r.ID, Workflow: r.Workflow, Ref: r.Ref, Status: r.Status,
			Conclusion: r.Conclusion, URL: r.URL, DurationS: r.DurationS, TriggerRef: r.TriggerRef})
	}
	return out, nil
}

func (b *Backend) TriggerRun(owner, name, workflow, ref string, inputs map[string]string) (githubres.ActionRun, error) {
	r, err := b.Store.TriggerRun(owner, name, workflow, ref, inputs)
	return githubres.ActionRun{ID: r.ID, Workflow: r.Workflow, Ref: r.Ref, Status: r.Status,
		Conclusion: r.Conclusion, URL: r.URL, DurationS: r.DurationS}, err
}

func (b *Backend) CancelRun(owner, name string, runID int64) error {
	return b.Store.CancelRun(owner, name, runID)
}

func (b *Backend) Comments(owner, name string, number int) ([]githubres.Comment, error) {
	cs, err := b.Store.Comments(owner, name, number)
	if err != nil {
		return nil, err
	}
	out := make([]githubres.Comment, 0, len(cs))
	for _, c := range cs {
		out = append(out, githubres.Comment{ID: c.ID, Author: c.Author, Body: c.Body, Kind: c.Kind})
	}
	return out, nil
}

func (b *Backend) Reviews(owner, name string, number int) ([]githubres.Review, error) {
	rs, err := b.Store.Reviews(owner, name, number)
	if err != nil {
		return nil, err
	}
	out := make([]githubres.Review, 0, len(rs))
	for _, r := range rs {
		out = append(out, githubres.Review{ID: r.ID, Reviewer: r.Reviewer, State: r.State, Body: r.Body})
	}
	return out, nil
}

func (b *Backend) Snapshot(owner, name string) (githubres.Snapshot, error) {
	s, err := b.Store.Snapshot(owner, name)
	if err != nil {
		return githubres.Snapshot{}, err
	}
	out := githubres.Snapshot{Branches: s.Branches, Tags: s.Tags, Protected: s.Protected,
		PRs: map[int]githubres.PR{}, Runs: map[int64]githubres.ActionRun{}}
	for k, v := range s.PRs {
		out.PRs[k] = toGPR(v)
	}
	for k, v := range s.Runs {
		out.Runs[k] = githubres.ActionRun{ID: v.ID, Workflow: v.Workflow, Ref: v.Ref, Status: v.Status,
			Conclusion: v.Conclusion, URL: v.URL, DurationS: v.DurationS}
	}
	return out, nil
}

// ---------------- issues (Backend over Store) ----------------

func (b *Backend) Issues(owner, name string) ([]githubres.Issue, error) {
	rows, err := b.Store.DB.Query(`SELECT number,title,body,state,author FROM issues WHERE owner=? AND name=? ORDER BY number`, owner, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []githubres.Issue
	for rows.Next() {
		var it githubres.Issue
		if err := rows.Scan(&it.Number, &it.Title, &it.Body, &it.State, &it.Author); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (b *Backend) Issue(owner, name string, number int) (githubres.Issue, error) {
	var it githubres.Issue
	err := b.Store.DB.QueryRow(`SELECT number,title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, owner, name, number).
		Scan(&it.Number, &it.Title, &it.Body, &it.State, &it.Author)
	if err != nil {
		return it, fmt.Errorf("issue #%d not found", number)
	}
	return it, nil
}

func (b *Backend) CreateIssue(owner, name, title, body string) (githubres.Issue, error) {
	n, _ := b.Store.nextCounter(owner, name, "issue")
	_, err := b.Store.DB.Exec(`INSERT INTO issues(owner,name,number,title,body,author,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
		owner, name, n, title, body, "", nowRFC(), nowRFC())
	if err != nil {
		return githubres.Issue{}, err
	}
	return githubres.Issue{Number: n, Title: title, Body: body, State: "open"}, nil
}

func (b *Backend) CommentIssue(owner, name string, number int, body string) (githubres.Comment, error) {
	if _, err := b.Issue(owner, name, number); err != nil {
		return githubres.Comment{}, err
	}
	res, err := b.Store.DB.Exec(`INSERT INTO issue_comments(owner,name,issue_number,author,body,created_at) VALUES(?,?,?,?,?,?)`,
		owner, name, number, "", body, nowRFC())
	if err != nil {
		return githubres.Comment{}, err
	}
	id, _ := res.LastInsertId()
	return githubres.Comment{ID: id, Body: body, Kind: "comment"}, nil
}

func (b *Backend) SetIssueState(owner, name string, number int, state string) (githubres.Issue, error) {
	if _, err := b.Issue(owner, name, number); err != nil {
		return githubres.Issue{}, err
	}
	if _, err := b.Store.DB.Exec(`UPDATE issues SET state=?, updated_at=? WHERE owner=? AND name=? AND number=?`, state, nowRFC(), owner, name, number); err != nil {
		return githubres.Issue{}, err
	}
	return b.Issue(owner, name, number)
}

func (b *Backend) IssueComments(owner, name string, number int) ([]githubres.Comment, error) {
	rows, err := b.Store.DB.Query(`SELECT id,author,body FROM issue_comments WHERE owner=? AND name=? AND issue_number=? ORDER BY id`, owner, name, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []githubres.Comment
	for rows.Next() {
		var c githubres.Comment
		if err := rows.Scan(&c.ID, &c.Author, &c.Body); err != nil {
			return nil, err
		}
		c.Kind = "comment"
		out = append(out, c)
	}
	return out, rows.Err()
}
