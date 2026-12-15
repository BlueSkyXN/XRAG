package tests

import (
	"strings"
	"testing"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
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

// files_read: a relation's ref reads the saved relation; its support_refs read the source text.
func TestRelationRefReadsResultAndSupportRefsReadSource(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "F2.md", "# 关系\n[[A]] --uses--> [[B]]\n")
	r := run(t, e, "graph.neighbors", core.Request{Name: "A", Direction: "out"})
	if r.Returned != 1 || len(r.Items[0].Refs) == 0 {
		t.Fatal(r)
	}
	saved := run(t, e, "files.read", core.Request{Ref: r.Items[0].Ref})
	if it, ok := saved.Data.(core.Item); !ok || it.Kind != "relation" {
		t.Fatalf("relation ref must read back the relation: %#v", saved.Data)
	}
	src := run(t, e, "files.read", core.Request{Ref: r.Items[0].Refs[0]})
	if d, ok := src.Data.(core.ReadData); !ok || d.Path != "F2.md" || d.Text == "" {
		t.Fatalf("support ref must read the source text: %#v", src.Data)
	}
}

// graph_neighbors: a second-hop relation cites its own source, not the hop that reached it.
func TestSecondHopRelationCitesOwnSupports(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "c1.md", "# 1\n[[A]] --feeds--> [[B]]\n")
	pub(t, s, "c2.md", "# 2\n[[B]] --feeds--> [[C]]\n")
	r := run(t, e, "graph.neighbors", core.Request{Name: "A", Direction: "out"})
	cited := map[string]string{}
	for _, it := range r.Items {
		paths := []string{}
		for _, raw := range it.Refs {
			ref, err := core.DecodeRef(raw)
			must(t, err)
			paths = append(paths, ref.Path)
		}
		cited[it.From+">"+it.To] = strings.Join(paths, ",")
	}
	if r.Returned != 2 || cited["A>B"] != "c1.md" || cited["B>C"] != "c2.md" {
		t.Fatalf("each relation must cite only its own supports: %v", cited)
	}
}

// recipe arguments use request field names (id, depth); a tool parameter name is reported.
func TestRecipeArgumentsReportUnknownToolNames(t *testing.T) {
	steps := func(args string) []byte {
		return []byte(`{"kb":"demo","goal":"x","recipe":{"version":"xrag.recipe/v1","name":"n","steps":[{"action":"graph.neighbors","arguments":` + args + `}]}}`)
	}
	_, err := build.DecodeInvestigation(steps(`{"entity_id":"en_x"}`))
	code(t, err, "INVALID_ARGUMENT")
	if !strings.Contains(err.Error(), `"entity_id"`) {
		t.Fatalf("error must name the unknown field: %v", err)
	}
	_, err = build.DecodeInvestigation(steps(`{"id":"en_x","depth":2}`))
	must(t, err)
}
