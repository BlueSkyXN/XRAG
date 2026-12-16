package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/cli"
)

// B2 Step 1 equivalence tests: prove that extracting baseline query planning into
// core.QueryPlan preserves member identity, order, errors, paged hydration, native
// pushdown, and metering across Server, Local, and Direct modes.
func TestB2Step1BaselinePlanEquivalenceAcrossModes(t *testing.T) {
	t.Run("server_identity_order_errors_and_metering", func(t *testing.T) {
		var embedCalls atomic.Int32
		var rerankCalls atomic.Int32
		modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/embeddings"):
				embedCalls.Add(1)
				_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}],"usage":{"prompt_tokens":3,"total_tokens":3}}`))
			case strings.HasSuffix(r.URL.Path, "/rerank"):
				rerankCalls.Add(1)
				var rr struct {
					Documents []string `json:"documents"`
				}
				_ = json.NewDecoder(r.Body).Decode(&rr)
				results := make([]map[string]any, 0, len(rr.Documents))
				for i := range rr.Documents {
					results = append(results, map[string]any{
						"index":           i,
						"relevance_score": float64(len(rr.Documents)-i) / float64(len(rr.Documents)+1),
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": results,
					"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 1},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer modelSrv.Close()

		s, _ := setup(t)
		epEmbed := adapters.Endpoint{URL: modelSrv.URL, Model: "sim-embed", Dimension: 2, Revision: "v1"}
		epRerank := adapters.Endpoint{URL: modelSrv.URL, Model: "sim-rerank"}
		b := &build.Builder{
			Store:  s,
			Config: adapters.Config{Embedding: &epEmbed, Rerank: &epRerank},
		}

		// Publish 1 doc with 5 matching chunks + 1 doc with 1 matching chunk.
		var sb strings.Builder
		sb.WriteString("# Dense\n")
		for i := 1; i <= 5; i++ {
			sb.WriteString(fmt.Sprintf("\n## Section %d\nPLANTOKEN dense chunk %d\n", i, i))
		}
		pub(t, s, "dense.md", sb.String())
		pub(t, s, "other.md", "# Other\n\nPLANTOKEN target chunk\n")

		// Build vectors so semantic route has valid vector projection.
		j := claim(t, s, "build", map[string]any{"mode": "vectors_only"})
		b.Execute(ctx, j)
		embedCalls.Store(0)
		rerankCalls.Store(0)

		eng, err := b.EngineFor(ctx, []string{"demo"})
		must(t, err)

		// Verify Engine.Plan reflects exact baseline decisions without side effects.
		no, yes := false, true
		planAsk, err := eng.Plan("+ask", core.Request{Kbs: []string{"demo"}, Q: "PLANTOKEN", Semantic: &no, Rerank: &yes})
		must(t, err)
		if planAsk.ExecutionPath != core.ExecutionCompact || planAsk.PerFile != 3 || planAsk.LexicalWindow != 200 || planAsk.RerankWindow != 200 {
			t.Fatalf("unexpected server +ask plan: %+v", planAsk)
		}
		if planAsk.Semantic.Enabled || !planAsk.Rerank.Enabled {
			t.Fatalf("unexpected route switches: sem=%+v rerank=%+v", planAsk.Semantic, planAsk.Rerank)
		}
		if embedCalls.Load() != 0 || rerankCalls.Load() != 0 {
			t.Fatalf("Engine.Plan must not invoke models: embed=%d rerank=%d", embedCalls.Load(), rerankCalls.Load())
		}

		// 1. Strict keyword via indexed path preserves exact total=6 and per_file=1 candidate trim.
		kw := run(t, eng, "search.keyword", core.Request{Q: "PLANTOKEN", Limit: 10})
		if kw.Strategy["execution"] != "indexed_metadata_then_page_hydration" {
			t.Fatalf("expected indexed execution, got %+v", kw.Strategy)
		}
		if kw.Total.Value == nil || *kw.Total.Value != 6 || kw.Returned != 6 {
			t.Fatalf("keyword exact total mismatch: total=%+v returned=%d", kw.Total, kw.Returned)
		}
		kwTrim := run(t, eng, "search.keyword", core.Request{Q: "PLANTOKEN", PerFile: 1, SaveScope: "required"})
		if kwTrim.Total.Value == nil || *kwTrim.Total.Value != 6 || kwTrim.Returned != 2 {
			t.Fatalf("keyword per_file=1 mismatch: total=%+v returned=%d", kwTrim.Total, kwTrim.Returned)
		}
		wantTrim, _ := core.ApplyPerFile(kw.Items, 1)
		for i := range wantTrim {
			if kwTrim.Items[i].ChunkID != wantTrim[i].ChunkID || kwTrim.Items[i].Path != wantTrim[i].Path || kwTrim.Items[i].Edition != wantTrim[i].Edition {
				t.Fatalf("trimmed item[%d] = %+v, want %+v", i, kwTrim.Items[i], wantTrim[i])
			}
		}
		// Equivalence between indexed path and general compact path via files.tree -> within.
		tree := run(t, eng, "files.tree", core.Request{SaveScope: "required"})
		kwScopedTrim := run(t, eng, "search.keyword", core.Request{Q: "PLANTOKEN", Within: tree.Handle, PerFile: 1, SaveScope: "required"})
		if kwScopedTrim.Total.Value == nil || *kwScopedTrim.Total.Value != 6 || kwScopedTrim.Returned != len(kwTrim.Items) {
			t.Fatalf("scoped keyword per_file=1 mismatch: %+v", kwScopedTrim)
		}
		for i := range kwTrim.Items {
			if kwScopedTrim.Items[i].ChunkID != kwTrim.Items[i].ChunkID || kwScopedTrim.Items[i].Path != kwTrim.Items[i].Path {
				t.Fatalf("indexed vs scoped trim order mismatch at %d: %+v vs %+v", i, kwScopedTrim.Items[i], kwTrim.Items[i])
			}
		}

		// 2. +ask default per_file=3 caps dense.md to 3 chunks and retains other.md at position 4.
		askOff := run(t, eng, "+ask", core.Request{Q: "PLANTOKEN", Semantic: &no, Limit: 10, Trace: true})
		if askOff.Strategy["execution"] != "metadata_projection_then_page_hydration" {
			t.Fatalf("expected compact hydration path, got %+v", askOff.Strategy)
		}
		if askOff.Returned != 4 {
			t.Fatalf("expected 3 from dense.md + 1 from other.md = 4, got %d", askOff.Returned)
		}
		denseCount, otherCount := 0, 0
		for _, it := range askOff.Items {
			if it.KB != "demo" || it.ChunkID == "" || it.Edition == "" || it.Text == "" {
				t.Fatalf("missing hydrated identity fields: %+v", it)
			}
			switch it.Path {
			case "dense.md":
				denseCount++
			case "other.md":
				otherCount++
			}
		}
		if denseCount != 3 || otherCount != 1 {
			t.Fatalf("default per_file=3 violated: dense=%d other=%d", denseCount, otherCount)
		}
		if embedCalls.Load() != 0 || rerankCalls.Load() != 0 {
			t.Fatalf("semantic=false must incur 0 model calls: embed=%d rerank=%d", embedCalls.Load(), rerankCalls.Load())
		}

		// 3. +ask with semantic=false and rerank=true: 0 embed calls, 1 rerank call, metered.
		askRerank := run(t, eng, "+ask", core.Request{Q: "PLANTOKEN", Semantic: &no, Rerank: &yes, Limit: 10})
		if askRerank.Strategy["rerank"] != true || askRerank.Returned != 4 {
			t.Fatalf("unexpected ask+rerank response: ret=%d strat=%+v", askRerank.Returned, askRerank.Strategy)
		}
		if embedCalls.Load() != 0 || rerankCalls.Load() != 1 {
			t.Fatalf("expected embed=0 rerank=1, got embed=%d rerank=%d", embedCalls.Load(), rerankCalls.Load())
		}

		// 4. +ask with semantic omitted (default on) uses 1 embed call and deterministic order across repeated runs.
		askSem1 := run(t, eng, "+ask", core.Request{Q: "PLANTOKEN", Limit: 10})
		askSem2 := run(t, eng, "+ask", core.Request{Q: "PLANTOKEN", Limit: 10})
		if embedCalls.Load() != 2 {
			t.Fatalf("expected 2 embed calls across 2 semantic +ask runs, got %d", embedCalls.Load())
		}
		if len(askSem1.Items) != len(askSem2.Items) {
			t.Fatalf("non-deterministic count: %d vs %d", len(askSem1.Items), len(askSem2.Items))
		}
		for i := range askSem1.Items {
			a, c := askSem1.Items[i], askSem2.Items[i]
			if a.KB != c.KB || a.Path != c.Path || a.Edition != c.Edition || a.ChunkID != c.ChunkID || a.Score != c.Score {
				t.Fatalf("item[%d] mismatch across identical runs: %+v vs %+v", i, a, c)
			}
		}

		// 5. Verify metering recorded exact usage counts in store.
		report, err := s.BudgetReport(ctx, "demo")
		must(t, err)
		usageJSON := core.JSON(report)
		if !strings.Contains(usageJSON, `"operation":"rerank"`) || !strings.Contains(usageJSON, `"operation":"embedding"`) {
			t.Fatalf("expected embedding and rerank metering records, got %s", usageJSON)
		}

		// 6. Early refusals incur 0 additional model calls.
		prevEmbed, prevRerank := embedCalls.Load(), rerankCalls.Load()
		_, err = eng.Run(ctx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "PLANTOKEN", RequireComplete: true, Rerank: &yes}, "tester")
		code(t, err, "INCOMPLETE_RESULT")
		_, err = eng.Run(ctx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "PLANTOKEN", Limit: 101}, "tester")
		code(t, err, "INVALID_ARGUMENT")
		if embedCalls.Load() != prevEmbed || rerankCalls.Load() != prevRerank {
			t.Fatalf("refused queries must not invoke models")
		}

		// 7. Legacy inline non-compact handle (h.View.Compact==false) with >200 lexical items
		// must NOT apply compact 200-item keyword_candidate_window truncation (pre-B2 equivalence).
		var bigSB strings.Builder
		bigSB.WriteString("# Legacy\n")
		for i := 1; i <= 205; i++ {
			bigSB.WriteString(fmt.Sprintf("\n## Sec %03d\nLEGACYWIN item %03d\n", i, i))
		}
		bigDoc := pub(t, s, "legacy_205.md", bigSB.String())
		ids := make([]string, 0, len(bigDoc.Chunks))
		for _, ch := range bigDoc.Chunks {
			ids = append(ids, ch.ID)
		}
		epNow, err := s.Epoch(ctx)
		must(t, err)
		legacyHandle := core.ID("h_legacy_")
		legacyPayload := map[string]any{
			"view":  core.View{Origin: s.Origin, Epoch: epNow, Mode: "server", Compact: false, Documents: []core.Document{bigDoc}},
			"ids":   ids,
			"basis": "corpus",
		}
		must(t, s.PutCache(ctx, legacyHandle, core.Cache{
			Kind: "handle", Owner: "tester", Expires: 4102444800, Epoch: epNow, Kbs: []string{"demo"},
			Data: json.RawMessage(core.JSON(legacyPayload)),
		}))
		rLegacy := run(t, eng, "+ask", core.Request{Q: "LEGACYWIN", Within: legacyHandle, Semantic: &no, PerFile: 250, Limit: 10, Trace: true})
		for _, st := range rLegacy.Trace {
			if st.Stage == "keyword_candidate_window" {
				t.Fatalf("non-compact legacy inline handle must not trigger compact keyword_candidate_window: %+v", rLegacy.Trace)
			}
			if st.Stage == "fusion" && st.Count != 205 {
				t.Fatalf("expected all 205 lexical candidates preserved in fusion for non-compact legacy handle, got %d", st.Count)
			}
		}
	})

	t.Run("local_identity_order_and_errors", func(t *testing.T) {
		root := t.TempDir()
		var sb strings.Builder
		sb.WriteString("# Dense\n")
		for i := 1; i <= 5; i++ {
			sb.WriteString(fmt.Sprintf("\n## Section %d\nLOCALTKN dense chunk %d\n", i, i))
		}
		must(t, os.WriteFile(filepath.Join(root, "dense.md"), []byte(sb.String()), 0600))
		must(t, os.WriteFile(filepath.Join(root, "other.md"), []byte("# Other\n\nLOCALTKN target chunk\n"), 0600))

		eng, err := cli.LocalEngine(cli.Profile{Type: "local", Root: root, Origin: "local-b2", KBs: []string{"demo"}}, t.TempDir())
		must(t, err)

		plan, err := eng.Plan("+ask", core.Request{Kbs: []string{"demo"}, Q: "LOCALTKN"})
		must(t, err)
		if plan.ExecutionPath != core.ExecutionSnapshot || plan.Lexical != core.LexicalRelaxed || plan.PerFile != 3 || plan.Semantic.Enabled {
			t.Fatalf("unexpected local +ask plan: %+v", plan)
		}

		r1 := run(t, eng, "+ask", core.Request{Q: "LOCALTKN", Limit: 10})
		r2 := run(t, eng, "+ask", core.Request{Q: "LOCALTKN", Limit: 10})
		if r1.Returned != 4 || len(r2.Items) != 4 {
			t.Fatalf("expected 4 items (3 dense + 1 other), got %d and %d", r1.Returned, r2.Returned)
		}
		for i := range r1.Items {
			if r1.Items[i].ChunkID != r2.Items[i].ChunkID || r1.Items[i].Path != r2.Items[i].Path || r1.Items[i].Score != r2.Items[i].Score {
				t.Fatalf("local order mismatch at %d: %+v vs %+v", i, r1.Items[i], r2.Items[i])
			}
		}

		// Local explicit per_file=1 returns 2 items (1 per file).
		rPer1 := run(t, eng, "+ask", core.Request{Q: "LOCALTKN", PerFile: 1, Limit: 10})
		if rPer1.Returned != 2 {
			t.Fatalf("expected 2 items with per_file=1, got %d", rPer1.Returned)
		}

		// Local errors preserved.
		yes := true
		_, err = eng.Run(ctx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "LOCALTKN", Graph: &yes}, "tester")
		code(t, err, "CAPABILITY_UNAVAILABLE")
		_, err = eng.Run(ctx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "LOCALTKN", RequireComplete: true}, "tester")
		code(t, err, "INCOMPLETE_RESULT")
	})

	t.Run("direct_native_pushdown_hydration_and_switches", func(t *testing.T) {
		eng, _, f := direct8(t, 12)
		f.desc["lexical_schema"] = core.LexicalSchema

		// Native pushdown plan check.
		no := false
		planOff, err := eng.Plan("+ask", core.Request{Kbs: []string{"demo"}, Q: "needle", Semantic: &no})
		must(t, err)
		if planOff.ExecutionPath != core.ExecutionIndexed || planOff.Semantic.Enabled || planOff.PerFile != 3 {
			t.Fatalf("unexpected direct native plan: %+v", planOff)
		}

		countEmbed := func() int {
			n := 0
			for _, req := range f.requests {
				if strings.HasSuffix(req["path"].(string), "/embeddings") {
					n++
				}
			}
			return n
		}

		// semantic=false: native pushdown, 0 embeddings, paged hydration reads only limit=4 full points.
		rOff := run(t, eng, "+ask", core.Request{Q: "needle", Semantic: &no, Limit: 4})
		if rOff.Returned != 4 || rOff.Strategy["execution"] != "direct_native_combination_then_page_hydration" {
			t.Fatalf("unexpected direct native semantic=false response: %+v", rOff)
		}
		if countEmbed() != 0 {
			t.Fatalf("direct semantic=false must make 0 embed calls, got %d", countEmbed())
		}
		if f.fullReads != 4 {
			t.Fatalf("direct paged hydration must only fetch current page (4), got %d", f.fullReads)
		}

		// semantic omitted (default on): embeds once, hydrates only requested page.
		f.requests = nil
		f.fullReads = 0
		rOn := run(t, eng, "+ask", core.Request{Q: "needle", Limit: 3})
		if rOn.Returned != 3 || !rOn.Coverage.Approximate || countEmbed() != 1 || f.fullReads != 3 {
			t.Fatalf("unexpected direct semantic-on run: ret=%d approx=%v embeds=%d fullReads=%d", rOn.Returned, rOn.Coverage.Approximate, countEmbed(), f.fullReads)
		}

		// Non-pushable prefix filter falls back to compact metadata + scoped sparse lexical with has_id.
		f.requests = nil
		planPrefix, err := eng.Plan("+ask", core.Request{Kbs: []string{"demo"}, Q: "needle", Filters: []core.Filter{{Field: "path", Op: "prefix", Value: "file-005.md"}}})
		must(t, err)
		if planPrefix.ExecutionPath != core.ExecutionCompact || planPrefix.Lexical != core.LexicalScoped {
			t.Fatalf("expected compact scoped plan for prefix filter: %+v", planPrefix)
		}
		rScoped := run(t, eng, "+ask", core.Request{Q: "needle", Semantic: &no, Filters: []core.Filter{{Field: "path", Op: "prefix", Value: "file-005.md"}}})
		if rScoped.Returned != 1 || rScoped.Items[0].Path != "file-005.md" || countEmbed() != 0 {
			t.Fatalf("unexpected direct scoped fallback: %+v embeds=%d", rScoped, countEmbed())
		}

		// Early refusal on direct makes 0 backend/embedding calls.
		f.requests = nil
		_, err = eng.Run(ctx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "needle", RequireComplete: true}, "tester")
		code(t, err, "INCOMPLETE_RESULT")
		if len(f.requests) != 0 {
			t.Fatalf("early refusal must not call backend, got %d requests", len(f.requests))
		}
	})
}
