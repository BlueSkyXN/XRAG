package tests

import (
	"testing"
	"github.com/BlueSkyXN/XRAG/core"
)

// Behaviors the Agent-facing tool descriptions promise.

// search_keyword: count files by passing the keyword handle to files_tree.
func TestKeywordHandleCountsFilesThroughTree(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "a.md", "# A\n\nE203 first.\n\n## More\n\nE203 second.")
	pub(t, s, "b.md", "# B\n\nE203 third.")
	pub(t, s, "c.md", "# C\n\nNothing relevant.")
	k := run(t, e, "search.keyword", core.Request{Q: "E203"})
	if k.Handle == "" || k.Total.Value == nil || *k.Total.Value != 3 {
		t.Fatalf("keyword total counts chunks: %+v", k.Total)
	}
	files := run(t, e, "files.tree", core.Request{Within: k.Handle})
	if files.Total.Value == nil || *files.Total.Value != 2 || files.Total.Unit != "files" {
		t.Fatalf("files_tree within the keyword handle must count distinct files: %+v", files.Total)
	}
}

// require_complete: an unknown total fails instead of returning a partial page.
func TestRequireCompleteRejectsUnknownTotals(t *testing.T) {
	e, _, _ := direct8(t, 3)
	for _, action := range []string{"search.keyword", "search.semantic", "+ask"} {
		_, err := e.Run(ctx, action, core.Request{Kbs: []string{"demo"}, Q: "needle", RequireComplete: true}, "tester")
		code(t, err, "INCOMPLETE_RESULT")
	}
	s, server := setup(t)
	pub(t, s, "a.md", "# log\nE203 queue full")
	if r := run(t, server, "search.keyword", core.Request{Q: "E203", RequireComplete: true}); r.Total.Value == nil || *r.Total.Value != 1 {
		t.Fatal(r)
	}
	_, err := server.Run(ctx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "E203", RequireComplete: true}, "tester")
	code(t, err, "INCOMPLETE_RESULT")
}
