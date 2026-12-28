package proxy

// GraphQL mutation resolvers for the schema subset. Business rules match the
// REST handlers: roles, whitelist, external read-only, branch ownership.

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/graphql-go/graphql"
)

func inputStr(in map[string]interface{}, k string) string { return strArg(in, k) }
func inputBool(in map[string]interface{}, k string) bool {
	if v, ok := in[k].(bool); ok {
		return v
	}
	return false
}
func inputStrSlice(in map[string]interface{}, k string) []string { return strSliceArg(in, k) }

// gqlIssueMutationResolve handles issue mutations and comment/label mutations.
func (s *Server) gqlIssueMutationResolve(sub *Subaccount, name string, in map[string]interface{}) (interface{}, error) {
	switch name {
	case "createIssue":
		owner, rname := parseGqlRepoID(inputStr(in, "repositoryId"))
		if _, err := s.st.Repo2(owner, rname); err != nil {
			return nil, fmt.Errorf("repository not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		title, body := inputStr(in, "title"), inputStr(in, "body")
		n, err := s.st.nextCounter(owner, rname, "issue")
		if err != nil {
			return nil, err
		}
		if _, err := s.st.DB.Exec(`INSERT INTO issues(owner,name,number,title,body,author,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
			owner, rname, n, title, body, eff.Login, nowRFC(), nowRFC()); err != nil {
			return nil, err
		}
		s.st.SetIssueLabels(owner, rname, n, labelNamesFromIDs(inputStrSlice(in, "labelIds")))
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "issue_opened", map[string]any{"number": n, "title": title, "actor": eff.Login})
		obj := s.gqlIssueObjFull(owner, rname, n, title, body, "open", eff.Login)
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "issue": obj}, nil
	case "updateIssue":
		owner, rname, num, ok := parseObjID(strings.TrimPrefix(inputStr(in, "id"), "I_"))
		if !ok {
			return nil, fmt.Errorf("issue not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		var title, body, state, author string
		if err := s.st.DB.QueryRow(`SELECT title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, owner, rname, num).Scan(&title, &body, &state, &author); err != nil {
			return nil, fmt.Errorf("issue not found")
		}
		if v := inputStr(in, "title"); v != "" {
			title = v
		}
		if v, ok := in["body"].(string); ok {
			body = v
		}
		if v := inputStr(in, "state"); v != "" {
			state = strings.ToLower(v)
		}
		if _, err := s.st.DB.Exec(`UPDATE issues SET title=?, body=?, state=?, updated_at=? WHERE owner=? AND name=? AND number=?`, title, body, state, nowRFC(), owner, rname, num); err != nil {
			return nil, err
		}
		if ids, ok := in["labelIds"]; ok {
			_ = ids
			s.st.SetIssueLabels(owner, rname, num, labelNamesFromIDs(inputStrSlice(in, "labelIds")))
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "issue_updated", map[string]any{"number": num, "state": state, "actor": eff.Login})
		obj := s.gqlIssueObjFull(owner, rname, num, title, body, state, author)
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "issue": obj}, nil
	case "closeIssue", "reopenIssue":
		key := "issueId"
		if name == "closeIssue" {
			key = "issueId"
		}
		owner, rname, num, ok := parseObjID(strings.TrimPrefix(inputStr(in, key), "I_"))
		if !ok {
			return nil, fmt.Errorf("issue not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		var title, body, state, author string
		if err := s.st.DB.QueryRow(`SELECT title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, owner, rname, num).Scan(&title, &body, &state, &author); err != nil {
			return nil, fmt.Errorf("issue not found")
		}
		newState := "open"
		if name == "closeIssue" {
			newState = "closed"
		}
		_, _ = s.st.DB.Exec(`UPDATE issues SET state=?, updated_at=? WHERE owner=? AND name=? AND number=?`, newState, nowRFC(), owner, rname, num)
		evName := "issue_closed"
		if newState == "open" {
			evName = "issue_reopened"
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, evName, map[string]any{"number": num, "actor": eff.Login})
		obj := s.gqlIssueObjFull(owner, rname, num, title, body, newState, author)
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "issue": obj}, nil
	case "deleteIssue":
		owner, rname, num, ok := parseObjID(strings.TrimPrefix(inputStr(in, "issueId"), "I_"))
		if !ok {
			return nil, fmt.Errorf("issue not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		if err := s.st.DeleteIssue(owner, rname, num, eff.Login); err != nil {
			return nil, err
		}
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "repository": s.newGqlRepoBrief(owner, rname)}, nil
	case "addComment":
		subject := inputStr(in, "subjectId")
		body := inputStr(in, "body")
		if strings.HasPrefix(subject, "I_") {
			owner, rname, num, ok := parseObjID(strings.TrimPrefix(subject, "I_"))
			if !ok {
				return nil, fmt.Errorf("issue not found")
			}
			if s.isExternal(owner, rname) {
				return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
			}
			eff := s.repoSub(sub, owner, rname)
			if roleLevel(eff.Role) < 20 {
				return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
			}
			res, err := s.st.DB.Exec(`INSERT INTO issue_comments(owner,name,issue_number,author,body,created_at) VALUES(?,?,?,?,?,?)`, owner, rname, num, eff.Login, body, nowRFC())
			if err != nil {
				return nil, err
			}
			id, _ := res.LastInsertId()
			s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "issue_commented", map[string]any{"number": num, "comment_id": id, "body": body, "actor": eff.Login})
			node := map[string]any{"__typename": "IssueComment", "id": "IC_" + strconv.FormatInt(id, 10), "body": body,
				"author": s.gqlUserMini(eff.Login), "authorAssociation": "MEMBER", "viewerDidAuthor": true, "includesCreatedEdit": false, "isMinimized": false, "minimizedReason": "", "reactionGroups": []any{}, "editor": nil,
				"createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z",
				"url": s.host + "/" + owner + "/" + rname + "/issues/" + strconv.Itoa(num) + "#issuecomment-" + strconv.FormatInt(id, 10)}
			return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"),
				"commentEdge": map[string]any{"node": node}, "comment": node, "subject": nil}, nil
		}
		if strings.HasPrefix(subject, "PR_") {
			owner, rname, num, ok := parseObjID(strings.TrimPrefix(subject, "PR_"))
			if !ok {
				return nil, fmt.Errorf("pull request not found")
			}
			if s.isExternal(owner, rname) {
				return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
			}
			eff := s.repoSub(sub, owner, rname)
			if roleLevel(eff.Role) < 20 {
				return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
			}
			c, err := s.st.CommentPRAs(owner, rname, num, body, eff.Login)
			if err != nil {
				return nil, err
			}
			node := map[string]any{"__typename": "IssueComment", "id": "C_" + strconv.FormatInt(c.ID, 10), "body": body,
				"author": s.gqlUserMini(eff.Login), "authorAssociation": "MEMBER", "viewerDidAuthor": true, "includesCreatedEdit": false, "isMinimized": false, "minimizedReason": "", "reactionGroups": []any{}, "editor": nil,
				"createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z",
				"url": s.host + "/" + owner + "/" + rname + "/pull/" + strconv.Itoa(num) + "#issuecomment-" + strconv.FormatInt(c.ID, 10)}
			s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "pr_commented", map[string]any{"number": num, "comment_id": c.ID, "body": body, "actor": eff.Login})
			return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"),
				"commentEdge": map[string]any{"node": node}, "comment": node, "subject": nil}, nil
		}
		return nil, fmt.Errorf("unsupported subjectId %s", subject)
	case "addLabelsToLabelable", "removeLabelsFromLabelable", "clearLabelsFromLabelable":
		id := inputStr(in, "labelableId")
		var owner, rname string
		var num int
		var ok bool
		switch {
		case strings.HasPrefix(id, "I_"):
			owner, rname, num, ok = parseObjID(strings.TrimPrefix(id, "I_"))
		case strings.HasPrefix(id, "PR_"):
			owner, rname, num, ok = parseObjID(strings.TrimPrefix(id, "PR_"))
		}
		if !ok {
			return nil, fmt.Errorf("labelable %s not found", id)
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		cur := s.st.IssueLabels(owner, rname, num)
		ids := labelNamesFromIDs(inputStrSlice(in, "labelIds"))
		switch name {
		case "clearLabelsFromLabelable":
			s.st.SetIssueLabels(owner, rname, num, nil)
		case "removeLabelsFromLabelable":
			rm := map[string]bool{}
			for _, l := range ids {
				rm[l] = true
			}
			var out []string
			for _, l := range cur {
				if !rm[l] {
					out = append(out, l)
				}
			}
			s.st.SetIssueLabels(owner, rname, num, out)
		default:
			seen := map[string]bool{}
			for _, l := range cur {
				seen[l] = true
			}
			for _, l := range ids {
				if !seen[l] {
					if _, err := s.st.GetLabel(owner, rname, l); err == nil {
						cur = append(cur, l)
						seen[l] = true
					}
				}
			}
			s.st.SetIssueLabels(owner, rname, num, cur)
		}
		var obj any
		if strings.HasPrefix(id, "PR_") {
			prs, _ := s.st.PRs(owner, rname)
			for _, pr := range prs {
				if pr.Number == num {
					obj = s.gqlPRObj(owner, rname, eff, pr)
				}
			}
		} else {
			var title, body, state, author string
			if err := s.st.DB.QueryRow(`SELECT title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, owner, rname, num).Scan(&title, &body, &state, &author); err == nil {
				obj = s.gqlIssueObjFull(owner, rname, num, title, body, state, author)
			}
		}
		key := name + "Payload"
		_ = key
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "labelable": obj}, nil
	}
	return nil, fmt.Errorf("unsupported mutation %s", name)
}

func labelNamesFromIDs(ids []string) []string {
	var out []string
	for _, id := range ids {
		out = append(out, strings.TrimPrefix(id, "L_"))
	}
	return out
}

// gqlPRMutationResolve handles pull request mutations.
func (s *Server) gqlPRMutationResolve(sub *Subaccount, name string, in map[string]interface{}) (interface{}, error) {
	switch name {
	case "createPullRequest":
		owner, rname := parseGqlRepoID(inputStr(in, "repositoryId"))
		if _, err := s.st.Repo2(owner, rname); err != nil {
			return nil, fmt.Errorf("repository not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		pr, err := s.st.CreatePRAs(owner, rname, NewPR{
			Head: inputStr(in, "headRefName"), Base: inputStr(in, "baseRefName"),
			Title: inputStr(in, "title"), Body: inputStr(in, "body"), Draft: inputBool(in, "draft"),
		}, eff.Login)
		if err != nil {
			return nil, err
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "pr_opened", map[string]any{"number": pr.Number, "title": pr.Title, "head": pr.Head, "base": pr.Base, "actor": eff.Login})
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "pullRequest": s.gqlPRObj(owner, rname, eff, pr)}, nil
	case "updatePullRequest":
		owner, rname, num, ok := parseObjID(strings.TrimPrefix(inputStr(in, "pullRequestId"), "PR_"))
		if !ok {
			return nil, fmt.Errorf("pull request not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		prs, _ := s.st.PRs(owner, rname)
		var cur *PR
		for i := range prs {
			if prs[i].Number == num {
				cur = &prs[i]
			}
		}
		if cur == nil {
			return nil, fmt.Errorf("pull request not found")
		}
		if base := inputStr(in, "baseRefName"); base != "" {
			if RefSHA(s.st.RepoDir(owner, rname), "refs/heads/"+base) == "" {
				return nil, fmt.Errorf("base branch %s not found", base)
			}
			_, _ = s.st.DB.Exec(`UPDATE prs SET base=?, updated_at=? WHERE owner=? AND name=? AND number=?`, base, nowRFC(), owner, rname, num)
			cur.Base = base
		}
		pr, err := s.st.UpdatePR(owner, rname, num, inputStr(in, "title"), inputStr(in, "body"))
		if err != nil {
			return nil, err
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "pr_updated", map[string]any{"number": num, "title": pr.Title, "actor": eff.Login})
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "pullRequest": s.gqlPRObj(owner, rname, eff, pr)}, nil
	case "closePullRequest", "reopenPullRequest":
		owner, rname, num, ok := parseObjID(strings.TrimPrefix(inputStr(in, "pullRequestId"), "PR_"))
		if !ok {
			return nil, fmt.Errorf("pull request not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		if name == "closePullRequest" {
			if _, err := s.st.ClosePR(owner, rname, num); err != nil {
				return nil, err
			}
			s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "pr_closed", map[string]any{"number": num, "merged": false, "actor": eff.Login})
		} else {
			_, _ = s.st.DB.Exec(`UPDATE prs SET state='open', updated_at=? WHERE owner=? AND name=? AND number=?`, nowRFC(), owner, rname, num)
			s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "pr_reopened", map[string]any{"number": num, "actor": eff.Login})
		}
		prs, _ := s.st.PRs(owner, rname)
		for _, pr := range prs {
			if pr.Number == num {
				return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "pullRequest": s.gqlPRObj(owner, rname, eff, pr)}, nil
			}
		}
		return nil, fmt.Errorf("pull request not found")
	case "mergePullRequest":
		owner, rname, num, ok := parseObjID(strings.TrimPrefix(inputStr(in, "pullRequestId"), "PR_"))
		if !ok {
			return nil, fmt.Errorf("pull request not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 30 {
			return nil, fmt.Errorf("maintainer role required to merge (and repo must be whitelisted)")
		}
		method := strings.ToLower(inputStr(in, "mergeMethod"))
		if method == "" {
			method = "merge"
		}
		pr, err := s.st.MergePRAs(owner, rname, num, method, eff.Login)
		if err != nil {
			return nil, err
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "pr_merged", map[string]any{"number": num, "merged": true, "merge_sha": pr.MergeSHA, "base": pr.Base, "head": pr.Head, "actor": eff.Login})
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "pullRequest": s.gqlPRObj(owner, rname, eff, pr)}, nil
	case "addPullRequestReview":
		owner, rname, num, ok := parseObjID(strings.TrimPrefix(inputStr(in, "pullRequestId"), "PR_"))
		if !ok {
			return nil, fmt.Errorf("pull request not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 30 {
			return nil, fmt.Errorf("maintainer role required for review (and repo must be whitelisted)")
		}
		ev := strings.ToLower(inputStr(in, "event"))
		if ev == "" {
			ev = "comment"
		}
		body := inputStr(in, "body")
		if err := s.st.ReviewPRAs(owner, rname, num, ev, body, eff.Login); err != nil {
			return nil, err
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "pr_review_submitted", map[string]any{"number": num, "state": ev, "body": body, "actor": eff.Login})
		revs, _ := s.st.Reviews(owner, rname, num)
		obj := map[string]any{"__typename": "PullRequestReview", "id": "RV_" + strconv.Itoa(num), "state": strings.ToUpper(ev), "body": body,
			"author": s.gqlUserMini(eff.Login), "submittedAt": "2026-01-01T00:00:00Z"}
		if len(revs) > 0 {
			obj["id"] = "RV_" + strconv.FormatInt(revs[len(revs)-1].ID, 10)
		}
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "pullRequestReview": obj}, nil
	}
	return nil, fmt.Errorf("unsupported mutation %s", name)
}

// gqlReleaseMutationResolve handles release mutations.
func (s *Server) gqlReleaseMutationResolve(sub *Subaccount, name string, in map[string]interface{}) (interface{}, error) {
	switch name {
	case "createRelease":
		owner, rname := parseGqlRepoID(inputStr(in, "repositoryId"))
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		rel, err := s.st.CreateRelease(owner, rname, inputStr(in, "tagName"), inputStr(in, "name"), inputStr(in, "body"), inputStr(in, "tagCommitish"), eff.Login, inputBool(in, "draft"), inputBool(in, "prerelease"))
		if err != nil {
			return nil, err
		}
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "release": s.gqlReleaseObj(rel, Repo{Owner: owner, Name: rname}, true)}, nil
	case "updateRelease":
		rid, _ := strconv.ParseInt(strings.TrimPrefix(inputStr(in, "releaseId"), "REL_"), 10, 64)
		owner, rname, rel, ok := s.findReleaseByID(rid)
		if !ok {
			return nil, fmt.Errorf("release not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		upd := map[string]any{}
		for _, k := range []string{"tagName", "name", "body", "tagCommitish"} {
			if v, ok := in[k].(string); ok && v != "" {
				key := k
				switch k {
				case "tagName":
					key = "tag_name"
				case "tagCommitish":
					key = "target_commitish"
				}
				upd[key] = v
			}
		}
		if v, ok := in["draft"].(bool); ok {
			upd["draft"] = v
		}
		if v, ok := in["prerelease"].(bool); ok {
			upd["prerelease"] = v
		}
		nrel, err := s.st.UpdateRelease(owner, rname, rel.ID, upd)
		if err != nil {
			return nil, err
		}
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"), "release": s.gqlReleaseObj(nrel, Repo{Owner: owner, Name: rname}, true)}, nil
	case "deleteRelease":
		rid, _ := strconv.ParseInt(strings.TrimPrefix(inputStr(in, "releaseId"), "REL_"), 10, 64)
		owner, rname, rel, ok := s.findReleaseByID(rid)
		if !ok {
			return nil, fmt.Errorf("release not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		if err := s.st.DeleteRelease(owner, rname, rel.ID); err != nil {
			return nil, err
		}
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId")}, nil
	}
	return nil, fmt.Errorf("unsupported mutation %s", name)
}

// gqlLabelMutationResolve handles label mutations.
func (s *Server) gqlLabelMutationResolve(sub *Subaccount, name string, in map[string]interface{}) (interface{}, error) {
	switch name {
	case "createLabel":
		owner, rname := parseGqlRepoID(inputStr(in, "repositoryId"))
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		l, err := s.st.CreateLabel(owner, rname, inputStr(in, "name"), inputStr(in, "color"), inputStr(in, "description"), eff.Login)
		if err != nil {
			return nil, err
		}
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"),
			"label": map[string]any{"__typename": "Label", "id": "L_" + l.Name, "name": l.Name, "color": l.Color, "description": l.Description}}, nil
	case "updateLabel", "deleteLabel":
		lname := strings.TrimPrefix(inputStr(in, "id"), "L_")
		var owner, rname string
		if err := s.st.DB.QueryRow(`SELECT owner,name FROM labels WHERE label_name=? LIMIT 1`, lname).Scan(&owner, &rname); err != nil {
			return nil, fmt.Errorf("label not found")
		}
		if s.isExternal(owner, rname) {
			return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
		}
		eff := s.repoSub(sub, owner, rname)
		if roleLevel(eff.Role) < 20 {
			return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
		}
		if name == "deleteLabel" {
			if err := s.st.DeleteLabel(owner, rname, lname, eff.Login); err != nil {
				return nil, err
			}
			return map[string]any{"clientMutationId": inputStr(in, "clientMutationId")}, nil
		}
		l, err := s.st.UpdateLabel(owner, rname, lname, inputStr(in, "name"), inputStr(in, "color"), inputStr(in, "description"), eff.Login)
		if err != nil {
			return nil, err
		}
		return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"),
			"label": map[string]any{"__typename": "Label", "id": "L_" + l.Name, "name": l.Name, "color": l.Color, "description": l.Description}}, nil
	}
	return nil, fmt.Errorf("unsupported mutation %s", name)
}

// gqlCreateLinkedBranchResolve handles gh issue develop.
func (s *Server) gqlCreateLinkedBranchResolve(sub *Subaccount, in map[string]interface{}) (interface{}, error) {
	issueID := inputStr(in, "issueId")
	repoID := inputStr(in, "repositoryId")
	name := inputStr(in, "name")
	oid := inputStr(in, "oid")
	owner, rname := parseGqlRepoID(repoID)
	if owner == "" || rname == "" {
		if strings.HasPrefix(issueID, "I_") {
			owner, rname, _, _ = parseObjID(strings.TrimPrefix(issueID, "I_"))
		}
	}
	if owner == "" || rname == "" {
		return nil, fmt.Errorf("repository not found")
	}
	if s.isExternal(owner, rname) {
		return nil, fmt.Errorf("external repository %s/%s is read-only", owner, rname)
	}
	eff := s.repoSub(sub, owner, rname)
	if roleLevel(eff.Role) < 20 {
		return nil, fmt.Errorf("developer role required (and repo must be whitelisted)")
	}
	if name == "" {
		name = "issue-branch"
	}
	if name == "main" || name == "master" {
		return nil, fmt.Errorf("branch name is reserved")
	}
	if i := strings.LastIndex(name, ":"); i >= 0 {
		name = name[i+1:]
	}
	name = strings.TrimPrefix(name, owner+"/")
	if err := s.st.CreateBranch(owner, rname, name, oid); err != nil {
		return nil, err
	}
	s.st.SetBranchOwner(owner, rname, name, eff.Login)
	s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "branch_created", map[string]any{"branch": name, "actor": eff.Login, "issue_id": issueID})
	sha := RefSHA(s.st.RepoDir(owner, rname), "refs/heads/"+name)
	return map[string]any{"clientMutationId": inputStr(in, "clientMutationId"),
		"linkedBranch": map[string]any{"__typename": "LinkedBranch", "id": "LB_" + name,
			"ref": map[string]any{"__typename": "Ref", "name": name, "prefix": "refs/heads/",
				"target": map[string]any{"__typename": "Commit", "oid": sha, "committedDate": "2026-01-01T00:00:00Z"}}}}, nil
}

// gqlSearchResolve implements Query.search for ISSUE / PR / REPOSITORY.
func (s *Server) gqlSearchResolve(sub *Subaccount, p graphql.ResolveParams) (interface{}, error) {
	query := strArg(p.Args, "query")
	typ := strings.ToUpper(strArg(p.Args, "type"))
	var owner, name string
	for _, f := range strings.Fields(query) {
		if strings.HasPrefix(f, "repo:") {
			parts := strings.SplitN(strings.TrimPrefix(f, "repo:"), "/", 2)
			if len(parts) == 2 {
				owner, name = parts[0], parts[1]
			}
		}
	}
	isPR := typ == "PR" || strings.Contains(strings.ToLower(query), "type:pr")
	// repository search: only local DB + optional outbound for repositories type
	if typ == "REPOSITORY" {
		var nodes []any
		rows, _ := s.st.DB.Query(`SELECT owner,name FROM repos ORDER BY owner,name`)
		if rows != nil {
			type row struct{ o, n string }
			var list []row
			for rows.Next() {
				var r row
				if rows.Scan(&r.o, &r.n) == nil {
					list = append(list, r)
				}
			}
			rows.Close()
			for _, r := range list {
				full := r.o + "/" + r.n
				if query != "" && !strings.Contains(strings.ToLower(full), strings.ToLower(strings.TrimSpace(strings.Split(query, " ")[0]))) {
					continue
				}
				if repo, err := s.st.Repo2(r.o, r.n); err == nil {
					obj := s.newGqlRepo(s.repoSub(sub, r.o, r.n), repo)
					obj["__typename"] = "Repository"
					nodes = append(nodes, obj)
				}
			}
		}
		if nodes == nil {
			nodes = []any{}
		}
		return map[string]any{"__typename": "SearchResultItemConnection", "repositoryCount": len(nodes), "issueCount": 0, "codeCount": 0, "wikiCount": 0, "userCount": 0, "discussionCount": 0, "nodes": nodes,
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}, nil
	}
	if owner == "" || name == "" {
		return map[string]any{"__typename": "SearchResultItemConnection", "repositoryCount": 0, "issueCount": 0, "codeCount": 0, "wikiCount": 0, "userCount": 0, "discussionCount": 0, "nodes": []any{},
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}, nil
	}
	if _, err := s.st.Repo2(owner, name); err != nil {
		return map[string]any{"__typename": "SearchResultItemConnection", "repositoryCount": 0, "issueCount": 0, "codeCount": 0, "wikiCount": 0, "userCount": 0, "discussionCount": 0, "nodes": []any{},
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}, nil
	}
	eff := s.repoSub(sub, owner, name)
	var labels []string
	state := ""
	for _, f := range strings.Fields(query) {
		switch {
		case strings.HasPrefix(f, "label:"):
			labels = append(labels, f[6:])
		case strings.HasPrefix(f, "state:"):
			state = strings.ToLower(f[6:])
		case f == "is:open":
			state = "open"
		case f == "is:closed":
			state = "closed"
		}
	}
	hasLabels := func(items []string) bool {
		have := map[string]bool{}
		for _, l := range items {
			have[l] = true
		}
		for _, w := range labels {
			if !have[w] {
				return false
			}
		}
		return true
	}
	var nodes []any
	if isPR {
		prs, _ := s.st.PRs(owner, name)
		for _, pr := range prs {
			if state != "" && pr.State != state && !(state == "closed" && pr.State == "merged") {
				continue
			}
			if lv := roleLevel(eff.Role); lv >= 20 && lv < 30 && pr.Author != eff.Login && s.st.BranchOwner(owner, name, pr.Head) != eff.Login {
				continue
			}
			obj := s.gqlPRObj(owner, name, eff, pr)
			nodes = append(nodes, obj)
		}
	} else {
		type row struct {
			n                       int
			title, body, st, author string
		}
		rows, _ := s.st.DB.Query(`SELECT number,title,body,state,author FROM issues WHERE owner=? AND name=? ORDER BY number`, owner, name)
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
		for _, r := range list {
			if state != "" && r.st != state {
				continue
			}
			if !hasLabels(s.st.IssueLabels(owner, name, r.n)) {
				continue
			}
			nodes = append(nodes, s.gqlIssueObjFull(owner, name, r.n, r.title, r.body, r.st, r.author))
		}
	}
	if nodes == nil {
		nodes = []any{}
	}
	return map[string]any{"__typename": "SearchResultItemConnection", "repositoryCount": 0, "issueCount": len(nodes), "codeCount": 0, "wikiCount": 0, "userCount": 0, "discussionCount": 0, "nodes": nodes,
		"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}, nil
}

// findReleaseByID locates the repo owning a release id.
func (s *Server) findReleaseByID(id int64) (owner, name string, rel Release, ok bool) {
	rows, err := s.st.DB.Query(`SELECT owner,name FROM releases WHERE id=?`, id)
	if err != nil {
		return "", "", Release{}, false
	}
	found := false
	if rows.Next() {
		if rows.Scan(&owner, &name) == nil {
			found = true
		}
	}
	rows.Close()
	if !found {
		return "", "", Release{}, false
	}
	r, e := s.st.releaseByID(owner, name, id)
	if e != nil {
		return "", "", Release{}, false
	}
	return owner, name, r, true
}
