package proxy

// GraphQL object providers: maps from GraphQL field name to values or lazy
// resolver functions. Combined with the schema subset, every field on the
// GitHub types resolves from these maps.

import (
	"strconv"
	"strings"

	"github.com/graphql-go/graphql"
)

// ---------- Repository ----------

func (s *Server) newGqlRepo(eff *Subaccount, repo Repo) map[string]any {
	owner, name := repo.Owner, repo.Name
	hasIssues, hasWiki, hasProjects := s.st.RepoFlags(owner, name)
	external := s.st.RepoIsExternal(owner, name)
	viewerPerm := gqlPermission(eff.Role)
	return map[string]any{
		"__typename": "Repository", "id": "R_" + owner + "_" + name, "name": name, "nameWithOwner": owner + "/" + name,
		"description": repo.Description, "descriptionHTML": "<p>" + repo.Description + "</p>",
		"isPrivate": false, "isFork": false, "isArchived": false, "isDisabled": false, "isLocked": false,
		"isMirror": external, "isTemplate": false, "isInOrganization": true, "isEmpty": false,
		"visibility": "PUBLIC", "url": s.host + "/" + owner + "/" + name, "urlClone": s.host + "/" + owner + "/" + name + ".git",
		"sshUrl": "", "homepageUrl": s.st.RepoHomepage(owner, name),
		"createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z", "pushedAt": nil,
		"stargazerCount": 0, "forkCount": 0, "diskUsage": 0,
		"defaultBranchRef": map[string]any{
			"__typename": "Ref", "id": "REF_" + owner + "_" + name, "name": repo.DefaultBranch, "prefix": "refs/heads/",
			"target": map[string]any{"__typename": "Commit", "oid": RefSHA(s.st.RepoDir(owner, name), "refs/heads/"+repo.DefaultBranch), "committedDate": "2026-01-01T00:00:00Z"},
		},
		"viewerPermission": viewerPerm, "viewerCanAdminister": eff.Role == "maintainer", "viewerCanPush": roleLevel(eff.Role) >= 20,
		"viewerCanCreateProjects": false, "viewerCanSubscribe": false, "viewerCanUpdateTopics": false, "viewerHasStarred": false,
		"hasIssuesEnabled": hasIssues, "hasWikiEnabled": hasWiki, "hasProjectsEnabled": hasProjects, "hasDiscussionsEnabled": false,
		"mergeCommitAllowed": true, "rebaseMergeAllowed": true, "squashMergeAllowed": true, "deleteBranchOnMerge": false,
		"isSecurityPolicyEnabled": false, "autoMergeAllowed": false, "viewerCanCreateIssues": roleLevel(eff.Role) >= 20,
		"viewerDefaultMergeMethod": "MERGE", "viewerDefaultCommitEmail": "", "canAdminister": eff.Role == "maintainer",
		"primaryLanguage": nil, "licenseInfo": nil, "latestRelease": nil, "parent": nil, "mergeQueue": nil,
		"repositoryTopics": map[string]any{"nodes": []any{}}, "collaborators": map[string]any{"nodes": []any{}},
		"assignableUsers": map[string]any{"nodes": []any{}}, "mentionableUsers": map[string]any{"nodes": []any{}},
		"milestones": map[string]any{"nodes": []any{}}, "contactLinks": []any{}, "codeOfConduct": nil,
		"owner": s.gqlOwnerForRepo(owner),
		// resolver fields
		"_issues":             func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoIssues(eff, repo, p), nil },
		"_issue":              func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoIssue(eff, repo, p), nil },
		"_issueOrPullRequest": func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoIssueOrPR(eff, repo, p), nil },
		"_pullRequests":       func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoPRs(eff, repo, p), nil },
		"_pullRequest":        func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoPR(eff, repo, p), nil },
		"_labels":             func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoLabels(eff, repo, p), nil },
		"_label":              func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoLabel(repo, p), nil },
		"_releases":           func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoReleases(eff, repo, p), nil },
		"_release":            func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoRelease(repo, p), nil },
		"_branches":           func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoBranches(repo, p), nil },
		"_ref":                func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoRef(repo, p), nil },
		"_object":             func(p graphql.ResolveParams) (interface{}, error) { return s.gqlRepoObject(repo, p), nil },
	}
}

func (s *Server) gqlOwnerForRepo(owner string) map[string]any {
	return map[string]any{
		"__typename": "Organization", "id": "O_" + owner, "login": owner, "name": owner,
		"avatarUrl": "", "url": s.host + "/" + owner, "resourcePath": "/" + owner,
	}
}

// gqlRepoIssues implements Repository.issues(first, states, filterBy, labels).
func (s *Server) gqlRepoIssues(eff *Subaccount, repo Repo, p graphql.ResolveParams) interface{} {
	owner, name := repo.Owner, repo.Name
	states := stateFilterFromArg(p.Args["states"])
	if len(states) == 0 {
		states["open"] = true
	}
	filterLabels := strSliceArg(p.Args, "labels")
	var createdBy string
	noMatches := false
	if fb, ok := p.Args["filterBy"].(map[string]interface{}); ok {
		createdBy = strArg(fb, "createdBy")
		// The proxy has no assignees/mentions: filters on them match nothing.
		if strArg(fb, "assignee") != "" || strArg(fb, "mentioned") != "" {
			noMatches = true
		}
	}
	if noMatches {
		return map[string]any{"totalCount": 0, "nodes": []any{},
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}
	}
	type row struct {
		n                       int
		title, body, st, author string
	}
	rows, _ := s.st.DB.Query(`SELECT number,title,body,state,author FROM issues WHERE owner=? AND name=? ORDER BY updated_at DESC, number DESC`, owner, name)
	var list []row
	if rows != nil {
		for rows.Next() {
			var r row
			if rows.Scan(&r.n, &r.title, &r.body, &r.st, &r.author) == nil {
				list = append(list, r)
			}
		}
		rows.Close()
	}
	var nodes []any
	for _, r := range list {
		if !states[strings.ToLower(r.st)] && !states["all"] {
			continue
		}
		if createdBy != "" && r.author != createdBy {
			continue
		}
		if len(filterLabels) > 0 {
			have := map[string]bool{}
			for _, l := range s.st.IssueLabels(owner, name, r.n) {
				have[l] = true
			}
			ok := true
			for _, want := range filterLabels {
				if !have[want] {
					ok = false
				}
			}
			if !ok {
				continue
			}
		}
		nodes = append(nodes, s.gqlIssueObjFull(owner, name, r.n, r.title, r.body, r.st, r.author))
	}
	if nodes == nil {
		nodes = []any{}
	}
	return map[string]any{"totalCount": len(nodes), "nodes": nodes,
		"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}
}

func (s *Server) gqlRepoIssue(eff *Subaccount, repo Repo, p graphql.ResolveParams) interface{} {
	n := intArg(p.Args, "number", 0)
	var title, body, state, author string
	if err := s.st.DB.QueryRow(`SELECT title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, repo.Owner, repo.Name, n).Scan(&title, &body, &state, &author); err != nil {
		return nil
	}
	return s.gqlIssueObjFull(repo.Owner, repo.Name, n, title, body, state, author)
}

func (s *Server) gqlRepoIssueOrPR(eff *Subaccount, repo Repo, p graphql.ResolveParams) interface{} {
	n := intArg(p.Args, "number", 0)
	var title, body, state, author string
	if err := s.st.DB.QueryRow(`SELECT title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, repo.Owner, repo.Name, n).Scan(&title, &body, &state, &author); err == nil {
		obj := s.gqlIssueObjFull(repo.Owner, repo.Name, n, title, body, state, author)
		obj["__typename"] = "Issue"
		return obj
	}
	prs, _ := s.st.PRs(repo.Owner, repo.Name)
	for _, pr := range prs {
		if pr.Number == n {
			obj := s.gqlPRObj(repo.Owner, repo.Name, eff, pr)
			obj["__typename"] = "PullRequest"
			return obj
		}
	}
	return nil
}

func (s *Server) gqlRepoPRs(eff *Subaccount, repo Repo, p graphql.ResolveParams) interface{} {
	states := stateFilterFromArg(p.Args["states"])
	if len(states) == 0 {
		states["open"] = true
	}
	headRef := strArg(p.Args, "headRefName")
	baseRef := strArg(p.Args, "baseRefName")
	prs, _ := s.st.PRs(repo.Owner, repo.Name)
	var nodes []any
	for _, pr := range prs {
		if !states[strings.ToLower(pr.State)] && !states["all"] {
			continue
		}
		if headRef != "" && pr.Head != headRef {
			continue
		}
		if baseRef != "" && pr.Base != baseRef {
			continue
		}
		if lv := roleLevel(eff.Role); lv >= 20 && lv < 30 && pr.Author != eff.Login && s.st.BranchOwner(repo.Owner, repo.Name, pr.Head) != eff.Login {
			continue
		}
		nodes = append(nodes, s.gqlPRObj(repo.Owner, repo.Name, eff, pr))
	}
	if nodes == nil {
		nodes = []any{}
	}
	return map[string]any{"totalCount": len(nodes), "nodes": nodes,
		"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}
}

func (s *Server) gqlRepoPR(eff *Subaccount, repo Repo, p graphql.ResolveParams) interface{} {
	n := intArg(p.Args, "number", 0)
	prs, _ := s.st.PRs(repo.Owner, repo.Name)
	for _, pr := range prs {
		if pr.Number == n {
			return s.gqlPRObj(repo.Owner, repo.Name, eff, pr)
		}
	}
	return nil
}

func (s *Server) gqlRepoLabels(eff *Subaccount, repo Repo, p graphql.ResolveParams) interface{} {
	ls, _ := s.st.ListLabels(repo.Owner, repo.Name)
	filter := strings.ToLower(strArg(p.Args, "query"))
	var nodes []any
	for _, l := range ls {
		if filter != "" && !strings.Contains(strings.ToLower(l.Name), filter) {
			continue
		}
		nodes = append(nodes, map[string]any{"__typename": "Label", "id": "L_" + l.Name, "name": l.Name, "color": l.Color, "description": l.Description, "isDefault": false})
	}
	if nodes == nil {
		nodes = []any{}
	}
	return map[string]any{"totalCount": len(nodes), "nodes": nodes,
		"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}
}

func (s *Server) gqlRepoLabel(repo Repo, p graphql.ResolveParams) interface{} {
	name := strArg(p.Args, "name")
	l, err := s.st.GetLabel(repo.Owner, repo.Name, name)
	if err != nil {
		return nil
	}
	return map[string]any{"__typename": "Label", "id": "L_" + l.Name, "name": l.Name, "color": l.Color, "description": l.Description, "isDefault": false}
}

func (s *Server) gqlRepoReleases(eff *Subaccount, repo Repo, p graphql.ResolveParams) interface{} {
	rels, _ := s.st.releasesByRepo(repo.Owner, repo.Name)
	var nodes []any
	for i, rel := range rels {
		nodes = append(nodes, s.gqlReleaseObj(rel, repo, i == 0))
	}
	if nodes == nil {
		nodes = []any{}
	}
	return map[string]any{"totalCount": len(nodes), "nodes": nodes,
		"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}
}

func (s *Server) gqlRepoRelease(repo Repo, p graphql.ResolveParams) interface{} {
	tag := strArg(p.Args, "tagName")
	rel, err := s.st.releaseByTag(repo.Owner, repo.Name, tag)
	if err != nil {
		if tag == "" {
			rels, _ := s.st.releasesByRepo(repo.Owner, repo.Name)
			if len(rels) > 0 {
				rel, err = rels[0], nil
			}
		}
		if err != nil {
			return nil
		}
	}
	return s.gqlReleaseObj(rel, repo, true)
}

func (s *Server) gqlRepoBranches(repo Repo, p graphql.ResolveParams) interface{} {
	brs, _ := s.st.Branches(repo.Owner, repo.Name)
	var nodes []any
	for _, b := range brs {
		nodes = append(nodes, map[string]any{
			"__typename": "Ref", "id": "REF_" + repo.Owner + "_" + repo.Name + "_" + b.Name, "name": b.Name, "prefix": "refs/heads/",
			"target": map[string]any{"__typename": "Commit", "oid": b.SHA, "committedDate": "2026-01-01T00:00:00Z"},
		})
	}
	if nodes == nil {
		nodes = []any{}
	}
	return map[string]any{"totalCount": len(nodes), "nodes": nodes,
		"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}
}

func (s *Server) gqlRepoRef(repo Repo, p graphql.ResolveParams) interface{} {
	qualified := strArg(p.Args, "qualifiedName")
	name := strings.TrimPrefix(qualified, "refs/heads/")
	name = strings.TrimPrefix(name, "refs/tags/")
	dir := s.st.RepoDir(repo.Owner, repo.Name)
	sha := RefSHA(dir, "refs/heads/"+name)
	prefix := "refs/heads/"
	if sha == "" {
		sha = RefSHA(dir, "refs/tags/"+name)
		prefix = "refs/tags/"
	}
	if sha == "" {
		return nil
	}
	return map[string]any{
		"__typename": "Ref", "id": "REF_" + repo.Owner + "_" + repo.Name + "_" + name, "name": name, "prefix": prefix,
		"target": map[string]any{"__typename": "Commit", "oid": sha, "committedDate": "2026-01-01T00:00:00Z"},
	}
}

func (s *Server) gqlRepoObject(repo Repo, p graphql.ResolveParams) interface{} {
	expr := strArg(p.Args, "expression")
	oid := strArg(p.Args, "oid")
	dir := s.st.RepoDir(repo.Owner, repo.Name)
	rev := oid
	if expr != "" {
		rev = expr
	}
	sha := RefSHA(dir, rev)
	if sha == "" {
		return nil
	}
	return map[string]any{"__typename": "Commit", "oid": sha, "committedDate": "2026-01-01T00:00:00Z"}
}

// ---------- Issue ----------

func (s *Server) gqlIssueObjFull(owner, name string, n int, title, body, state, author string) map[string]any {
	labels := s.st.IssueLabels(owner, name, n)
	var labelNodes []any
	for _, l := range labels {
		if lab, err := s.st.GetLabel(owner, name, l); err == nil {
			labelNodes = append(labelNodes, map[string]any{"__typename": "Label", "id": "L_" + lab.Name, "name": lab.Name, "color": lab.Color, "description": lab.Description})
		}
	}
	if labelNodes == nil {
		labelNodes = []any{}
	}
	comments, _ := s.st.IssueComments(owner, name, n)
	var commentNodes []any
	for _, c := range comments {
		commentNodes = append(commentNodes, map[string]any{
			"__typename": "IssueComment", "id": "IC_" + strconv.FormatInt(c.ID, 10), "body": c.Body,
			"author": s.gqlUserMini(c.Author), "authorAssociation": "MEMBER", "viewerDidAuthor": false, "createdAt": "2026-01-01T00:00:00Z",
			"updatedAt": "2026-01-01T00:00:00Z", "url": "", "reactionGroups": []any{},
			"isMinimized": false, "minimizedReason": "", "includesCreatedEdit": false, "editor": nil,
		})
	}
	if commentNodes == nil {
		commentNodes = []any{}
	}
	return map[string]any{
		"__typename": "Issue", "id": gqlIssueID(owner, name, n), "number": n, "title": title, "body": body,
		"bodyHTML": "<p>" + body + "</p>", "bodyText": body, "state": strings.ToUpper(state),
		"stateReason": nil, "author": s.gqlUserMini(author),
		"createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z", "closedAt": nil,
		"url": s.host + "/" + owner + "/" + name + "/issues/" + strconv.Itoa(n), "resourcePath": "",
		"labels":    map[string]any{"totalCount": len(labelNodes), "nodes": labelNodes, "pageInfo": gqlPageInfo()},
		"comments":  map[string]any{"totalCount": len(commentNodes), "nodes": commentNodes, "pageInfo": gqlPageInfo()},
		"assignees": map[string]any{"totalCount": 0, "nodes": []any{}, "pageInfo": gqlPageInfo()},
		"milestone": nil, "reactionGroups": []any{}, "projectCards": map[string]any{"totalCount": 0, "nodes": []any{}},
		"repository": s.newGqlRepoBrief(owner, name),
	}
}

func (s *Server) newGqlRepoBrief(owner, name string) map[string]any {
	if _, err := s.st.Repo2(owner, name); err != nil {
		return nil
	}
	return map[string]any{"__typename": "Repository", "id": "R_" + owner + "_" + name, "name": name, "nameWithOwner": owner + "/" + name, "isPrivate": false,
		"owner": s.gqlOwnerForRepo(owner)}
}

// gqlUserMini is the compact User object referenced by author/owner fields.
func (s *Server) gqlUserMini(login string) map[string]any {
	if login == "" {
		login = "ghost"
	}
	name := login
	email := login + "@github-proxy.local"
	return map[string]any{"__typename": "User", "id": "U_" + login, "login": login, "name": name, "email": email,
		"avatarUrl": "", "url": s.host + "/" + login, "resourcePath": "/" + login, "createdAt": "2026-01-01T00:00:00Z",
		"updatedAt": "2026-01-01T00:00:00Z", "bio": "", "company": "", "location": "", "websiteUrl": ""}
}

// ---------- PullRequest ----------

func (s *Server) gqlPRObj(owner, name string, eff *Subaccount, p PR) map[string]any {
	headOID := RefSHA(s.st.RepoDir(owner, name), "refs/heads/"+p.Head)
	if headOID == "" {
		headOID = p.MergeSHA
	}
	comments, _ := s.st.Comments(owner, name, p.Number)
	commentNodes := []any{}
	for _, c := range comments {
		commentNodes = append(commentNodes, map[string]any{
			"__typename": "IssueComment", "id": "C_" + strconv.FormatInt(c.ID, 10), "body": c.Body,
			"author": s.gqlUserMini(c.Author), "authorAssociation": "MEMBER", "viewerDidAuthor": false, "createdAt": "2026-01-01T00:00:00Z",
			"updatedAt": "2026-01-01T00:00:00Z", "url": "", "reactionGroups": []any{},
			"isMinimized": false, "minimizedReason": "", "includesCreatedEdit": false, "editor": nil,
		})
	}
	reviews, _ := s.st.Reviews(owner, name, p.Number)
	reviewNodes := []any{}
	for _, rv := range reviews {
		st := strings.ToUpper(rv.State)
		switch st {
		case "APPROVE", "APPROVED":
			st = "APPROVED"
		case "REQUEST_CHANGES", "CHANGES_REQUESTED":
			st = "CHANGES_REQUESTED"
		case "COMMENT", "COMMENTED":
			st = "COMMENTED"
		case "DISMISS", "DISMISSED":
			st = "DISMISSED"
		default:
			st = "COMMENTED"
		}
		reviewNodes = append(reviewNodes, map[string]any{
			"__typename": "PullRequestReview", "id": "RV_" + strconv.FormatInt(rv.ID, 10), "body": rv.Body,
			"state": st, "author": s.gqlUserMini(rv.Reviewer), "authorAssociation": "MEMBER", "viewerDidAuthor": false,
			"submittedAt": "2026-01-01T00:00:00Z", "createdAt": "2026-01-01T00:00:00Z",
			"updatedAt": "2026-01-01T00:00:00Z", "url": "", "reactionGroups": []any{},
			"comments": map[string]any{"totalCount": 0, "nodes": []any{}, "pageInfo": gqlPageInfo()},
		})
	}
	commits := map[string]any{"totalCount": 1, "pageInfo": gqlPageInfo(), "nodes": []any{map[string]any{
		"__typename": "PullRequestCommit", "id": "PC_" + strconv.Itoa(p.Number),
		"commit": map[string]any{"__typename": "Commit", "oid": headOID, "messageHeadline": p.Title, "committedDate": "2026-01-01T00:00:00Z",
			"author": map[string]any{"__typename": "GitActor", "name": p.Author, "email": p.Author + "@github-proxy.local",
				"user": s.gqlUserMini(p.Author)}},
	}}}
	return map[string]any{
		"__typename": "PullRequest", "id": gqlPRID(owner, name, p.Number), "number": p.Number, "title": p.Title, "body": p.Body,
		"bodyHTML": "<p>" + p.Body + "</p>", "state": strings.ToUpper(p.State), "isDraft": p.Draft,
		"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "reviewDecision": "",
		"merged": p.State == "merged", "mergedAt": nil, "mergedBy": s.gqlUserMini(p.MergedBy),
		"mergeCommit": map[string]any{"__typename": "Commit", "oid": p.MergeSHA}, "mergeCommitOid": p.MergeSHA,
		"headRefName": p.Head, "baseRefName": p.Base, "headRefOid": headOID, "baseRefOid": "",
		"headRepositoryOwner": s.gqlUserMini(p.Author),
		"headRepository":      s.newGqlRepoBrief(owner, name), "baseRepository": s.newGqlRepoBrief(owner, name),
		"author":    s.gqlUserMini(p.Author),
		"createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z", "closedAt": nil,
		"url": s.host + "/" + owner + "/" + name + "/pull/" + strconv.Itoa(p.Number), "resourcePath": "", "permalink": "",
		"comments":                map[string]any{"totalCount": len(commentNodes), "nodes": commentNodes, "pageInfo": gqlPageInfo()},
		"reviews":                 map[string]any{"totalCount": len(reviewNodes), "nodes": reviewNodes, "pageInfo": gqlPageInfo()},
		"reviewRequests":          map[string]any{"totalCount": 0, "nodes": []any{}, "pageInfo": gqlPageInfo()},
		"commits":                 commits,
		"files":                   map[string]any{"totalCount": 0, "nodes": []any{}, "pageInfo": gqlPageInfo()},
		"labels":                  map[string]any{"totalCount": 0, "nodes": []any{}, "pageInfo": gqlPageInfo()},
		"assignees":               map[string]any{"totalCount": 0, "nodes": []any{}, "pageInfo": gqlPageInfo()},
		"projectCards":            map[string]any{"totalCount": 0, "nodes": []any{}, "pageInfo": gqlPageInfo()},
		"projectItems":            map[string]any{"nodes": []any{}, "pageInfo": gqlPageInfo()},
		"closingIssuesReferences": map[string]any{"nodes": []any{}, "pageInfo": gqlPageInfo()},
		"isInMergeQueue":          false, "isMergeQueueEnabled": false, "mergeQueueEntry": nil, "autoMergeRequest": nil,
		"mergeQueue": nil,
		"milestone":  nil, "reactionGroups": []any{},
		"statusCheckRollup": map[string]any{"contexts": map[string]any{"nodes": []any{}, "pageInfo": gqlPageInfo(), "totalCount": 0}},
		"isCrossRepository": false, "maintainerCanModify": true,
		"additions": 0, "deletions": 0, "changedFiles": 0, "stateReason": "",
		"repository": s.newGqlRepoBrief(owner, name),
	}
}

// ---------- Release ----------

func (s *Server) gqlReleaseObj(rel Release, repo Repo, isLatest bool) map[string]any {
	created := rel.CreatedAt
	if created == "" {
		created = "2026-01-01T00:00:00Z"
	}
	var published any = nil
	if rel.PublishedAt != "" {
		published = rel.PublishedAt
	}
	oid := RefSHA(s.st.RepoDir(repo.Owner, repo.Name), "refs/tags/"+rel.TagName)
	tag := map[string]any{"__typename": "Ref", "id": "REF_" + repo.Owner + "_" + repo.Name + "_" + rel.TagName, "name": rel.TagName, "prefix": "refs/tags/",
		"target": map[string]any{"__typename": "Commit", "oid": oid, "committedDate": "2026-01-01T00:00:00Z"}}
	assets, _ := s.st.DB.Query(`SELECT id,file_name,size,content_type,download_count,created_at FROM release_assets WHERE owner=? AND name=? AND release_id=? ORDER BY id`, repo.Owner, repo.Name, rel.ID)
	var anodes []any
	if assets != nil {
		for assets.Next() {
			var id, size, dc int64
			var fn, ct, ca string
			if assets.Scan(&id, &fn, &size, &ct, &dc, &ca) == nil {
				anodes = append(anodes, map[string]any{"__typename": "ReleaseAsset", "id": "RA_" + strconv.FormatInt(id, 10), "name": fn, "size": size,
					"contentType": ct, "downloadCount": dc, "createdAt": ca, "updatedAt": ca, "url": "", "downloadUrl": ""})
			}
		}
		assets.Close()
	}
	if anodes == nil {
		anodes = []any{}
	}
	assetsObj := map[string]any{"totalCount": len(anodes), "nodes": anodes}
	return map[string]any{
		"__typename": "Release", "id": "REL_" + strconv.FormatInt(rel.ID, 10), "databaseId": rel.ID, "name": rel.Title, "tagName": rel.TagName,
		"description": rel.Body, "isDraft": rel.Draft, "isPrerelease": rel.Prerelease, "isLatest": isLatest,
		"createdAt": created, "publishedAt": published,
		"url":    s.host + "/" + repo.Owner + "/" + repo.Name + "/releases/tag/" + rel.TagName,
		"author": map[string]any{"__typename": "User", "login": rel.Author},
		"tag":    tag, "tagCommit": map[string]any{"__typename": "Commit", "oid": oid},
		"releaseAssets": assetsObj, "assets": assetsObj,
	}
}

// ---------- remaining small helpers for issue comment listing ----------

// IssueComments returns comments of an issue.
type IssueCommentRow struct {
	ID     int64
	Author string
	Body   string
}

func (s *Store) IssueComments(owner, name string, number int) ([]IssueCommentRow, error) {
	rows, err := s.DB.Query(`SELECT id,author,body FROM issue_comments WHERE owner=? AND name=? AND issue_number=? ORDER BY id`, owner, name, number)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IssueCommentRow
	for rows.Next() {
		var c IssueCommentRow
		if err := rows.Scan(&c.ID, &c.Author, &c.Body); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func gqlPageInfo() map[string]any {
	return map[string]any{"hasNextPage": false, "hasPreviousPage": false, "startCursor": nil, "endCursor": nil}
}
