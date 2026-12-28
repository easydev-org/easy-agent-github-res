package gqlschema

import "testing"

func TestBuildSchema(t *testing.T) {
	s, err := Build(nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if s.QueryType() == nil || s.MutationType() == nil {
		t.Fatal("missing query/mutation types")
	}
	if s.QueryType().Fields()["viewer"] == nil {
		t.Fatal("viewer field missing")
	}
	if s.MutationType().Fields()["createIssue"] == nil {
		t.Fatal("createIssue missing")
	}
	var hasOwner bool
	for _, a := range s.QueryType().Fields()["repository"].Args {
		if a.Name() == "owner" {
			hasOwner = true
		}
	}
	if !hasOwner {
		t.Fatal("repository.owner arg missing")
	}
}
