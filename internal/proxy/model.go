package proxy

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Backend is the minimal GitHub surface the ARP resource service needs
// (kept in sync with githubres.Backend). The Store implements it directly.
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
	Author    string `json:"author,omitempty"`
	Draft     bool   `json:"draft,omitempty"`
	Mergeable bool   `json:"mergeable"`
	MergedBy  string `json:"merged_by,omitempty"`
	MergeSHA  string `json:"merge_sha,omitempty"`
	Comments  int    `json:"comments,omitempty"`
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
	ID            int64  `json:"run_id"`
	Workflow      string `json:"workflow"`
	Ref           string `json:"ref"`
	Status        string `json:"status"`     // queued|in_progress|completed
	Conclusion    string `json:"conclusion"` // success|failure|cancelled|...
	URL           string `json:"html_url,omitempty"`
	DurationS     int    `json:"duration_s,omitempty"`
	UpstreamRunID int64  `json:"upstream_run_id,omitempty"`
	Attempt       int    `json:"attempt,omitempty"`
	SyncState     string `json:"-"`
	TriggerRef    string `json:"-"`
}
type NewPR struct {
	Head  string `json:"head"`
	Base  string `json:"base"`
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	Draft bool   `json:"draft,omitempty"`
}
type Snapshot struct {
	Branches  map[string]string
	Tags      map[string]string
	Protected map[string][]string
	PRs       map[int]PR
	Runs      map[int64]ActionRun
}

// Actor carries the calling subaccount so the store can record authorship and
// ownership (never visible to ARP callers; default "" = maintainer/system).
type Actor struct{ Name, Role string }

// --- repository operations ---

func (s *Store) Repo2(owner, name string) (Repo, error) {
	var r Repo
	err := s.DB.QueryRow(`SELECT owner,name,default_branch,description FROM repos WHERE owner=? AND name=?`, owner, name).
		Scan(&r.Owner, &r.Name, &r.DefaultBranch, &r.Description)
	if err != nil {
		return Repo{}, fmt.Errorf("repo %s/%s not found", owner, name)
	}
	return r, nil
}

// SeedSource creates a repo with an explicit source ("local" = created via
// proxy; "upstream"/"mirror" = external, subject to the whitelist policy).
func (s *Store) SeedSource(owner, name, defaultBranch, description, source string, protected ...string) error {
	return s.SeedSourceAs(owner, name, defaultBranch, description, source, "", protected...)
}

// SeedSourceAs is SeedSource with an explicit creator (used as the identity of
// the initial README commit).
func (s *Store) SeedSourceAs(owner, name, defaultBranch, description, source, creator string, protected ...string) error {
	if err := s.SeedAs(owner, name, defaultBranch, description, creator, protected...); err != nil {
		return err
	}
	if source != "" && source != "local" {
		_, err := s.DB.Exec(`UPDATE repos SET source=? WHERE owner=? AND name=?`, source, owner, name)
		return err
	}
	return nil
}

// Seed creates a repo (and its bare git repository) with a default branch.
func (s *Store) Seed(owner, name, defaultBranch, description string, protected ...string) error {
	return s.SeedAs(owner, name, defaultBranch, description, "", protected...)
}

// SeedAs creates a repo whose initial commit is authored by creator (defaults
// to "maintainer" when empty).
func (s *Store) SeedAs(owner, name, defaultBranch, description, creator string, protected ...string) error {
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	if creator == "" {
		creator = "maintainer"
	}
	prot, _ := json.Marshal(append([]string(nil), protected...))
	var existing string
	err := s.DB.QueryRow(`SELECT default_branch FROM repos WHERE owner=? AND name=?`, owner, name).Scan(&existing)
	if err == nil {
		// update protection only
		_, e := s.DB.Exec(`UPDATE repos SET protected_json=? WHERE owner=? AND name=?`, string(prot), owner, name)
		return e
	}
	if _, err := s.DB.Exec(`INSERT INTO repos(owner,name,default_branch,description,protected_json) VALUES(?,?,?,?,?)`,
		owner, name, defaultBranch, description, string(prot)); err != nil {
		return err
	}
	if err := InitRepo(s.RepoDir(owner, name), defaultBranch, creator, description); err != nil {
		return err
	}
	s.SeedDefaultLabels(owner, name)
	// The repo creator owns the default branch (so a developer who created the
	// repo can push to its default branch, while other developers cannot).
	if creator != "" && creator != "maintainer" && creator != "admin" {
		s.SetBranchOwner(owner, name, defaultBranch, creator)
	}
	return nil
}

func (s *Store) repoProtected(owner, name string) map[string][]string {
	out := map[string][]string{}
	var raw string
	if err := s.DB.QueryRow(`SELECT protected_json FROM repos WHERE owner=? AND name=?`, owner, name).Scan(&raw); err != nil {
		return out
	}
	var pats []string
	_ = json.Unmarshal([]byte(raw), &pats)
	for _, p := range pats {
		out[p] = []string{"no-force-push", "require-pr"}
	}
	return out
}

func (s *Store) Repo(owner, name string) (Repo, error) { return s.Repo2(owner, name) }

func (s *Store) Branches(owner, name string) ([]Branch, error) {
	if _, err := s.Repo2(owner, name); err != nil {
		return nil, err
	}
	refs, err := ListRefs(s.RepoDir(owner, name))
	if err != nil {
		return nil, err
	}
	out := make([]Branch, 0, len(refs))
	for b, sha := range refs {
		out = append(out, Branch{Name: b, SHA: sha})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Store) Tags(owner, name string) ([]Tag, error) {
	if _, err := s.Repo2(owner, name); err != nil {
		return nil, err
	}
	refs, err := ListTagRefs(s.RepoDir(owner, name))
	if err != nil {
		return nil, err
	}
	out := make([]Tag, 0, len(refs))
	for t, sha := range refs {
		out = append(out, Tag{Name: t, SHA: sha})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Store) Protected(owner, name string) ([]Protection, error) {
	if _, err := s.Repo2(owner, name); err != nil {
		return nil, err
	}
	m := s.repoProtected(owner, name)
	out := make([]Protection, 0, len(m))
	for b, r := range m {
		out = append(out, Protection{Branch: b, Rules: r})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Branch < out[j].Branch })
	return out, nil
}

// SetBranchOwner records that branch was created via this service by principal.
func (s *Store) SetBranchOwner(owner, name, branch, principal string) {
	_, _ = s.DB.Exec(`INSERT INTO branches_owner(owner,name,branch,principal) VALUES(?,?,?,?)
		ON CONFLICT(owner,name,branch) DO UPDATE SET principal=excluded.principal`, owner, name, branch, principal)
}

func (s *Store) BranchOwner(owner, name, branch string) string {
	var p string
	_ = s.DB.QueryRow(`SELECT principal FROM branches_owner WHERE owner=? AND name=? AND branch=?`, owner, name, branch).Scan(&p)
	return p
}

func (s *Store) CreateBranch(owner, name, branch, fromSHA string) error {
	if err := s.checkWritable(owner, name); err != nil {
		return err
	}

	dir := s.RepoDir(owner, name)
	if RefSHA(dir, "refs/heads/"+branch) != "" {
		return fmt.Errorf("branch %s already exists", branch)
	}
	if fromSHA == "" {
		r, _ := s.Repo2(owner, name)
		fromSHA = RefSHA(dir, "refs/heads/"+r.DefaultBranch)
	}
	if err := CreateBranch(dir, branch, fromSHA, "maintainer"); err != nil {
		return err
	}
	return nil
}

func (s *Store) PushCommits(owner, name, branch, message string, files []FileChange) (string, error) {
	return s.PushCommitsAs(owner, name, branch, message, files, "maintainer")
}

func (s *Store) PushCommitsAs(owner, name, branch, message string, files []FileChange, author string) (string, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return "", err
	}

	dir := s.RepoDir(owner, name)
	if RefSHA(dir, "refs/heads/"+branch) == "" {
		return "", fmt.Errorf("branch %s not found", branch)
	}
	var ops []FileOp
	for _, f := range files {
		if f.Delete {
			ops = append(ops, FileOp{Path: f.Path, Delete: true})
			continue
		}
		var data []byte
		if f.ContentBase64 != "" {
			d, err := base64.StdEncoding.DecodeString(f.ContentBase64)
			if err != nil {
				return "", fmt.Errorf("bad base64 for %s: %w", f.Path, err)
			}
			data = d
		} else {
			data = []byte(f.Content)
		}
		ops = append(ops, FileOp{Path: f.Path, Data: data})
	}
	if author == "" {
		author = "maintainer"
	}
	return CommitFiles(dir, branch, message, author, ops, "")
}

func (s *Store) DeleteBranch(owner, name, branch string) error {
	if err := s.checkWritable(owner, name); err != nil {
		return err
	}

	dir := s.RepoDir(owner, name)
	if RefSHA(dir, "refs/heads/"+branch) == "" {
		return fmt.Errorf("branch %s not found", branch)
	}
	if err := DeleteBranch(dir, branch, "maintainer"); err != nil {
		return err
	}
	_, _ = s.DB.Exec(`DELETE FROM branches_owner WHERE owner=? AND name=? AND branch=?`, owner, name, branch)
	return nil
}

func (s *Store) ReadFile(owner, name, branch, path string) (string, error) {
	dir := s.RepoDir(owner, name)
	if RefSHA(dir, "refs/heads/"+branch) == "" {
		return "", fmt.Errorf("branch %s not found", branch)
	}
	data, err := ReadFileAt(dir, branch, path)
	if err != nil {
		return "", fmt.Errorf("file not found: %s@%s", path, branch)
	}
	return base64.StdEncoding.EncodeToString(data), nil
}

// --- PRs ---

func (s *Store) PRs(owner, name string) ([]PR, error) {
	if _, err := s.Repo2(owner, name); err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(`SELECT p.number,p.title,p.body,p.state,p.head,p.base,p.author,p.draft,p.mergeable,p.merged_by,p.merge_sha,
		(SELECT COUNT(*) FROM comments c WHERE c.owner=p.owner AND c.name=p.name AND c.pr_number=p.number)
		FROM prs p WHERE p.owner=? AND p.name=? ORDER BY p.number`, owner, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PR
	for rows.Next() {
		var p PR
		var draft, mergeable int
		if err := rows.Scan(&p.Number, &p.Title, &p.Body, &p.State, &p.Head, &p.Base, &p.Author, &draft, &mergeable, &p.MergedBy, &p.MergeSHA, &p.Comments); err != nil {
			return nil, err
		}
		p.Draft = draft != 0
		p.Mergeable = mergeable != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) CreatePR(owner, name string, np NewPR) (PR, error) {
	return s.CreatePRAs(owner, name, np, "")
}

func (s *Store) CreatePRAs(owner, name string, np NewPR, author string) (PR, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return PR{}, err
	}

	dir := s.RepoDir(owner, name)
	if RefSHA(dir, "refs/heads/"+np.Head) == "" {
		return PR{}, fmt.Errorf("head branch %q not found", np.Head)
	}
	if RefSHA(dir, "refs/heads/"+np.Base) == "" {
		return PR{}, fmt.Errorf("base branch %q not found", np.Base)
	}
	n, err := s.nextCounter(owner, name, "pr")
	if err != nil {
		return PR{}, err
	}
	draft := 0
	if np.Draft {
		draft = 1
	}
	if author == "" {
		author = "branch:" + np.Head
	}
	if _, err := s.DB.Exec(`INSERT INTO prs(owner,name,number,title,body,state,head,base,author,draft) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		owner, name, n, np.Title, np.Body, "open", np.Head, np.Base, author, draft); err != nil {
		return PR{}, err
	}
	pr := PR{Number: n, Title: np.Title, Body: np.Body, State: "open", Head: np.Head, Base: np.Base, Author: author, Draft: np.Draft, Mergeable: true}
	return pr, nil
}

func (s *Store) prGet(owner, name string, number int) (PR, error) {
	var p PR
	var draft, mergeable int
	err := s.DB.QueryRow(`SELECT number,title,body,state,head,base,author,draft,mergeable,merged_by,merge_sha FROM prs WHERE owner=? AND name=? AND number=?`, owner, name, number).
		Scan(&p.Number, &p.Title, &p.Body, &p.State, &p.Head, &p.Base, &p.Author, &draft, &mergeable, &p.MergedBy, &p.MergeSHA)
	if err != nil {
		return PR{}, fmt.Errorf("pr #%d not found", number)
	}
	p.Draft = draft != 0
	p.Mergeable = mergeable != 0
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM comments WHERE owner=? AND name=? AND pr_number=?`, owner, name, number).Scan(&p.Comments)
	return p, nil
}

func (s *Store) UpdatePR(owner, name string, number int, title, body string) (PR, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return PR{}, err
	}

	p, err := s.prGet(owner, name, number)
	if err != nil {
		return PR{}, err
	}
	if title != "" {
		p.Title = title
	}
	if body != "" {
		p.Body = body
	}
	_, err = s.DB.Exec(`UPDATE prs SET title=?, body=?, updated_at=? WHERE owner=? AND name=? AND number=?`, p.Title, p.Body, nowRFC(), owner, name, number)
	return p, err
}

func (s *Store) CommentPR(owner, name string, number int, body string) (Comment, error) {
	return s.CommentPRAs(owner, name, number, body, "")
}

// CommentPRAs records a PR comment with the author subaccount login.
func (s *Store) CommentPRAs(owner, name string, number int, body, author string) (Comment, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return Comment{}, err
	}

	if _, err := s.prGet(owner, name, number); err != nil {
		return Comment{}, err
	}
	res, err := s.DB.Exec(`INSERT INTO comments(owner,name,pr_number,author,body,kind) VALUES(?,?,?,?,?, 'comment')`, owner, name, number, author, body)
	if err != nil {
		return Comment{}, err
	}
	id, _ := res.LastInsertId()
	return Comment{ID: id, Author: author, Body: body, Kind: "comment"}, nil
}

func (s *Store) ClosePR(owner, name string, number int) (PR, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return PR{}, err
	}

	p, err := s.prGet(owner, name, number)
	if err != nil {
		return PR{}, err
	}
	if p.State == "merged" {
		return PR{}, fmt.Errorf("pr #%d already merged", number)
	}
	p.State = "closed"
	_, err = s.DB.Exec(`UPDATE prs SET state='closed', updated_at=? WHERE owner=? AND name=? AND number=?`, nowRFC(), owner, name, number)
	return p, err
}

func (s *Store) ReviewPR(owner, name string, number int, event, body string) error {
	return s.ReviewPRAs(owner, name, number, event, body, "")
}

// ReviewPRAs records a review with the reviewer subaccount login.
func (s *Store) ReviewPRAs(owner, name string, number int, event, body, reviewer string) error {
	if err := s.checkWritable(owner, name); err != nil {
		return err
	}

	if _, err := s.prGet(owner, name, number); err != nil {
		return err
	}
	_, err := s.DB.Exec(`INSERT INTO reviews(owner,name,pr_number,reviewer,state,body) VALUES(?,?,?,?,?,?)`, owner, name, number, reviewer, event, body)
	return err
}

func (s *Store) MergePR(owner, name string, number int, method string) (PR, error) {
	return s.MergePRAs(owner, name, number, method, "")
}

// MergePRAs merges a PR recording the acting subaccount as merged_by and as
// the author/committer of a generated merge commit.
func (s *Store) MergePRAs(owner, name string, number int, method, actor string) (PR, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return PR{}, err
	}

	p, err := s.prGet(owner, name, number)
	if err != nil {
		return PR{}, err
	}
	if p.State != "open" {
		return PR{}, fmt.Errorf("pr #%d is %s", number, p.State)
	}
	if p.Draft {
		return PR{}, fmt.Errorf("pr #%d is a draft", number)
	}
	if method == "" {
		method = "merge"
	}
	if actor == "" {
		actor = "maintainer"
	}
	sha, err := MergeBranch(s.RepoDir(owner, name), p.Base, p.Head, method, actor)
	if err != nil {
		return PR{}, err
	}
	p.State = "merged"
	p.MergedBy = actor
	p.MergeSHA = sha
	if _, err := s.DB.Exec(`UPDATE prs SET state='merged', merge_sha=?, method=?, merged_by=?, updated_at=? WHERE owner=? AND name=? AND number=?`,
		sha, method, actor, nowRFC(), owner, name, number); err != nil {
		return PR{}, err
	}
	return p, nil
}

func (s *Store) CreateTag(owner, name, tag, ref, message string) (Tag, error) {
	return s.CreateTagAs(owner, name, tag, ref, message, "")
}

// CreateTagAs creates a tag recording the acting subaccount as author.
func (s *Store) CreateTagAs(owner, name, tag, ref, message, actor string) (Tag, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return Tag{}, err
	}

	if actor == "" {
		actor = "maintainer"
	}
	sha, err := CreateTag(s.RepoDir(owner, name), tag, ref, actor)
	if err != nil {
		return Tag{}, err
	}
	return Tag{Name: tag, SHA: sha}, nil
}

func (s *Store) DeleteTag(owner, name, tag string) error {
	if err := s.checkWritable(owner, name); err != nil {
		return err
	}

	return DeleteTag(s.RepoDir(owner, name), tag, "maintainer")
}

func (s *Store) Comments(owner, name string, number int) ([]Comment, error) {
	rows, err := s.DB.Query(`SELECT id,author,body,kind FROM comments WHERE owner=? AND name=? AND pr_number=? ORDER BY id`, owner, name, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Comment
	for rows.Next() {
		var c Comment
		if err := rows.Scan(&c.ID, &c.Author, &c.Body, &c.Kind); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) Reviews(owner, name string, number int) ([]Review, error) {
	rows, err := s.DB.Query(`SELECT id,reviewer,state,body FROM reviews WHERE owner=? AND name=? AND pr_number=? ORDER BY id`, owner, name, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Review
	for rows.Next() {
		var r Review
		if err := rows.Scan(&r.ID, &r.Reviewer, &r.State, &r.Body); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- actions (records only; the outbound worker dispatches/polls GitHub) ---

func (s *Store) Runs(owner, name string) ([]ActionRun, error) {
	if _, err := s.Repo2(owner, name); err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(`SELECT id,workflow,ref,status,conclusion,url,duration_s,upstream_run_id,attempt,sync_state FROM action_runs WHERE owner=? AND name=? ORDER BY id`, owner, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ActionRun
	for rows.Next() {
		var r ActionRun
		if err := rows.Scan(&r.ID, &r.Workflow, &r.Ref, &r.Status, &r.Conclusion, &r.URL, &r.DurationS, &r.UpstreamRunID, &r.Attempt, &r.SyncState); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) TriggerRun(owner, name, workflow, ref string, inputs map[string]string) (ActionRun, error) {
	return s.TriggerRunAs(owner, name, workflow, ref, inputs, "")
}

func (s *Store) TriggerRunAs(owner, name, workflow, ref string, inputs map[string]string, actor string) (ActionRun, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return ActionRun{}, err
	}

	dir := s.RepoDir(owner, name)
	if _, err := s.Repo2(owner, name); err != nil {
		return ActionRun{}, err
	}
	if RefSHA(dir, "refs/heads/"+ref) == "" && RefSHA(dir, "refs/tags/"+ref) == "" {
		return ActionRun{}, fmt.Errorf("ref %s not found", ref)
	}
	in, _ := json.Marshal(inputs)
	if inputs == nil {
		in = []byte("{}")
	}
	// Let SQLite assign the global run id: action_runs.id is the primary key
	// shared across repositories, so per-repo counters would collide.
	res, err := s.DB.Exec(`INSERT INTO action_runs(owner,name,workflow,ref,head_sha,status,actor,inputs_json,created_at,sync_state)
		VALUES(?,?,?,?,?,?,?,?,?, 'pending_dispatch')`,
		owner, name, workflow, ref, RefSHA(dir, "refs/heads/"+ref), "queued", actor, string(in), nowRFC())
	if err != nil {
		return ActionRun{}, err
	}
	n, _ := res.LastInsertId()
	if _, err := s.DB.Exec(`INSERT INTO outbox(kind,payload_json,created_at) VALUES('dispatch',?,?)`,
		fmt.Sprintf(`{"run_id":%d,"owner":%q,"name":%q,"workflow":%q,"ref":%q}`, n, owner, name, workflow, ref), nowRFC()); err != nil {
		return ActionRun{}, err
	}
	return ActionRun{ID: n, Workflow: workflow, Ref: ref, Status: "queued"}, nil
}

func (s *Store) CancelRun(owner, name string, runID int64) error {
	if err := s.checkWritable(owner, name); err != nil {
		return err
	}

	res, err := s.DB.Exec(`UPDATE action_runs SET status='completed', conclusion='cancelled', completed_at=? WHERE owner=? AND name=? AND id=? AND status!='completed'`,
		nowRFC(), owner, name, runID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		if err := s.DB.QueryRow(`SELECT id FROM action_runs WHERE owner=? AND name=? AND id=?`, owner, name, runID).Scan(new(int)); err != nil {
			return fmt.Errorf("run %d not found", runID)
		}
	}
	_, _ = s.DB.Exec(`INSERT INTO outbox(kind,payload_json,created_at) VALUES('cancel',?,?)`,
		fmt.Sprintf(`{"run_id":%d,"owner":%q,"name":%q}`, runID, owner, name), nowRFC())
	return nil
}

func (s *Store) Snapshot(owner, name string) (Snapshot, error) {
	snap := Snapshot{Branches: map[string]string{}, Tags: map[string]string{}, Protected: s.repoProtected(owner, name), PRs: map[int]PR{}, Runs: map[int64]ActionRun{}}
	brs, err := s.Branches(owner, name)
	if err != nil {
		return snap, err
	}
	for _, b := range brs {
		snap.Branches[b.Name] = b.SHA
	}
	tags, _ := s.Tags(owner, name)
	for _, t := range tags {
		snap.Tags[t.Name] = t.SHA
	}
	prs, _ := s.PRs(owner, name)
	for _, p := range prs {
		snap.PRs[p.Number] = p
	}
	runs, _ := s.Runs(owner, name)
	for _, r := range runs {
		snap.Runs[r.ID] = r
	}
	return snap, nil
}

// Events returns events newer than since (seq) for a resource id (or all when rid="").
func (s *Store) Events(since int64, rid string, limit int) ([]map[string]any, int64, error) {
	if limit <= 0 {
		limit = 200
	}
	q := `SELECT seq,resource_type,resource_id,event_type,payload_json,created_at FROM events WHERE seq>?`
	args := []any{since}
	if rid != "" {
		q += ` AND resource_id=?`
		args = append(args, rid)
	}
	q += ` ORDER BY seq LIMIT ?`
	args = append(args, limit)
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, since, err
	}
	defer rows.Close()
	var out []map[string]any
	maxSeq := since
	for rows.Next() {
		var seq int64
		var rt, rid2, ev, pj, at string
		if err := rows.Scan(&seq, &rt, &rid2, &ev, &pj, &at); err != nil {
			return nil, since, err
		}
		if seq > maxSeq {
			maxSeq = seq
		}
		var payload any
		_ = json.Unmarshal([]byte(pj), &payload)
		out = append(out, map[string]any{"seq": seq, "resource_type": rt, "resource_id": rid2, "event_type": ev, "payload": payload, "created_at": at})
	}
	return out, maxSeq, rows.Err()
}

// ensure strings import used
var _ = strings.TrimSpace
