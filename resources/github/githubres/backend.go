// Package githubres is the GitHub repository resource service: a fakeable
// GitHub backend + polling watcher + ARP service with three roles
// (maintainer/developer/watcher).
package githubres

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Backend is the minimal GitHub surface the resource service needs.
// A real implementation calls the GitHub REST API; the in-memory Fake is used
// for development and tests.
type Backend interface {
	Repo(owner, name string) (Repo, error)
	Branches(owner, name string) ([]Branch, error)
	Tags(owner, name string) ([]Tag, error)
	Protected(owner, name string) ([]Protection, error)
	CreateBranch(owner, name, branch, fromSHA string) error
	PushCommits(owner, name, branch, message string, files []FileChange) (string, error)
	DeleteBranch(owner, name, branch string) error
	ReadFile(owner, name, branch, path string) (string, error) // base64
	PRs(owner, name string) ([]PR, error)
	CreatePR(owner, name string, p NewPR) (PR, error)
	UpdatePR(owner, name string, number int, title, body string) (PR, error)
	CommentPR(owner, name string, number int, body string) (Comment, error)
	ClosePR(owner, name string, number int) (PR, error)
	ReviewPR(owner, name string, number int, event, body string) error
	MergePR(owner, name string, number int, method string) (PR, error)
	CreateTag(owner, name, tag, ref, message string) (Tag, error)
	DeleteTag(owner, name, tag string) error
	Runs(owner, name string) ([]ActionRun, error)
	TriggerRun(owner, name, workflow, ref string, inputs map[string]string) (ActionRun, error)
	CancelRun(owner, name string, runID int64) error
	Comments(owner, name string, number int) ([]Comment, error)
	Reviews(owner, name string, number int) ([]Review, error)
	Snapshot(owner, name string) (Snapshot, error)
	Issues(owner, name string) ([]Issue, error)
	Issue(owner, name string, number int) (Issue, error)
	CreateIssue(owner, name, title, body string) (Issue, error)
	CommentIssue(owner, name string, number int, body string) (Comment, error)
	SetIssueState(owner, name string, number int, state string) (Issue, error)
	IssueComments(owner, name string, number int) ([]Comment, error)
}

type Repo struct {
	Owner, Name, DefaultBranch string
	Description                string
}
type Branch struct {
	Name string `json:"name"`
	SHA  string `json:"sha"`
}
type Tag struct {
	Name string `json:"name"`
	SHA  string `json:"sha"`
}
type Protection struct {
	Branch string   `json:"branch"`
	Rules  []string `json:"rules"`
}
type FileChange struct {
	Path          string `json:"path" validate:"required,minlen=1"`
	Content       string `json:"content" validate:"optional"`
	ContentBase64 string `json:"content_base64" validate:"optional"`
	Delete        bool   `json:"delete" validate:"optional"`
}
type PR struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body,omitempty"`
	State     string `json:"state"` // open|closed|merged
	Head      string `json:"head"`
	Base      string `json:"base"`
	Author    string `json:"author,omitempty"` // principal-independent: branch/sha marker
	Draft     bool   `json:"draft,omitempty"`
	Mergeable bool   `json:"mergeable"`
	MergedBy  string `json:"merged_by,omitempty"`
	MergeSHA  string `json:"merge_sha,omitempty"`
	Comments  int    `json:"comments,omitempty"`
}
type Issue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body,omitempty"`
	State  string `json:"state"` // open|closed
	Author string `json:"author,omitempty"`
}

type Comment struct {
	ID     int64  `json:"id"`
	Author string `json:"author,omitempty"`
	Body   string `json:"body"`
	Kind   string `json:"kind,omitempty"` // comment|review
}
type Review struct {
	ID       int64  `json:"id"`
	Reviewer string `json:"reviewer,omitempty"`
	State    string `json:"state"`
	Body     string `json:"body,omitempty"`
}
type ActionRun struct {
	ID         int64  `json:"run_id"`
	Workflow   string `json:"workflow"`
	Ref        string `json:"ref"`
	Status     string `json:"status"`     // queued|in_progress|completed
	Conclusion string `json:"conclusion"` // success|failure|cancelled|...
	URL        string `json:"html_url,omitempty"`
	DurationS  int    `json:"duration_s,omitempty"`
	TriggerRef string `json:"-"`
}
type NewPR struct {
	Head  string `json:"head"`
	Base  string `json:"base"`
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	Draft bool   `json:"draft,omitempty"`
}

// ---------------- Fake backend (in-memory, for dev/tests) ----------------

type Fake struct {
	mu       sync.Mutex
	repos    map[string]*fakeRepo
	nextPR   int
	nextRun  int64
	nextCmt  int64
	runDelay time.Duration // how long a triggered run stays "in_progress"
}

type fakeRepo struct {
	repo       Repo
	branches   map[string]string // branch -> sha
	owned      map[string]string // branch -> owner principal marker ("" = unowned)
	tags       map[string]string
	protected  map[string][]string
	prs        map[int]*PR
	comments   map[int][]Comment
	reviews    map[int][]Review
	runs       map[int64]*ActionRun
	runStarted map[int64]time.Time
	issues     map[int]*Issue
	issueCmts  map[int][]Comment
	nextIssue  int
}

func NewFake() *Fake {
	return &Fake{repos: map[string]*fakeRepo{}, nextPR: 0, nextRun: 1000, runDelay: 1500 * time.Millisecond}
}

func (f *Fake) SetRunDelay(d time.Duration) { f.mu.Lock(); f.runDelay = d; f.mu.Unlock() }

// Seed adds/updates a repo with a default branch and protection rules.
func (f *Fake) Seed(owner, name, defaultBranch string, protected ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := owner + "/" + name
	r := f.repos[key]
	if r == nil {
		r = &fakeRepo{repo: Repo{Owner: owner, Name: name, DefaultBranch: defaultBranch},
			branches: map[string]string{}, tags: map[string]string{}, protected: map[string][]string{},
			prs: map[int]*PR{}, comments: map[int][]Comment{}, reviews: map[int][]Review{},
			runs: map[int64]*ActionRun{}, runStarted: map[int64]time.Time{}, owned: map[string]string{},
			issues: map[int]*Issue{}, issueCmts: map[int][]Comment{}}
		f.repos[key] = r
	}
	if _, ok := r.branches[defaultBranch]; !ok {
		r.branches[defaultBranch] = shaFor(key, defaultBranch)
	}
	for _, p := range protected {
		r.protected[p] = []string{"no-force-push", "require-pr"}
	}
}

func (f *Fake) key(owner, name string) string { return owner + "/" + name }

func (f *Fake) get(owner, name string) (*fakeRepo, error) {
	r := f.repos[f.key(owner, name)]
	if r == nil {
		return nil, fmt.Errorf("repo %s/%s not found", owner, name)
	}
	return r, nil
}

func shaFor(parts ...string) string {
	s := strings.Join(parts, "|")
	h := uint64(1469598103934665603)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return fmt.Sprintf("%016x%016x", h, uint64(len(s))*2654435761+uint64(time.Now().UnixNano()))
}

func (f *Fake) Repo(owner, name string) (Repo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return Repo{}, err
	}
	return r.repo, nil
}

func (f *Fake) Branches(owner, name string) ([]Branch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]Branch, 0, len(r.branches))
	for b, sha := range r.branches {
		out = append(out, Branch{Name: b, SHA: sha})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (f *Fake) Tags(owner, name string) ([]Tag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]Tag, 0, len(r.tags))
	for t, sha := range r.tags {
		out = append(out, Tag{Name: t, SHA: sha})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (f *Fake) Protected(owner, name string) ([]Protection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]Protection, 0, len(r.protected))
	for b, rules := range r.protected {
		out = append(out, Protection{Branch: b, Rules: append([]string(nil), rules...)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Branch < out[j].Branch })
	return out, nil
}

func (f *Fake) CreateBranch(owner, name, branch, fromSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return err
	}
	if _, exists := r.branches[branch]; exists {
		return fmt.Errorf("branch %s already exists", branch)
	}
	sha := fromSHA
	if sha == "" {
		sha = r.branches[r.repo.DefaultBranch]
	}
	r.branches[branch] = sha
	return nil
}

func (f *Fake) PushCommits(owner, name, branch, message string, files []FileChange) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return "", err
	}
	if _, ok := r.branches[branch]; !ok {
		return "", fmt.Errorf("branch %s not found", branch)
	}
	sha := shaFor(owner, name, branch, message, fmt.Sprint(time.Now().UnixNano()))
	r.branches[branch] = sha
	return sha, nil
}

func (f *Fake) DeleteBranch(owner, name, branch string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return err
	}
	if _, ok := r.branches[branch]; !ok {
		return fmt.Errorf("branch %s not found", branch)
	}
	delete(r.branches, branch)
	delete(r.owned, branch)
	return nil
}

func (f *Fake) ReadFile(owner, name, branch, path string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return "", err
	}
	if _, ok := r.branches[branch]; !ok {
		return "", fmt.Errorf("branch %s not found", branch)
	}
	return "aGVsbG8gZnJvbSAi + path", nil
}

func (f *Fake) PRs(owner, name string) ([]PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]PR, 0, len(r.prs))
	for _, p := range r.prs {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

func (f *Fake) CreatePR(owner, name string, np NewPR) (PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return PR{}, err
	}
	if _, ok := r.branches[np.Head]; !ok {
		return PR{}, fmt.Errorf("head branch %s not found", np.Head)
	}
	if _, ok := r.branches[np.Base]; !ok {
		return PR{}, fmt.Errorf("base branch %s not found", np.Base)
	}
	f.nextPR++
	p := &PR{Number: f.nextPR, Title: np.Title, Body: np.Body, State: "open", Head: np.Head, Base: np.Base,
		Author: "branch:" + np.Head, Draft: np.Draft, Mergeable: !np.Draft}
	r.prs[p.Number] = p
	return *p, nil
}

func (f *Fake) UpdatePR(owner, name string, number int, title, body string) (PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return PR{}, err
	}
	p := r.prs[number]
	if p == nil {
		return PR{}, fmt.Errorf("pr #%d not found", number)
	}
	if title != "" {
		p.Title = title
	}
	if body != "" {
		p.Body = body
	}
	return *p, nil
}

func (f *Fake) CommentPR(owner, name string, number int, body string) (Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return Comment{}, err
	}
	p := r.prs[number]
	if p == nil {
		return Comment{}, fmt.Errorf("pr #%d not found", number)
	}
	f.nextCmt++
	c := Comment{ID: f.nextCmt, Body: body, Kind: "comment"}
	r.comments[number] = append(r.comments[number], c)
	p.Comments++
	return c, nil
}

func (f *Fake) ClosePR(owner, name string, number int) (PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return PR{}, err
	}
	p := r.prs[number]
	if p == nil {
		return PR{}, fmt.Errorf("pr #%d not found", number)
	}
	if p.State == "merged" {
		return PR{}, fmt.Errorf("pr #%d already merged", number)
	}
	p.State = "closed"
	return *p, nil
}

func (f *Fake) ReviewPR(owner, name string, number int, event, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return err
	}
	p := r.prs[number]
	if p == nil {
		return fmt.Errorf("pr #%d not found", number)
	}
	f.nextCmt++
	rv := Review{ID: f.nextCmt, State: event, Body: body}
	r.reviews[number] = append(r.reviews[number], rv)
	return nil
}

func (f *Fake) MergePR(owner, name string, number int, method string) (PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return PR{}, err
	}
	p := r.prs[number]
	if p == nil {
		return PR{}, fmt.Errorf("pr #%d not found", number)
	}
	if p.State != "open" {
		return PR{}, fmt.Errorf("pr #%d is %s", number, p.State)
	}
	if p.Draft {
		return PR{}, fmt.Errorf("pr #%d is a draft", number)
	}
	sha := shaFor(owner, name, "merge", fmt.Sprint(number), fmt.Sprint(time.Now().UnixNano()))
	r.branches[p.Base] = sha
	p.State = "merged"
	p.MergedBy = method // marker; role-level
	p.MergeSHA = sha
	return *p, nil
}

func (f *Fake) CreateTag(owner, name, tag, ref, message string) (Tag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return Tag{}, err
	}
	if _, exists := r.tags[tag]; exists {
		return Tag{}, fmt.Errorf("tag %s already exists", tag)
	}
	sha := r.branches[ref]
	if sha == "" {
		sha = ref
	}
	r.tags[tag] = sha
	return Tag{Name: tag, SHA: sha}, nil
}

func (f *Fake) DeleteTag(owner, name, tag string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return err
	}
	if _, ok := r.tags[tag]; !ok {
		return fmt.Errorf("tag %s not found", tag)
	}
	delete(r.tags, tag)
	return nil
}

func (f *Fake) Runs(owner, name string) ([]ActionRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return nil, err
	}
	f.advanceRunsLocked(r)
	out := make([]ActionRun, 0, len(r.runs))
	for _, run := range r.runs {
		out = append(out, *run)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *Fake) advanceRunsLocked(r *fakeRepo) {
	for id, run := range r.runs {
		if run.Status == "completed" {
			continue
		}
		st := r.runStarted[id]
		if time.Since(st) > f.runDelay {
			run.Status = "completed"
			run.Conclusion = "success"
			run.DurationS = int(time.Since(st).Seconds())
		}
	}
}

func (f *Fake) TriggerRun(owner, name, workflow, ref string, inputs map[string]string) (ActionRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return ActionRun{}, err
	}
	if _, ok := r.branches[ref]; !ok {
		if _, ok2 := r.tags[ref]; !ok2 {
			return ActionRun{}, fmt.Errorf("ref %s not found", ref)
		}
	}
	f.nextRun++
	run := &ActionRun{ID: f.nextRun, Workflow: workflow, Ref: ref, Status: "in_progress",
		URL: fmt.Sprintf("https://github.com/%s/%s/actions/runs/%d", owner, name, f.nextRun)}
	r.runs[run.ID] = run
	r.runStarted[run.ID] = time.Now()
	return *run, nil
}

func (f *Fake) CancelRun(owner, name string, runID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return err
	}
	run := r.runs[runID]
	if run == nil {
		return fmt.Errorf("run %d not found", runID)
	}
	if run.Status != "completed" {
		run.Status = "completed"
		run.Conclusion = "cancelled"
	}
	return nil
}

func (f *Fake) Comments(owner, name string, number int) ([]Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return nil, err
	}
	return append([]Comment(nil), r.comments[number]...), nil
}

func (f *Fake) Reviews(owner, name string, number int) ([]Review, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return nil, err
	}
	return append([]Review(nil), r.reviews[number]...), nil
}

// Snapshot is used by the poller.
type Snapshot struct {
	Branches  map[string]string // branch -> sha
	Tags      map[string]string
	Protected map[string][]string
	PRs       map[int]PR
	Runs      map[int64]ActionRun
}

func (f *Fake) Snapshot(owner, name string) (Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return Snapshot{}, err
	}
	f.advanceRunsLocked(r)
	s := Snapshot{Branches: map[string]string{}, Tags: map[string]string{}, Protected: map[string][]string{},
		PRs: map[int]PR{}, Runs: map[int64]ActionRun{}}
	for b, sha := range r.branches {
		s.Branches[b] = sha
	}
	for t, sha := range r.tags {
		s.Tags[t] = sha
	}
	for b, rules := range r.protected {
		s.Protected[b] = append([]string(nil), rules...)
	}
	for n, p := range r.prs {
		s.PRs[n] = *p
	}
	for id, run := range r.runs {
		s.Runs[id] = *run
	}
	return s, nil
}

var _ = context.Background

// ---------------- issues (Fake) ----------------

func (f *Fake) Issues(owner, name string) ([]Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return nil, err
	}
	out := make([]Issue, 0, len(r.issues))
	for _, it := range r.issues {
		out = append(out, *it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

func (f *Fake) Issue(owner, name string, number int) (Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return Issue{}, err
	}
	it := r.issues[number]
	if it == nil {
		return Issue{}, fmt.Errorf("issue #%d not found", number)
	}
	return *it, nil
}

func (f *Fake) CreateIssue(owner, name, title, body string) (Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return Issue{}, err
	}
	r.nextIssue++
	it := &Issue{Number: r.nextIssue, Title: title, Body: body, State: "open"}
	r.issues[it.Number] = it
	return *it, nil
}

func (f *Fake) CommentIssue(owner, name string, number int, body string) (Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return Comment{}, err
	}
	if r.issues[number] == nil {
		return Comment{}, fmt.Errorf("issue #%d not found", number)
	}
	f.nextCmt++
	c := Comment{ID: f.nextCmt, Body: body, Kind: "comment"}
	r.issueCmts[number] = append(r.issueCmts[number], c)
	return c, nil
}

func (f *Fake) SetIssueState(owner, name string, number int, state string) (Issue, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return Issue{}, err
	}
	it := r.issues[number]
	if it == nil {
		return Issue{}, fmt.Errorf("issue #%d not found", number)
	}
	it.State = state
	return *it, nil
}

func (f *Fake) IssueComments(owner, name string, number int) ([]Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(owner, name)
	if err != nil {
		return nil, err
	}
	return append([]Comment(nil), r.issueCmts[number]...), nil
}
