package proxy

// A tiny GraphQL shim so the REAL gh CLI (which uses GraphQL for repo/pr/issue
// views and for auth status) works against the local proxy. We do NOT implement
// general GraphQL: we recognize the handful of queries gh 2.x emits, answer
// them from the local store, and return a clear GraphqlError for the rest.
// lgh itself only uses the REST subset.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

func gqlPRID(owner, name string, num int) string {
	return "PR_" + base64.RawURLEncoding.EncodeToString([]byte(owner+"/"+name)) + "_" + strconv.Itoa(num)
}

func gqlIssueID(owner, name string, num int) string {
	return "I_" + base64.RawURLEncoding.EncodeToString([]byte(owner+"/"+name)) + "_" + strconv.Itoa(num)
}

// parseObjID decodes <prefix><b64(owner/name)>_<number>.
func parseObjID(id string) (owner, name string, num int, ok bool) {
	i := strings.LastIndex(id, "_")
	if i < 0 {
		return "", "", 0, false
	}
	b, err := base64.RawURLEncoding.DecodeString(id[:i])
	if err != nil {
		return "", "", 0, false
	}
	parts := strings.SplitN(string(b), "/", 2)
	if len(parts) != 2 {
		return "", "", 0, false
	}
	n, err := strconv.Atoi(id[i+1:])
	if err != nil {
		return "", "", 0, false
	}
	return parts[0], parts[1], n, true
}

// parseGqlRepoID decodes the synthetic repository id "R_<owner>_<name>".
func parseGqlRepoID(id string) (string, string) {
	if !strings.HasPrefix(id, "R_") {
		return "", ""
	}
	rest := strings.TrimPrefix(id, "R_")
	i := strings.Index(rest, "_")
	if i <= 0 {
		return "", ""
	}
	return rest[:i], rest[i+1:]
}

type gqlRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

type gqlError struct {
	Message string `json:"message"`
	Type    string `json:"type,omitempty"`
}

type gqlBufferedWriter struct {
	http.ResponseWriter
	buf bytes.Buffer
}

func (g *gqlBufferedWriter) Write(b []byte) (int, error) { return g.buf.Write(b) }
func (g *gqlBufferedWriter) WriteHeader(int)             {}

func writeGraphQL(w http.ResponseWriter, data any, errs ...gqlError) {
	out := map[string]any{"data": data}
	if len(errs) > 0 {
		out["errors"] = errs
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_ = json.NewEncoder(w).Encode(out)
}

// pruneGQL drops keys from the response that never occur in the query text.
// The real gh CLI decodes GraphQL responses with a strict decoder that errors
// on any field it did not ask for (shurcooL/graphql), while our shim builds
// generous objects; pruning makes the response acceptable to gh.
// selection is a parsed GraphQL selection set node.
type selection struct {
	fields    map[string]*selection
	hasFields bool // true if a selection set was present
}

// GraphQL lexer for the subset gh emits.
type gqlTok struct {
	kind string // ident, punct, string
	val  string
}

func lexGQL(q string) []gqlTok {
	var out []gqlTok
	i := 0
	for i < len(q) {
		c := q[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',':
			i++
		case c == '#':
			for i < len(q) && q[i] != '\n' {
				i++
			}
		case c == '"':
			j := i + 1
			for j < len(q) {
				if q[j] == '\\' {
					j += 2
					continue
				}
				if q[j] == '"' {
					break
				}
				j++
			}
			out = append(out, gqlTok{"string", q[i+1 : j]})
			i = j + 1
		case c == '{' || c == '}' || c == '(' || c == ')' || c == ':' || c == '!' || c == '[' || c == ']' || c == '=' || c == '@' || c == '.':
			out = append(out, gqlTok{"punct", string(c)})
			i++
		default:
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' {
				j := i
				for j < len(q) && ((q[j] >= 'a' && q[j] <= 'z') || (q[j] >= 'A' && q[j] <= 'Z') || (q[j] >= '0' && q[j] <= '9') || q[j] == '_') {
					j++
				}
				out = append(out, gqlTok{"ident", q[i:j]})
				i = j
			} else {
				i++
			}
		}
	}
	return out
}

// parseGQLSelections parses a query into named fragment definitions and the
// root selection set (first operation).
func parseGQLSelections(q string) (map[string]*selection, *selection) {
	toks := lexGQL(q)
	frags := map[string]*selection{}
	var root *selection
	pos := 0
	peek := func() gqlTok {
		if pos < len(toks) {
			return toks[pos]
		}
		return gqlTok{}
	}
	next := func() gqlTok {
		t := peek()
		pos++
		return t
	}
	var parseSet func() *selection
	parseSet = func() *selection {
		sel := &selection{fields: map[string]*selection{}, hasFields: true}
		for pos < len(toks) {
			t := next()
			if t.kind == "punct" && t.val == "}" {
				return sel
			}
			if t.kind == "punct" && t.val == "." {
				// fragment spread: . . . Name
				next()
				next()
				if peek().kind == "ident" {
					fname := next().val
					if fname == "on" {
						if peek().kind == "ident" {
							next()
						}
					} else {
						sel.fields["..."+fname] = &selection{fields: map[string]*selection{}}
					}
				}
				continue
			}
			if t.kind != "ident" {
				continue
			}
			// skip directives
			for peek().kind == "punct" && peek().val == "@" {
				next()
				if peek().kind == "ident" {
					next()
				}
				if peek().kind == "punct" && peek().val == "(" {
					depth := 0
					for pos < len(toks) {
						x := next()
						if x.kind == "punct" && x.val == "(" {
							depth++
						} else if x.kind == "punct" && x.val == ")" {
							depth--
							if depth == 0 {
								break
							}
						}
					}
				}
			}
			if t.val == "..." {
				continue
			}
			if t.val == "on" {
				if peek().kind == "ident" {
					next()
				}
				continue
			}
			name := t.val
			// alias: response keys use the alias (e.g. "assigned: issues(...)")
			if peek().kind == "punct" && peek().val == ":" {
				next()
				if peek().kind == "ident" {
					next() // consume real field name; keep alias as response key
				}
			}
			// skip field arguments, including nested input objects and lists
			if peek().kind == "punct" && peek().val == "(" {
				paren, brace, bracket := 0, 0, 0
				for pos < len(toks) {
					x := next()
					if x.kind == "punct" {
						switch x.val {
						case "(":
							paren++
						case ")":
							paren--
						case "{":
							brace++
						case "}":
							brace--
						case "[":
							bracket++
						case "]":
							bracket--
						}
					}
					if paren == 0 && brace == 0 && bracket == 0 {
						break
					}
				}
			}
			child := &selection{fields: map[string]*selection{}}
			if peek().kind == "punct" && peek().val == "{" {
				next()
				child = parseSet()
			}
			sel.fields[name] = child
		}
		return sel
	}
	for pos < len(toks) {
		t := next()
		switch {
		case t.kind == "punct" && t.val == "{":
			if root == nil {
				root = parseSet()
			} else {
				_ = parseSet()
			}
		case t.kind == "ident" && t.val == "fragment":
			// "." "." "." then fragment name then "on" Type then "{...}"
			for pos < len(toks) && !(peek().kind == "ident") {
				next()
			}
			nameTok := next()
			for pos < len(toks) && !(peek().kind == "punct" && peek().val == "{") {
				next()
			}
			next()
			frags[nameTok.val] = parseSet()
		case t.kind == "ident" && t.val == "query":
			// skip until operation selection set
			for pos < len(toks) && !(peek().kind == "punct" && peek().val == "{") {
				next()
			}
		case t.kind == "ident" && t.val == "mutation":
			for pos < len(toks) && !(peek().kind == "punct" && peek().val == "{") {
				next()
			}
		}
	}
	if root == nil {
		root = &selection{fields: map[string]*selection{}}
	}
	// expand fragments used inside selection sets (store fragment names in fields["...name"])
	expandFragments(root, frags)
	return frags, root
}

func expandFragments(sel *selection, frags map[string]*selection) {
	if sel == nil {
		return
	}
	for k, v := range sel.fields {
		if strings.HasPrefix(k, "...") {
			name := strings.TrimPrefix(k, "...")
			if f, ok := frags[name]; ok {
				for fk, fv := range f.fields {
					if _, exists := sel.fields[fk]; !exists {
						sel.fields[fk] = fv
					}
				}
			}
			delete(sel.fields, k)
			continue
		}
		expandFragments(v, frags)
	}
}

func pruneBySel(v any, sel *selection) any {
	switch x := v.(type) {
	case map[string]any:
		if sel == nil || len(sel.fields) == 0 {
			return x // no selection info: keep as is
		}
		out := map[string]any{}
		for k, val := range x {
			if k == "__typename" {
				out[k] = val
				continue
			}
			fs, ok := sel.fields[k]
			if !ok {
				continue
			}
			if fs != nil && len(fs.fields) > 0 {
				out[k] = pruneBySel(val, fs)
			} else {
				out[k] = val
			}
		}
		return out
	case []any:
		out := make([]any, 0, len(x))
		for _, e := range x {
			out = append(out, pruneBySel(e, sel))
		}
		return out
	default:
		return v
	}
}

func filterGQLResponse(body []byte, query string) []byte {
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return body
	}
	_, root := parseGQLSelections(query)
	if d, ok := out["data"]; ok {
		out["data"] = pruneBySel(d, root)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return body
	}
	return b
}

var (
	reTypeFields = regexp.MustCompile(`(\w+)\s*:\s*__type\s*\(\s*name\s*:\s*"([^"]+)"\s*\)`)
)

func (s *Server) graphql(w0 http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w0, 405, "method not allowed")
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var req gqlRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeGraphQL(w0, nil, gqlError{Message: "invalid json"})
		return
	}
	gw := &gqlBufferedWriter{ResponseWriter: w0}
	w := http.ResponseWriter(gw)
	defer func() {
		filtered := filterGQLResponse(gw.buf.Bytes(), req.Query)
		if ct := gw.Header().Get("Content-Type"); ct == "" {
			gw.Header().Set("Content-Type", "application/json")
		}
		gw.ResponseWriter.WriteHeader(200)
		_, _ = gw.ResponseWriter.Write(filtered)
	}()
	sub, err := s.auth(r)
	if err != nil {
		sub = &Subaccount{Login: "anonymous", Role: "tourist"}
	}
	q := req.Query
	vars := req.Variables
	str := func(k string) string {
		if v, ok := vars[k]; ok {
			switch x := v.(type) {
			case string:
				return x
			case float64:
				return strconv.FormatFloat(x, 'f', -1, 64)
			}
		}
		return ""
	}
	// gh introspects __type(name:"Repository"|"Issue"|...) to feature-detect
	// newer fields; returning an empty fields list makes it fall back to the
	// conservative schema we support.
	if m := reTypeFields.FindStringSubmatch(q); m != nil {
		// reply under the query's alias (gh: `Repository: __type(name:"Repository")`)
		fields := schemaFields(m[2])
		writeGraphQL(w, map[string]any{m[1]: map[string]any{"fields": fields}})
		return
	}
	// auth status: query UserCurrent{viewer{login}} (on enterprise hosts)
	if strings.Contains(q, "viewer") && strings.Contains(q, "login") && !strings.Contains(q, "repository") {
		writeGraphQL(w, map[string]any{"viewer": map[string]any{"login": sub.Login}})
		return
	}
	// createRepository mutation (gh repo create)
	if strings.Contains(q, "createRepository(") {
		in, _ := vars["input"].(map[string]any)
		name, _ := in["name"].(string)
		desc, _ := in["description"].(string)
		if name == "" {
			writeGraphQL(w, map[string]any{"createRepository": map[string]any{"repository": nil}}, gqlError{Message: "name required"})
			return
		}
		// target org: gh passes owner only for user-owned? default to sub.Account; allow owner in input
		owner, _ := in["owner"].(string)
		if owner == "" {
			owner = sub.Account
		}
		if owner == "" {
			writeGraphQL(w, map[string]any{"createRepository": map[string]any{"repository": nil}}, gqlError{Message: "no target account for repository"})
			return
		}
		if roleLevel(sub.Role) < 20 {
			writeGraphQL(w, map[string]any{"createRepository": map[string]any{"repository": nil}}, gqlError{Message: "developer role required to create repositories"})
			return
		}
		if owner != sub.Account && !s.st.OrgWhitelisted(owner) {
			writeGraphQL(w, map[string]any{"createRepository": map[string]any{"repository": nil}}, gqlError{Message: "not allowed to create repositories under " + owner})
			return
		}
		if err := s.st.SeedSourceAs(owner, name, "main", desc, "local", sub.Login); err != nil {
			writeGraphQL(w, map[string]any{"createRepository": map[string]any{"repository": nil}}, gqlError{Message: err.Error()})
			return
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "repo_created", map[string]any{"actor": sub.Login})
		writeGraphQL(w, map[string]any{"createRepository": map[string]any{"repository": map[string]any{
			"id": "R_" + owner + "_" + name, "name": name, "owner": map[string]any{"login": owner},
			"url": s.host + "/" + owner + "/" + name,
		}}})
		return
	}
	// deleteRepository mutation (gh repo delete)
	if strings.Contains(q, "deleteRepository(") {
		in, _ := vars["input"].(map[string]any)
		id, _ := in["repositoryId"].(string)
		owner, name := parseGqlRepoID(id)
		if owner == "" || name == "" {
			writeGraphQL(w, map[string]any{"deleteRepository": map[string]any{"clientMutationId": nil}}, gqlError{Message: "invalid repository id " + id})
			return
		}
		if roleLevel(s.effectiveRole(sub, owner, name)) < 30 {
			writeGraphQL(w, map[string]any{"deleteRepository": nil}, gqlError{Message: "maintainer role required (and repo must be whitelisted)"})
			return
		}
		s.st.DeleteRepo(owner, name)
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "repo_deleted", map[string]any{"actor": sub.Login})
		writeGraphQL(w, map[string]any{"deleteRepository": map[string]any{"clientMutationId": nil}})
		return
	}
	// repositoryOwner(login: $owner) { login repositories(...) { nodes } } (gh repo list)
	if strings.Contains(q, "repositoryOwner(") {
		login := str("owner")
		perPage := 30
		if f, ok := vars["perPage"].(float64); ok && f > 0 {
			perPage = int(f)
		}
		rows, _ := s.st.DB.Query(`SELECT owner,name,description,default_branch FROM repos WHERE owner=? AND source NOT IN ('mirror','upstream') ORDER BY name LIMIT ?`, login, perPage)
		var nodes []map[string]any
		for rows.Next() {
			var o, n, d, db string
			_ = rows.Scan(&o, &n, &d, &db)
			nodes = append(nodes, map[string]any{"nameWithOwner": o + "/" + n, "description": d, "isPrivate": false,
				"isFork": false, "isArchived": false, "createdAt": "2026-01-01T00:00:00Z", "pushedAt": nil,
				"name": n, "owner": map[string]any{"login": o}})
		}
		rows.Close()
		if nodes == nil {
			nodes = []map[string]any{}
		}
		writeGraphQL(w, map[string]any{"repositoryOwner": map[string]any{
			"login": login, "id": "O_" + login,
			"repositories": map[string]any{"nodes": nodes, "totalCount": len(nodes),
				"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}},
		}})
		return
	}
	// node(id: ...) — used by gh pr checks (PullRequestStatusChecks) and others
	if strings.Contains(q, "node(") || strings.Contains(q, "node (") {
		id := str("id")
		if strings.HasPrefix(id, "PR_") {
			owner, name, num, ok := parseObjID(strings.TrimPrefix(id, "PR_"))
			if !ok {
				writeGraphQL(w, map[string]any{"node": nil})
				return
			}
			prs, _ := s.st.PRs(owner, name)
			for _, p := range prs {
				if p.Number == num {
					obj := s.gqlPRObj(owner, name, p)
					obj["__typename"] = "PullRequest"
					// gh's PR checks query aliases commits(last:1) as statusCheckRollup:
					// statusCheckRollup.nodes[0].commit.statusCheckRollup.contexts.nodes
					obj["statusCheckRollup"] = map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{
						"statusCheckRollup": map[string]any{"contexts": map[string]any{"nodes": []any{},
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}}}}}}
					writeGraphQL(w, map[string]any{"node": obj})
					return
				}
			}
			writeGraphQL(w, map[string]any{"node": nil})
			return
		}
		if strings.HasPrefix(id, "I_") {
			o, n, n2, ok2 := parseObjID(strings.TrimPrefix(id, "I_"))
			if ok2 {
				var title, body, state, author string
				if err := s.st.DB.QueryRow(`SELECT title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, o, n, n2).Scan(&title, &body, &state, &author); err == nil {
					obj := s.gqlIssueObj(o, n, n2, title, body, state, author)
					obj["__typename"] = "Issue"
					writeGraphQL(w, map[string]any{"node": obj})
					return
				}
			}
		}
		writeGraphQL(w, map[string]any{"node": nil})
		return
	}
	// RepositoryResolveMetadataIDs: gh resolves labels to IDs using inline args
	// query: repository(owner:"o",name:"r"){ l000: label(name:"bug"){id,name} }
	if strings.Contains(q, "RepositoryResolveMetadataIDs") {
		reRepo := regexp.MustCompile(`repository\(owner:\s*"([^"]+)",\s*name:\s*"([^"]+)"\)`)
		reLabel := regexp.MustCompile(`(\w+):\s*label\(name:\s*"([^"]+)"\)`)
		m := reRepo.FindStringSubmatch(q)
		if m == nil {
			writeGraphQL(w, map[string]any{"repository": nil})
			return
		}
		owner, name := m[1], m[2]
		repoObj := map[string]any{}
		for _, lm := range reLabel.FindAllStringSubmatch(q, -1) {
			alias, label := lm[1], lm[2]
			if l, err := s.st.GetLabel(owner, name, label); err == nil {
				repoObj[alias] = map[string]any{"id": "L_" + l.Name, "name": l.Name}
			} else {
				repoObj[alias] = nil
			}
		}
		writeGraphQL(w, map[string]any{"repository": repoObj})
		return
	}
	// release / label mutations
	if strings.Contains(q, "createRelease(") || strings.Contains(q, "updateRelease(") || strings.Contains(q, "deleteRelease(") {
		s.gqlReleaseMutation(w, sub, q, vars)
		return
	}
	if strings.Contains(q, "createLinkedBranch(") {
		s.gqlCreateLinkedBranch(w, sub, vars)
		return
	}
	if strings.Contains(q, "addLabelsToLabelable(") || strings.Contains(q, "removeLabelsFromLabelable(") ||
		strings.Contains(q, "clearLabelsFromLabelable(") {
		s.gqlLabelableMutation(w, sub, q, vars)
		return
	}
	if strings.Contains(q, "createLabel(") || strings.Contains(q, "updateLabel(") || strings.Contains(q, "deleteLabel(") || strings.Contains(q, "cloneLabel(") {
		s.gqlLabelMutation(w, sub, q, vars)
		return
	}
	// issue mutations (gh issue create/comment/close/reopen)
	if strings.Contains(q, "createIssue(") || strings.Contains(q, "updateIssue(") || strings.Contains(q, "addComment(") ||
		strings.Contains(q, "closeIssue(") || strings.Contains(q, "reopenIssue(") || strings.Contains(q, "deleteIssue(") {
		s.gqlIssueMutation(w, sub, q, vars)
		return
	}
	// PR mutations (gh pr create/comment/review/merge/close/reopen)
	if strings.Contains(q, "createPullRequest(") || strings.Contains(q, "addPullRequestReview(") ||
		strings.Contains(q, "mergePullRequest(") || strings.Contains(q, "closePullRequest(") || strings.Contains(q, "reopenPullRequest(") ||
		strings.Contains(q, "updatePullRequest(") {
		s.gqlPRMutation(w, sub, q, vars)
		return
	}
	// root search(type: ISSUE|PR, query: "label:bug repo:o/r state:open type:issue")
	if strings.Contains(q, "search(type:") || strings.Contains(q, "search(") {
		if strings.Contains(q, "query: $query") || strings.Contains(q, "SearchType") {
			s.gqlSearch(w, sub, vars)
			return
		}
	}
	// gh pr edit metadata resolution: PullRequestProjectItems -> empty list
	if strings.Contains(q, "PullRequestProjectItems") || strings.Contains(q, "projectItems(") {
		owner, name, num, ok := parseObjID(strings.TrimPrefix(str("id"), "PR_"))
		_ = owner
		_ = name
		_ = num
		_ = ok
		writeGraphQL(w, map[string]any{"repository": map[string]any{
			"name": str("name"), "nameWithOwner": str("owner") + "/" + str("name"), "owner": map[string]any{"login": str("owner")},
			"pullRequest": map[string]any{"projectItems": map[string]any{"nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}},
		}})
		return
	}
	// repository lookup
	if strings.Contains(q, "repository(") || strings.Contains(q, "Repository(") {
		owner := str("owner")
		name := str("name")
		if name == "" {
			name = str("repo")
		}
		if owner == "" {
			owner = str("owner")
		}
		repo, rerr := s.st.Repo2(owner, name)
		if rerr != nil && !strings.Contains(q, "mutation") {
			// read-through mirror: gh repo view/clone on an external repo
			if ext, eerr := s.EnsureExternal(r.Context(), owner, name, true); eerr == nil {
				repo, rerr = ext, nil
			}
		}
		if rerr != nil {
			writeGraphQL(w, map[string]any{"repository": nil},
				gqlError{Message: "Could not resolve to a Repository with the name '" + owner + "/" + name + "'.", Type: "NOT_FOUND"})
			return
		}
		eff := s.repoSub(sub, owner, name)
		switch {
		case strings.Contains(q, "IssueStatus") || strings.Contains(q, "assigned: issues("):
			s.gqlIssueStatus(w, eff, repo, q, vars)
		case strings.Contains(q, "issueOrPullRequest("):
			s.gqlIssueOrPR(w, eff, repo, str("number"))
		case strings.Contains(q, "pullRequests(") || strings.Contains(q, "pullRequests{"):
			s.gqlPullRequests(w, eff, repo, q, vars)
		case strings.Contains(q, "pullRequest("):
			num := str("number")
			if num == "" {
				num = str("pr_number")
			}
			s.gqlPullRequest(w, eff, repo, q, num)
		case strings.Contains(q, "issues(") || strings.Contains(q, "issues{"):
			s.gqlIssues(w, eff, repo, q, vars)
		case strings.Contains(q, "issue("):
			s.gqlIssue(w, eff, repo, q, str("number"))
		case strings.Contains(q, "workflowRun(") || strings.Contains(q, "workflowRuns("):
			s.gqlWorkflowRuns(w, repo, q)
		case strings.Contains(q, "releases(") || strings.Contains(q, "releases{") || strings.Contains(q, "release("):
			s.gqlReleases(w, eff, repo, q, vars)
		case strings.Contains(q, "labels(") || strings.Contains(q, "labels{"):
			s.gqlLabels(w, eff, repo, q, vars)
		case strings.Contains(q, "ref(") || strings.Contains(q, "branches(") || strings.Contains(q, "defaultBranchRef") || strings.Contains(q, "object("):
			s.gqlRepoMeta(w, eff, repo, q, vars)
		default:
			writeGraphQL(w, map[string]any{"repository": s.gqlRepoObj(eff, repo)})
		}
		return
	}
	// viewer + organizations / repositories
	if strings.Contains(q, "viewer") {
		data := map[string]any{"viewer": s.gqlViewer(sub)}
		if strings.Contains(q, "organizations(") {
			// easydev-org-test-style account -> return the account as an org
			var orgs []map[string]any
			if sub.Account != "" {
				orgs = append(orgs, map[string]any{"login": sub.Account, "name": sub.Account, "avatarUrl": ""})
			}
			data["viewer"].(map[string]any)["organizations"] = map[string]any{"nodes": orgs}
		}
		if strings.Contains(q, "repositories(") || strings.Contains(q, "repositories{") {
			first := 10
			if f, ok := vars["first"].(float64); ok {
				first = int(f)
			}
			rows, _ := s.st.DB.Query(`SELECT owner,name,description FROM repos ORDER BY owner,name LIMIT ?`, first)
			var nodes []map[string]any
			for rows.Next() {
				var o, n, d string
				_ = rows.Scan(&o, &n, &d)
				nodes = append(nodes, map[string]any{"name": n, "nameWithOwner": o + "/" + n, "description": d, "isPrivate": false,
					"defaultBranchRef": map[string]any{"name": defaultBranchOf(s.st, o, n)}})
			}
			rows.Close()
			data["viewer"].(map[string]any)["repositories"] = map[string]any{"nodes": nodes}
		}
		writeGraphQL(w, data)
		return
	}
	writeGraphQL(w, map[string]any{}, gqlError{Message: "github-proxy: unsupported GraphQL query (only the gh CLI subset is implemented; use REST /api/v3 or lgh)", Type: "UNSUPPORTED"})
}

func defaultBranchOf(st *Store, owner, name string) string {
	r, err := st.Repo2(owner, name)
	if err != nil || r.DefaultBranch == "" {
		return "main"
	}
	return r.DefaultBranch
}

func (s *Server) gqlViewer(sub *Subaccount) map[string]any {
	// Only the local subaccount identity is exposed (never the parent account).
	return map[string]any{"login": sub.Login, "name": sub.Login, "id": sub.ID, "type": "User", "avatarUrl": "",
		"__typename": "User"}
}

func (s *Server) gqlRepoObj(eff *Subaccount, repo Repo) map[string]any {
	wl := s.st.RepoWhitelisted(repo.Owner, repo.Name)
	return map[string]any{
		"id": "R_" + repo.Owner + "_" + repo.Name, "name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name,
		"owner": map[string]any{"login": repo.Owner}, "description": repo.Description, "isPrivate": false,
		"url": s.host + "/" + repo.Owner + "/" + repo.Name, "urlClone": s.host + "/" + repo.Owner + "/" + repo.Name + ".git",
		"sshUrl": "", "defaultBranchRef": map[string]any{"name": repo.DefaultBranch, "target": map[string]any{"oid": RefSHA(s.st.RepoDir(repo.Owner, repo.Name), "refs/heads/"+repo.DefaultBranch)}},
		"viewerPermission": gqlPermission(eff.Role), "viewerCanAdminister": eff.Role == "maintainer", "viewerCanPush": roleLevel(eff.Role) >= 20,
		"isArchived": false, "isFork": false, "isEmpty": false, "hasIssuesEnabled": true, "hasPullRequestsEnabled": true,
		"hasDiscussionsEnabled": false, "hasWikiEnabled": false, "isDisabled": false, "isLocked": false, "isMirror": false,
		"isTemplate": false, "visibility": "PUBLIC", "primaryLanguage": nil, "licenseInfo": nil,
		"stargazerCount": 0, "forkCount": 0, "issueCount": 0, "pullRequestCount": 0, "diskUsage": 0,
		"createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z", "pushedAt": nil,
		"parent": nil, "releases": map[string]any{"nodes": []any{}}, "labels": map[string]any{"nodes": []any{}},
		"milestones": map[string]any{"nodes": []any{}}, "assignableUsers": map[string]any{"nodes": []any{}},
		"mentionableUsers": map[string]any{"nodes": []any{}}, "collaborators": map[string]any{"nodes": []any{}},
		"repositoryTopics": map[string]any{"nodes": []any{}}, "latestRelease": nil,
		"whitelisted": wl, "effectiveRole": eff.Role,
		"mergeCommitAllowed": true, "rebaseMergeAllowed": true, "squashMergeAllowed": true, "deleteBranchOnMerge": false,
		"homepageUrl": s.st.RepoHomepage(repo.Owner, repo.Name), "hasProjectsEnabled": false,
		"viewerDefaultCommitEmail": "", "viewerDefaultMergeMethod": "MERGE", "isInOrganization": true,
	}
}

func gqlPermission(role string) string {
	switch role {
	case "maintainer":
		return "ADMIN"
	case "developer":
		return "WRITE"
	case "watcher":
		return "READ"
	}
	return "READ"
}

func (s *Server) gqlRepoMeta(w http.ResponseWriter, eff *Subaccount, repo Repo, q string, vars map[string]any) {
	obj := s.gqlRepoObj(eff, repo)
	dir := s.st.RepoDir(repo.Owner, repo.Name)
	// ref(qualifiedName: "refs/heads/x") { name target { oid ... on Commit { committedDate } } }
	if strings.Contains(q, "ref(") {
		qualified, _ := vars["qualifiedName"].(string)
		qualified = strings.TrimPrefix(qualified, "refs/heads/")
		sha := RefSHA(dir, "refs/heads/"+qualified)
		if sha == "" {
			obj["ref"] = nil
		} else {
			obj["ref"] = map[string]any{"name": qualified, "target": map[string]any{"oid": sha, "committedDate": "2026-01-01T00:00:00Z",
				"history": map[string]any{"totalCount": 1}}}
		}
	}
	if strings.Contains(q, "branches(") || strings.Contains(q, "branches{") {
		brs, _ := s.st.Branches(repo.Owner, repo.Name)
		var nodes []map[string]any
		for _, b := range brs {
			nodes = append(nodes, map[string]any{"name": b.Name, "target": map[string]any{"oid": b.SHA}})
		}
		obj["branches"] = map[string]any{"nodes": nodes, "totalCount": len(nodes)}
	}
	writeGraphQL(w, map[string]any{"repository": obj})
}

func (s *Server) gqlPrems(n int, vars map[string]any) int {
	if n <= 0 {
		n = 30
		if f, ok := vars["first"].(float64); ok && f > 0 {
			n = int(f)
		}
	}
	return n
}

func (s *Server) gqlPullRequests(w http.ResponseWriter, eff *Subaccount, repo Repo, q string, vars map[string]any) {
	prs, _ := s.st.PRs(repo.Owner, repo.Name)
	state := ""
	states := map[string]bool{}
	if st, ok := vars["state"].(string); ok {
		state = strings.ToLower(st)
	}
	if arr, ok := vars["state"].([]any); ok && len(arr) > 0 {
		for _, e := range arr {
			if st, ok := e.(string); ok {
				states[strings.ToLower(st)] = true
			}
		}
		if len(states) == 1 {
			for k := range states {
				state = k
			}
		}
	}
	var nodes []map[string]any
	for _, p := range prs {
		if len(states) > 0 {
			if !states[p.State] {
				continue
			}
		} else if state != "" && state != "all" && p.State != state {
			continue
		}
		if lv := roleLevel(eff.Role); lv >= 20 && lv < 30 && p.Author != eff.Login && s.st.BranchOwner(repo.Owner, repo.Name, p.Head) != eff.Login {
			continue
		}
		nodes = append(nodes, s.gqlPRObj(repo.Owner, repo.Name, p))
	}
	writeGraphQL(w, map[string]any{"repository": map[string]any{
		"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name, "owner": map[string]any{"login": repo.Owner},
		"pullRequests": map[string]any{"nodes": nodes, "totalCount": len(nodes), "pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}},
	}})
}

func (s *Server) gqlPRObj(owner, name string, p PR) map[string]any {
	headOID := RefSHA(s.st.RepoDir(owner, name), "refs/heads/"+p.Head)
	if headOID == "" {
		headOID = p.MergeSHA
	}
	return map[string]any{
		"id": gqlPRID(owner, name, p.Number), "number": p.Number, "title": p.Title, "body": p.Body,
		"state": strings.ToUpper(p.State), "isDraft": p.Draft,
		"url": "", "createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z", "closedAt": nil, "mergedAt": nil,
		"headRefName": p.Head, "baseRefName": p.Base, "headRefOid": headOID, "headRepositoryOwner": map[string]any{"login": p.Author},
		"author": map[string]any{"login": p.Author}, "mergedBy": map[string]any{"login": p.MergedBy}, "mergeCommit": map[string]any{"oid": p.MergeSHA},
		"comments":       map[string]any{"totalCount": p.Comments, "nodes": []any{}},
		"reviews":        map[string]any{"totalCount": 0, "nodes": []any{}},
		"reviewRequests": map[string]any{"totalCount": 0, "nodes": []any{}},
		"files":          map[string]any{"totalCount": 0, "nodes": []any{}},
		"labels":         map[string]any{"nodes": []any{}}, "assignees": map[string]any{"nodes": []any{}},
		"statusCheckRollup":       map[string]any{"state": "", "contexts": map[string]any{"nodes": []any{}}},
		"closingIssuesReferences": map[string]any{"nodes": []any{}},
		"isCrossRepository":       false, "maintainerCanModify": true, "autoMergeRequest": nil, "merged": p.State == "merged",
		"mergeCommitOid": p.MergeSHA, "mergeableState": "clean", "permalink": "",
		"headRepository": map[string]any{"name": "", "owner": map[string]any{"login": ""}},
		"baseRepository": map[string]any{"name": "", "owner": map[string]any{"login": ""}},
	}
}

func (s *Server) gqlPullRequest(w http.ResponseWriter, eff *Subaccount, repo Repo, q, numStr string) {
	n, _ := strconv.Atoi(numStr)
	prs, _ := s.st.PRs(repo.Owner, repo.Name)
	for _, p := range prs {
		if p.Number == n {
			obj := s.gqlPRObj(repo.Owner, repo.Name, p)
			cm, _ := s.st.Comments(repo.Owner, repo.Name, n)
			var cnodes []map[string]any
			for _, c := range cm {
				cnodes = append(cnodes, map[string]any{"id": "C_" + strconv.FormatInt(c.ID, 10), "body": c.Body, "author": map[string]any{"login": c.Author}, "createdAt": "2026-01-01T00:00:00Z", "url": ""})
			}
			obj["comments"] = map[string]any{"totalCount": len(cnodes), "nodes": cnodes}
			rv, _ := s.st.Reviews(repo.Owner, repo.Name, n)
			var rnodes []map[string]any
			for _, x := range rv {
				rnodes = append(rnodes, map[string]any{"state": strings.ToUpper(x.State), "body": x.Body, "author": map[string]any{"login": x.Reviewer}})
			}
			obj["reviews"] = map[string]any{"totalCount": len(rnodes), "nodes": rnodes}
			writeGraphQL(w, map[string]any{"repository": map[string]any{"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name, "owner": map[string]any{"login": repo.Owner}, "pullRequest": obj}})
			return
		}
	}
	writeGraphQL(w, map[string]any{"repository": map[string]any{"pullRequest": nil}},
		gqlError{Message: "Could not resolve to a PullRequest with the number of " + numStr + ".", Type: "NOT_FOUND"})
}

func (s *Server) gqlIssues(w http.ResponseWriter, eff *Subaccount, repo Repo, q string, vars map[string]any) {
	state := ""
	if st, ok := vars["state"].(string); ok {
		state = strings.ToLower(st)
	}
	if arr, ok := vars["states"].([]any); ok && len(arr) > 0 {
		if st, ok := arr[0].(string); ok {
			state = strings.ToLower(st)
		}
	}
	// Collect rows before fetching labels: the SQLite pool is limited to one
	// connection, so nested queries inside an open row iterator would deadlock.
	type issueRow struct {
		n                       int
		title, body, st, author string
	}
	rows, _ := s.st.DB.Query(`SELECT number,title,body,state,author FROM issues WHERE owner=? AND name=? ORDER BY number`, repo.Owner, repo.Name)
	var list []issueRow
	if rows != nil {
		for rows.Next() {
			var r issueRow
			if rows.Scan(&r.n, &r.title, &r.body, &r.st, &r.author) == nil {
				list = append(list, r)
			}
		}
		rows.Close()
	}
	var nodes []map[string]any
	for _, r := range list {
		if state != "" && state != "all" && r.st != state {
			continue
		}
		obj := s.gqlIssueObj(repo.Owner, repo.Name, r.n, r.title, r.body, r.st, r.author)
		obj["labels"] = s.gqlIssueLabels(repo.Owner, repo.Name, r.n)
		nodes = append(nodes, obj)
	}
	writeGraphQL(w, map[string]any{"repository": map[string]any{
		"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name, "owner": map[string]any{"login": repo.Owner},
		"hasIssuesEnabled": true, "hasPullRequestsEnabled": true, "hasDiscussionsEnabled": false, "hasWikiEnabled": false,
		"issues": map[string]any{"nodes": nodes, "totalCount": len(nodes), "pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}},
	}})
}

func (s *Server) gqlIssueObj(owner, name string, n int, title, body, state, author string) map[string]any {
	return map[string]any{
		"id": gqlIssueID(owner, name, n), "number": n, "title": title, "body": body, "state": strings.ToUpper(state),
		"author": map[string]any{"login": author}, "createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z",
		"closedAt": nil, "url": "", "labels": map[string]any{"nodes": []any{}}, "assignees": map[string]any{"nodes": []any{}},
		"comments": map[string]any{"totalCount": 0, "nodes": []any{}}, "milestone": nil, "reactionGroups": []any{},
	}
}

func (s *Server) gqlIssue(w http.ResponseWriter, eff *Subaccount, repo Repo, q, numStr string) {
	n, _ := strconv.Atoi(numStr)
	var title, body, state, author string
	err := s.st.DB.QueryRow(`SELECT title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, repo.Owner, repo.Name, n).
		Scan(&title, &body, &state, &author)
	if err != nil {
		writeGraphQL(w, map[string]any{"repository": map[string]any{"issue": nil}},
			gqlError{Message: "Could not resolve to an Issue with the number of " + numStr + ".", Type: "NOT_FOUND"})
		return
	}
	obj := s.gqlIssueObj(repo.Owner, repo.Name, n, title, body, state, author)
	obj["labels"] = s.gqlIssueLabels(repo.Owner, repo.Name, n)
	rows, _ := s.st.DB.Query(`SELECT id,author,body FROM issue_comments WHERE owner=? AND name=? AND issue_number=? ORDER BY id`, repo.Owner, repo.Name, n)
	var nodes []map[string]any
	for rows.Next() {
		var id int64
		var a, b string
		_ = rows.Scan(&id, &a, &b)
		nodes = append(nodes, map[string]any{"id": "IC_" + strconv.FormatInt(id, 10), "body": b, "author": map[string]any{"login": a}, "createdAt": "2026-01-01T00:00:00Z", "url": ""})
	}
	rows.Close()
	obj["comments"] = map[string]any{"totalCount": len(nodes), "nodes": nodes}
	writeGraphQL(w, map[string]any{"repository": map[string]any{"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name, "owner": map[string]any{"login": repo.Owner}, "issue": obj}})
}

func (s *Server) gqlWorkflowRuns(w http.ResponseWriter, repo Repo, q string) {
	runs, _ := s.st.Runs(repo.Owner, repo.Name)
	var nodes []map[string]any
	for _, r := range runs {
		nodes = append(nodes, map[string]any{"databaseId": r.ID, "number": r.ID, "displayTitle": r.Workflow, "name": r.Workflow,
			"status": strings.ToUpper(r.Status), "conclusion": strings.ToUpper(r.Conclusion), "url": r.URL,
			"event": "workflow_dispatch", "headBranch": strings.TrimPrefix(r.Ref, "refs/heads/"), "headSha": "",
			"workflowName": r.Workflow, "createdAt": "2026-01-01T00:00:00Z", "startedAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z"})
	}
	writeGraphQL(w, map[string]any{"repository": map[string]any{"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name,
		"owner": map[string]any{"login": repo.Owner}, "workflowRuns": map[string]any{"nodes": nodes, "totalCount": len(nodes)}}})
}

// schemaFields returns the introspection field list gh uses to feature-detect
// newer schema fields. We advertise the conservative set we actually answer;
// omitting newer fields makes gh 2.46 fall back to legacy queries (which our
// shim handles, e.g. reviewer/assignee fields and metrics.totalCount).
func schemaFields(typeName string) []map[string]any {
	names := []string{"name", "id"}
	switch typeName {
	case "Repository":
		names = []string{"name", "nameWithOwner", "owner", "description", "isPrivate", "url", "defaultBranchRef",
			"pullRequests", "issues", "branches", "ref", "isEmpty", "isArchived", "viewerPermission",
			"hasIssuesEnabled", "hasPullRequestsEnabled", "primaryLanguage", "pushedAt", "createdAt",
			"releases", "labels", "milestones"}
	case "Issue":
		names = []string{"number", "title", "body", "state", "author", "createdAt", "updatedAt", "closedAt", "labels",
			"comments", "url"}
	case "PullRequest":
		names = []string{"number", "title", "body", "state", "isDraft", "headRefName", "baseRefName", "author",
			"createdAt", "updatedAt", "url", "mergeable", "merged", "comments", "reviews", "commits", "files"}
	}
	var out []map[string]any
	for _, n := range names {
		out = append(out, map[string]any{"name": n})
	}
	return out
}

// --- issue mutations & issueOrPullRequest resolution ---

func (s *Server) gqlIssueMutation(w http.ResponseWriter, sub *Subaccount, q string, vars map[string]any) {
	in, _ := vars["input"].(map[string]any)
	getS := func(k string) string {
		if v, ok := in[k]; ok {
			if x, ok := v.(string); ok {
				return x
			}
		}
		return ""
	}
	switch {
	case strings.Contains(q, "deleteIssue("):
		id := getS("issueId")
		owner, name, num, ok := parseObjID(strings.TrimPrefix(id, "I_"))
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "issue not found"})
			return
		}
		if s.isExternal(owner, name) {
			writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
			return
		}
		eff := s.repoSub(sub, owner, name)
		if roleLevel(eff.Role) < 20 {
			writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
			return
		}
		if err := s.st.DeleteIssue(owner, name, num, eff.Login); err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		writeGraphQL(w, map[string]any{"deleteIssue": map[string]any{"repository": map[string]any{"id": "R_" + owner + "_" + name}}})
	case strings.Contains(q, "closeIssue(") || strings.Contains(q, "reopenIssue("):
		id := getS("issueId")
		owner, name, num, eff, ok := s.resolveIssueID(id)
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "issue not found"})
			return
		}
		if s.isExternal(owner, name) {
			writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
			return
		}
		eff = s.repoSub(sub, owner, name)
		if roleLevel(eff.Role) < 20 {
			writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
			return
		}
		state := "open"
		if strings.Contains(q, "closeIssue(") {
			state = "closed"
		}
		_, _ = s.st.DB.Exec(`UPDATE issues SET state=?, updated_at=? WHERE owner=? AND name=? AND number=?`, state, nowRFC(), owner, name, num)
		key := "closeIssue"
		if state == "open" {
			key = "reopenIssue"
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "issue_"+state, map[string]any{"number": num, "actor": eff.Login})
		writeGraphQL(w, map[string]any{key: map[string]any{"issue": map[string]any{"id": gqlIssueID(owner, name, num), "number": num, "state": strings.ToUpper(state)}}})
	case strings.Contains(q, "createIssue("):
		owner, name := parseGqlRepoID(getS("repositoryId"))
		title, body := getS("title"), getS("body")
		eff := s.repoSub(sub, owner, name)
		if _, err := s.st.Repo2(owner, name); err != nil {
			writeGraphQL(w, nil, gqlError{Message: "repository not found"})
			return
		}
		if s.isExternal(owner, name) {
			writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
			return
		}
		if roleLevel(eff.Role) < 20 {
			writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
			return
		}
		n, err := s.st.nextCounter(owner, name, "issue")
		if err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		_, err = s.st.DB.Exec(`INSERT INTO issues(owner,name,number,title,body,author,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`,
			owner, name, n, title, body, eff.Login, nowRFC(), nowRFC())
		if err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		if ids, ok := in["labelIds"].([]any); ok {
			var names []string
			for _, x := range ids {
				if id, ok := x.(string); ok {
					names = append(names, strings.TrimPrefix(id, "L_"))
				}
			}
			s.st.SetIssueLabels(owner, name, n, names)
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "issue_opened", map[string]any{"number": n, "title": title, "actor": eff.Login})
		writeGraphQL(w, map[string]any{"createIssue": map[string]any{"issue": map[string]any{"id": gqlIssueID(owner, name, n), "number": n,
			"url": s.host + "/" + owner + "/" + name + "/issues/" + strconv.Itoa(n), "title": title, "body": body, "state": "OPEN"}}})
	case strings.Contains(q, "updateIssue("):
		id := getS("id")
		owner, name, num, ok := parseObjID(strings.TrimPrefix(id, "I_"))
		var title, body, state, author string
		if ok {
			if err := s.st.DB.QueryRow(`SELECT title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, owner, name, num).Scan(&title, &body, &state, &author); err != nil {
				ok = false
			}
		}
		if !ok {
			// fallback for legacy ids
			n2, _ := strconv.Atoi(strings.TrimPrefix(id, "I_"))
			num = n2
			owner, name, title, body, state, author, ok = s.findIssueByNumber(num)
		}
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "issue not found"})
			return
		}
		if s.isExternal(owner, name) {
			writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
			return
		}
		eff := s.repoSub(sub, owner, name)
		if roleLevel(eff.Role) < 20 {
			writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
			return
		}
		if v := getS("state"); v != "" {
			state = strings.ToLower(v)
		}
		if v := getS("title"); v != "" {
			title = v
		}
		if v := getS("body"); v != "" {
			body = v
		}
		_, _ = s.st.DB.Exec(`UPDATE issues SET title=?, body=?, state=?, updated_at=? WHERE owner=? AND name=? AND number=?`, title, body, state, nowRFC(), owner, name, num)
		if ids, ok := in["labelIds"].([]any); ok {
			var names []string
			for _, x := range ids {
				if id, ok := x.(string); ok {
					names = append(names, strings.TrimPrefix(id, "L_"))
				}
			}
			s.st.SetIssueLabels(owner, name, num, names)
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "issue_updated", map[string]any{"number": num, "state": state, "actor": eff.Login})
		writeGraphQL(w, map[string]any{"updateIssue": map[string]any{"issue": s.gqlIssueObj(owner, name, num, title, body, state, author)}})
	case strings.Contains(q, "addComment("):
		subj := getS("subjectId")
		body := getS("body")
		commentObj := func(id int64, author string) map[string]any {
			return map[string]any{"id": "C_" + strconv.FormatInt(id, 10), "body": body, "author": map[string]any{"login": author},
				"createdAt": "2026-01-01T00:00:00Z", "url": "", "viewerDidAuthor": true}
		}
		switch {
		case strings.HasPrefix(subj, "I_"):
			owner, name, num, eff, ok := s.resolveIssueID(subj)
			if !ok {
				writeGraphQL(w, nil, gqlError{Message: "issue not found"})
				return
			}
			if s.isExternal(owner, name) {
				writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
				return
			}
			if roleLevel(eff.Role) < 20 {
				writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
				return
			}
			res, _ := s.st.DB.Exec(`INSERT INTO issue_comments(owner,name,issue_number,author,body,created_at) VALUES(?,?,?,?,?,?)`, owner, name, num, eff.Login, body, nowRFC())
			id, _ := res.LastInsertId()
			co := commentObj(id, eff.Login)
			co["url"] = s.host + "/" + owner + "/" + name + "/issues/" + strconv.Itoa(num) + "#issuecomment-" + strconv.FormatInt(id, 10)
			writeGraphQL(w, map[string]any{"addComment": map[string]any{"commentEdge": map[string]any{"node": co}, "comment": co}})
		case strings.HasPrefix(subj, "PR_"):
			owner, name, num, eff, ok := s.resolvePRID(subj)
			if !ok {
				writeGraphQL(w, nil, gqlError{Message: "pull request not found"})
				return
			}
			if s.isExternal(owner, name) {
				writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
				return
			}
			if roleLevel(eff.Role) < 20 {
				writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
				return
			}
			c, err := s.st.CommentPRAs(owner, name, num, body, eff.Login)
			if err != nil {
				writeGraphQL(w, nil, gqlError{Message: err.Error()})
				return
			}
			co := commentObj(c.ID, eff.Login)
			co["url"] = s.host + "/" + owner + "/" + name + "/pull/" + strconv.Itoa(num) + "#issuecomment-" + strconv.FormatInt(c.ID, 10)
			s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "pr_commented", map[string]any{"number": num, "comment_id": c.ID, "body": body, "actor": eff.Login})
			writeGraphQL(w, map[string]any{"addComment": map[string]any{"commentEdge": map[string]any{"node": co}, "comment": co}})
		default:
			writeGraphQL(w, nil, gqlError{Message: "unsupported subjectId " + subj})
		}
	}
}

// resolveIssueID finds the repository for an issue id I_<number>.
func (s *Server) resolveIssueID(id string) (owner, name string, num int, eff *Subaccount, ok bool) {
	if o, n, n2, ok2 := parseObjID(strings.TrimPrefix(id, "I_")); ok2 {
		var login, role string
		_ = s.st.DB.QueryRow(`SELECT login,role FROM subaccounts ORDER BY id LIMIT 1`).Scan(&login, &role)
		return o, n, n2, &Subaccount{Login: login, Role: role}, true
	}
	num, _ = strconv.Atoi(strings.TrimPrefix(id, "I_"))
	var login, role string
	_ = s.st.DB.QueryRow(`SELECT login,role FROM subaccounts ORDER BY id LIMIT 1`).Scan(&login, &role)
	rows, err := s.st.DB.Query(`SELECT owner,name FROM issues WHERE number=? ORDER BY owner,name LIMIT 1`, num)
	if err != nil {
		return "", "", 0, nil, false
	}
	defer rows.Close()
	if rows.Next() {
		_ = rows.Scan(&owner, &name)
		return owner, name, num, &Subaccount{Login: login, Role: role}, true
	}
	return "", "", 0, nil, false
}

func (s *Server) findIssueByNumber(num int) (owner, name, title, body, state, author string, ok bool) {
	rows, _ := s.st.DB.Query(`SELECT owner,name,title,body,state,author FROM issues WHERE number=? LIMIT 1`, num)
	defer rows.Close()
	if rows.Next() {
		_ = rows.Scan(&owner, &name, &title, &body, &state, &author)
		return owner, name, title, body, state, author, true
	}
	return
}

func (s *Server) resolvePRID(id string) (owner, name string, num int, eff *Subaccount, ok bool) {
	if o, n, n2, ok2 := parseObjID(strings.TrimPrefix(id, "PR_")); ok2 {
		var login, role string
		_ = s.st.DB.QueryRow(`SELECT login,role FROM subaccounts ORDER BY id LIMIT 1`).Scan(&login, &role)
		return o, n, n2, &Subaccount{Login: login, Role: role}, true
	}
	num, _ = strconv.Atoi(strings.TrimPrefix(id, "PR_"))
	var login, role string
	_ = s.st.DB.QueryRow(`SELECT login,role FROM subaccounts ORDER BY id LIMIT 1`).Scan(&login, &role)
	rows, err := s.st.DB.Query(`SELECT owner,name FROM prs WHERE number=? ORDER BY owner,name LIMIT 1`, num)
	if err != nil {
		return "", "", 0, nil, false
	}
	defer rows.Close()
	if rows.Next() {
		_ = rows.Scan(&owner, &name)
		return owner, name, num, &Subaccount{Login: login, Role: role}, true
	}
	return "", "", 0, nil, false
}

func (s *Server) gqlIssueOrPR(w http.ResponseWriter, eff *Subaccount, repo Repo, numStr string) {
	n, _ := strconv.Atoi(numStr)
	var title, body, state, author string
	err := s.st.DB.QueryRow(`SELECT title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, repo.Owner, repo.Name, n).Scan(&title, &body, &state, &author)
	if err == nil {
		obj := s.gqlIssueObj(repo.Owner, repo.Name, n, title, body, state, author)
		obj["labels"] = s.gqlIssueLabels(repo.Owner, repo.Name, n)
		obj["__typename"] = "Issue"
		obj["number"] = n
		obj["title"] = title
		obj["body"] = body
		obj["state"] = strings.ToUpper(state)
		obj["author"] = map[string]any{"login": author}
		writeGraphQL(w, map[string]any{"repository": map[string]any{
			"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name, "owner": map[string]any{"login": repo.Owner},
			"hasIssuesEnabled": true, "hasPullRequestsEnabled": true,
			"issue": obj,
		}})
		return
	}
	prs, _ := s.st.PRs(repo.Owner, repo.Name)
	for _, p := range prs {
		if p.Number == n {
			obj := s.gqlPRObj(repo.Owner, repo.Name, p)
			obj["__typename"] = "PullRequest"
			writeGraphQL(w, map[string]any{"repository": map[string]any{
				"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name, "owner": map[string]any{"login": repo.Owner},
				"hasIssuesEnabled": true, "hasPullRequestsEnabled": true,
				"issue": obj,
			}})
			return
		}
	}
	writeGraphQL(w, map[string]any{"repository": map[string]any{"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name,
		"owner": map[string]any{"login": repo.Owner}, "hasIssuesEnabled": true, "issue": nil}},
		gqlError{Message: "Could not resolve to an issue or pull request with the number of " + numStr + ".", Type: "NOT_FOUND"})
}

func (s *Server) gqlPRMutation(w http.ResponseWriter, sub *Subaccount, q string, vars map[string]any) {
	in, _ := vars["input"].(map[string]any)
	getS := func(k string) string {
		if v, ok := in[k]; ok {
			if x, ok := v.(string); ok {
				return x
			}
		}
		return ""
	}
	extCheck := func(owner, name string) bool {
		if s.isExternal(owner, name) {
			writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
			return true
		}
		return false
	}
	switch {
	case strings.Contains(q, "createPullRequest("):
		owner, name := parseGqlRepoID(getS("repositoryId"))
		eff := s.repoSub(sub, owner, name)
		if _, err := s.st.Repo2(owner, name); err != nil {
			writeGraphQL(w, nil, gqlError{Message: "repository not found"})
			return
		}
		if extCheck(owner, name) {
			return
		}
		if roleLevel(eff.Role) < 20 {
			writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
			return
		}
		draft, _ := in["draft"].(bool)
		pr, err := s.st.CreatePRAs(owner, name, NewPR{Head: getS("headRefName"), Base: getS("baseRefName"), Title: getS("title"), Body: getS("body"), Draft: draft}, eff.Login)
		if err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "pr_opened", map[string]any{"number": pr.Number, "title": pr.Title, "head": pr.Head, "base": pr.Base, "actor": eff.Login})
		writeGraphQL(w, map[string]any{"createPullRequest": map[string]any{"pullRequest": map[string]any{
			"id": gqlPRID(owner, name, pr.Number), "number": pr.Number,
			"url": s.host + "/" + owner + "/" + name + "/pull/" + strconv.Itoa(pr.Number), "title": pr.Title, "state": "OPEN"}}})
	case strings.Contains(q, "addPullRequestReview("):
		owner, name, num, eff, ok := s.resolvePRID(getS("pullRequestId"))
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "pull request not found"})
			return
		}
		if extCheck(owner, name) {
			return
		}
		eff = s.repoSub(sub, owner, name)
		if roleLevel(eff.Role) < 30 {
			writeGraphQL(w, nil, gqlError{Message: "maintainer role required for review (and repo must be whitelisted)"})
			return
		}
		ev := strings.ToLower(getS("event"))
		if ev == "" {
			ev = "comment"
		}
		body := getS("body")
		if err := s.st.ReviewPRAs(owner, name, num, ev, body, eff.Login); err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "pr_review_submitted", map[string]any{"number": num, "state": ev, "body": body, "actor": eff.Login})
		writeGraphQL(w, map[string]any{"addPullRequestReview": map[string]any{"pullRequestReview": map[string]any{
			"id": "RV_" + strconv.Itoa(num), "state": strings.ToUpper(ev), "body": body,
			"author": map[string]any{"login": eff.Login}, "url": ""}}})
	case strings.Contains(q, "mergePullRequest("):
		owner, name, num, _, ok := s.resolvePRID(getS("pullRequestId"))
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "pull request not found"})
			return
		}
		eff := s.repoSub(sub, owner, name)
		if roleLevel(eff.Role) < 30 {
			writeGraphQL(w, nil, gqlError{Message: "maintainer role required to merge (and repo must be whitelisted)"})
			return
		}
		method := strings.ToLower(getS("mergeMethod"))
		if method == "" {
			method = "MERGE"
		}
		pr, err := s.st.MergePRAs(owner, name, num, method, eff.Login)
		if err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "pr_merged", map[string]any{"number": num, "merged": true, "merge_sha": pr.MergeSHA, "base": pr.Base, "head": pr.Head, "actor": eff.Login})
		writeGraphQL(w, map[string]any{"mergePullRequest": map[string]any{"pullRequest": map[string]any{"id": gqlPRID(owner, name, num), "number": num, "state": "MERGED", "merged": true, "mergeCommit": map[string]any{"oid": pr.MergeSHA}}}})
	case strings.Contains(q, "closePullRequest("):
		owner, name, num, _, ok := s.resolvePRID(getS("pullRequestId"))
		if !ok {
			owner, name, num, _, ok = s.resolvePRID(getS("id"))
		}
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "pull request not found"})
			return
		}
		if extCheck(owner, name) {
			return
		}
		eff := s.repoSub(sub, owner, name)
		if roleLevel(eff.Role) < 20 {
			writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
			return
		}
		if _, err := s.st.ClosePR(owner, name, num); err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "pr_closed", map[string]any{"number": num, "merged": false, "actor": eff.Login})
		writeGraphQL(w, map[string]any{"closePullRequest": map[string]any{"pullRequest": map[string]any{"id": gqlPRID(owner, name, num), "number": num, "state": "CLOSED"}}})
	case strings.Contains(q, "updatePullRequest("):
		owner, name, num, _, ok := s.resolvePRID(getS("pullRequestId"))
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "pull request not found"})
			return
		}
		if extCheck(owner, name) {
			return
		}
		eff := s.repoSub(sub, owner, name)
		if roleLevel(eff.Role) < 20 {
			writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
			return
		}
		title, body := getS("title"), getS("body")
		if base := getS("baseRefName"); base != "" {
			// only allow changing base to an existing branch
			prs, _ := s.st.PRs(owner, name)
			for _, p := range prs {
				if p.Number == num {
					if RefSHA(s.st.RepoDir(owner, name), "refs/heads/"+base) == "" {
						writeGraphQL(w, nil, gqlError{Message: "base branch " + base + " not found"})
						return
					}
					_, _ = s.st.DB.Exec(`UPDATE prs SET base=?, updated_at=? WHERE owner=? AND name=? AND number=?`, base, nowRFC(), owner, name, num)
				}
			}
		}
		p, err := s.st.UpdatePR(owner, name, num, title, body)
		if err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "pr_updated", map[string]any{"number": num, "title": p.Title, "actor": eff.Login})
		writeGraphQL(w, map[string]any{"updatePullRequest": map[string]any{"pullRequest": map[string]any{"id": gqlPRID(owner, name, num), "number": num, "state": strings.ToUpper(p.State), "title": p.Title, "body": p.Body}}})
	case strings.Contains(q, "reopenPullRequest("):
		owner, name, num, _, ok := s.resolvePRID(getS("pullRequestId"))
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "pull request not found"})
			return
		}
		eff := s.repoSub(sub, owner, name)
		if roleLevel(eff.Role) < 20 {
			writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
			return
		}
		_, _ = s.st.DB.Exec(`UPDATE prs SET state='open', updated_at=? WHERE owner=? AND name=? AND number=?`, nowRFC(), owner, name, num)
		s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "pr_reopened", map[string]any{"number": num, "actor": eff.Login})
		writeGraphQL(w, map[string]any{"reopenPullRequest": map[string]any{"pullRequest": map[string]any{"id": gqlPRID(owner, name, num), "number": num, "state": "OPEN"}}})
	}
}

// ---- releases ----

func (s *Server) gqlReleases(w http.ResponseWriter, eff *Subaccount, repo Repo, q string, vars map[string]any) {
	if strings.Contains(q, "release(tagName:") || strings.Contains(q, "release(") {
		tag := ""
		if v, ok := vars["tagName"].(string); ok {
			tag = v
		} else if v, ok := vars["tag"].(string); ok {
			tag = v
		}
		rel, err := s.st.releaseByTag(repo.Owner, repo.Name, tag)
		if err != nil {
			// gh release view also asks for release(tagName: "") when looking up latest; return latest non-draft
			if tag == "" {
				rels, _ := s.st.releasesByRepo(repo.Owner, repo.Name)
				if len(rels) > 0 {
					rel, err = rels[0], nil
				}
			}
			if err != nil {
				writeGraphQL(w, map[string]any{"repository": map[string]any{
					"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name, "owner": map[string]any{"login": repo.Owner},
					"release": nil}}, gqlError{Message: "release not found"})
				return
			}
		}
		writeGraphQL(w, map[string]any{"repository": map[string]any{
			"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name, "owner": map[string]any{"login": repo.Owner},
			"release": s.gqlReleaseObj(rel, repo, false),
		}})
		return
	}
	rels, _ := s.st.releasesByRepo(repo.Owner, repo.Name)
	var nodes []map[string]any
	for i, rel := range rels {
		nodes = append(nodes, s.gqlReleaseObj(rel, repo, i == 0))
	}
	writeGraphQL(w, map[string]any{"repository": map[string]any{
		"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name, "owner": map[string]any{"login": repo.Owner},
		"releases": map[string]any{"nodes": nodes, "totalCount": len(nodes), "pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}},
	}})
}

func (s *Server) gqlReleaseObj(rel Release, repo Repo, isLatest bool) map[string]any {
	created := rel.CreatedAt
	if created == "" {
		created = "2026-01-01T00:00:00Z"
	}
	var published any = nil
	if rel.PublishedAt != "" {
		published = rel.PublishedAt
	}
	tag := map[string]any{"name": rel.TagName, "oid": RefSHA(s.st.RepoDir(repo.Owner, repo.Name), "refs/tags/"+rel.TagName)}
	assets, _ := s.st.DB.Query(`SELECT id,file_name,size,content_type,download_count,created_at FROM release_assets WHERE owner=? AND name=? AND release_id=? ORDER BY id`, repo.Owner, repo.Name, rel.ID)
	var anodes []map[string]any
	if assets != nil {
		for assets.Next() {
			var id, size, dc int64
			var fn, ct, ca string
			if assets.Scan(&id, &fn, &size, &ct, &dc, &ca) == nil {
				anodes = append(anodes, map[string]any{"id": "RA_" + strconv.FormatInt(id, 10), "name": fn, "size": size, "contentType": ct,
					"downloadCount": dc, "createdAt": ca, "updatedAt": ca, "url": "", "downloadUrl": ""})
			}
		}
		assets.Close()
	}
	if anodes == nil {
		anodes = []map[string]any{}
	}
	assetsObj := map[string]any{"nodes": anodes, "totalCount": len(anodes)}
	if strings.Contains("", "") { // placeholder to keep structure simple
	}
	return map[string]any{
		"id": "REL_" + strconv.FormatInt(rel.ID, 10), "databaseId": rel.ID, "name": rel.Title, "tagName": rel.TagName,
		"description": rel.Body, "isDraft": rel.Draft, "isPrerelease": rel.Prerelease, "isLatest": isLatest,
		"createdAt": created, "publishedAt": published, "url": "",
		"author": map[string]any{"login": rel.Author}, "tag": tag, "tagCommit": map[string]any{"oid": tag["oid"]},
		"releaseAssets": assetsObj, "assets": assetsObj,
		"body": rel.Body, "bodyHTML": "",
		"targetCommitish": rel.TargetCommitish,
	}
}

func (s *Server) gqlReleaseMutation(w http.ResponseWriter, sub *Subaccount, q string, vars map[string]any) {
	in, _ := vars["input"].(map[string]any)
	getS := func(k string) string {
		if v, ok := in[k]; ok {
			if x, ok := v.(string); ok {
				return x
			}
		}
		return ""
	}
	getB := func(k string) bool {
		if v, ok := in[k]; ok {
			x, _ := v.(bool)
			return x
		}
		return false
	}
	switch {
	case strings.Contains(q, "createRelease("):
		owner, name := parseGqlRepoID(getS("repositoryId"))
		if s.isExternal(owner, name) {
			writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
			return
		}
		rel, err := s.st.CreateRelease(owner, name, getS("tagName"), getS("name"), getS("body"), "", sub.Login, getB("draft"), getB("prerelease"))
		if err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		writeGraphQL(w, map[string]any{"createRelease": map[string]any{"release": s.gqlReleaseObj(rel, Repo{Owner: owner, Name: name}, true)}})
	case strings.Contains(q, "updateRelease("):
		id := getS("releaseId")
		rid, _ := strconv.ParseInt(strings.TrimPrefix(id, "REL_"), 10, 64)
		owner, name, rel, ok := s.findReleaseByID(rid)
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "release not found"})
			return
		}
		if s.isExternal(owner, name) {
			writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
			return
		}
		upd := map[string]any{}
		for _, k := range []string{"tagName", "name", "body", "tagCommitish"} {
			if v, ok := in[k].(string); ok {
				key := k
				if k == "tagName" {
					key = "tag_name"
				}
				if k == "tagCommitish" {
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
		nrel, err := s.st.UpdateRelease(owner, name, rel.ID, upd)
		if err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		writeGraphQL(w, map[string]any{"updateRelease": map[string]any{"release": s.gqlReleaseObj(nrel, Repo{Owner: owner, Name: name}, true)}})
	case strings.Contains(q, "deleteRelease("):
		id := getS("releaseId")
		rid, _ := strconv.ParseInt(strings.TrimPrefix(id, "REL_"), 10, 64)
		owner, name, rel, ok := s.findReleaseByID(rid)
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "release not found"})
			return
		}
		if s.isExternal(owner, name) {
			writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
			return
		}
		if err := s.st.DeleteRelease(owner, name, rel.ID); err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		writeGraphQL(w, map[string]any{"deleteRelease": map[string]any{"clientMutationId": nil}})
	}
}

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

// ---- labels ----

func (s *Server) gqlIssueLabels(owner, name string, number int) map[string]any {
	names := s.st.IssueLabels(owner, name, number)
	var nodes []map[string]any
	for _, n := range names {
		if l, err := s.st.GetLabel(owner, name, n); err == nil {
			nodes = append(nodes, map[string]any{"id": "L_" + l.Name, "name": l.Name, "color": l.Color, "description": l.Description})
		}
	}
	if nodes == nil {
		nodes = []map[string]any{}
	}
	return map[string]any{"nodes": nodes, "totalCount": len(nodes)}
}

func (s *Server) gqlLabels(w http.ResponseWriter, eff *Subaccount, repo Repo, q string, vars map[string]any) {
	ls, _ := s.st.ListLabels(repo.Owner, repo.Name)
	filter, _ := vars["query"].(string)
	var nodes []map[string]any
	for _, l := range ls {
		if filter != "" && !strings.Contains(strings.ToLower(l.Name), strings.ToLower(filter)) {
			continue
		}
		nodes = append(nodes, map[string]any{"id": "L_" + l.Name, "name": l.Name, "color": l.Color, "description": l.Description})
	}
	if nodes == nil {
		nodes = []map[string]any{}
	}
	repoObj := s.gqlRepoObj(eff, repo)
	repoObj["labels"] = map[string]any{"nodes": nodes, "totalCount": len(nodes), "pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}
	writeGraphQL(w, map[string]any{"repository": repoObj})
}

func (s *Server) gqlLabelMutation(w http.ResponseWriter, sub *Subaccount, q string, vars map[string]any) {
	in, _ := vars["input"].(map[string]any)
	getS := func(k string) string {
		if v, ok := in[k]; ok {
			if x, ok := v.(string); ok {
				return x
			}
		}
		return ""
	}
	switch {
	case strings.Contains(q, "createLabel("):
		owner, name := parseGqlRepoID(getS("repositoryId"))
		if s.isExternal(owner, name) {
			writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
			return
		}
		l, err := s.st.CreateLabel(owner, name, getS("name"), getS("color"), getS("description"), sub.Login)
		if err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		writeGraphQL(w, map[string]any{"createLabel": map[string]any{"label": map[string]any{"id": "L_" + l.Name, "name": l.Name, "color": l.Color, "description": l.Description}}})
	case strings.Contains(q, "updateLabel("):
		id := getS("id")
		lname := strings.TrimPrefix(id, "L_")
		var owner, name string
		_ = s.st.DB.QueryRow(`SELECT owner,name FROM labels WHERE label_name=? LIMIT 1`, lname).Scan(&owner, &name)
		if owner == "" {
			writeGraphQL(w, nil, gqlError{Message: "label not found"})
			return
		}
		if s.isExternal(owner, name) {
			writeGraphQL(w, nil, gqlError{Message: "external repository is read-only"})
			return
		}
		l, err := s.st.UpdateLabel(owner, name, lname, getS("name"), getS("color"), getS("description"), sub.Login)
		if err != nil {
			writeGraphQL(w, nil, gqlError{Message: err.Error()})
			return
		}
		writeGraphQL(w, map[string]any{"updateLabel": map[string]any{"label": map[string]any{"id": "L_" + l.Name, "name": l.Name, "color": l.Color, "description": l.Description}}})
	case strings.Contains(q, "deleteLabel("):
		id := getS("id")
		lname := strings.TrimPrefix(id, "L_")
		var owner, name string
		_ = s.st.DB.QueryRow(`SELECT owner,name FROM labels WHERE label_name=? LIMIT 1`, lname).Scan(&owner, &name)
		if owner == "" {
			writeGraphQL(w, nil, gqlError{Message: "label not found"})
			return
		}
		if s.isExternal(owner, name) {
			writeGraphQL(w, nil, gqlError{Message: "external repository is read-only"})
			return
		}
		_ = s.st.DeleteLabel(owner, name, lname, sub.Login)
		writeGraphQL(w, map[string]any{"deleteLabel": map[string]any{"clientMutationId": nil}})
	}
}

// gqlLabelableMutation handles gh issue edit --add-label/--remove-label (and
// the PR equivalents): addLabelsToLabelable / removeLabelsFromLabelable /
// clearLabelsFromLabelable.
func (s *Server) gqlLabelableMutation(w http.ResponseWriter, sub *Subaccount, q string, vars map[string]any) {
	in, _ := vars["input"].(map[string]any)
	id, _ := in["labelableId"].(string)
	var owner, name string
	var number int
	switch {
	case strings.HasPrefix(id, "I_"):
		o, n, num, ok := parseObjID(strings.TrimPrefix(id, "I_"))
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "issue not found"})
			return
		}
		owner, name, number = o, n, num
	case strings.HasPrefix(id, "PR_"):
		o, n, num, ok := parseObjID(strings.TrimPrefix(id, "PR_"))
		if !ok {
			writeGraphQL(w, nil, gqlError{Message: "pull request not found"})
			return
		}
		owner, name, number = o, n, num
	default:
		writeGraphQL(w, nil, gqlError{Message: "unsupported labelable id " + id})
		return
	}
	if s.isExternal(owner, name) {
		writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + name + " is read-only"})
		return
	}
	eff := s.repoSub(sub, owner, name)
	if roleLevel(eff.Role) < 20 {
		writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
		return
	}
	cur := s.st.IssueLabels(owner, name, number)
	setLabels := func(names []string) {
		s.st.SetIssueLabels(owner, name, number, names)
	}
	ids, _ := in["labelIds"].([]any)
	switch {
	case strings.Contains(q, "clearLabelsFromLabelable("):
		setLabels(nil)
		writeGraphQL(w, map[string]any{"clearLabelsFromLabelable": map[string]any{"clientMutationId": nil}})
	case strings.Contains(q, "removeLabelsFromLabelable("):
		rm := map[string]bool{}
		for _, x := range ids {
			if v, ok := x.(string); ok {
				rm[strings.TrimPrefix(v, "L_")] = true
			}
		}
		var out []string
		for _, l := range cur {
			if !rm[l] {
				out = append(out, l)
			}
		}
		setLabels(out)
		writeGraphQL(w, map[string]any{"removeLabelsFromLabelable": map[string]any{"clientMutationId": nil}})
	default: // addLabelsToLabelable
		seen := map[string]bool{}
		for _, l := range cur {
			seen[l] = true
		}
		for _, x := range ids {
			if v, ok := x.(string); ok {
				l := strings.TrimPrefix(v, "L_")
				if !seen[l] {
					if _, err := s.st.GetLabel(owner, name, l); err == nil {
						cur = append(cur, l)
						seen[l] = true
					}
				}
			}
		}
		setLabels(cur)
		writeGraphQL(w, map[string]any{"addLabelsToLabelable": map[string]any{"clientMutationId": nil}})
	}
}

// gqlIssueStatus serves gh issue status: assigned / mentioned / authored open
// issue sets for the viewer. The proxy has no assignees/mentions, so assigned
// and mentioned are always empty and authored = issues authored by the viewer
// (or all open issues when the viewer has none? no: strictly authored by viewer).
func (s *Server) gqlIssueStatus(w http.ResponseWriter, eff *Subaccount, repo Repo, q string, vars map[string]any) {
	viewer, _ := vars["viewer"].(string)
	if viewer == "" {
		viewer = eff.Login
	}
	list := func(where, who string) map[string]any {
		// The proxy has no assignees/mentions support: assigned and mentioned
		// sets are always empty; authored shows open issues created by viewer.
		if who == "" {
			return map[string]any{"totalCount": 0, "nodes": []map[string]any{}}
		}
		rows, _ := s.st.DB.Query(`SELECT number,title,body,state,author FROM issues WHERE owner=? AND name=? AND state='open' AND author=? ORDER BY updated_at DESC`, repo.Owner, repo.Name, who)
		type issueRow struct {
			n                       int
			title, body, st, author string
		}
		var listRows []issueRow
		if rows != nil {
			for rows.Next() {
				var r issueRow
				if rows.Scan(&r.n, &r.title, &r.body, &r.st, &r.author) == nil {
					listRows = append(listRows, r)
				}
			}
			rows.Close()
		}
		nodes := []map[string]any{}
		for _, r := range listRows {
			obj := s.gqlIssueObj(repo.Owner, repo.Name, r.n, r.title, r.body, r.st, r.author)
			obj["labels"] = s.gqlIssueLabels(repo.Owner, repo.Name, r.n)
			obj["url"] = ""
			obj["updatedAt"] = "2026-01-01T00:00:00Z"
			nodes = append(nodes, obj)
		}
		return map[string]any{"totalCount": len(nodes), "nodes": nodes}
	}
	writeGraphQL(w, map[string]any{"repository": map[string]any{
		"name": repo.Name, "nameWithOwner": repo.Owner + "/" + repo.Name, "owner": map[string]any{"login": repo.Owner},
		"hasIssuesEnabled": true,
		"assigned":         list("assignee", ""),
		"mentioned":        list("mentioned", ""),
		"authored":         list("createdBy", viewer),
	}})
}

// gqlCreateLinkedBranch serves gh issue develop: create a branch from the given
// oid (usually default branch head) for the issue, recording the caller as
// branch owner. The branch is local and pushed on demand by the client.
func (s *Server) gqlCreateLinkedBranch(w http.ResponseWriter, sub *Subaccount, vars map[string]any) {
	in, _ := vars["input"].(map[string]any)
	issueID, _ := in["issueId"].(string)
	repoID, _ := in["repositoryId"].(string)
	name, _ := in["name"].(string)
	oid, _ := in["oid"].(string)
	owner, rname := parseGqlRepoID(repoID)
	if owner == "" || rname == "" {
		// fallback: derive repo from issue id
		if strings.HasPrefix(issueID, "I_") {
			owner, rname, _, _ = parseObjID(strings.TrimPrefix(issueID, "I_"))
		}
	}
	if owner == "" || rname == "" {
		writeGraphQL(w, nil, gqlError{Message: "repository not found"})
		return
	}
	if s.isExternal(owner, rname) {
		writeGraphQL(w, nil, gqlError{Message: "external repository " + owner + "/" + rname + " is read-only"})
		return
	}
	eff := s.repoSub(sub, owner, rname)
	if roleLevel(eff.Role) < 20 {
		writeGraphQL(w, nil, gqlError{Message: "developer role required (and repo must be whitelisted)"})
		return
	}
	if name == "" {
		name = "issue-branch"
	}
	if name == "main" || name == "master" {
		writeGraphQL(w, nil, gqlError{Message: "branch name is reserved"})
		return
	}
	// In GitHub the `name` may omit the owner prefix; repo branches are
	// plain names here.
	if strings.HasPrefix(name, owner+"/") || strings.Contains(name, ":") {
		// GitHub supports "<owner>/<branch>" link names; take the branch part.
		if i := strings.LastIndex(name, ":"); i >= 0 {
			name = name[i+1:]
		}
		name = strings.TrimPrefix(name, owner+"/")
	}
	if err := s.st.CreateBranch(owner, rname, name, oid); err != nil {
		writeGraphQL(w, nil, gqlError{Message: err.Error()})
		return
	}
	s.st.SetBranchOwner(owner, rname, name, eff.Login)
	s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+rname, "branch_created", map[string]any{"branch": name, "actor": eff.Login, "issue_id": issueID})
	writeGraphQL(w, map[string]any{"createLinkedBranch": map[string]any{"linkedBranch": map[string]any{
		"id": "LB_" + name, "ref": map[string]any{"name": name, "prefix": "refs/heads/", "target": map[string]any{"oid": RefSHA(s.st.RepoDir(owner, rname), "refs/heads/"+name)}},
	}}})
}

// gqlSearch implements gh issue/pr list --label/--search (IssueSearch /
// PullRequestSearch): query string is GitHub search syntax with repo: and
// type: and label:/state:/is: terms. Only label and state filtering are honored.
func (s *Server) gqlSearch(w http.ResponseWriter, sub *Subaccount, vars map[string]any) {
	query, _ := vars["query"].(string)
	var owner, name string
	if v, ok := vars["owner"].(string); ok {
		owner = v
	}
	if v, ok := vars["repo"].(string); ok {
		name = v
	}
	typ, _ := vars["type"].(string)
	isPR := strings.EqualFold(typ, "PR") || strings.Contains(strings.ToLower(query), "type:pr")
	if owner == "" || name == "" {
		// parse repo:owner/name from query
		for _, f := range strings.Fields(query) {
			if strings.HasPrefix(f, "repo:") {
				p := strings.SplitN(strings.TrimPrefix(f, "repo:"), "/", 2)
				if len(p) == 2 {
					owner, name = p[0], p[1]
				}
			}
		}
	}
	if _, err := s.st.Repo2(owner, name); err != nil {
		writeGraphQL(w, map[string]any{"search": map[string]any{"issueCount": 0, "nodes": []any{}, "pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}})
		return
	}
	eff := s.repoSub(sub, owner, name)
	// parse search terms
	var labels []string
	state := ""
	for _, f := range strings.Fields(query) {
		switch {
		case strings.HasPrefix(f, "label:"):
			labels = append(labels, strings.TrimPrefix(f, "label:"))
		case strings.HasPrefix(f, "state:"):
			state = strings.ToLower(strings.TrimPrefix(f, "state:"))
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
		for _, want := range labels {
			if !have[want] {
				return false
			}
		}
		return true
	}
	var nodes []map[string]any
	if isPR {
		prs, _ := s.st.PRs(owner, name)
		for _, p := range prs {
			if state != "" && p.State != state && !(state == "closed" && p.State == "merged") {
				continue
			}
			if lv := roleLevel(eff.Role); lv >= 20 && lv < 30 && p.Author != eff.Login && s.st.BranchOwner(owner, name, p.Head) != eff.Login {
				continue
			}
			pobj := s.gqlPRObj(owner, name, p)
			pobj["url"] = ""
			nodes = append(nodes, pobj)
		}
	} else {
		type ir struct {
			n                       int
			title, body, st, author string
		}
		rows, _ := s.st.DB.Query(`SELECT number,title,body,state,author FROM issues WHERE owner=? AND name=? ORDER BY number`, owner, name)
		var list []ir
		if rows != nil {
			for rows.Next() {
				var r ir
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
			labs := s.st.IssueLabels(owner, name, r.n)
			if !hasLabels(labs) {
				continue
			}
			obj := s.gqlIssueObj(owner, name, r.n, r.title, r.body, r.st, r.author)
			obj["labels"] = s.gqlIssueLabels(owner, name, r.n)
			nodes = append(nodes, obj)
		}
	}
	if nodes == nil {
		nodes = []map[string]any{}
	}
	writeGraphQL(w, map[string]any{"search": map[string]any{
		"issueCount": len(nodes), "nodes": nodes,
		"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
	}, "repository": map[string]any{"name": name, "nameWithOwner": owner + "/" + name,
		"owner": map[string]any{"login": owner}, "hasIssuesEnabled": true}})
}
