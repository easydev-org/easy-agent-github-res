package gqlschema

import (
	"os"
	"testing"
	"time"
)

func TestBuildFull(t *testing.T) {
	if os.Getenv("FULL_SCHEMA") == "" {
		t.Skip("set FULL_SCHEMA to test full GitHub schema")
	}
	// reuse Build by temporarily overriding SDL
	if _, err := os.Stat("/tmp/github-schema-fixed.graphql"); err != nil {
		t.Skip("no full schema at /tmp/github-schema-fixed.graphql")
	}
	orig := SDL
	SDL = mustRead("/tmp/github-schema-fixed.graphql")
	defer func() { SDL = orig }()
	start := time.Now()
	s, err := Build(nil)
	if err != nil {
		t.Fatalf("build full: %v", err)
	}
	t.Logf("built full schema in %v; types=%d", time.Since(start), len(s.TypeMap()))
}

func mustRead(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		panic(err)
	}
	return string(b)
}
