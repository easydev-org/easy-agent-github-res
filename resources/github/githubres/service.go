package githubres

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/easydev-org/easy-agent-core/arp"
)

const (
	ServiceID  = "github-res"
	RepoType   = "github.repo"
	BranchType = "github.branch"
	PRType     = "github.pr"
	IssueType  = "github.issue"
)

// Resource id conventions:
//
//	github.repo/<owner>/<repo>              repo resource; its role is maintainer|developer|watcher
//	github.branch/<owner>/<repo>/<branch>   a branch resource (added to its creator's account)
//	github.pr/<owner>/<repo>/<number>       a PR resource (added to its opener's account)
//	github.issue/<owner>/<repo>/<number>    an issue resource (added to its author's account)
//
// The provider never sees agent ids: core binds each (agent, service) to one
// account id, injects it into every invoke, and the SDK resolves ctx.Role from
// the account's resource list in the AccountStore. Ownership ("my branches")
// is tracked per account id too, so two accounts sharing a repo never see or
// modify each other's objects.
type Service struct {
	be     Backend
	svc    *arp.Service
	poller *Poller

	mu        sync.Mutex
	repos     map[string]*repoState // "owner/repo" -> state
	branches  map[string][]string   // account_id + "\x00" + repo_resource_id -> branches created via this service by that account
	protSetup map[string][]string
}

type repoState struct {
	owner, name  string
	protected    []string
	lastSnapshot Snapshot
	initialized  bool
}

// Options configure the service.
type Options struct {
	Backend    Backend // nil = Fake
	PollEvery  time.Duration
	RunPoll    time.Duration // run_action polling interval (default 800ms)
	RunMaxWait time.Duration
	Log        *slog.Logger
}

func New(opt Options) *Service {
	if opt.Backend == nil {
		opt.Backend = NewFake()
	}
	if opt.PollEvery <= 0 {
		opt.PollEvery = 15 * time.Second
	}
	if opt.RunPoll <= 0 {
		opt.RunPoll = 800 * time.Millisecond
	}
	if opt.RunMaxWait <= 0 {
		opt.RunMaxWait = 30 * time.Minute
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	s := &Service{be: opt.Backend, repos: map[string]*repoState{},
		branches: map[string][]string{}, protSetup: map[string][]string{}}
	s.poller = NewPoller(s, opt.PollEvery, opt.Log)
	svc := arp.New(ServiceID, "0.0.1")
	svc.Description = "GitHub repository resource service: branches, PRs, tags, actions with maintainer/developer/watcher roles."

	svc.Resource(arp.ResourceType{Type: RepoType, Stateful: true,
		Description: "A GitHub repository. Resource id: github.repo/<owner>/<repo>."})
	svc.Roles(RepoType, map[string]arp.Role{
		"maintainer": {Level: 30, Description: "listen to all events; merge PRs, create/delete tags, run actions, delete branches; cannot push protected branches and cannot modify other owners' branches"},
		"developer":  {Level: 20, Description: "covers watcher; create/own non-protected branches, open/comment/manage own PRs, run actions, watch own objects + protected branch/tag events; cannot tag, push protected branches, merge"},
		"watcher":    {Level: 10, Description: "read-only; only observes releases (tag_created)"},
	})
	svc.Resource(arp.ResourceType{Type: BranchType, Stateful: true, ParentType: RepoType,
		Description: "A branch resource (github.branch/<owner>/<repo>/<branch>). Added to its creator's account; only accounts holding it push it."})
	svc.Roles(BranchType, map[string]arp.Role{
		"developer":  {Level: 20, Description: "branch owner: push/delete own non-protected branch"},
		"maintainer": {Level: 20, Description: "branch owner (maintainer) or maintainer-level delete via repo"},
	})
	svc.Resource(arp.ResourceType{Type: PRType, Stateful: true, ParentType: RepoType,
		Description: "A pull request resource (github.pr/<owner>/<repo>/<number>). Added to its opener's account."})
	svc.Resource(arp.ResourceType{Type: IssueType, Stateful: true, ParentType: RepoType,
		Description: "An issue resource (github.issue/<owner>/<repo>/<number>). Added to its author's account; event routing target for issue interactions."})
	svc.Roles(IssueType, map[string]arp.Role{
		"developer":  {Level: 20, Description: "issue author: comment/close/reopen own issue"},
		"maintainer": {Level: 30, Description: "maintainer: comment/close/reopen any issue"},
	})
	svc.Roles(PRType, map[string]arp.Role{
		"developer":  {Level: 20, Description: "PR owner: update/comment/close own PR"},
		"maintainer": {Level: 30, Description: "maintainer: review/merge/comment any PR"},
	})

	s.svc = svc
	s.registerMethods()
	s.poller.SetBackend(opt.Backend)
	return s
}

// ARP returns the underlying ARP service definition (for tests).
func (s *Service) ARP() *arp.Service { return s.svc }

// ServiceID returns the service manifest id.
func (s *Service) ServiceID() string { return ServiceID }

// PollerStart starts the background polling loop (protected branches, tags,
// branches, PRs, actions). Call Stop to end.
func (s *Service) PollerStart(ctx context.Context) { s.poller.Start(ctx) }

// PollerStop stops the poller.
func (s *Service) PollerStop() { s.poller.Stop() }

// ServerNotifier is wired by cmd/github-res to publish ARP events via the SDK server.
type Notifier func(ctx context.Context, resourceType, resourceID, eventType string, payload any) error

func (s *Service) SetNotifier(n Notifier) { s.poller.notify = n }

// eventSink is implemented by backends that persist events (the proxy Store).
type eventSink interface {
	EmitEvent(resourceType, resourceID, eventType string, payload any)
}

// emitEvent records an event into the persistent event log when the backend
// supports it (so the ARP dispatcher tails one unified stream), otherwise
// falls back to publishing directly through the notifier.
func (s *Service) emitEvent(rt, rid, ev string, payload any) {
	if es, ok := s.be.(eventSink); ok {
		es.EmitEvent(rt, rid, ev, payload)
		return
	}
	if s.poller != nil && s.poller.notify != nil {
		if err := s.poller.notify(context.Background(), rt, rid, ev, payload); err != nil {
			slog.Warn("github-res emit event", "type", ev, "err", err)
		}
	}
}

// Seed registers a repo locally and in the backend (dev convenience).
func (s *Service) Seed(owner, name, defaultBranch string, protected ...string) {
	if f, ok := s.be.(*Fake); ok {
		f.Seed(owner, name, defaultBranch, protected...)
	}
	s.mu.Lock()
	rs := &repoState{owner: owner, name: name, protected: append([]string(nil), protected...)}
	s.repos[owner+"/"+name] = rs
	s.mu.Unlock()
}

// ParseRepoID parses a github.repo resource id.
// Accepts github.repo/<owner>/<repo> and github.repo/<owner>/<repo>#<scope>.
func ParseRepoID(rid string) (owner, name, scope string, err error) {
	rest := strings.TrimPrefix(rid, RepoType+"/")
	if i := strings.Index(rest, "#"); i >= 0 {
		scope = rest[i+1:]
		rest = rest[:i]
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", fmt.Errorf("invalid github.repo resource id %q (want github.repo/<owner>/<repo>[#<scope>])", rid)
	}
	return parts[0], parts[1], scope, nil
}

func (s *Service) states(owner, name string) *repoState {
	key := owner + "/" + name
	s.mu.Lock()
	defer s.mu.Unlock()
	rs := s.repos[key]
	if rs == nil {
		rs = &repoState{owner: owner, name: name}
		s.repos[key] = rs
	}
	return rs
}

func (s *Service) isProtected(owner, name, branch string) bool {
	rs := s.states(owner, name)
	s.mu.Lock()
	prot := append([]string(nil), rs.protected...)
	s.mu.Unlock()
	if len(prot) == 0 {
		if ps, err := s.be.Protected(owner, name); err == nil {
			for _, p := range ps {
				prot = append(prot, p.Branch)
			}
			s.mu.Lock()
			rs.protected = prot
			s.mu.Unlock()
		}
	}
	for _, p := range prot {
		if p == branch {
			return true
		}
		if strings.HasSuffix(p, "*") && strings.HasPrefix(branch, strings.TrimSuffix(p, "*")) {
			return true
		}
	}
	return false
}

// repoBase maps github.branch/<o>/<r>/<b>, github.pr/<o>/<r>/<n> and
// github.issue/<o>/<r>/<n> to github.repo/<o>/<r>.
func repoBase(rid string) string {
	switch {
	case strings.HasPrefix(rid, RepoType+"/"):
		rest := strings.TrimPrefix(rid, RepoType+"/")
		if i := strings.Index(rest, "#"); i >= 0 {
			rest = rest[:i]
		}
		return RepoType + "/" + rest
	case strings.HasPrefix(rid, BranchType+"/"):
		rest := strings.TrimPrefix(rid, BranchType+"/")
		parts := strings.Split(rest, "/")
		if len(parts) >= 3 {
			return RepoType + "/" + parts[0] + "/" + parts[1]
		}
	case strings.HasPrefix(rid, PRType+"/"):
		rest := strings.TrimPrefix(rid, PRType+"/")
		parts := strings.Split(rest, "/")
		if len(parts) >= 3 {
			return RepoType + "/" + parts[0] + "/" + parts[1]
		}
	case strings.HasPrefix(rid, IssueType+"/"):
		rest := strings.TrimPrefix(rid, IssueType+"/")
		parts := strings.Split(rest, "/")
		if len(parts) >= 3 {
			return RepoType + "/" + parts[0] + "/" + parts[1]
		}
	}
	return rid
}

// acctRepoKey is the ownership key for branches created via the ARP service:
// per account id + repo resource id (so two accounts sharing a repo have
// independent "my branches" lists).
func acctRepoKey(accountID, repoRID string) string { return accountID + "\x00" + repoRID }

func (s *Service) myBranches(accountID, repoRID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.branches[acctRepoKey(accountID, repoRID)]...)
}

func (s *Service) addMyBranch(accountID, repoRID, branch string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := acctRepoKey(accountID, repoRID)
	for _, b := range s.branches[k] {
		if b == branch {
			return
		}
	}
	s.branches[k] = append(s.branches[k], branch)
}

// hasMyBranch reports whether the account created/owns the branch in this repo.
func (s *Service) hasMyBranch(accountID, repoRID, branch string) bool {
	for _, b := range s.myBranches(accountID, repoRID) {
		if b == branch {
			return true
		}
	}
	return false
}

func fileChangesToFiles(fs []FileChange) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Path)
	}
	return out
}

// ---------------- method args ----------------

type RepoArgs struct{}

type IssueCommentArgs struct {
	Body string `json:"body" validate:"required,minlen=1,maxlen=20000"`
}

type ListBranchesArgs struct{}
type GetBranchArgs struct {
	Branch string `json:"branch" validate:"required,minlen=1,maxlen=200"`
}
type ReadFileArgs struct {
	Branch string `json:"branch" validate:"required,minlen=1,maxlen=200"`
	Path   string `json:"path" validate:"required,minlen=1,maxlen=1024"`
}

type CreateBranchArgs struct {
	Name string `json:"name" validate:"required,minlen=1,maxlen=200"`
	From string `json:"from" validate:"optional,maxlen=200"`
}

type PushCommitsArgs struct {
	Branch  string       `json:"branch" validate:"optional,maxlen=200"`
	Message string       `json:"message" validate:"required,minlen=1,maxlen=2000"`
	Files   []FileChange `json:"files" validate:"optional"`
}

type DeleteBranchArgs struct {
	Name string `json:"name" validate:"required,minlen=1,maxlen=200"`
}

type OpenPRArgs struct {
	Head  string `json:"head" validate:"required,minlen=1,maxlen=200"`
	Base  string `json:"base" validate:"required,minlen=1,maxlen=200"`
	Title string `json:"title" validate:"required,minlen=1,maxlen=300"`
	Body  string `json:"body" validate:"optional,maxlen=20000"`
	Draft bool   `json:"draft" validate:"optional"`
}

type PRArgs struct {
	Number int `json:"number" validate:"required,min=1"`
}

type UpdatePRArgs struct {
	Number int    `json:"number" validate:"optional,min=1"`
	Title  string `json:"title" validate:"optional,maxlen=300"`
	Body   string `json:"body" validate:"optional,maxlen=20000"`
}

type CommentPRArgs struct {
	Number int    `json:"number" validate:"optional,min=1"`
	Body   string `json:"body" validate:"required,minlen=1,maxlen=20000"`
}

type ReviewPRArgs struct {
	Number int    `json:"number" validate:"required,min=1"`
	Event  string `json:"event" validate:"required,enum=approve|comment|request_changes"`
	Body   string `json:"body" validate:"optional,maxlen=20000"`
}

type MergePRArgs struct {
	Number int    `json:"number" validate:"required,min=1"`
	Method string `json:"method" validate:"optional,enum=merge|squash|rebase"`
}

type CreateTagArgs struct {
	Name    string `json:"name" validate:"required,minlen=1,maxlen=120"`
	Ref     string `json:"ref" validate:"required,minlen=1,maxlen=200"`
	Message string `json:"message" validate:"optional,maxlen=1000"`
}

type TagArgs struct {
	Name string `json:"name" validate:"required,minlen=1,maxlen=120"`
}

type RunActionArgs struct {
	Workflow string            `json:"workflow" validate:"required,minlen=1,maxlen=200"`
	Ref      string            `json:"ref" validate:"required,minlen=1,maxlen=200"`
	Inputs   map[string]string `json:"inputs" validate:"optional"`
}

type RunIDArgs struct {
	RunID int64 `json:"run_id" validate:"required,min=1"`
}

type WatchAddArgs struct {
	Events []string `json:"events" validate:"required,minitems=1"`
}

type WatchRemoveArgs struct {
	Events []string `json:"events" validate:"required,minitems=1"`
}

var allowedEvents = map[string]map[string]bool{
	"watcher": {
		"tag_created": true,
	},
	"developer": {
		"tag_created":  true,
		"pr_commented": true, "pr_review_submitted": true,
		"pr_merged": true, "pr_closed": true, "pr_reopened": true, "pr_checks_updated": true,
		"issue_commented": true,
		"issue_closed":    true, "issue_reopened": true, "issue_deleted": true,
	},
	"maintainer": {
		"pr_opened": true, "issue_opened": true, "issue_updated": true,
	},
}

func (s *Service) registerMethods() {
	svc := s.svc
	// ---------- read-only ----------
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "get_repo", Effect: "read", RequiredScope: "repo:read", RequiredRole: "watcher",
		Description: "Repository metadata: default branch, protected branch list."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			repo, err := s.be.Repo(owner, name)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			prot, _ := s.be.Protected(owner, name)
			var pnames []string
			for _, p := range prot {
				pnames = append(pnames, p.Branch)
			}
			return map[string]any{"owner": owner, "name": name, "default_branch": repo.DefaultBranch,
				"description": repo.Description, "protected_branches": pnames, "role": ctx.Role}, nil
		})
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "list_protected_branches", Effect: "read", RequiredScope: "repo:read", RequiredRole: "watcher",
		Description: "List protected branches and their protection rules."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			prot, err := s.be.Protected(owner, name)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			return map[string]any{"protected": prot}, nil
		})
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "list_tags", Effect: "read", RequiredScope: "repo:read", RequiredRole: "watcher",
		Description: "List tags."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			tags, err := s.be.Tags(owner, name)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			return map[string]any{"tags": tags}, nil
		})
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "list_branches", Effect: "read", RequiredScope: "repo:read", RequiredRole: "developer",
		Description: "List branches. Developer sees only branches created via this service (plus protected names); maintainer sees all."},
		func(ctx *arp.Ctx, a ListBranchesArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			brs, err := s.be.Branches(owner, name)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			if ctx.Role == "maintainer" {
				return map[string]any{"branches": brs}, nil
			}
			// developer (and watcher cannot reach here): own branches (this
			// account's) + protected names
			mine := map[string]bool{}
			for _, b := range s.myBranches(ctx.AccountID, ctx.Resource) {
				mine[b] = true
			}
			var out []Branch
			for _, b := range brs {
				if mine[b.Name] || s.isProtected(owner, name, b.Name) {
					out = append(out, b)
				}
			}
			return map[string]any{"branches": out}, nil
		})
	arp.TypedMethod(svc, BranchType, arp.Method{MethodID: "get_branch", Effect: "read", RequiredScope: "repo:read", RequiredRole: "developer",
		Description: "Get a branch's head sha and recent commits (branch resource: github.branch/<owner>/<repo>/<branch>)."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, branch, err := parseBranchID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			brs, err := s.be.Branches(owner, name)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			for _, b := range brs {
				if b.Name == branch {
					return map[string]any{"branch": b.Name, "sha": b.SHA, "protected": s.isProtected(owner, name, branch)}, nil
				}
			}
			return nil, arp.NewError(arp.ErrNotFound, "branch not found: "+branch, nil)
		})
	arp.TypedMethod(svc, BranchType, arp.Method{MethodID: "read_file", Effect: "read", RequiredScope: "repo:read", RequiredRole: "developer",
		Description: "Read a file on this branch (base64). Branch resource."},
		func(ctx *arp.Ctx, a ReadFileArgs) (any, *arp.Error) {
			owner, name, branch, err := parseBranchID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			if a.Branch != "" && a.Branch != branch {
				return nil, arp.NewError(arp.ErrForbidden, "branch resource only allows reading its own branch", map[string]any{"reason": "not_branch_owner"})
			}
			content, err := s.be.ReadFile(owner, name, branch, a.Path)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			return map[string]any{"branch": branch, "path": a.Path, "content_base64": content}, nil
		})
	// PR reads: repo resource (filtered by role) or PR resource (own PR).
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "list_prs", Effect: "read", RequiredScope: "repo:read", RequiredRole: "developer",
		Description: "List PRs. Developer sees only PRs opened via branches they own; maintainer sees all."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			prs, err := s.be.PRs(owner, name)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			if ctx.Role == "maintainer" {
				return map[string]any{"prs": prs}, nil
			}
			mine := map[string]bool{}
			for _, b := range s.myBranches(ctx.AccountID, ctx.Resource) {
				mine[b] = true
			}
			var out []PR
			for _, p := range prs {
				if mine[p.Head] || mine[strings.TrimPrefix(p.Author, "branch:")] {
					out = append(out, p)
				}
			}
			if out == nil {
				out = []PR{}
			}
			return map[string]any{"prs": out}, nil
		})
	arp.TypedMethod(svc, PRType, arp.Method{MethodID: "get_pr", Effect: "read", RequiredScope: "repo:read", RequiredRole: "developer",
		Description: "PR details, checks summary, reviews, comments (PR resource)."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, num, err := parsePRID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			prs, err := s.be.PRs(owner, name)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			for _, p := range prs {
				if p.Number == num {
					cm, _ := s.be.Comments(owner, name, num)
					rv, _ := s.be.Reviews(owner, name, num)
					return map[string]any{"pr": p, "comments": cm, "reviews": rv}, nil
				}
			}
			return nil, arp.NewError(arp.ErrNotFound, fmt.Sprintf("pr #%d not found", num), nil)
		})
	arp.TypedMethod(svc, PRType, arp.Method{MethodID: "list_pr_comments", Effect: "read", RequiredScope: "repo:read", RequiredRole: "developer",
		Description: "List comments and reviews on a PR (PR resource)."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, num, err := parsePRID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			cm, err := s.be.Comments(owner, name, num)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			rv, _ := s.be.Reviews(owner, name, num)
			return map[string]any{"comments": cm, "reviews": rv}, nil
		})
	// action reads
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "list_action_runs", Effect: "read", RequiredScope: "repo:read", RequiredRole: "developer",
		Description: "List workflow runs. Developer sees only runs they triggered; maintainer sees all."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			runs, err := s.be.Runs(owner, name)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			if ctx.Role == "maintainer" {
				return map[string]any{"runs": runs}, nil
			}
			mine := s.myBranches(ctx.AccountID, ctx.Resource)
			set := map[string]bool{}
			for _, b := range mine {
				set[b] = true
			}
			var out []ActionRun
			for _, r := range runs {
				if set[r.Ref] {
					out = append(out, r)
				}
			}
			if out == nil {
				out = []ActionRun{}
			}
			return map[string]any{"runs": out}, nil
		})
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "get_action_run", Effect: "read", RequiredScope: "repo:read", RequiredRole: "developer",
		Description: "Get a workflow run's status and conclusion."},
		func(ctx *arp.Ctx, a RunIDArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			runs, err := s.be.Runs(owner, name)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			for _, r := range runs {
				if r.ID == a.RunID {
					return map[string]any{"run": r}, nil
				}
			}
			return nil, arp.NewError(arp.ErrNotFound, fmt.Sprintf("run %d not found", a.RunID), nil)
		})

	// ---------- branch writes (repo resource: create; branch resource: push; repo: delete) ----------
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "create_branch", Effect: "write", RequiredScope: "repo:write", RequiredRole: "developer",
		Description: "Create a non-protected branch. Protected names are rejected. Core grants the new branch resource to the creator."},
		func(ctx *arp.Ctx, a CreateBranchArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			if s.isProtected(owner, name, a.Name) {
				return nil, arp.NewError(arp.ErrForbidden, "protected branch names cannot be created directly", map[string]any{"reason": "protected_branch_name", "branch": a.Name})
			}
			if a.Name == "main" || a.Name == "master" {
				return nil, arp.NewError(arp.ErrForbidden, "default branch names cannot be created", map[string]any{"reason": "protected_branch_name", "branch": a.Name})
			}
			var fromSHA string
			if a.From != "" {
				brs, _ := s.be.Branches(owner, name)
				for _, b := range brs {
					if b.Name == a.From {
						fromSHA = b.SHA
					}
				}
				if fromSHA == "" {
					return nil, arp.NewError(arp.ErrNotFound, "from branch not found: "+a.From, nil)
				}
			}
			if err := s.be.CreateBranch(owner, name, a.Name, fromSHA); err != nil {
				return nil, arp.NewError(arp.ErrConflict, err.Error(), nil)
			}
			// core adds github.branch/owner/repo/branch to the caller's account;
			// record it as this account's branch for listing/ownership checks.
			branchRID := BranchType + "/" + owner + "/" + name + "/" + a.Name
			s.addMyBranch(ctx.AccountID, ctx.Resource, a.Name)
			s.emitEvent(RepoType, ctx.Resource, "branch_created", map[string]any{"branch": a.Name, "owner_role": ctx.Role, "account_id": ctx.AccountID})
			return map[string]any{"branch": a.Name, "branch_resource_id": branchRID, "protected": false}, nil
		})
	arp.TypedMethod(svc, BranchType, arp.Method{MethodID: "push_commits", Effect: "write", RequiredScope: "repo:write", RequiredRole: "developer",
		Description: "Push commits to this branch (branch resource; granted to its creator only). Protected branches are rejected."},
		func(ctx *arp.Ctx, a PushCommitsArgs) (any, *arp.Error) {
			owner, name, branch, err := parseBranchID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			if a.Branch != "" && a.Branch != branch {
				return nil, arp.NewError(arp.ErrForbidden, "branch resource only allows pushing its own branch", map[string]any{"reason": "not_branch_owner"})
			}
			if s.isProtected(owner, name, branch) {
				return nil, arp.NewError(arp.ErrForbidden, "protected branches cannot be pushed directly; open a PR", map[string]any{"reason": "protected_branch", "branch": branch})
			}
			sha, err := s.be.PushCommits(owner, name, branch, a.Message, a.Files)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			s.emitEvent(BranchType, ctx.Resource, "branch_pushed", map[string]any{"branch": branch, "after_sha": sha, "message": a.Message})
			return map[string]any{"branch": branch, "sha": sha, "files": fileChangesToFiles(a.Files)}, nil
		})
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "delete_branch", Effect: "write", RequiredScope: "repo:write", RequiredRole: "developer",
		Description: "Delete a non-protected branch (developer: own branches only; maintainer: any)."},
		func(ctx *arp.Ctx, a DeleteBranchArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			if s.isProtected(owner, name, a.Name) || a.Name == "main" || a.Name == "master" {
				return nil, arp.NewError(arp.ErrForbidden, "protected/default branch cannot be deleted", map[string]any{"reason": "protected_branch", "branch": a.Name})
			}
			mine := s.hasMyBranch(ctx.AccountID, ctx.Resource, a.Name)
			if ctx.Role != "maintainer" && !mine {
				return nil, arp.NewError(arp.ErrForbidden, "developer can only delete own branches", map[string]any{"reason": "not_branch_owner"})
			}
			if err := s.be.DeleteBranch(owner, name, a.Name); err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			s.emitEvent(RepoType, ctx.Resource, "branch_deleted", map[string]any{"branch": a.Name})
			return map[string]any{"deleted": a.Name}, nil
		})

	// ---------- PR writes ----------
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "open_pr", Effect: "write", RequiredScope: "repo:write", RequiredRole: "developer",
		Description: "Open a pull request. head must be a non-protected branch you own; base can be a protected branch."},
		func(ctx *arp.Ctx, a OpenPRArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			if s.isProtected(owner, name, a.Head) {
				return nil, arp.NewError(arp.ErrForbidden, "head must be a non-protected branch", map[string]any{"reason": "protected_branch", "branch": a.Head})
			}
			if a.Head == a.Base {
				return nil, arp.NewError(arp.ErrInvalidArgs, "head and base must differ", nil)
			}
			mine := s.hasMyBranch(ctx.AccountID, ctx.Resource, a.Head)
			if !mine && ctx.Role != "maintainer" {
				return nil, arp.NewError(arp.ErrForbidden, "developer may only open PRs from own branches", map[string]any{"reason": "not_branch_owner", "branch": a.Head})
			}
			pr, err := s.be.CreatePR(owner, name, NewPR{Head: a.Head, Base: a.Base, Title: a.Title, Body: a.Body, Draft: a.Draft})
			if err != nil {
				return nil, arp.NewError(arp.ErrConflict, err.Error(), nil)
			}
			prRID := fmt.Sprintf("%s/%s/%s/%d", PRType, owner, name, pr.Number)
			s.emitEvent(RepoType, ctx.Resource, "pr_opened", map[string]any{"number": pr.Number, "title": pr.Title, "head": pr.Head, "base": pr.Base, "draft": pr.Draft, "pr_resource_id": prRID})
			return map[string]any{"pr": pr, "pr_resource_id": prRID}, nil
		})
	arp.TypedMethod(svc, PRType, arp.Method{MethodID: "update_pr", Effect: "write", RequiredScope: "repo:write", RequiredRole: "developer",
		Description: "Update title/body of this PR (PR resource; owner or maintainer via repo method mapping)."},
		func(ctx *arp.Ctx, a UpdatePRArgs) (any, *arp.Error) {
			owner, name, num, err := parsePRID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			if a.Number != 0 && int(a.Number) != num {
				return nil, arp.NewError(arp.ErrForbidden, "PR resource only allows updating itself", map[string]any{"reason": "not_pr_owner"})
			}
			pr, err := s.be.UpdatePR(owner, name, num, a.Title, a.Body)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			s.emitEvent(PRType, ctx.Resource, "pr_updated", map[string]any{"number": num, "title": pr.Title})
			return map[string]any{"pr": pr}, nil
		})
	arp.TypedMethod(svc, PRType, arp.Method{MethodID: "comment_pr", Effect: "write", RequiredScope: "repo:write", RequiredRole: "developer",
		Description: "Comment on this PR (PR resource)."},
		func(ctx *arp.Ctx, a CommentPRArgs) (any, *arp.Error) {
			owner, name, num, err := parsePRID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			if a.Number != 0 && int(a.Number) != num {
				return nil, arp.NewError(arp.ErrForbidden, "PR resource only allows commenting itself", map[string]any{"reason": "not_pr_owner"})
			}
			c, err := s.be.CommentPR(owner, name, num, a.Body)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			s.emitEvent(PRType, ctx.Resource, "pr_commented", map[string]any{"number": num, "comment_id": c.ID, "body": c.Body, "kind": "comment"})
			return map[string]any{"comment": c}, nil
		})
	arp.TypedMethod(svc, PRType, arp.Method{MethodID: "close_pr", Effect: "write", RequiredScope: "repo:write", RequiredRole: "developer",
		Description: "Close this PR (PR resource)."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, num, err := parsePRID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			pr, err := s.be.ClosePR(owner, name, num)
			if err != nil {
				return nil, arp.NewError(arp.ErrConflict, err.Error(), nil)
			}
			s.emitEvent(PRType, ctx.Resource, "pr_closed", map[string]any{"number": num, "merged": false})
			return map[string]any{"pr": pr}, nil
		})
	// review/merge on repo resource: maintainer only (any PR), developer forbidden
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "review_pr", Effect: "write", RequiredScope: "repo:review", RequiredRole: "maintainer",
		Description: "Review a PR (maintainer only)."},
		func(ctx *arp.Ctx, a ReviewPRArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			if err := s.be.ReviewPR(owner, name, a.Number, a.Event, a.Body); err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			s.emitEvent(RepoType, ctx.Resource, "pr_review_submitted", map[string]any{"number": a.Number, "state": a.Event, "body": a.Body})
			return map[string]any{"reviewed": a.Number, "state": a.Event}, nil
		})
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "merge_pr", Effect: "write", RequiredScope: "repo:write", RequiredRole: "maintainer",
		Description: "Merge a PR (maintainer only; drafts rejected). Protected branches are merged only through PRs."},
		func(ctx *arp.Ctx, a MergePRArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			method := a.Method
			if method == "" {
				method = "merge"
			}
			pr, err := s.be.MergePR(owner, name, a.Number, method)
			if err != nil {
				return nil, arp.NewError(arp.ErrConflict, err.Error(), nil)
			}
			s.emitEvent(RepoType, ctx.Resource, "pr_merged", map[string]any{"number": a.Number, "merged": true, "merge_sha": pr.MergeSHA, "base": pr.Base, "head": pr.Head, "method": method})
			return map[string]any{"pr": pr}, nil
		})

	// ---------- tags ----------
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "create_tag", Effect: "write", RequiredScope: "repo:tag", RequiredRole: "maintainer",
		Description: "Create a tag (maintainer only; developer forbidden)."},
		func(ctx *arp.Ctx, a CreateTagArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			tag, err := s.be.CreateTag(owner, name, a.Name, a.Ref, a.Message)
			if err != nil {
				return nil, arp.NewError(arp.ErrConflict, err.Error(), nil)
			}
			s.emitEvent(RepoType, ctx.Resource, "tag_created", map[string]any{"tag": tag.Name, "sha": tag.SHA})
			return map[string]any{"tag": tag}, nil
		})
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "delete_tag", Effect: "write", RequiredScope: "repo:tag", RequiredRole: "maintainer",
		Description: "Delete a tag (maintainer only)."},
		func(ctx *arp.Ctx, a TagArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			if err := s.be.DeleteTag(owner, name, a.Name); err != nil {
				return nil, arp.NewError(arp.ErrConflict, err.Error(), nil)
			}
			s.emitEvent(RepoType, ctx.Resource, "tag_deleted", map[string]any{"tag": a.Name})
			return map[string]any{"deleted": a.Name}, nil
		})

	// ---------- actions ----------
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "run_action", Effect: "write", RequiredScope: "repo:actions", RequiredRole: "developer",
		Async: true, TimeoutMS: 1800000, Description: "Trigger a workflow and poll until it completes; Result carries conclusion + run details. Developer: only non-protected refs."},
		func(ctx *arp.Ctx, a RunActionArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			if ctx.Role != "maintainer" && s.isProtected(owner, name, a.Ref) {
				return nil, arp.NewError(arp.ErrForbidden, "developer can only run actions on non-protected refs", map[string]any{"reason": "protected_branch", "ref": a.Ref})
			}
			run, err := s.be.TriggerRun(owner, name, a.Workflow, a.Ref, a.Inputs)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			s.emitEvent(RepoType, ctx.Resource, "action_run_queued", map[string]any{"run_id": run.ID, "workflow": a.Workflow, "ref": a.Ref, "status": "queued"})
			maxWait := s.optRunMaxWait()
			deadline := time.Now().Add(maxWait)
			lastStatus := ""
			for time.Now().Before(deadline) {
				select {
				case <-ctx.Cancel.Done():
					return nil, arp.NewError(arp.ErrCancelled, "run_action wait cancelled", map[string]any{"run_id": run.ID, "html_url": run.URL})
				case <-time.After(s.optRunPoll()):
				}
				runs, _ := s.be.Runs(owner, name)
				var cur *ActionRun
				for i := range runs {
					if runs[i].ID == run.ID {
						cur = &runs[i]
					}
				}
				if cur == nil {
					break
				}
				if cur.Status != lastStatus {
					lastStatus = cur.Status
					ev := "action_run_in_progress"
					if cur.Status == "queued" {
						ev = "action_run_queued"
					}
					s.emitEvent(RepoType, ctx.Resource, ev, map[string]any{"run_id": cur.ID, "workflow": cur.Workflow, "ref": cur.Ref, "status": cur.Status})
				}
				if cur.Status == "completed" {
					s.emitEvent(RepoType, ctx.Resource, "action_run_completed", map[string]any{
						"run_id": cur.ID, "workflow": cur.Workflow, "ref": cur.Ref, "status": cur.Status,
						"conclusion": cur.Conclusion, "html_url": cur.URL, "duration_s": cur.DurationS})
					ok := cur.Conclusion == "success"
					res := map[string]any{"run_id": cur.ID, "conclusion": cur.Conclusion, "html_url": cur.URL,
						"duration_s": cur.DurationS, "workflow": cur.Workflow, "ref": cur.Ref}
					if ok {
						return res, nil
					}
					return nil, arp.NewError(arp.ErrInternal, "workflow failed: "+cur.Conclusion, res)
				}
			}
			return nil, arp.NewError(arp.ErrTimeout, "workflow did not finish before the wait budget", map[string]any{"run_id": run.ID, "html_url": run.URL})
		})
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "cancel_action", Effect: "write", RequiredScope: "repo:actions", RequiredRole: "developer",
		Description: "Cancel a workflow run."},
		func(ctx *arp.Ctx, a RunIDArgs) (any, *arp.Error) {
			owner, name, _, err := ParseRepoID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			if err := s.be.CancelRun(owner, name, a.RunID); err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			return map[string]any{"cancelled": a.RunID}, nil
		})

	// ---------- notifications ----------
	// There is no per-agent subscription (watch_add/remove/clear/list were
	// removed). Events are routed by account: the provider emits events on the
	// repo resource (and on PR/issue/branch object resources); the SDK fills
	// account_ids from the AccountStore (every account holding that resource)
	// and core maps account_id → agent_id. This method reports the fixed event
	// set for the caller's role on this repo.
	arp.TypedMethod(svc, RepoType, arp.Method{MethodID: "notify_events", Effect: "read", RequiredScope: "repo:read", RequiredRole: "watcher",
		Description: "List the fixed event types delivered to an account with this role on the repository."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			role := ctx.Role
			if role != "watcher" && role != "developer" && role != "maintainer" {
				role = ctx.Role
			}
			var evs []string
			for ev := range allowedEvents[role] {
				evs = append(evs, ev)
			}
			sort.Strings(evs)
			return map[string]any{"resource_id": ctx.Resource, "role": role, "events": evs}, nil
		})

	// ---------- issue resource (object-scoped event target + basic methods) ----------
	arp.TypedMethod(svc, IssueType, arp.Method{MethodID: "get_issue", Effect: "read", RequiredScope: "repo:read", RequiredRole: "developer",
		Description: "Issue details (issue resource: github.issue/<owner>/<repo>/<number>)."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, num, err := parseIssueID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			it, err := s.be.Issue(owner, name, num)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			cm, _ := s.be.IssueComments(owner, name, num)
			return map[string]any{"issue": it, "comments": cm}, nil
		})
	arp.TypedMethod(svc, IssueType, arp.Method{MethodID: "comment_issue", Effect: "write", RequiredScope: "repo:write", RequiredRole: "developer",
		Description: "Comment on this issue (issue resource)."},
		func(ctx *arp.Ctx, a IssueCommentArgs) (any, *arp.Error) {
			owner, name, num, err := parseIssueID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			c, err := s.be.CommentIssue(owner, name, num, a.Body)
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			s.emitEvent(IssueType, ctx.Resource, "issue_commented", map[string]any{"number": num, "comment_id": c.ID, "body": c.Body})
			return map[string]any{"comment": c}, nil
		})
	arp.TypedMethod(svc, IssueType, arp.Method{MethodID: "close_issue", Effect: "write", RequiredScope: "repo:write", RequiredRole: "developer",
		Description: "Close this issue (issue resource)."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, num, err := parseIssueID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			it, err := s.be.SetIssueState(owner, name, num, "closed")
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			s.emitEvent(IssueType, ctx.Resource, "issue_closed", map[string]any{"number": num})
			return map[string]any{"issue": it}, nil
		})
	arp.TypedMethod(svc, IssueType, arp.Method{MethodID: "reopen_issue", Effect: "write", RequiredScope: "repo:write", RequiredRole: "developer",
		Description: "Reopen this issue (issue resource)."},
		func(ctx *arp.Ctx, a RepoArgs) (any, *arp.Error) {
			owner, name, num, err := parseIssueID(ctx.Resource)
			if err != nil {
				return nil, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
			it, err := s.be.SetIssueState(owner, name, num, "open")
			if err != nil {
				return nil, arp.NewError(arp.ErrNotFound, err.Error(), nil)
			}
			s.emitEvent(IssueType, ctx.Resource, "issue_reopened", map[string]any{"number": num})
			return map[string]any{"issue": it}, nil
		})

	// provisioning (account model): core sends account_id + resource; the SDK
	// records the resource on the account's resource list (creating the account
	// if account_id is empty) and resolves ctx.Role per invoke from it. The
	// provider never sees agent ids.
	arp.Provision(svc, RepoType, func(ctx *arp.Ctx, a arp.ProvisionArgs) (arp.ProvisionResult, *arp.Error) {
		if a.ResourceID == "" {
			// account registration only (no resource yet): just ensure the account
			return arp.ProvisionResult{OK: true, AccountID: a.AccountID}, nil
		}
		owner, name, _, err := ParseRepoID(a.ResourceID)
		if err != nil {
			return arp.ProvisionResult{}, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
		}
		if _, err := s.be.Repo(owner, name); err != nil {
			return arp.ProvisionResult{}, arp.NewError(arp.ErrNotFound, err.Error(), nil)
		}
		// make sure the repo state is known locally
		s.states(owner, name)
		return arp.ProvisionResult{OK: true, AccountID: a.AccountID, ResourceID: a.ResourceID,
			Details: map[string]any{"repo": owner + "/" + name, "role": a.Role}}, nil
	})
	arp.Provision(svc, BranchType, func(ctx *arp.Ctx, a arp.ProvisionArgs) (arp.ProvisionResult, *arp.Error) {
		// core adds a branch resource to the creator's account; nothing to
		// register besides the account resource entry done by the SDK.
		if a.ResourceID != "" {
			if _, _, _, err := parseBranchID(a.ResourceID); err != nil {
				return arp.ProvisionResult{}, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
		}
		return arp.ProvisionResult{OK: true, AccountID: a.AccountID, ResourceID: a.ResourceID, Details: map[string]any{"role": a.Role}}, nil
	})
	arp.Provision(svc, PRType, func(ctx *arp.Ctx, a arp.ProvisionArgs) (arp.ProvisionResult, *arp.Error) {
		if a.ResourceID != "" {
			if _, _, _, err := parsePRID(a.ResourceID); err != nil {
				return arp.ProvisionResult{}, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
		}
		return arp.ProvisionResult{OK: true, AccountID: a.AccountID, ResourceID: a.ResourceID, Details: map[string]any{"role": a.Role}}, nil
	})
	arp.Provision(svc, IssueType, func(ctx *arp.Ctx, a arp.ProvisionArgs) (arp.ProvisionResult, *arp.Error) {
		if a.ResourceID != "" {
			if _, _, _, err := parseIssueID(a.ResourceID); err != nil {
				return arp.ProvisionResult{}, arp.NewError(arp.ErrInvalidArgs, err.Error(), nil)
			}
		}
		return arp.ProvisionResult{OK: true, AccountID: a.AccountID, ResourceID: a.ResourceID, Details: map[string]any{"role": a.Role}}, nil
	})
}

func (s *Service) optRunPoll() time.Duration {
	if s.poller != nil && s.poller.runPoll > 0 {
		return s.poller.runPoll
	}
	return 800 * time.Millisecond
}

func (s *Service) optRunMaxWait() time.Duration {
	if s.poller != nil && s.poller.runMaxWait > 0 {
		return s.poller.runMaxWait
	}
	return 30 * time.Minute
}

func parseBranchID(rid string) (owner, name, branch string, err error) {
	rest := strings.TrimPrefix(rid, BranchType+"/")
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", fmt.Errorf("invalid github.branch resource id %q (want github.branch/<owner>/<repo>/<branch>)", rid)
	}
	return parts[0], parts[1], strings.Join(parts[2:], "/"), nil
}

func parseIssueID(rid string) (owner, name string, number int, err error) {
	rest := strings.TrimPrefix(rid, IssueType+"/")
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" {
		return "", "", 0, fmt.Errorf("invalid github.issue resource id %q (want github.issue/<owner>/<repo>/<number>)", rid)
	}
	_, e := fmt.Sscanf(parts[2], "%d", &number)
	if e != nil || number <= 0 {
		return "", "", 0, fmt.Errorf("invalid issue number in %q", rid)
	}
	return parts[0], parts[1], number, nil
}

func parsePRID(rid string) (owner, name string, number int, err error) {
	rest := strings.TrimPrefix(rid, PRType+"/")
	parts := strings.Split(rest, "/")
	if len(parts) < 3 {
		return "", "", 0, fmt.Errorf("invalid github.pr resource id %q (want github.pr/<owner>/<repo>/<number>)", rid)
	}
	_, e := fmt.Sscanf(parts[2], "%d", &number)
	if e != nil || number <= 0 {
		return "", "", 0, fmt.Errorf("invalid pr number in %q", rid)
	}
	return parts[0], parts[1], number, nil
}

// SnapshotAll returns snapshots for all known repos (used by the poller).
func (s *Service) SnapshotAll() (map[string]Snapshot, error) {
	s.mu.Lock()
	keys := make([]string, 0, len(s.repos))
	for k := range s.repos {
		keys = append(keys, k)
	}
	s.mu.Unlock()
	// also discover repos mentioned by subscriptions/grants we have seen
	out := map[string]Snapshot{}
	fake, isFake := s.be.(*Fake)
	if isFake {
		fake.mu.Lock()
		for k := range fake.repos {
			if !contains(keys, k) {
				keys = append(keys, k)
			}
		}
		fake.mu.Unlock()
	}
	// Backends that own their repo list (the real on-disk store) can expose it
	// so repos created via HTTP/GraphQL are polled too.
	if lister, ok := s.be.(interface{ ListRepos() []string }); ok {
		for _, k := range lister.ListRepos() {
			if !contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	for _, k := range keys {
		parts := strings.SplitN(k, "/", 2)
		if len(parts) != 2 {
			continue
		}
		snap, err := s.be.Snapshot(parts[0], parts[1])
		if err != nil {
			continue
		}
		out[k] = snap
	}
	return out, nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// Base64 helpers
func enc(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

var _ = path.Join
var _ = enc
