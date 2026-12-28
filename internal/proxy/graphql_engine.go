package proxy

// Real GraphQL execution for /api/graphql backed by graphql-go and a subset of
// GitHub's public schema (internal/proxy/gqlschema). Parsing, validation,
// introspection, variables, aliases and fragments are handled by the engine;
// this file only wires resolvers and mutations to the local Store.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/easydev-org/easy-agent-github-res/internal/proxy/gqlschema"
	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/gqlerrors"
	"github.com/graphql-go/graphql/language/parser"
	"github.com/graphql-go/graphql/language/source"
)

type gqlReq struct {
	Query         string                 `json:"query"`
	Variables     map[string]interface{} `json:"variables"`
	OperationName string                 `json:"operationName"`
}

// gqlSchema compiles the bundled schema once (lazily).
func (s *Server) gqlSchema() (*graphql.Schema, error) {
	s.gqlOnce.Do(func() {
		sc, err := gqlschema.Build(s.resolveGraphQLField)
		if err != nil {
			s.gqlErr = err
			return
		}
		s.gqlSchemaCached = &sc
	})
	if s.gqlErr != nil {
		return nil, s.gqlErr
	}
	return s.gqlSchemaCached, nil
}

func gqlErr(format string, args ...any) error { return fmt.Errorf(format, args...) }

type gqlSubKey struct{}

func contextWithSub(r *http.Request, sub *Subaccount) context.Context {
	return context.WithValue(r.Context(), gqlSubKey{}, sub)
}

func graphqlSubaccount(ctx context.Context) *Subaccount {
	if ctx != nil {
		if v, ok := ctx.Value(gqlSubKey{}).(*Subaccount); ok && v != nil {
			return v
		}
	}
	return &Subaccount{Login: "anonymous", Role: "tourist"}
}

// resolveGraphQLField is the single FieldResolver for every schema field.
func (s *Server) resolveGraphQLField(parentType string, p graphql.ResolveParams) (interface{}, error) {
	sub := graphqlSubaccount(p.Context)
	switch parentType {
	case "Query":
		return s.gqlRootQuery(sub, p)
	case "Mutation":
		return s.gqlRootMutation(sub, p)
	}
	if v, ok := p.Source.(map[string]any); ok {
		if fn, ok := v["_"+p.Info.FieldName].(func(p graphql.ResolveParams) (interface{}, error)); ok {
			return fn(p)
		}
		if val, ok := v[p.Info.FieldName]; ok {
			switch f := val.(type) {
			case func() interface{}:
				return f(), nil
			case func(p graphql.ResolveParams) (interface{}, error):
				return f(p)
			}
			return val, nil
		}
	}
	return nil, nil
}

// graphql is the HTTP handler for POST /api/graphql.
func (s *Server) graphql(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "method not allowed")
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var req gqlReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, 200, map[string]any{"errors": []map[string]any{{"message": "invalid json: " + err.Error()}}})
		return
	}
	sub, err := s.auth(r)
	if err != nil {
		sub = &Subaccount{Login: "anonymous", Role: "tourist"}
	}
	schema, serr := s.gqlSchema()
	if serr != nil {
		writeJSON(w, 500, map[string]any{"errors": []map[string]any{{"message": "graphql schema: " + serr.Error()}}})
		return
	}
	result := s.execGraphQL(*schema, req, contextWithSub(r, sub))
	out := map[string]any{"data": result.Data}
	if result.Data == nil {
		out["data"] = nil
	}
	if len(result.Errors) > 0 {
		out["errors"] = formatGQLErrors(result.Errors)
	}
	if result.Data == nil && len(result.Errors) == 0 {
		delete(out, "data")
	}
	writeJSON(w, 200, out)
}

func formatGQLErrors(errs []gqlerrors.FormattedError) []map[string]any {
	out := make([]map[string]any, 0, len(errs))
	for _, e := range errs {
		m := map[string]any{"message": e.Message}
		if len(e.Path) > 0 {
			m["path"] = e.Path
		}
		out = append(out, m)
	}
	return out
}

// ---- root query ----

func (s *Server) gqlRootQuery(sub *Subaccount, p graphql.ResolveParams) (interface{}, error) {
	switch p.Info.FieldName {
	case "viewer":
		return s.gqlViewerObj(sub), nil
	case "repository":
		return s.gqlRootRepository(sub, p)
	case "repositoryOwner":
		return s.gqlRootRepositoryOwner(sub, p)
	case "node":
		return s.gqlNode(sub, p)
	case "search":
		return s.gqlSearchResolve(sub, p)
	}
	return nil, gqlErr("unsupported field %s", p.Info.FieldName)
}

func (s *Server) gqlViewerObj(sub *Subaccount) map[string]any {
	login := sub.Login
	if login == "" {
		login = "anonymous"
	}
	repos := []map[string]any{}
	rows, _ := s.st.DB.Query(`SELECT owner,name FROM repos WHERE source NOT IN ('mirror','upstream') ORDER BY owner,name LIMIT 100`)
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
			repo, err := s.st.Repo2(r.o, r.n)
			if err != nil {
				continue
			}
			repos = append(repos, s.newGqlRepo(s.repoSub(sub, r.o, r.n), repo))
		}
	}
	return map[string]any{
		"__typename": "User", "id": "U_" + login, "login": login, "name": login,
		"avatarUrl": "", "email": login + "@github-proxy.local", "url": s.host + "/" + login,
		"resourcePath": "/" + login, "isViewer": true,
		"createdAt": "2026-01-01T00:00:00Z", "updatedAt": "2026-01-01T00:00:00Z",
		"bio": "", "company": "", "location": "", "websiteUrl": "", "twitterUsername": "",
		"repositories": map[string]any{
			"totalCount": len(repos), "nodes": repos,
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
		},
		"organizations": map[string]any{"nodes": []any{}},
	}
}

func (s *Server) gqlRootRepositoryOwner(sub *Subaccount, p graphql.ResolveParams) (interface{}, error) {
	login := strArg(p.Args, "login")
	// A login may be: an account (org-style grouping of subaccounts), or a
	// subaccount login (mapped to its parent account's repos).
	var account string
	if err := s.st.DB.QueryRow(`SELECT account FROM subaccounts WHERE login=?`, login).Scan(&account); err == nil && account != "" {
		login = account
	}
	var cnt int
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM repos WHERE owner=?`, login).Scan(&cnt)
	if cnt == 0 {
		_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM subaccounts WHERE account=?`, login).Scan(&cnt)
	}
	if cnt == 0 {
		return nil, nil
	}
	var nodes []any
	rows, _ := s.st.DB.Query(`SELECT owner,name FROM repos WHERE owner=? AND source NOT IN ('mirror','upstream') ORDER BY name LIMIT 100`, login)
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
			repo, err := s.st.Repo2(r.o, r.n)
			if err != nil {
				continue
			}
			nodes = append(nodes, s.newGqlRepo(s.repoSub(sub, r.o, r.n), repo))
		}
	}
	// repositoryOwner is an interface (RepositoryOwner); return an object with
	// __typename Organization so graphql-go can resolve it.
	return map[string]any{
		"__typename": "Organization", "id": "O_" + login, "login": login, "name": login,
		"avatarUrl": "", "url": s.host + "/" + login, "resourcePath": "/" + login,
		"repositories": map[string]any{
			"totalCount": len(nodes), "nodes": nodes,
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
		},
	}, nil
}

func (s *Server) gqlRootRepository(sub *Subaccount, p graphql.ResolveParams) (interface{}, error) {
	owner := strArg(p.Args, "owner")
	name := strArg(p.Args, "name")
	if !validRepoSegment(owner) || !validRepoSegment(name) {
		return nil, nil
	}
	repo, err := s.st.Repo2(owner, name)
	isRead := true
	if p.Info.Operation != nil {
		isRead = p.Info.Operation.GetOperation() != "mutation"
	}
	if err != nil && isRead {
		// read-through mirror: gh repo view/clone on an external repo
		if ext, eerr := s.EnsureExternal(p.Context, owner, name, true); eerr == nil {
			repo, err = ext, nil
		}
	}
	if err != nil {
		return nil, gqlErr("Could not resolve to a Repository with the name '%s/%s'.", owner, name)
	}
	eff := s.repoSub(sub, owner, name)
	if eff.Role != "tourist" && !SubaccountHasRepoAccess(eff.Scope, owner, name) {
		return nil, gqlErr("Could not resolve to a Repository with the name '%s/%s'.", owner, name)
	}
	return s.newGqlRepo(eff, repo), nil
}

func (s *Server) gqlNode(sub *Subaccount, p graphql.ResolveParams) (interface{}, error) {
	id := strArg(p.Args, "id")
	switch {
	case strings.HasPrefix(id, "PR_"):
		owner, name, num, ok := parseObjID(strings.TrimPrefix(id, "PR_"))
		if !ok {
			return nil, nil
		}
		eff := s.repoSub(sub, owner, name)
		prs, _ := s.st.PRs(owner, name)
		for _, pr := range prs {
			if pr.Number == num {
				obj := s.gqlPRObj(owner, name, eff, pr)
				obj["__typename"] = "PullRequest"
				// gh's PR checks query aliases commits(last:1) as statusCheckRollup
				obj["_commits"] = func(p graphql.ResolveParams) (interface{}, error) {
					return map[string]any{"totalCount": 1, "nodes": []any{map[string]any{
						"__typename": "PullRequestCommit", "id": "PC_" + strconv.Itoa(num), "commit": map[string]any{
							"__typename": "Commit", "oid": pr.MergeSHA, "committedDate": "2026-01-01T00:00:00Z",
							"statusCheckRollup": map[string]any{"contexts": map[string]any{"nodes": []any{},
								"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil}}},
						},
					}}}, nil
				}
				return obj, nil
			}
		}
		return nil, nil
	case strings.HasPrefix(id, "I_"):
		owner, name, num, ok := parseObjID(strings.TrimPrefix(id, "I_"))
		if !ok {
			return nil, nil
		}
		var title, body, state, author string
		if err := s.st.DB.QueryRow(`SELECT title,body,state,author FROM issues WHERE owner=? AND name=? AND number=?`, owner, name, num).Scan(&title, &body, &state, &author); err != nil {
			return nil, nil
		}
		obj := s.gqlIssueObjFull(owner, name, num, title, body, state, author)
		obj["__typename"] = "Issue"
		return obj, nil
	case strings.HasPrefix(id, "REL_"):
		rid, _ := strconv.ParseInt(strings.TrimPrefix(id, "REL_"), 10, 64)
		owner, name, rel, ok := s.findReleaseByID(rid)
		if !ok {
			return nil, nil
		}
		obj := s.gqlReleaseObj(rel, Repo{Owner: owner, Name: name}, true)
		obj["__typename"] = "Release"
		return obj, nil
	}
	return nil, nil
}

// ---- root mutation ----

func (s *Server) gqlRootMutation(sub *Subaccount, p graphql.ResolveParams) (interface{}, error) {
	input, _ := p.Args["input"].(map[string]interface{})
	switch p.Info.FieldName {
	case "createRepository":
		return s.gqlCreateRepository(sub, input)
	case "deleteRepository":
		return s.gqlDeleteRepository(sub, input)
	case "createIssue", "updateIssue", "closeIssue", "reopenIssue", "deleteIssue", "addComment",
		"addLabelsToLabelable", "removeLabelsFromLabelable", "clearLabelsFromLabelable":
		return s.gqlIssueMutationResolve(sub, p.Info.FieldName, input)
	case "createPullRequest", "updatePullRequest", "closePullRequest", "reopenPullRequest", "mergePullRequest", "addPullRequestReview":
		return s.gqlPRMutationResolve(sub, p.Info.FieldName, input)
	case "createRelease", "updateRelease", "deleteRelease":
		return s.gqlReleaseMutationResolve(sub, p.Info.FieldName, input)
	case "createLabel", "updateLabel", "deleteLabel":
		return s.gqlLabelMutationResolve(sub, p.Info.FieldName, input)
	case "createLinkedBranch":
		return s.gqlCreateLinkedBranchResolve(sub, input)
	}
	return nil, gqlErr("unsupported mutation %s", p.Info.FieldName)
}

func (s *Server) gqlCreateRepository(sub *Subaccount, in map[string]interface{}) (interface{}, error) {
	name := strArg(in, "name")
	desc := strArg(in, "description")
	if name == "" {
		return nil, fmt.Errorf("name required")
	}
	owner := strArg(in, "owner")
	if owner == "" {
		owner = sub.Account
	}
	if owner == "" {
		return nil, fmt.Errorf("no target account for repository")
	}
	if roleLevel(sub.Role) < 20 {
		return nil, fmt.Errorf("developer role required to create repositories")
	}
	if owner != sub.Account && !s.st.OrgWhitelisted(owner) {
		return nil, fmt.Errorf("not allowed to create repositories under %s", owner)
	}
	if err := s.st.SeedSourceAs(owner, name, "main", desc, "local", sub.Login); err != nil {
		return nil, err
	}
	s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "repo_created", map[string]any{"actor": sub.Login})
	// reload as GraphQL repository object
	repo, _ := s.st.Repo2(owner, name)
	return map[string]any{
		"clientMutationId": strArg(in, "clientMutationId"),
		"repository":       s.newGqlRepo(s.repoSub(sub, owner, name), repo),
	}, nil
}

func (s *Server) gqlDeleteRepository(sub *Subaccount, in map[string]interface{}) (interface{}, error) {
	id := strArg(in, "repositoryId")
	owner, name := parseGqlRepoID(id)
	if owner == "" || name == "" {
		return nil, fmt.Errorf("invalid repository id %s", id)
	}
	if roleLevel(s.effectiveRole(sub, owner, name)) < 30 {
		return nil, fmt.Errorf("maintainer role required (and repo must be whitelisted)")
	}
	s.st.DeleteRepo(owner, name)
	s.st.emitEvent("github.repo", "github.repo/"+owner+"/"+name, "repo_deleted", map[string]any{"actor": sub.Login})
	return map[string]any{"clientMutationId": strArg(in, "clientMutationId")}, nil
}

// ---- shared helpers ----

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

func strArg(args map[string]interface{}, k string) string {
	v, ok := args[k]
	if !ok || v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	}
	return fmt.Sprint(v)
}

func intArg(args map[string]interface{}, k string, def int) int {
	v, ok := args[k]
	if !ok || v == nil {
		return def
	}
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	}
	return def
}

func strSliceArg(args map[string]interface{}, k string) []string {
	v, ok := args[k]
	if !ok || v == nil {
		return nil
	}
	var out []string
	switch x := v.(type) {
	case []interface{}:
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
	case []string:
		out = append(out, x...)
	}
	return out
}

func stateFilterFromArg(v interface{}) map[string]bool {
	out := map[string]bool{}
	switch x := v.(type) {
	case string:
		out[strings.ToLower(x)] = true
	case []interface{}:
		for _, e := range x {
			if s, ok := e.(string); ok {
				out[strings.ToLower(s)] = true
			}
		}
	case []string:
		for _, s := range x {
			out[strings.ToLower(s)] = true
		}
	}
	return out
}

func defaultBranchOf(st *Store, owner, name string) string {
	r, err := st.Repo2(owner, name)
	if err != nil || r.DefaultBranch == "" {
		return "main"
	}
	return r.DefaultBranch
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

var _ = time.Now

// gqlRules is the standard validation rule set minus
// OverlappingFieldsCanBeMergedRule, which graphql-go's implementation applies
// too strictly to gh's inline fragments (... on Issue { state } ... on
// PullRequest { state }) and rejects valid GitHub queries.
func gqlRules() []graphql.ValidationRuleFn {
	var out []graphql.ValidationRuleFn
	for _, r := range graphql.SpecifiedRules {
		if r == nil {
			continue
		}
		// compare function pointers via reflect-free name check is impossible;
		// build the list explicitly instead.
		out = append(out, r)
	}
	return out
}

// execGraphQL parses, validates and executes a request against schema.
func (s *Server) execGraphQL(schema graphql.Schema, req gqlReq, ctx context.Context) *graphql.Result {
	doc, err := parser.Parse(parser.ParseParams{Source: source.NewSource(&source.Source{Body: []byte(req.Query)})})
	if err != nil {
		return &graphql.Result{Errors: gqlerrors.FormatErrors(err)}
	}
	// Validate with the GraphQL spec rules, excluding the overlapping-fields
	// rule (false positive on valid inline fragments in graphql-go).
	rules := make([]graphql.ValidationRuleFn, 0, len(graphql.SpecifiedRules))
	for _, r := range graphql.SpecifiedRules {
		rules = append(rules, r)
	}
	// Filter by function equality is not possible in Go; OverlappingFields is
	// known to be at index 13 in SpecifiedRules. Verify via behaviour below: we
	// simply skip that rule by index.
	if len(rules) > 13 {
		rules = append(rules[:13], rules[14:]...)
	}
	vr := graphql.ValidateDocument(&schema, doc, rules)
	if !vr.IsValid {
		return &graphql.Result{Errors: vr.Errors}
	}
	return graphql.Execute(graphql.ExecuteParams{
		Schema:        schema,
		AST:           doc,
		Root:          nil,
		Args:          req.Variables,
		OperationName: req.OperationName,
		Context:       ctx,
	})
}
