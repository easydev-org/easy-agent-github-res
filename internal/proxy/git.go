package proxy

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// NewToken returns a random 40-hex token.
func NewToken() string {
	var b [20]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// git runs a git command in dir with identity configured via env.
func git(dir string, name string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+identEmail(name),
		"GIT_COMMITTER_NAME="+name, "GIT_COMMITTER_EMAIL="+identEmail(name),
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// InitRepo creates a bare repo at dir with default branch and one initial
// commit (README.md) so clones/pushes work immediately.
func InitRepo(dir, defaultBranch, author, description string) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0755); err != nil {
		return err
	}
	if _, err := git(filepath.Dir(dir), author, "init", "--bare", "--initial-branch="+defaultBranch, dir); err != nil {
		return err
	}
	// configure HEAD to the default branch and allow authenticated smart HTTP
	if _, err := git(dir, author, "symbolic-ref", "HEAD", "refs/heads/"+defaultBranch); err != nil {
		return err
	}
	for _, kv := range [][2]string{{"http.receivepack", "true"}, {"http.uploadpack", "true"}, {"receive.denyNonFastForwards", "false"}} {
		if _, err := git(dir, author, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	// create an initial commit via a temp worktree
	tmp, err := os.MkdirTemp("", "ghproxy-init-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if _, err := git(tmp, author, "init", "--initial-branch="+defaultBranch, "."); err != nil {
		return err
	}
	readme := "# " + filepath.Base(filepath.Dir(dir)) + "/" + strings.TrimSuffix(filepath.Base(dir), ".git") + "\n"
	if description != "" {
		readme += "\n" + description + "\n"
	}
	if err := os.WriteFile(filepath.Join(tmp, "README.md"), []byte(readme), 0644); err != nil {
		return err
	}
	if _, err := git(tmp, author, "add", "README.md"); err != nil {
		return err
	}
	if _, err := git(tmp, author, "commit", "-m", "Initial commit"); err != nil {
		return err
	}
	if _, err := git(tmp, author, "push", dir, "HEAD:refs/heads/"+defaultBranch); err != nil {
		return err
	}
	return nil
}

// ListRefs lists refs/heads/<branch> in the bare repo.
func ListRefs(dir string) (map[string]string, error) {
	out, err := git(dir, "local", "for-each-ref", "--format=%(refname:short) %(objectname)", "refs/heads")
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			m[f[0]] = f[1]
		}
	}
	return m, nil
}

// ListTagRefs lists tags and their pointed sha.
func ListTagRefs(dir string) (map[string]string, error) {
	out, err := git(dir, "local", "for-each-ref", "--format=%(refname:strip=2) %(objectname)", "refs/tags")
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			m[f[0]] = f[1]
		}
	}
	return m, nil
}

// RefSHA resolves rev to a sha (or "").
func RefSHA(dir, rev string) string {
	out, err := git(dir, "local", "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// CreateBranch creates refs/heads/branch at startPoint (branch or sha).
func CreateBranch(dir, branch, startPoint, author string) error {
	if startPoint == "" {
		startPoint = "HEAD"
	}
	_, err := git(dir, author, "branch", branch, startPoint)
	return err
}

// DeleteBranch deletes a branch ref.
func DeleteBranch(dir, branch, author string) error {
	_, err := git(dir, author, "branch", "-D", branch)
	return err
}

// ReadFileAt returns the raw file bytes at <branch>:<path>.
func ReadFileAt(dir, branch, p string) ([]byte, error) {
	out, err := git(dir, "local", "show", branch+":"+strings.TrimPrefix(p, "/"))
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

// CommitFiles writes files (content or delete) in a temp worktree on branch
// and commits them, updating refs/heads/branch directly (no clone/push).
// file body: decode base64 helper lives in service; here accept raw bytes.
type FileOp struct {
	Path   string
	Data   []byte // nil + Delete=true means remove
	Delete bool
}

func CommitFiles(dir, branch, message, author string, ops []FileOp, baseSha string) (string, error) {
	// Use plumbing: create a temp index from branch tree, apply changes, write tree+commit.
	tmp, err := os.MkdirTemp("", "ghproxy-commit-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	env := append(os.Environ(), "GIT_INDEX_FILE="+filepath.Join(tmp, "index"),
		"GIT_AUTHOR_NAME="+author, "GIT_AUTHOR_EMAIL="+identEmail(author),
		"GIT_COMMITTER_NAME="+author, "GIT_COMMITTER_EMAIL="+identEmail(author))
	run := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = env
		out, e := cmd.CombinedOutput()
		if e != nil {
			return string(out), fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), e, strings.TrimSpace(string(out)))
		}
		return string(out), nil
	}
	parent := baseSha
	if parent == "" {
		parent = RefSHA(dir, "refs/heads/"+branch)
	}
	if _, err := run("read-tree", parent); err != nil {
		return "", err
	}
	// Re-do reliably using temp files for blobs
	if _, err := run("read-tree", parent); err != nil {
		return "", err
	}
	for _, op := range ops {
		p := strings.TrimPrefix(op.Path, "/")
		if op.Delete {
			_, _ = run("update-index", "--force-remove", "--", p)
			continue
		}
		fp := filepath.Join(tmp, "blob")
		if err := os.WriteFile(fp, op.Data, 0644); err != nil {
			return "", err
		}
		blob, err := run("hash-object", "-w", "--", fp)
		if err != nil {
			return "", err
		}
		blob = strings.TrimSpace(blob)
		mode := "100644"
		if _, err := run("update-index", "--add", "--cacheinfo", mode+","+blob+","+p); err != nil {
			return "", err
		}
	}
	tree, err := run("write-tree")
	if err != nil {
		return "", err
	}
	tree = strings.TrimSpace(tree)
	args := []string{"commit-tree", tree, "-p", parent, "-m", message}
	sha, err := run(args...)
	if err != nil {
		return "", err
	}
	sha = strings.TrimSpace(sha)
	if _, err := run("update-ref", "refs/heads/"+branch, sha, parent); err != nil {
		return "", err
	}
	return sha, nil
}

// CreateTag creates a lightweight tag pointing at ref (branch or sha).
func CreateTag(dir, tag, ref, author string) (string, error) {
	sha := RefSHA(dir, ref)
	if sha == "" {
		return "", fmt.Errorf("ref %q not found", ref)
	}
	_, err := git(dir, author, "update-ref", "refs/tags/"+tag, sha)
	return sha, err
}

// DeleteTag removes a tag ref.
func DeleteTag(dir, tag, author string) error {
	_, err := git(dir, author, "update-ref", "-d", "refs/tags/"+tag)
	return err
}

// MergeBranch merges head into base in the bare repo (fast-forward or merge
// commit via plumbing) and returns the new base sha.
func MergeBranch(dir, base, head, method, author string) (string, error) {
	baseSHA := RefSHA(dir, "refs/heads/"+base)
	headSHA := RefSHA(dir, "refs/heads/"+head)
	if baseSHA == "" || headSHA == "" {
		return "", fmt.Errorf("branch not found (base=%q head=%q)", base, head)
	}
	// Squash always creates a single commit on top of base (even when the head
	// could be fast-forwarded), matching GitHub's squash merge semantics.
	if method == "squash" {
		msg := "Squash branch '" + head + "' into '" + base + "'"
		sha, err := commitTreeOnBase(dir, baseSHA, headSHA, msg, author)
		if err != nil {
			return "", err
		}
		if _, err := git(dir, author, "update-ref", "refs/heads/"+base, sha, baseSHA); err != nil {
			return "", err
		}
		return sha, nil
	}
	// Try fast-forward first (merge/rebase-ff).
	if ok, _ := isAncestor(dir, baseSHA, headSHA); ok {
		if _, err := git(dir, author, "update-ref", "refs/heads/"+base, headSHA, baseSHA); err != nil {
			return "", err
		}
		return headSHA, nil
	}
	if method == "rebase" {
		// Not supported precisely: fall back to merge commit.
		method = "merge"
	}
	msg := "Merge branch '" + head + "' into '" + base + "'"
	tree, err := git(dir, author, "merge-tree", "--write-tree", baseSHA, headSHA)
	if err != nil {
		return "", fmt.Errorf("merge conflict: %v", err)
	}
	tree = strings.TrimSpace(strings.Split(strings.TrimSpace(tree), "\n")[0])
	sha, err := git(dir, author, "commit-tree", tree, "-p", baseSHA, "-p", headSHA, "-m", msg)
	if err != nil {
		return "", err
	}
	sha = strings.TrimSpace(sha)
	if _, err := git(dir, author, "update-ref", "refs/heads/"+base, sha, baseSHA); err != nil {
		return "", err
	}
	return sha, nil
}

func isAncestor(dir, anc, desc string) (bool, error) {
	cmd := exec.Command("git", "merge-base", "--is-ancestor", anc, desc)
	cmd.Dir = dir
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	return false, nil
}

// identEmail is the canonical email for a local subaccount identity.
func identEmail(login string) string {
	if login == "maintainer" || login == "system" {
		return login + "@local"
	}
	return login + "@github-proxy.local"
}

// commitTreeOnBase merges headSHA into baseSHA's tree and creates a single
// commit with baseSHA as its only parent.
func commitTreeOnBase(dir, baseSHA, headSHA, msg, author string) (string, error) {
	tree, err := git(dir, author, "merge-tree", "--write-tree", baseSHA, headSHA)
	if err != nil {
		return "", fmt.Errorf("merge conflict: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(tree), "\n")
	tree = strings.TrimSpace(lines[0])
	if (len(lines) > 1 && strings.HasPrefix(tree, "CONFLICT")) || len(tree) != 40 {
		return "", fmt.Errorf("merge conflict")
	}
	sha, err := git(dir, author, "commit-tree", tree, "-p", baseSHA, "-m", msg)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(sha), nil
}
