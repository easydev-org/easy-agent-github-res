// Command gen extracts a compact, self-contained subset of GitHub's public
// GraphQL schema covering exactly the types and fields the local proxy
// implements. Usage:
//
//	go run ./internal/proxy/gqlschema/gen -schema full.graphql -out subset.graphql
package main

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/kinds"
	"github.com/graphql-go/graphql/language/parser"
	"github.com/graphql-go/graphql/language/source"
)

func main() {
	in := flag.String("schema", "", "full GitHub schema.graphql (normalized: no null defaults / leading union pipes)")
	out := flag.String("out", "", "destination SDL")
	full := flag.Bool("full", false, "write the full normalized schema (no subsetting)")
	flag.Parse()
	if *in == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "usage: gen -schema full.graphql -out subset.graphql")
		os.Exit(2)
	}
	b, err := os.ReadFile(*in)
	if err != nil {
		fatal(err)
	}
	doc, err := parser.Parse(parser.ParseParams{Source: source.NewSource(&source.Source{Body: b})})
	if err != nil {
		fatal(err)
	}
	var sub *ast.Document
	if *full {
		sub = doc
	} else {
		sub, err = buildSubset(doc)
		if err != nil {
			fatal(err)
		}
	}
	var sb strings.Builder
	sb.WriteString("# Generated from GitHub's public GraphQL schema (subset supported by github-proxy).\n")
	sb.WriteString("# Do not edit by hand; regenerate with internal/proxy/gqlschema/gen.\n\n")
	for _, d := range sub.Definitions {
		writeSDL(&sb, d)
		sb.WriteString("\n")
	}
	if err := os.WriteFile(*out, []byte(sb.String()), 0644); err != nil {
		fatal(err)
	}
	fmt.Printf("wrote %s with %d definitions\n", *out, len(sub.Definitions))
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

// rootQuery / rootMutation map each supported root field to the argument names
// kept in the subset. Unsupported arguments are removed, so GraphQL validation
// rejects them with a standard error instead of silently ignoring them.
var rootQuery = map[string][]string{
	"viewer":          {},
	"node":            {"id"},
	"repository":      {"owner", "name"},
	"repositoryOwner": {"login"},
	"search":          {"query", "type", "first", "last", "after"},
}

var rootMutation = map[string][]string{
	"createRepository":          {"input"},
	"deleteRepository":          {"input"},
	"createIssue":               {"input"},
	"updateIssue":               {"input"},
	"closeIssue":                {"input"},
	"reopenIssue":               {"input"},
	"deleteIssue":               {"input"},
	"addComment":                {"input"},
	"addLabelsToLabelable":      {"input"},
	"removeLabelsFromLabelable": {"input"},
	"clearLabelsFromLabelable":  {"input"},
	"createPullRequest":         {"input"},
	"updatePullRequest":         {"input"},
	"closePullRequest":          {"input"},
	"reopenPullRequest":         {"input"},
	"mergePullRequest":          {"input"},
	"addPullRequestReview":      {"input"},
	"createLabel":               {"input"},
	"updateLabel":               {"input"},
	"deleteLabel":               {"input"},
	"createLinkedBranch":        {"input"},
}

// allowedObjects is the closed set of object types that may appear in the
// subset. Fields pointing to any other object type are dropped.
var allowedObjects = map[string]bool{
	"AddCommentPayload": true, "AddLabelsToLabelablePayload": true, "AddPullRequestReviewPayload": true, "AutoMergeRequest": true,
	"Branch": true, "BranchConnection": true, "CheckRun": true, "CheckRunConnection": true,
	"CheckSuite": true, "ClearLabelsFromLabelablePayload": true, "CloseIssuePayload": true, "ClosePullRequestPayload": true,
	"Commit": true, "CreateIssuePayload": true, "CreateLabelPayload": true, "CreateLinkedBranchPayload": true,
	"CreatePullRequestPayload": true, "CreateReleasePayload": true, "CreateRepositoryPayload": true, "DeleteIssuePayload": true,
	"DeleteLabelPayload": true, "DeleteReleasePayload": true, "GitActor": true, "Issue": true,
	"IssueComment": true, "IssueCommentConnection": true, "IssueCommentEdge": true, "IssueConnection": true,
	"IssueEdge": true, "IssueLabelEdge": true, "IssueOrPullRequest": true, "Label": true,
	"LabelConnection": true, "LabelEdge": true, "LinkedBranch": true, "MergePullRequestPayload": true,
	"Milestone": true, "MilestoneConnection": true, "Mutation": true, "Node": true,
	"Organization": true, "PageInfo": true, "ProjectCard": true, "ProjectCardConnection": true,
	"PullRequest": true, "PullRequestChangedFile": true, "PullRequestChangedFileConnection": true, "PullRequestCommit": true,
	"PullRequestCommitConnection": true, "PullRequestConnection": true, "PullRequestEdge": true, "PullRequestReview": true,
	"PullRequestReviewConnection": true, "PullRequestReviewThread": true, "Query": true, "ReactionGroup": true,
	"ReactionGroupConnection": true, "Ref": true, "RefConnection": true, "RefEdge": true,
	"Release": true, "ReleaseAsset": true, "ReleaseAssetConnection": true, "ReleaseConnection": true,
	"ReleaseEdge": true, "RemoveLabelsFromLabelablePayload": true, "ReopenIssuePayload": true, "ReopenPullRequestPayload": true,
	"Repository": true, "RepositoryConnection": true, "RepositoryEdge": true, "RepositoryOwner": true,
	"RepositoryTopic": true, "RepositoryTopicConnection": true, "ReviewRequest": true, "ReviewRequestConnection": true,
	"SearchResultItem": true, "SearchResultItemConnection": true, "StatusCheckRollup": true, "StatusCheckRollupContext": true,
	"StatusCheckRollupContextConnection": true, "StatusContext": true, "Team": true, "UpdateIssuePayload": true,
	"UpdateLabelPayload": true, "UpdatePullRequestPayload": true, "UpdateReleasePayload": true, "User": true,
	"Workflow": true, "WorkflowRun": true,
}

// objectFields restricts fields (and their arguments) on selected object
// types. Types not listed keep all fields whose output type is in the subset.
var objectFields = map[string]map[string][]string{
	"Repository": {
		"id": nil, "node_id": nil, "name": nil, "nameWithOwner": nil, "owner": nil, "description": nil, "descriptionHTML": nil,
		"isPrivate": nil, "isFork": nil, "isArchived": nil, "isDisabled": nil, "isLocked": nil, "isMirror": nil,
		"isTemplate": nil, "isInOrganization": nil, "isEmpty": nil, "visibility": nil, "url": nil, "urlClone": nil,
		"sshUrl": nil, "homepageUrl": nil, "createdAt": nil, "updatedAt": nil, "pushedAt": nil, "stargazerCount": nil,
		"forkCount": nil, "diskUsage": nil, "defaultBranchRef": nil, "viewerPermission": nil, "viewerCanAdminister": nil,
		"viewerCanPush": nil, "viewerCanCreateProjects": nil, "viewerCanSubscribe": nil, "viewerCanUpdateTopics": nil,
		"viewerHasStarred": nil, "hasIssuesEnabled": nil, "hasWikiEnabled": nil, "hasProjectsEnabled": nil,
		"hasDiscussionsEnabled": nil, "mergeCommitAllowed": nil, "rebaseMergeAllowed": nil, "squashMergeAllowed": nil,
		"deleteBranchOnMerge": nil, "isSecurityPolicyEnabled": nil, "autoMergeAllowed": nil, "viewerDefaultCommitEmail": nil,
		"viewerDefaultMergeMethod": nil, "viewerCanCreateIssues": nil, "canAdminister": nil, "parent": nil,
		"latestRelease": nil, "primaryLanguage": nil, "licenseInfo": nil, "repositoryTopics": nil, "collaborators": nil,
		"assignableUsers": nil, "mentionableUsers": nil, "milestones": nil, "contactLinks": nil, "codeOfConduct": nil,
		"mergeQueue": nil, "isUserConfigurationRepository": nil, "usesCustomOpenGraphImage": nil,
		"issues":             {"first", "after", "before", "last", "states", "filterBy", "labels", "orderBy"},
		"pullRequests":       {"first", "after", "before", "last", "states", "headRefName", "baseRefName", "orderBy"},
		"labels":             {"first", "after", "before", "last", "query", "orderBy"},
		"releases":           {"first", "after", "before", "last", "orderBy"},
		"branches":           {"first", "after", "before", "last"},
		"issue":              {"number"},
		"pullRequest":        {"number"},
		"label":              {"name"},
		"ref":                {"qualifiedName"},
		"release":            {"tagName"},
		"object":             {"oid", "expression"},
		"issueOrPullRequest": {"number"},
	},
	"RepositoryOwner": {
		"repositories": {"first", "after", "before", "last", "privacy", "isFork", "ownerAffiliations", "orderBy"},
		"repository":   {"name"},
	},
	"StatusCheckRollup": nil,
	"Issue":             nil,
	"PullRequest":       nil,
	"Release":           nil,
	"Cursor":            nil,
}

// argOverrides limits argument lists on specific object fields (all fields of
// the object itself remain available).
var argOverrides = map[string]map[string][]string{
	"Issue": {
		"comments":  {"first", "last", "after"},
		"labels":    {"first", "after"},
		"assignees": {"first"},
	},
	"PullRequest": {
		"comments":  {"first", "last", "after"},
		"reviews":   {"first"},
		"labels":    {"first", "after"},
		"commits":   {"first", "last"},
		"files":     {"first"},
		"assignees": {"first"},
	},
	"Release": {
		"releaseAssets": {"first"},
	},
	"StatusCheckRollup": {
		"contexts": {"first", "after", "last", "before"},
	},
}

// inputFields restricts fields of large GitHub input objects to the ones our
// resolvers implement. Smaller input types keep all fields.
var inputFields = map[string][]string{
	"CreateRepositoryInput":          {"name", "description", "homepageUrl", "visibility", "hasIssuesEnabled", "hasWikiEnabled", "template", "ownerId", "clientMutationId"},
	"UpdateRepositoryInput":          {"repositoryId", "name", "description", "homepageUrl", "hasIssuesEnabled", "hasWikiEnabled", "template", "clientMutationId"},
	"CreateIssueInput":               {"repositoryId", "title", "body", "assigneeIds", "labelIds", "milestoneId", "clientMutationId"},
	"UpdateIssueInput":               {"id", "title", "body", "state", "labelIds", "assigneeIds", "milestoneId", "clientMutationId"},
	"CloseIssueInput":                {"issueId", "stateReason", "clientMutationId"},
	"ReopenIssueInput":               {"issueId", "clientMutationId"},
	"DeleteIssueInput":               {"issueId", "clientMutationId"},
	"AddCommentInput":                {"subjectId", "body", "clientMutationId"},
	"AddLabelsToLabelableInput":      {"labelableId", "labelIds", "clientMutationId"},
	"RemoveLabelsFromLabelableInput": {"labelableId", "labelIds", "clientMutationId"},
	"ClearLabelsFromLabelableInput":  {"labelableId", "clientMutationId"},
	"CreatePullRequestInput":         {"repositoryId", "baseRefName", "headRefName", "title", "body", "draft", "maintainerCanModify", "clientMutationId"},
	"UpdatePullRequestInput":         {"pullRequestId", "baseRefName", "title", "body", "state", "maintainerCanModify", "clientMutationId"},
	"ClosePullRequestInput":          {"pullRequestId", "clientMutationId"},
	"ReopenPullRequestInput":         {"pullRequestId", "clientMutationId"},
	"MergePullRequestInput":          {"pullRequestId", "commitHeadline", "commitBody", "expectedHeadOid", "mergeMethod", "authorEmail", "clientMutationId"},
	"AddPullRequestReviewInput":      {"pullRequestId", "commitOID", "body", "event", "comments", "threads", "clientMutationId"},
	"CreateLinkedBranchInput":        {"issueId", "oid", "name", "repositoryId", "clientMutationId"},
	"CreateLabelInput":               {"repositoryId", "name", "color", "description", "clientMutationId"},
	"UpdateLabelInput":               {"id", "name", "color", "description", "clientMutationId"},
	"DeleteLabelInput":               {"id", "clientMutationId"},
	"CreateReleaseInput":             {"repositoryId", "tagName", "name", "body", "draft", "prerelease", "tagCommitish", "clientMutationId"},
	"UpdateReleaseInput":             {"releaseId", "tagName", "name", "body", "draft", "prerelease", "tagCommitish", "clientMutationId"},
	"DeleteReleaseInput":             {"releaseId", "clientMutationId"},
}

func buildSubset(doc *ast.Document) (*ast.Document, error) {
	defs := map[string]ast.Definition{}
	var all []ast.Definition
	for _, n := range doc.Definitions {
		d, ok := n.(ast.Definition)
		if !ok {
			continue
		}
		switch x := d.(type) {
		case *ast.ObjectDefinition:
			defs["object:"+x.Name.Value] = x
		case *ast.InterfaceDefinition:
			defs["iface:"+x.Name.Value] = x
		case *ast.UnionDefinition:
			defs["union:"+x.Name.Value] = x
		case *ast.EnumDefinition:
			defs["enum:"+x.Name.Value] = x
		case *ast.InputObjectDefinition:
			defs["input:"+x.Name.Value] = x
		case *ast.ScalarDefinition:
			defs["scalar:"+x.Name.Value] = x
		}
		all = append(all, d)
	}
	idx := indexDefs(all)
	scalars := map[string]bool{"String": true, "Int": true, "Float": true, "Boolean": true, "ID": true}
	for k := range idx.scalars {
		scalars[k] = true
	}
	used := map[string]bool{}
	var work []string
	use := func(name string) {
		if name == "" || scalars[name] || used[name] {
			return
		}
		d, ok := idx.byName[name]
		if !ok {
			return
		}
		switch d.(type) {
		case *ast.ObjectDefinition:
			if !allowedObjects[name] {
				return
			}
		case *ast.InterfaceDefinition:
			if !allowedObjects[name] {
				return
			}
		case *ast.EnumDefinition, *ast.InputObjectDefinition:
		case *ast.UnionDefinition:
			if name != "SearchResultItem" && name != "IssueOrPullRequest" {
				return
			}
		default:
			return
		}
		used[name] = true
		work = append(work, name)
	}
	var useType func(ast.Type)
	useType = func(t ast.Type) {
		switch x := t.(type) {
		case *ast.NonNull:
			useType(x.Type)
		case *ast.List:
			useType(x.Type)
		case *ast.Named:
			use(x.Name.Value)
		}
	}
	keepOutput := func(t ast.Type) bool {
		nt := namedType(t)
		if scalars[nt] {
			return true
		}
		if _, isEnum := idx.byName[nt].(*ast.EnumDefinition); isEnum {
			return true
		}
		if _, isUnion := idx.byName[nt].(*ast.UnionDefinition); isUnion {
			return allowedObjects[nt]
		}
		return allowedObjects[nt]
	}
	// root fields
	var queryFields, mutationFields []*ast.FieldDefinition
	if qd, ok := defs["object:Query"]; ok {
		for _, f := range qd.(*ast.ObjectDefinition).Fields {
			if args, keep := rootQuery[f.Name.Value]; keep {
				nf := cloneField(f)
				nf.Arguments = filterArgs(f.Arguments, args)
				queryFields = append(queryFields, nf)
				useType(nf.Type)
				for _, a := range nf.Arguments {
					useType(a.Type)
				}
			}
		}
	}
	if md, ok := defs["object:Mutation"]; ok {
		for _, f := range md.(*ast.ObjectDefinition).Fields {
			if args, keep := rootMutation[f.Name.Value]; keep {
				nf := cloneField(f)
				nf.Arguments = filterArgs(f.Arguments, args)
				mutationFields = append(mutationFields, nf)
				useType(nf.Type)
				for _, a := range nf.Arguments {
					useType(a.Type)
				}
			}
		}
	}
	if len(queryFields) == 0 {
		return nil, fmt.Errorf("no root query fields found in schema")
	}
	// expand
	for len(work) > 0 {
		name := work[0]
		work = work[1:]
		switch d := idx.byName[name].(type) {
		case *ast.ObjectDefinition:
			allow, restricted := objectFields[name]
			for _, f := range d.Fields {
				fname := f.Name.Value
				if name == "Repository" && !repoFieldAllowed(fname) {
					continue
				}
				if restricted && allow != nil {
					if _, ok := allow[fname]; !ok {
						continue
					}
				}
				if !keepOutput(f.Type) {
					continue
				}
				argAllow, hasAllow := allow[fname]
				if ao, ok := argOverrides[name]; ok {
					if list, ok := ao[fname]; ok {
						argAllow, hasAllow = list, true
					}
				}
				for _, iname := range interfaceNamesFor(name) {
					if ia, ok := argOverrides[iname]; ok {
						if list, ok := ia[fname]; ok {
							argAllow, hasAllow = list, true
						}
					}
					if ia, ok := objectFields[iname]; ok && ia != nil {
						if list, ok := ia[fname]; ok {
							argAllow, hasAllow = list, true
						}
					}
				}
				if hasAllow {
					for _, a := range filterArgs(f.Arguments, argAllow) {
						useType(a.Type)
					}
				}
				useType(f.Type)
			}
			for _, i := range d.Interfaces {
				use(i.Name.Value)
			}
		case *ast.InterfaceDefinition:
			allow := objectFields[name]
			for _, f := range d.Fields {
				if !keepOutput(f.Type) {
					continue
				}
				useType(f.Type)
				if args, ok := allow[f.Name.Value]; ok {
					for _, a := range filterArgs(f.Arguments, args) {
						useType(a.Type)
					}
				}
			}
		case *ast.UnionDefinition:
			for _, t := range d.Types {
				use(t.Name.Value)
			}
		case *ast.InputObjectDefinition:
			allow, restricted := inputFields[name]
			for _, f := range d.Fields {
				if restricted && !contains(allow, f.Name.Value) {
					continue
				}
				useType(f.Type)
			}
		}
	}
	// build output
	var outDefs []ast.Node
	add := func(d ast.Definition) { outDefs = append(outDefs, d) }
	names := make([]string, 0, len(used))
	for n := range used {
		if n != "Query" && n != "Mutation" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	// include scalar definitions for every non-builtin scalar referenced
	scalarUsed := map[string]bool{}
	var collectScalars func(t ast.Type)
	collectScalars = func(t ast.Type) {
		switch x := t.(type) {
		case *ast.NonNull:
			collectScalars(x.Type)
		case *ast.List:
			collectScalars(x.Type)
		case *ast.Named:
			if idx.scalars[x.Name.Value] {
				scalarUsed[x.Name.Value] = true
			}
		}
	}
	for _, n := range names {
		d := idx.byName[n]
		switch x := d.(type) {
		case *ast.ObjectDefinition:
			for _, f := range x.Fields {
				collectScalars(f.Type)
				for _, a := range f.Arguments {
					collectScalars(a.Type)
				}
			}
		case *ast.InterfaceDefinition:
			for _, f := range x.Fields {
				collectScalars(f.Type)
				for _, a := range f.Arguments {
					collectScalars(a.Type)
				}
			}
		case *ast.InputObjectDefinition:
			for _, f := range x.Fields {
				collectScalars(f.Type)
			}
		}
	}
	for _, f := range queryFields {
		collectScalars(f.Type)
		for _, a := range f.Arguments {
			collectScalars(a.Type)
		}
	}
	for _, f := range mutationFields {
		collectScalars(f.Type)
		for _, a := range f.Arguments {
			collectScalars(a.Type)
		}
	}
	var scalarNames []string
	for sn := range scalarUsed {
		if sn == "String" || sn == "Int" || sn == "Float" || sn == "Boolean" || sn == "ID" {
			continue
		}
		scalarNames = append(scalarNames, sn)
	}
	sort.Strings(scalarNames)
	for _, sn := range scalarNames {
		if sd, ok := idx.byName[sn].(*ast.ScalarDefinition); ok && sd != nil {
			add(sd)
		}
	}
	for _, n := range names {
		d := idx.byName[n]
		if d == nil {
			continue
		}
		switch x := d.(type) {
		case *ast.ObjectDefinition:
			nf := cloneObject(x)
			nf.Interfaces = filterInterfaces(n, x.Interfaces)
			allow, restricted := objectFields[n]
			var fields []*ast.FieldDefinition
			for _, f := range x.Fields {
				fname := f.Name.Value
				if n == "Repository" && !repoFieldAllowed(fname) {
					continue
				}
				if restricted && allow != nil {
					if _, ok := allow[fname]; !ok {
						continue
					}
				}
				if !keepOutput(f.Type) {
					continue
				}
				ff := cloneField(f)
				argAllow, hasAllow := allow[fname]
				for _, iname := range interfaceNamesFor(n) {
					if ia, ok := objectFields[iname]; ok && ia != nil {
						if list, ok := ia[fname]; ok {
							argAllow, hasAllow = list, true
						}
					}
				}
				if hasAllow {
					ff.Arguments = filterArgs(f.Arguments, argAllow)
				} else {
					ff.Arguments = filterArgs(f.Arguments, nil)
				}
				fields = append(fields, ff)
			}
			nf.Fields = fields
			add(nf)
		case *ast.InputObjectDefinition:
			if allow, restricted := inputFields[n]; restricted {
				nf := *x
				var fields []*ast.InputValueDefinition
				for _, f := range x.Fields {
					if contains(allow, f.Name.Value) {
						fields = append(fields, f)
					}
				}
				nf.Fields = fields
				add(&nf)
			} else {
				add(d)
			}
		case *ast.InterfaceDefinition, *ast.UnionDefinition, *ast.EnumDefinition:
			add(d)
		}
	}
	if len(mutationFields) > 0 {
		add(&ast.ObjectDefinition{Kind: kinds.ObjectDefinition, Name: &ast.Name{Value: "Mutation"}, Fields: mutationFields})
	}
	add(&ast.ObjectDefinition{Kind: kinds.ObjectDefinition, Name: &ast.Name{Value: "Query"}, Fields: queryFields})
	return &ast.Document{Definitions: outDefs}, nil
}

// repoFieldAllowed limits Repository fields to a useful, implementable set.
func repoFieldAllowed(name string) bool {
	switch name {
	case "id", "name", "nameWithOwner", "owner", "description", "descriptionHTML", "isPrivate", "isFork", "isArchived",
		"isDisabled", "isLocked", "isMirror", "isTemplate", "isInOrganization", "isEmpty", "visibility", "url", "urlClone",
		"sshUrl", "homepageUrl", "createdAt", "updatedAt", "pushedAt", "stargazerCount", "forkCount", "diskUsage",
		"defaultBranchRef", "viewerPermission", "viewerCanAdminister", "viewerCanPush", "viewerCanCreateProjects",
		"viewerCanSubscribe", "viewerCanUpdateTopics", "viewerHasStarred", "hasIssuesEnabled", "hasWikiEnabled",
		"hasProjectsEnabled", "hasDiscussionsEnabled", "mergeCommitAllowed", "rebaseMergeAllowed", "squashMergeAllowed",
		"deleteBranchOnMerge", "isSecurityPolicyEnabled", "issues", "pullRequests", "labels", "releases", "branches",
		"issue", "pullRequest", "issueOrPullRequest", "ref", "release", "label", "object", "parent", "latestRelease", "primaryLanguage", "licenseInfo",
		"repositoryTopics", "collaborators", "assignableUsers", "mentionableUsers", "milestones",
		"viewerDefaultCommitEmail", "viewerDefaultMergeMethod", "viewerCanCreateIssues", "canAdminister", "mergeQueue",
		"autoMergeAllowed", "codeOfConduct", "contactLinks":
		return true
	}
	return false
}

type defIndex struct {
	byName  map[string]ast.Definition
	scalars map[string]bool
}

func indexDefs(all []ast.Definition) *defIndex {
	idx := &defIndex{byName: map[string]ast.Definition{}, scalars: map[string]bool{}}
	for _, d := range all {
		switch x := d.(type) {
		case *ast.ObjectDefinition:
			idx.byName[x.Name.Value] = x
		case *ast.InterfaceDefinition:
			idx.byName[x.Name.Value] = x
		case *ast.UnionDefinition:
			idx.byName[x.Name.Value] = x
		case *ast.EnumDefinition:
			idx.byName[x.Name.Value] = x
		case *ast.InputObjectDefinition:
			idx.byName[x.Name.Value] = x
		case *ast.ScalarDefinition:
			idx.byName[x.Name.Value] = x
			idx.scalars[x.Name.Value] = true
		}
	}
	return idx
}

func namedType(t ast.Type) string {
	switch x := t.(type) {
	case *ast.Named:
		return x.Name.Value
	case *ast.NonNull:
		return namedType(x.Type)
	case *ast.List:
		return namedType(x.Type)
	}
	return ""
}

func filterArgs(args []*ast.InputValueDefinition, allow []string) []*ast.InputValueDefinition {
	if allow == nil {
		return nil
	}
	want := map[string]bool{}
	for _, a := range allow {
		want[a] = true
	}
	var out []*ast.InputValueDefinition
	for _, a := range args {
		if want[a.Name.Value] {
			out = append(out, a)
		}
	}
	return out
}

func cloneField(f *ast.FieldDefinition) *ast.FieldDefinition {
	nf := *f
	nf.Directives = nil
	return &nf
}

// interfaceNamesFor returns the interfaces kept on an object type.
func interfaceNamesFor(typeName string) []string {
	switch typeName {
	case "User", "Organization":
		return []string{"Node", "RepositoryOwner"}
	case "Repository", "Issue", "PullRequest", "Release", "Label", "Ref", "Commit", "IssueComment", "PullRequestReview", "PullRequestCommit", "StatusCheckRollup", "StatusContext", "CheckRun", "CheckSuite", "WorkflowRun", "Workflow", "ReleaseAsset", "PullRequestChangedFile", "ReviewRequest", "Milestone", "RepositoryTopic", "Team", "LinkedBranch", "IssueCommentEdge", "IssueLabelEdge":
		return []string{"Node"}
	}
	return nil
}

func filterInterfaces(typeName string, ifaces []*ast.Named) []*ast.Named {
	var out []*ast.Named
	for _, i := range ifaces {
		switch i.Name.Value {
		case "Node":
			out = append(out, i)
		case "RepositoryOwner":
			if typeName == "User" || typeName == "Organization" {
				out = append(out, i)
			}
		}
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func cloneObject(o *ast.ObjectDefinition) *ast.ObjectDefinition {
	nf := *o
	nf.Directives = nil
	return &nf
}

func writeSDL(sb *strings.Builder, d ast.Node) {
	switch x := d.(type) {
	case *ast.ObjectDefinition:
		sb.WriteString("type " + x.Name.Value)
		if len(x.Interfaces) > 0 {
			sb.WriteString(" implements ")
			for i, n := range x.Interfaces {
				if i > 0 {
					sb.WriteString(" & ")
				}
				sb.WriteString(n.Name.Value)
			}
		}
		sb.WriteString(" {\n")
		for _, f := range x.Fields {
			writeField(sb, f)
		}
		sb.WriteString("}\n")
	case *ast.InterfaceDefinition:
		sb.WriteString("interface " + x.Name.Value + " {\n")
		allow := objectFields[x.Name.Value]
		for _, f := range x.Fields {
			nf := *f
			if args, ok := allow[f.Name.Value]; ok {
				nf.Arguments = filterArgs(f.Arguments, args)
			} else {
				nf.Arguments = filterArgs(f.Arguments, nil)
			}
			writeField(sb, &nf)
		}
		sb.WriteString("}\n")
	case *ast.UnionDefinition:
		sb.WriteString("union " + x.Name.Value + " = ")
		first := true
		for _, t := range x.Types {
			if !allowedObjects[t.Name.Value] {
				continue
			}
			if !first {
				sb.WriteString(" | ")
			}
			first = false
			sb.WriteString(t.Name.Value)
		}
		sb.WriteString("\n")
	case *ast.EnumDefinition:
		sb.WriteString("enum " + x.Name.Value + " {\n")
		for _, v := range x.Values {
			sb.WriteString("  " + v.Name.Value + "\n")
		}
		sb.WriteString("}\n")
	case *ast.ScalarDefinition:
		sb.WriteString("scalar " + x.Name.Value + "\n")
	case *ast.InputObjectDefinition:
		sb.WriteString("input " + x.Name.Value + " {\n")
		for _, f := range x.Fields {
			writeInputValue(sb, f)
		}
		sb.WriteString("}\n")
	}
}

func writeField(sb *strings.Builder, f *ast.FieldDefinition) {
	sb.WriteString("  " + f.Name.Value)
	if len(f.Arguments) > 0 {
		sb.WriteString("(")
		for i, a := range f.Arguments {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(a.Name.Value + ": " + typeRef(a.Type))
		}
		sb.WriteString(")")
	}
	sb.WriteString(": " + typeRef(f.Type) + "\n")
}

func writeInputValue(sb *strings.Builder, f *ast.InputValueDefinition) {
	sb.WriteString("  " + f.Name.Value + ": " + typeRef(f.Type))
	sb.WriteString("\n")
}

func typeRef(t ast.Type) string {
	switch x := t.(type) {
	case *ast.NonNull:
		return typeRef(x.Type) + "!"
	case *ast.List:
		return "[" + typeRef(x.Type) + "]"
	case *ast.Named:
		return x.Name.Value
	}
	return ""
}
