package proxy

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ---- Releases ----

type Release struct {
	ID              int64  `json:"id"`
	TagName         string `json:"tag_name"`
	Title           string `json:"name"`
	Body            string `json:"body"`
	Draft           bool   `json:"draft"`
	Prerelease      bool   `json:"prerelease"`
	TargetCommitish string `json:"target_commitish"`
	Author          string `json:"-"`
	CreatedAt       string `json:"created_at"`
	PublishedAt     string `json:"published_at"`
}

// ReleaseJSON returns the GitHub REST representation of a release.
func (s *Store) ReleaseJSON(rel Release, owner, name string) map[string]any {
	created := rel.CreatedAt
	if created == "" {
		created = "2026-01-01T00:00:00Z"
	}
	published := rel.PublishedAt
	if published == "" && !rel.Draft {
		published = created
	}
	tagSHA := RefSHA(s.RepoDir(owner, name), "refs/tags/"+rel.TagName)
	if tagSHA == "" {
		tagSHA = RefSHA(s.RepoDir(owner, name), rel.TagName)
	}
	return map[string]any{
		"id": rel.ID, "tag_name": rel.TagName, "name": rel.Title, "body": rel.Body,
		"draft": rel.Draft, "prerelease": rel.Prerelease, "target_commitish": rel.TargetCommitish,
		"author": map[string]any{"login": rel.Author}, "created_at": created, "published_at": published,
		"html_url":    s.Host + "/" + owner + "/" + name + "/releases/tag/" + rel.TagName,
		"url":         s.Host + "/api/v3/repos/" + owner + "/" + name + "/releases/" + fmt.Sprint(rel.ID),
		"assets_url":  s.Host + "/api/v3/repos/" + owner + "/" + name + "/releases/" + fmt.Sprint(rel.ID) + "/assets",
		"upload_url":  s.Host + "/api/v3/repos/" + owner + "/" + name + "/releases/" + fmt.Sprint(rel.ID) + "/assets/upload{?name,label}",
		"tarball_url": "", "zipball_url": "", "assets": s.ReleaseAssets(owner, name, rel.ID),
		"body_html": "", "mentions_count": 0,
		"tag_commitish": tagSHA,
	}
}

// ReleaseAssets returns asset metadata for a release.
func (s *Store) ReleaseAssets(owner, name string, releaseID int64) []map[string]any {
	rows, err := s.DB.Query(`SELECT id,file_name,content_type,size,path,download_count,created_at FROM release_assets WHERE owner=? AND name=? AND release_id=? ORDER BY id`, owner, name, releaseID)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, size, dc int64
		var fn, ct, p, ca string
		if rows.Scan(&id, &fn, &ct, &size, &p, &dc, &ca) == nil {
			out = append(out, map[string]any{"id": id, "name": fn, "label": nil, "content_type": ct, "size": size,
				"download_count": dc, "created_at": ca, "updated_at": ca, "browser_download_url": "", "url": ""})
		}
	}
	return out
}

func (s *Store) releasesByRepo(owner, name string) ([]Release, error) {
	if _, err := s.Repo2(owner, name); err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(`SELECT id,tag_name,title,body,draft,prerelease,target_commitish,author,created_at,published_at
		FROM releases WHERE owner=? AND name=? ORDER BY id DESC`, owner, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Release
	for rows.Next() {
		var r Release
		var d, p int
		if err := rows.Scan(&r.ID, &r.TagName, &r.Title, &r.Body, &d, &p, &r.TargetCommitish, &r.Author, &r.CreatedAt, &r.PublishedAt); err != nil {
			return nil, err
		}
		r.Draft, r.Prerelease = d != 0, p != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) releaseByTag(owner, name, tag string) (Release, error) {
	var r Release
	var d, p int
	err := s.DB.QueryRow(`SELECT id,tag_name,title,body,draft,prerelease,target_commitish,author,created_at,published_at
		FROM releases WHERE owner=? AND name=? AND tag_name=?`, owner, name, tag).Scan(&r.ID, &r.TagName, &r.Title, &r.Body, &d, &p, &r.TargetCommitish, &r.Author, &r.CreatedAt, &r.PublishedAt)
	if err != nil {
		return Release{}, fmt.Errorf("release %q not found", tag)
	}
	r.Draft, r.Prerelease = d != 0, p != 0
	return r, nil
}

func (s *Store) releaseByID(owner, name string, id int64) (Release, error) {
	var r Release
	var d, p int
	err := s.DB.QueryRow(`SELECT id,tag_name,title,body,draft,prerelease,target_commitish,author,created_at,published_at
		FROM releases WHERE owner=? AND name=? AND id=?`, owner, name, id).Scan(&r.ID, &r.TagName, &r.Title, &r.Body, &d, &p, &r.TargetCommitish, &r.Author, &r.CreatedAt, &r.PublishedAt)
	if err != nil {
		return Release{}, fmt.Errorf("release %d not found", id)
	}
	r.Draft, r.Prerelease = d != 0, p != 0
	return r, nil
}

// CreateRelease creates a release (and its tag if missing) attributed to actor.
func (s *Store) CreateRelease(owner, name, tag, title, body, target, actor string, draft, prerelease bool) (Release, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return Release{}, err
	}
	if _, err := s.Repo2(owner, name); err != nil {
		return Release{}, err
	}
	if tag == "" {
		return Release{}, fmt.Errorf("tag_name is required")
	}
	dir := s.RepoDir(owner, name)
	target = strings.TrimPrefix(target, "refs/heads/")
	if target == "" {
		r, _ := s.Repo2(owner, name)
		target = r.DefaultBranch
	}
	start := RefSHA(dir, "refs/heads/"+target)
	if start == "" {
		start = target // could be a sha
	}
	if RefSHA(dir, "refs/tags/"+tag) == "" {
		sha := RefSHA(dir, start)
		if sha == "" {
			return Release{}, fmt.Errorf("target_commitish %q not found", target)
		}
		if _, err := git(dir, actor, "update-ref", "refs/tags/"+tag, sha); err != nil {
			return Release{}, err
		}
	}
	if _, err := s.DB.Exec(`DELETE FROM releases WHERE owner=? AND name=? AND tag_name=?`, owner, name, tag); err != nil {
		return Release{}, err
	}
	d, p := 0, 0
	if draft {
		d = 1
	}
	if prerelease {
		p = 1
	}
	pub := ""
	if !draft {
		pub = nowRFC()
	}
	res, err := s.DB.Exec(`INSERT INTO releases(owner,name,tag_name,title,body,draft,prerelease,target_commitish,author,created_at,published_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, owner, name, tag, title, body, d, p, target, actor, nowRFC(), pub)
	if err != nil {
		return Release{}, err
	}
	id, _ := res.LastInsertId()
	s.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "release_published", map[string]any{"tag": tag, "release_id": id, "actor": actor})
	return Release{ID: id, TagName: tag, Title: title, Body: body, Draft: draft, Prerelease: prerelease, TargetCommitish: target, Author: actor, CreatedAt: nowRFC(), PublishedAt: pub}, nil
}

// UpdateRelease patches fields of a release.
func (s *Store) UpdateRelease(owner, name string, id int64, upd map[string]any) (Release, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return Release{}, err
	}
	r, err := s.releaseByID(owner, name, id)
	if err != nil {
		return Release{}, err
	}
	if v, ok := upd["tag_name"].(string); ok && v != "" {
		r.TagName = v
	}
	if v, ok := upd["name"].(string); ok {
		r.Title = v
	}
	if v, ok := upd["body"].(string); ok {
		r.Body = v
	}
	if v, ok := upd["draft"].(bool); ok {
		r.Draft = v
	}
	if v, ok := upd["prerelease"].(bool); ok {
		r.Prerelease = v
	}
	if v, ok := upd["target_commitish"].(string); ok && v != "" {
		r.TargetCommitish = v
	}
	if !r.Draft && r.PublishedAt == "" {
		r.PublishedAt = nowRFC()
	}
	_, err = s.DB.Exec(`UPDATE releases SET tag_name=?,title=?,body=?,draft=?,prerelease=?,target_commitish=?,published_at=? WHERE id=?`,
		r.TagName, r.Title, r.Body, r.Draft, r.Prerelease, r.TargetCommitish, r.PublishedAt, id)
	return r, err
}

// DeleteRelease removes a release and its assets.
func (s *Store) DeleteRelease(owner, name string, id int64) error {
	if err := s.checkWritable(owner, name); err != nil {
		return err
	}
	if _, err := s.releaseByID(owner, name, id); err != nil {
		return err
	}
	rows, _ := s.DB.Query(`SELECT path FROM release_assets WHERE owner=? AND name=? AND release_id=?`, owner, name, id)
	if rows != nil {
		for rows.Next() {
			var p string
			if rows.Scan(&p) == nil && p != "" {
				_ = os.Remove(p)
			}
		}
		rows.Close()
	}
	_, _ = s.DB.Exec(`DELETE FROM release_assets WHERE owner=? AND name=? AND release_id=?`, owner, name, id)
	_, err := s.DB.Exec(`DELETE FROM releases WHERE owner=? AND name=? AND id=?`, owner, name, id)
	s.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "release_deleted", map[string]any{"release_id": id})
	return err
}

// AddReleaseAsset stores an uploaded asset file for a release.
func (s *Store) AddReleaseAsset(owner, name string, releaseID int64, fileName, contentType string, data []byte) (int64, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return 0, err
	}
	if _, err := s.releaseByID(owner, name, releaseID); err != nil {
		return 0, err
	}
	fileName = strings.ReplaceAll(fileName, "/", "_")
	if fileName == "" {
		fileName = "asset"
	}
	dir := filepath.Join(s.Dir, "assets", owner, name, fmt.Sprintf("%d", releaseID))
	if err := os.MkdirAll(dir, 0755); err != nil {
		return 0, err
	}
	p := filepath.Join(dir, fmt.Sprintf("%d-%s", time.Now().UnixNano(), fileName))
	if err := os.WriteFile(p, data, 0644); err != nil {
		return 0, err
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	res, err := s.DB.Exec(`INSERT INTO release_assets(owner,name,release_id,file_name,content_type,size,path,created_at)
		VALUES(?,?,?,?,?,?,?,?)`, owner, name, releaseID, fileName, contentType, len(data), p, nowRFC())
	if err != nil {
		_ = os.Remove(p)
		return 0, err
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// ReleaseAssetPath returns the on-disk path + metadata for an asset id.
func (s *Store) ReleaseAssetPath(owner, name string, assetID int64) (string, string, int64, error) {
	var p, fn, ct string
	var size int64
	err := s.DB.QueryRow(`SELECT path,file_name,content_type,size FROM release_assets WHERE owner=? AND name=? AND id=?`, owner, name, assetID).Scan(&p, &fn, &ct, &size)
	if err != nil {
		return "", "", 0, fmt.Errorf("asset %d not found", assetID)
	}
	_, _ = s.DB.Exec(`UPDATE release_assets SET download_count=download_count+1 WHERE id=?`, assetID)
	return p, ct, size, nil
}

// DeleteReleaseAsset removes one asset by id or name.
func (s *Store) DeleteReleaseAsset(owner, name string, releaseID int64, assetID int64) error {
	if err := s.checkWritable(owner, name); err != nil {
		return err
	}
	var p string
	if err := s.DB.QueryRow(`SELECT path FROM release_assets WHERE owner=? AND name=? AND release_id=? AND id=?`, owner, name, releaseID, assetID).Scan(&p); err != nil {
		return fmt.Errorf("asset %d not found", assetID)
	}
	_ = os.Remove(p)
	_, err := s.DB.Exec(`DELETE FROM release_assets WHERE owner=? AND name=? AND id=?`, owner, name, assetID)
	return err
}

// ---- Labels ----

var defaultLabels = [][3]string{
	{"bug", "d73a4a", "Something isn't working"},
	{"documentation", "0075ca", "Improvements or additions to documentation"},
	{"duplicate", "cfd3d7", "This issue or pull request already exists"},
	{"enhancement", "a2eeef", "New feature or request"},
	{"good first issue", "7057ff", "Good for newcomers"},
	{"help wanted", "008672", "Extra attention is needed"},
	{"invalid", "e4e669", "This doesn't seem right"},
	{"question", "d876e3", "Further information is requested"},
	{"wontfix", "ffffff", "This will not be worked on"},
}

// SeedDefaultLabels adds GitHub's default label set to a new repo.
func (s *Store) SeedDefaultLabels(owner, name string) {
	for _, l := range defaultLabels {
		_, _ = s.DB.Exec(`INSERT INTO labels(owner,name,label_name,color,description) VALUES(?,?,?,?,?)
			ON CONFLICT(owner,name,label_name) DO NOTHING`, owner, name, l[0], l[1], l[2])
	}
}

type Label struct {
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

func (s *Store) ListLabels(owner, name string) ([]Label, error) {
	if _, err := s.Repo2(owner, name); err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(`SELECT label_name,color,description FROM labels WHERE owner=? AND name=? ORDER BY label_name`, owner, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Label
	for rows.Next() {
		var l Label
		if err := rows.Scan(&l.Name, &l.Color, &l.Description); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) GetLabel(owner, name, label string) (Label, error) {
	var l Label
	err := s.DB.QueryRow(`SELECT label_name,color,description FROM labels WHERE owner=? AND name=? AND label_name=?`, owner, name, label).Scan(&l.Name, &l.Color, &l.Description)
	if err != nil {
		return Label{}, fmt.Errorf("label %q not found", label)
	}
	return l, nil
}

func normColor(c string) string {
	c = strings.TrimPrefix(strings.TrimSpace(c), "#")
	if c == "" {
		c = "ededed"
	}
	return c
}

func (s *Store) CreateLabel(owner, name, label, color, desc string, actor string) (Label, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return Label{}, err
	}
	if _, err := s.Repo2(owner, name); err != nil {
		return Label{}, err
	}
	if label == "" {
		return Label{}, fmt.Errorf("name is required")
	}
	if _, err := s.GetLabel(owner, name, label); err == nil {
		return Label{}, fmt.Errorf("label %q already exists", label)
	}
	l := Label{Name: label, Color: normColor(color), Description: desc}
	if _, err := s.DB.Exec(`INSERT INTO labels(owner,name,label_name,color,description) VALUES(?,?,?,?,?)`, owner, name, l.Name, l.Color, l.Description); err != nil {
		return Label{}, err
	}
	s.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "label_created", map[string]any{"label": l.Name, "actor": actor})
	return l, nil
}

func (s *Store) UpdateLabel(owner, name, label, newName, color, desc string, actor string) (Label, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return Label{}, err
	}
	l, err := s.GetLabel(owner, name, label)
	if err != nil {
		return Label{}, err
	}
	if newName != "" && newName != label {
		l.Name = newName
		_, _ = s.DB.Exec(`UPDATE issue_labels SET label_name=? WHERE owner=? AND name=? AND label_name=?`, newName, owner, name, label)
	}
	if color != "" {
		l.Color = normColor(color)
	}
	if desc != "" {
		l.Description = desc
	}
	if _, err := s.DB.Exec(`UPDATE labels SET label_name=?,color=?,description=? WHERE owner=? AND name=? AND label_name=?`, l.Name, l.Color, l.Description, owner, name, label); err != nil {
		return Label{}, err
	}
	s.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "label_updated", map[string]any{"label": l.Name, "actor": actor})
	return l, nil
}

func (s *Store) DeleteLabel(owner, name, label, actor string) error {
	if err := s.checkWritable(owner, name); err != nil {
		return err
	}
	if _, err := s.GetLabel(owner, name, label); err != nil {
		return err
	}
	_, _ = s.DB.Exec(`DELETE FROM labels WHERE owner=? AND name=? AND label_name=?`, owner, name, label)
	_, _ = s.DB.Exec(`DELETE FROM issue_labels WHERE owner=? AND name=? AND label_name=?`, owner, name, label)
	s.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "label_deleted", map[string]any{"label": label, "actor": actor})
	return nil
}

// IssueLabels returns the label names attached to an issue.
func (s *Store) IssueLabels(owner, name string, number int) []string {
	rows, err := s.DB.Query(`SELECT label_name FROM issue_labels WHERE owner=? AND name=? AND issue_number=? ORDER BY label_name`, owner, name, number)
	if err != nil {
		return []string{}
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var l string
		if rows.Scan(&l) == nil {
			out = append(out, l)
		}
	}
	return out
}

// SetIssueLabels replaces the label set of an issue (creating unknown labels is
// not implicit; unknown labels are ignored like GitHub).
func (s *Store) SetIssueLabels(owner, name string, number int, labels []string) {
	_, _ = s.DB.Exec(`DELETE FROM issue_labels WHERE owner=? AND name=? AND issue_number=?`, owner, name, number)
	for _, l := range labels {
		if _, err := s.GetLabel(owner, name, l); err != nil {
			continue
		}
		_, _ = s.DB.Exec(`INSERT OR IGNORE INTO issue_labels(owner,name,issue_number,label_name) VALUES(?,?,?,?)`, owner, name, number, l)
	}
}

// RepoUpdate holds mutable repo settings (gh repo edit).
type RepoUpdate struct {
	Name          string
	Description   *string
	Homepage      *string
	DefaultBranch *string
	HasIssues     *bool
	HasWiki       *bool
	HasProjects   *bool
}

// UpdateRepo applies repo settings and/or renames the repository. Renaming
// moves the bare repository directory and updates every metadata table.
func (s *Store) UpdateRepo(owner, name string, upd RepoUpdate, actor string) (Repo, error) {
	if err := s.checkWritable(owner, name); err != nil {
		return Repo{}, err
	}
	repo, err := s.Repo2(owner, name)
	if err != nil {
		return Repo{}, err
	}
	newName := name
	if upd.Name != "" && upd.Name != name {
		if !validRepoSegment(upd.Name) {
			return Repo{}, fmt.Errorf("invalid repository name %q", upd.Name)
		}
		if _, err := s.Repo2(owner, upd.Name); err == nil {
			return Repo{}, fmt.Errorf("repository %s/%s already exists", owner, upd.Name)
		}
		newName = upd.Name
	}
	if upd.DefaultBranch != nil && *upd.DefaultBranch != "" {
		br := *upd.DefaultBranch
		if RefSHA(s.RepoDir(owner, name), "refs/heads/"+br) == "" {
			return Repo{}, fmt.Errorf("branch %q not found", br)
		}
		if _, err := git(s.RepoDir(owner, name), actor, "symbolic-ref", "HEAD", "refs/heads/"+br); err != nil {
			return Repo{}, err
		}
		repo.DefaultBranch = br
	}
	if upd.Description != nil {
		repo.Description = *upd.Description
	}
	if newName != name {
		oldDir := s.RepoDir(owner, name)
		newDir := s.RepoDir(owner, newName)
		if _, err := os.Stat(oldDir); err == nil {
			if err := os.Rename(oldDir, newDir); err != nil {
				return Repo{}, fmt.Errorf("move repository: %w", err)
			}
		}
		tx, err := s.DB.Begin()
		if err != nil {
			return Repo{}, err
		}
		rollback := func(e error) (Repo, error) {
			_ = tx.Rollback()
			_ = os.Rename(newDir, oldDir)
			return Repo{}, e
		}
		stmts := []string{
			`UPDATE repos SET name=? WHERE owner=? AND name=?`,
			`UPDATE branches_owner SET name=? WHERE owner=? AND name=?`,
			`UPDATE comments SET name=? WHERE owner=? AND name=?`,
			`UPDATE reviews SET name=? WHERE owner=? AND name=?`,
			`UPDATE prs SET name=? WHERE owner=? AND name=?`,
			`UPDATE issue_comments SET name=? WHERE owner=? AND name=?`,
			`UPDATE issues SET name=? WHERE owner=? AND name=?`,
			`UPDATE issue_labels SET name=? WHERE owner=? AND name=?`,
			`UPDATE action_runs SET name=? WHERE owner=? AND name=?`,
			`UPDATE labels SET name=? WHERE owner=? AND name=?`,
			`UPDATE releases SET name=? WHERE owner=? AND name=?`,
			`UPDATE release_assets SET name=? WHERE owner=? AND name=?`,
			`UPDATE counters SET name=? WHERE owner=? AND name=?`,
			`UPDATE repos_external_meta SET name=? WHERE owner=? AND name=?`,
		}
		for _, q := range stmts {
			if _, err := tx.Exec(q, newName, owner, name); err != nil {
				return rollback(err)
			}
		}
		if _, err := tx.Exec(`UPDATE watches SET resource_id=? WHERE resource_id=?`, "github.repo/"+owner+"/"+newName, "github.repo/"+owner+"/"+name); err != nil {
			return rollback(err)
		}
		if err := tx.Commit(); err != nil {
			return rollback(err)
		}
		name = newName
		s.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "repo_renamed", map[string]any{"old_name": owner + "/" + repo.Name, "new_name": owner + "/" + newName, "actor": actor})
		_, _ = s.DB.Exec(`UPDATE repos SET description=?, default_branch=? WHERE owner=? AND name=?`, repo.Description, repo.DefaultBranch, owner, name)
	} else {
		if _, err := s.DB.Exec(`UPDATE repos SET description=?, default_branch=? WHERE owner=? AND name=?`, repo.Description, repo.DefaultBranch, owner, name); err != nil {
			return Repo{}, err
		}
	}
	repo.Name = name
	if upd.HasIssues != nil {
		v := 0
		if *upd.HasIssues {
			v = 1
		}
		_, _ = s.DB.Exec(`UPDATE repos SET has_issues=? WHERE owner=? AND name=?`, v, owner, name)
	}
	if upd.HasWiki != nil {
		v := 0
		if *upd.HasWiki {
			v = 1
		}
		_, _ = s.DB.Exec(`UPDATE repos SET has_wiki=? WHERE owner=? AND name=?`, v, owner, name)
	}
	if upd.HasProjects != nil {
		v := 0
		if *upd.HasProjects {
			v = 1
		}
		_, _ = s.DB.Exec(`UPDATE repos SET has_projects=? WHERE owner=? AND name=?`, v, owner, name)
	}
	if newName != name {
		// handled above
	}
	r, _ := s.Repo2(owner, repo.Name)
	_ = json.Marshal
	_ = sql.ErrNoRows
	return r, nil
}

// RepoHomepage reads the homepage column for a repo ("" if unset).
func (s *Store) RepoHomepage(owner, name string) string {
	var h string
	_ = s.DB.QueryRow(`SELECT homepage FROM repos WHERE owner=? AND name=?`, owner, name).Scan(&h)
	return h
}

// ---- HTTP handlers ----

func (s *Server) hLabels(w http.ResponseWriter, r *http.Request, sub *Subaccount, owner, name string, rest []string) {
	if _, err := s.st.Repo2(owner, name); err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		ls, _ := s.st.ListLabels(owner, name)
		if ls == nil {
			ls = []Label{}
		}
		writeJSON(w, 200, ls)
	case len(rest) == 0 && r.Method == http.MethodPost:
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required")
			return
		}
		var b struct {
			Name        string `json:"name"`
			NewName     string `json:"new_name"`
			Color       string `json:"color"`
			Description string `json:"description"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		l, err := s.st.CreateLabel(owner, name, b.Name, b.Color, b.Description, sub.Login)
		if err != nil {
			writeErr(w, 422, err.Error())
			return
		}
		writeJSON(w, 201, l)
	case len(rest) == 1 && r.Method == http.MethodGet:
		l, err := s.st.GetLabel(owner, name, rest[0])
		if err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		writeJSON(w, 200, l)
	case len(rest) == 1 && (r.Method == http.MethodPatch || r.Method == http.MethodPost):
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required")
			return
		}
		var b struct {
			NewName     string `json:"new_name"`
			Color       string `json:"color"`
			Description string `json:"description"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		l, err := s.st.UpdateLabel(owner, name, rest[0], b.NewName, b.Color, b.Description, sub.Login)
		if err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		writeJSON(w, 200, l)
	case len(rest) == 1 && r.Method == http.MethodDelete:
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required")
			return
		}
		if err := s.st.DeleteLabel(owner, name, rest[0], sub.Login); err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		w.WriteHeader(204)
	default:
		writeErr(w, 404, "unsupported by github-proxy: labels endpoint")
	}
}

func (s *Server) hReleases(w http.ResponseWriter, r *http.Request, sub *Subaccount, owner, name string, rest []string) {
	if _, err := s.st.Repo2(owner, name); err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		rels, _ := s.st.releasesByRepo(owner, name)
		out := []map[string]any{}
		for _, rel := range rels {
			out = append(out, s.st.ReleaseJSON(rel, owner, name))
		}
		writeJSON(w, 200, out)
	case len(rest) == 0 && r.Method == http.MethodPost:
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required")
			return
		}
		var b struct {
			TagName         string `json:"tag_name"`
			Name            string `json:"name"`
			Body            string `json:"body"`
			TargetCommitish string `json:"target_commitish"`
			Draft           bool   `json:"draft"`
			Prerelease      bool   `json:"prerelease"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		rel, err := s.st.CreateRelease(owner, name, b.TagName, b.Name, b.Body, b.TargetCommitish, sub.Login, b.Draft, b.Prerelease)
		if err != nil {
			writeErr(w, 422, err.Error())
			return
		}
		writeJSON(w, 201, s.st.ReleaseJSON(rel, owner, name))
	case len(rest) == 2 && rest[0] == "tags" && r.Method == http.MethodGet:
		rel, err := s.st.releaseByTag(owner, name, rest[1])
		if err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		writeJSON(w, 200, s.st.ReleaseJSON(rel, owner, name))
	case len(rest) == 1 && r.Method == http.MethodGet:
		id := atoi64(rest[0])
		rel, err := s.st.releaseByID(owner, name, id)
		if err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		writeJSON(w, 200, s.st.ReleaseJSON(rel, owner, name))
	case len(rest) == 1 && (r.Method == http.MethodPatch || r.Method == http.MethodPost):
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required")
			return
		}
		var upd map[string]any
		_ = json.NewDecoder(r.Body).Decode(&upd)
		rel, err := s.st.UpdateRelease(owner, name, atoi64(rest[0]), upd)
		if err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		writeJSON(w, 200, s.st.ReleaseJSON(rel, owner, name))
	case len(rest) == 1 && r.Method == http.MethodDelete:
		if roleLevel(sub.Role) < 20 {
			writeErr(w, 403, "developer role required")
			return
		}
		if err := s.st.DeleteRelease(owner, name, atoi64(rest[0])); err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		w.WriteHeader(204)
	case len(rest) >= 3 && rest[1] == "assets":
		relID := atoi64(rest[0])
		if _, err := s.st.releaseByID(owner, name, relID); err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		if len(rest) == 3 && rest[2] == "upload" && r.Method == http.MethodPost {
			if roleLevel(sub.Role) < 20 {
				writeErr(w, 403, "developer role required")
				return
			}
			data, err := io.ReadAll(io.LimitReader(r.Body, 200<<20))
			if err != nil {
				writeErr(w, 400, err.Error())
				return
			}
			fn := r.URL.Query().Get("name")
			if fn == "" {
				fn = "asset"
			}
			id, err := s.st.AddReleaseAsset(owner, name, relID, fn, r.Header.Get("Content-Type"), data)
			if err != nil {
				writeErr(w, 422, err.Error())
				return
			}
			writeJSON(w, 201, map[string]any{"id": id, "name": fn, "size": len(data), "content_type": r.Header.Get("Content-Type"),
				"browser_download_url": s.host + "/api/v3/repos/" + owner + "/" + name + "/releases/assets/" + fmt.Sprint(id), "url": "https://api.github.com/repos/" + owner + "/" + name + "/releases/assets/" + fmt.Sprint(id)})
			return
		}
		if len(rest) == 3 && r.Method == http.MethodGet {
			p, ct, _, err := s.st.ReleaseAssetPath(owner, name, atoi64(rest[2]))
			if err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			data, err := os.ReadFile(p)
			if err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			if ct == "" {
				ct = "application/octet-stream"
			}
			w.Header().Set("Content-Type", ct)
			_, _ = w.Write(data)
			return
		}
		if len(rest) == 3 && r.Method == http.MethodDelete {
			if roleLevel(sub.Role) < 20 {
				writeErr(w, 403, "developer role required")
				return
			}
			if err := s.st.DeleteReleaseAsset(owner, name, relID, atoi64(rest[2])); err != nil {
				writeErr(w, 404, err.Error())
				return
			}
			w.WriteHeader(204)
			return
		}
		writeErr(w, 405, "method not allowed")
	default:
		writeErr(w, 404, "unsupported by github-proxy: releases endpoint")
	}
}

// GET/DELETE /repos/{owner}/{name}/releases/assets/{asset_id} (direct asset URL)
func (s *Server) hReleaseAsset(w http.ResponseWriter, r *http.Request, owner, name string, assetID int64) {
	switch r.Method {
	case http.MethodGet:
		p, ct, _, err := s.st.ReleaseAssetPath(owner, name, assetID)
		if err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		data, err := os.ReadFile(p)
		if err != nil {
			writeErr(w, 404, err.Error())
			return
		}
		if ct == "" {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		_, _ = w.Write(data)
	case http.MethodDelete:
		_, _ = s.st.DB.Exec(`DELETE FROM release_assets WHERE owner=? AND name=? AND id=?`, owner, name, assetID)
		w.WriteHeader(204)
	default:
		writeErr(w, 405, "method not allowed")
	}
}

func atoi64(s string) int64 {
	var v int64
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		v = v*10 + int64(c-'0')
	}
	return v
}

// RepoFlags returns has_issues/has_wiki/has_projects for repo.
func (s *Store) RepoFlags(owner, name string) (issues, wiki, projects bool) {
	var a, b, c int
	_ = s.DB.QueryRow(`SELECT has_issues,has_wiki,has_projects FROM repos WHERE owner=? AND name=?`, owner, name).Scan(&a, &b, &c)
	return a != 0, b != 0, c != 0
}

// DeleteIssue removes an issue and its comments/labels.
func (s *Store) DeleteIssue(owner, name string, number int, actor string) error {
	if err := s.checkWritable(owner, name); err != nil {
		return err
	}
	var n int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM issues WHERE owner=? AND name=? AND number=?`, owner, name, number).Scan(&n); err != nil || n == 0 {
		return fmt.Errorf("issue #%d not found", number)
	}
	_, _ = s.DB.Exec(`DELETE FROM issue_comments WHERE owner=? AND name=? AND issue_number=?`, owner, name, number)
	_, _ = s.DB.Exec(`DELETE FROM issue_labels WHERE owner=? AND name=? AND issue_number=?`, owner, name, number)
	_, err := s.DB.Exec(`DELETE FROM issues WHERE owner=? AND name=? AND number=?`, owner, name, number)
	s.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "issue_deleted", map[string]any{"number": number, "actor": actor})
	return err
}
