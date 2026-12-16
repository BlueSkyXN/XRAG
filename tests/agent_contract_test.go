package tests

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"github.com/BlueSkyXN/XRAG/contracts"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/cli"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
	"github.com/BlueSkyXN/XRAG/internal/store"
	"github.com/BlueSkyXN/XRAG/research"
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
	e, _, f := direct8(t, 3)
	for _, action := range []string{"search.keyword", "search.semantic", "+ask"} {
		_, err := e.Run(ctx, action, core.Request{Kbs: []string{"demo"}, Q: "needle", RequireComplete: true}, "tester")
		code(t, err, "INCOMPLETE_RESULT")
	}
	for _, r := range f.requests {
		if strings.HasSuffix(r["path"].(string), "/embeddings") {
			t.Fatal("always-incomplete actions must fail before embedding the query")
		}
	}
	s, server := setup(t)
	pub(t, s, "a.md", "# log\nE203 queue full")
	if r := run(t, server, "search.keyword", core.Request{Q: "E203", RequireComplete: true}); r.Total.Value == nil || *r.Total.Value != 1 {
		t.Fatal(r)
	}
	sem := &countingSemantic{}
	server.Semantic = sem
	for _, action := range []string{"search.semantic", "+ask"} {
		_, err := server.Run(ctx, action, core.Request{Kbs: []string{"demo"}, Q: "E203", RequireComplete: true}, "tester")
		code(t, err, "INCOMPLETE_RESULT")
	}
	if sem.calls != 0 {
		t.Fatalf("always-incomplete actions must fail before the semantic model: calls=%d", sem.calls)
	}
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

// graph_chunks and scope_expand follow [[entity]] marks; search_keyword finds unmarked names.
func TestEntityToolsFollowMarkedMentions(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "marked.md", "# 标注\n[[组件B]] 记录日志。\n")
	pub(t, s, "plain.md", "# 未标注\n组件B 没有相关故障。\n")
	g := run(t, e, "graph.chunks", core.Request{Name: "组件B"})
	if g.Returned != 1 || g.Items[0].Path != "marked.md" {
		t.Fatalf("graph_chunks returns marked chunks only: %s", core.JSON(g.Items))
	}
	if k := run(t, e, "search.keyword", core.Request{Q: "组件B"}); k.Total.Value == nil || *k.Total.Value != 2 {
		t.Fatalf("search_keyword finds the unmarked name too: %+v", k.Total)
	}
	all := run(t, e, "files.tree", core.Request{})
	x := run(t, e, "scope.expand", core.Request{Within: all.Handle})
	if x.Returned != 1 || x.Items[0].Path != "marked.md" {
		t.Fatalf("scope_expand keeps chunks that mark a shared entity: %s", core.JSON(x.Items))
	}
}

// knowledge_submit: result refs are cited before the result expires; summary_ref needs an exact total.
func TestKnowledgeResultRefsExpireWithResult(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "F2.md", "# 关系\n[[A]] --uses--> [[B]]\nE203\n")
	actor := store.WithActor(ctx, "tester")
	draft := func(ref string) error {
		_, err := s.SaveKnowledge(actor, store.Knowledge{KB: "demo", Title: "t", Body: "b", Refs: []string{ref}})
		return err
	}
	code(t, draft(run(t, e, "+ask", core.Request{Q: "E203"}).SummaryRef), "INCOMPLETE_RESULT")
	r := run(t, e, "graph.neighbors", core.Request{Name: "A"})
	must(t, s.DB.Do(ctx, func(c *db.Conn) error { return c.Exec("UPDATE cache SET expires=0 WHERE id=?", r.ResultID) }))
	code(t, draft(r.Items[0].Ref), "RESULT_EXPIRED")
	must(t, draft(r.Items[0].Refs[0]))
}

// results_page and within: kbs must include every knowledge base the saved result or handle used.
func TestContinuationKeepsSavedKnowledgeBases(t *testing.T) {
	s, e := setup(t)
	must(t, s.CreateKB(ctx, "other", "Other"))
	pub(t, s, "a.md", "# a\nE203")
	d, err := core.Parse("other", "b.md", "# b\nE203", core.ID("ed_"), "manual")
	must(t, err)
	must(t, s.Stage(ctx, d))
	must(t, s.Publish(ctx, d, store.Job{}, "", ""))
	both := []string{"demo", "other"}
	r := run(t, e, "search.keyword", core.Request{Kbs: both, Q: "E203"})
	_, err = e.Run(ctx, "results.page", core.Request{Kbs: []string{"demo"}, ResultID: r.ResultID}, "tester")
	code(t, err, "PERMISSION_DENIED")
	_, err = e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "E203", Within: r.Handle}, "tester")
	code(t, err, "PERMISSION_DENIED")
	if p := run(t, e, "results.page", core.Request{Kbs: both, ResultID: r.ResultID}); p.Returned != 2 {
		t.Fatalf("the same kbs pages the saved result: %+v", p)
	}
	if w := run(t, e, "search.keyword", core.Request{Kbs: both, Q: "E203", Within: r.Handle}); w.Total.Value == nil || *w.Total.Value != 2 {
		t.Fatalf("the same kbs searches within the handle: %+v", w.Total)
	}
}

// require_complete covers the total only; a bounded saved window has no handle,
// save_scope=required reports it, and zero hits never return a handle.
func TestExactTotalIsSeparateFromSavedScope(t *testing.T) {
	s, _ := setup(t)
	e := &core.Engine{Repo: s, Mode: "server", MaxItems: 2}
	for _, p := range []string{"a.md", "b.md", "c.md"} {
		pub(t, s, p, "# "+p+"\nE203")
	}
	r := run(t, e, "search.keyword", core.Request{Q: "E203", RequireComplete: true})
	if r.Total.Value == nil || *r.Total.Value != 3 || !r.Total.CalculationComplete || r.CacheComplete || r.Handle != "" {
		t.Fatalf("exact total with a bounded window and no handle: %+v cache_complete=%v handle=%q", r.Total, r.CacheComplete, r.Handle)
	}
	_, err := e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "E203", SaveScope: "required"}, "tester")
	code(t, err, "HANDLE_TOO_LARGE")
	if z := run(t, e, "search.keyword", core.Request{Q: "absent-term", SaveScope: "required"}); z.Handle != "" {
		t.Fatalf("zero hits return no handle: %q", z.Handle)
	}
}

// local mode: a ref fails with SCOPE_CHANGED once its file changes.
func TestLocalRefFailsAfterFileChange(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "a.md")
	must(t, os.WriteFile(file, []byte("# a\nE203"), 0600))
	e, err := cli.LocalEngine(cli.Profile{Type: "local", Root: root, Origin: "local-fixture", KBs: []string{"demo"}}, t.TempDir())
	must(t, err)
	r := run(t, e, "search.keyword", core.Request{Q: "E203"})
	must(t, os.WriteFile(file, []byte("# a\nE203 changed"), 0600))
	_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: r.Items[0].Ref}, "tester")
	code(t, err, "SCOPE_CHANGED")
}

// files_read: a path read must name exactly one knowledge base; a ref read may omit kbs.
func TestFilesReadPathNeedsKBs(t *testing.T) {
	a, _ := contracts.Find("files.read")
	_, err := contracts.Decode(a, []byte(`{"path":"a.md"}`))
	code(t, err, "INVALID_ARGUMENT")
	_, err = contracts.Decode(a, []byte(`{"path":"a.md","kbs":["demo"]}`))
	must(t, err)
	_, err = contracts.Decode(a, []byte(`{"ref":"xr1:x"}`))
	must(t, err)
}

// recipe arguments: $input fills top-level strings only; $last.ref needs a previous first item.
func TestRecipeSubstitutionScope(t *testing.T) {
	rec := research.Recipe{Version: "xrag.recipe/v1", Name: "n", Steps: []research.RecipeStep{
		{Action: "search.keyword", Arguments: core.Request{Q: "$input 故障", Filters: []core.Filter{{Field: "fields.product", Op: "eq", Value: "$input"}}}},
		{Action: "files.read", Arguments: core.Request{Ref: "$last.ref"}},
	}}
	p, err := research.RecipePlanner(rec)
	must(t, err)
	st := research.State{Task: research.Task{KB: "demo", Goal: "Beta"}}
	d, err := p.Next(ctx, st)
	must(t, err)
	if d.Arguments.Q != "Beta 故障" || d.Arguments.Filters[0].Value != "$input" {
		t.Fatalf("$input fills top-level strings, not filter values: %+v", d.Arguments)
	}
	st.Observations = []research.Observation{{Step: 1, Action: "search.keyword"}}
	_, err = p.Next(ctx, st)
	code(t, err, "RECIPE_INPUT_MISSING")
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

// +ask semantic=false skips the semantic branch and its model call.
type countingSemantic struct{ calls int }

func (c *countingSemantic) Label() string { return "counting" }
func (c *countingSemantic) Search(context.Context, core.View, string) ([]core.Ranked, error) {
	c.calls++
	return nil, nil
}

func TestAskSemanticOffSkipsModel(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "a.md", "# A\n\nE203 日志写入失败")
	sem := &countingSemantic{}
	e.Semantic = sem
	off := false
	r := run(t, e, "+ask", core.Request{Q: "E203", Semantic: &off, Trace: true})
	if sem.calls != 0 || r.Returned != 1 {
		t.Fatalf("semantic=false must not call the model: calls=%d returned=%d", sem.calls, r.Returned)
	}
	for _, st := range r.Trace {
		if st.Stage == "semantic" {
			t.Fatal("semantic stage ran with semantic=false")
		}
	}
	for _, n := range r.Notes {
		if strings.Contains(n, "not configured") {
			t.Fatalf("semantic is configured; note is wrong: %q", n)
		}
	}
	run(t, e, "+ask", core.Request{Q: "E203"})
	if sem.calls != 1 {
		t.Fatalf("+ask without semantic uses the configured model: calls=%d", sem.calls)
	}
}

func TestDirectAskSemanticOffSkipsEmbedding(t *testing.T) {
	e, _, f := direct8(t, 6)
	embeddings := func() int {
		n := 0
		for _, q := range f.requests {
			if strings.HasSuffix(q["path"].(string), "/embeddings") {
				n++
			}
		}
		return n
	}
	off := false
	r := run(t, e, "+ask", core.Request{Q: "needle", Limit: 5, Semantic: &off})
	if r.Returned == 0 || embeddings() != 0 {
		t.Fatalf("semantic=false must not embed the query: returned=%d embeddings=%d", r.Returned, embeddings())
	}
	run(t, e, "+ask", core.Request{Q: "needle", Limit: 5})
	if embeddings() == 0 {
		t.Fatal("+ask without semantic embeds the query in direct mode")
	}
}
