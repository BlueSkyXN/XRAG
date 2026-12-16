package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

// b3RunMetrics records per-stage latency, read/materialization counts, and cache bytes
// for a single query or query chain in the B3 (R09/T09) benchmark harness.
type b3RunMetrics struct {
	TotalMS             float64 `json:"total_ms"`
	SelectIndexMS       float64 `json:"select_index_ms"`
	QueryViewMS         float64 `json:"query_view_ms"`
	LexicalMS           float64 `json:"lexical_ms"`
	HydrateMS           float64 `json:"hydrate_ms"`
	PutCacheMS          float64 `json:"put_cache_ms"`
	GetCacheMS          float64 `json:"get_cache_ms"`
	ViewDocsLoaded      int     `json:"view_docs_materialized"`
	ViewChunksLoaded    int     `json:"view_chunks_materialized"`
	LexicalInputDocs    int     `json:"lexical_input_docs"`
	LexicalInputChunks  int     `json:"lexical_input_chunks"`
	CatalogRowsScanned  int     `json:"catalog_rows_scanned"`
	QueryDocsLoaded     int     `json:"query_docs_loaded"`
	StoreChunksLoaded   int     `json:"store_chunks_materialized"`
	FTSQueriesRun       int     `json:"fts_queries_run"`
	HydrateItemsCount   int     `json:"hydrate_items_count"`
	DependenciesCount   int     `json:"dependencies_count"`
	ResultCacheBytes    int     `json:"result_cache_bytes"`
	HandleCacheBytes    int     `json:"handle_cache_bytes"`
	TotalChainCacheByte int     `json:"total_chain_cache_bytes"`
	Returned            int     `json:"returned"`
	TotalValue          *int    `json:"total_value,omitempty"`
}

type b3ScenarioReport struct {
	Scenario      string       `json:"scenario"`
	ScaleDocs     int          `json:"scale_docs"`
	ScaleChunks   int          `json:"scale_chunks"`
	Warmups       int          `json:"warmups"`
	Runs          int          `json:"runs"`
	Median        b3RunMetrics `json:"median"`
	AllKBChunkMat bool         `json:"materializes_all_kb_chunks"`
	Notes         string       `json:"notes,omitempty"`
}

type b3BenchReport struct {
	Phase        string             `json:"phase"`
	TimestampUTC string             `json:"timestamp_utc"`
	SQLiteVer    string             `json:"sqlite_version"`
	Scenarios    []b3ScenarioReport `json:"scenarios"`
}

// b3Instrument wraps *store.Store to observe all core repository/compact/indexed calls
// without modifying core/ or altering execution semantics.
type b3Instrument struct {
	*store.Store
	m b3RunMetrics
}

func (w *b3Instrument) reset() { w.m = b3RunMetrics{} }

func (w *b3Instrument) addStats(st store.QueryStats) {
	w.m.CatalogRowsScanned += st.CatalogRowsScanned
	w.m.QueryDocsLoaded += st.QueryDocsLoaded
	w.m.StoreChunksLoaded += st.ChunksMaterialized
	w.m.FTSQueriesRun += st.FTSQueriesRun
}

func (w *b3Instrument) QueryView(ctx context.Context, kbs []string, refs []core.Ref, withWiki bool) (core.View, error) {
	var st store.QueryStats
	start := time.Now()
	v, err := w.Store.QueryView(store.WithQueryStats(ctx, &st), kbs, refs, withWiki)
	w.m.QueryViewMS += time.Since(start).Seconds() * 1000
	w.addStats(st)
	w.m.ViewDocsLoaded += len(v.Documents)
	for _, d := range v.Documents {
		w.m.ViewChunksLoaded += len(d.Chunks)
	}
	return v, err
}

func (w *b3Instrument) QueryViewFiltered(ctx context.Context, kbs []string, refs []core.Ref, filters []core.Filter, withWiki bool) (core.View, error) {
	var st store.QueryStats
	start := time.Now()
	v, err := w.Store.QueryViewFiltered(store.WithQueryStats(ctx, &st), kbs, refs, filters, withWiki)
	w.m.QueryViewMS += time.Since(start).Seconds() * 1000
	w.addStats(st)
	w.m.ViewDocsLoaded += len(v.Documents)
	for _, d := range v.Documents {
		w.m.ViewChunksLoaded += len(d.Chunks)
	}
	return v, err
}

func (w *b3Instrument) SelectIndex(ctx context.Context, action string, q core.Request, limit int) (core.IndexSelection, error) {
	var st store.QueryStats
	start := time.Now()
	sel, err := w.Store.SelectIndex(store.WithQueryStats(ctx, &st), action, q, limit)
	w.m.SelectIndexMS += time.Since(start).Seconds() * 1000
	w.addStats(st)
	return sel, err
}

func (w *b3Instrument) Lexical(ctx context.Context, v core.View, q string) ([]core.Ranked, error) {
	start := time.Now()
	w.m.LexicalInputDocs += len(v.Documents)
	for _, d := range v.Documents {
		w.m.LexicalInputChunks += len(d.Chunks)
	}
	rs, err := w.Store.Lexical(ctx, v, q)
	w.m.LexicalMS += time.Since(start).Seconds() * 1000
	return rs, err
}

func (w *b3Instrument) RelaxedLexical(ctx context.Context, v core.View, q string) ([]core.Ranked, error) {
	start := time.Now()
	w.m.LexicalInputDocs += len(v.Documents)
	for _, d := range v.Documents {
		w.m.LexicalInputChunks += len(d.Chunks)
	}
	rs, err := w.Store.RelaxedLexical(ctx, v, q)
	w.m.LexicalMS += time.Since(start).Seconds() * 1000
	return rs, err
}

func (w *b3Instrument) HydrateItems(ctx context.Context, items []core.Item) ([]core.Item, error) {
	start := time.Now()
	w.m.HydrateItemsCount += len(items)
	out, err := w.Store.HydrateItems(ctx, items)
	w.m.HydrateMS += time.Since(start).Seconds() * 1000
	return out, err
}

func (w *b3Instrument) PutCache(ctx context.Context, id string, v core.Cache) error {
	start := time.Now()
	raw := len(core.JSON(v))
	w.m.TotalChainCacheByte += raw
	switch v.Kind {
	case "result":
		// Record the final step's result cache JSON size and dependency count
		// (matching SPEC §8.3 single-query result JSON measurement).
		w.m.ResultCacheBytes = len(v.Data)
		var decoded struct {
			Dependencies []core.Ref `json:"dependencies"`
		}
		if json.Unmarshal(v.Data, &decoded) == nil {
			w.m.DependenciesCount = len(decoded.Dependencies)
		}
	case "handle":
		w.m.HandleCacheBytes += len(v.Data)
	}
	err := w.Store.PutCache(ctx, id, v)
	w.m.PutCacheMS += time.Since(start).Seconds() * 1000
	return err
}

func (w *b3Instrument) GetCache(ctx context.Context, id string) (core.Cache, error) {
	start := time.Now()
	c, err := w.Store.GetCache(ctx, id)
	w.m.GetCacheMS += time.Since(start).Seconds() * 1000
	return c, err
}

func b3FastPopulate(t *testing.T, s *store.Store, docs []core.Document) int {
	t.Helper()
	// Speed up synthetic corpus population in temp dir, then restore FULL synchronous
	// before any timed measurement runs so queries use exact production pragmas.
	must(t, s.DB.Do(ctx, func(c *db.Conn) error { return c.Exec("PRAGMA synchronous=OFF") }))
	defer func() {
		must(t, s.DB.Do(ctx, func(c *db.Conn) error { return c.Exec("PRAGMA synchronous=FULL") }))
	}()
	totalChunks := 0
	for _, d := range docs {
		must(t, s.Stage(ctx, d))
		must(t, s.Publish(ctx, d, store.Job{}, "", ""))
		totalChunks += len(d.Chunks)
	}
	return totalChunks
}

func b3ScaleCorpus(t *testing.T, nDocs int) (*store.Store, int, int) {
	t.Helper()
	s, _ := setup(t)
	docs := make([]core.Document, 0, nDocs)

	docs = append(docs, parsed(t, "goal.md", "---\ncategory: target\nyear: 2025\nproducts: [VSU, CORE]\n---\n# Goal\nTARGET_CODE_99 single-file target document.\n"))
	docs = append(docs, parsed(t, "target/dir_goal.md", "---\ncategory: target\nyear: 2025\nproducts: [VSU]\n---\n# Dir Goal\nDIR_TARGET_88 inside target directory.\n"))
	docs = append(docs, parsed(t, "target-old/distractor.md", "---\ncategory: distractor\nyear: 2023\nproducts: [OLD]\n---\n# Old Distractor\nDIR_TARGET_88 boundary distractor outside target prefix.\n"))
	docs = append(docs, parsed(t, "clean.md", "---\ncategory: clean\nyear: 2024\nproducts: [VSU]\n---\n# Clean\nOrdinary clean document without absent token.\n"))

	filler := nDocs - len(docs)
	for i := 0; i < filler; i++ {
		if i%2 == 0 {
			p := fmt.Sprintf("general/doc_%04d.md", i)
			body := fmt.Sprintf("---\ncategory: general\nyear: 2024\nproducts: [GEN]\n---\n# General %d\nWIDE_COMMON_TOKEN ordinary document body %d.\n", i, i)
			docs = append(docs, parsed(t, p, body))
		} else {
			p := fmt.Sprintf("archive/doc_%04d.md", i)
			body := fmt.Sprintf("---\ncategory: archive\nyear: 2023\nproducts: [ARC]\n---\n# Archive %d\nHistorical record entry %d.\n", i, i)
			docs = append(docs, parsed(t, p, body))
		}
	}
	chunks := b3FastPopulate(t, s, docs)
	return s, len(docs), chunks
}

func b3MultiChunkCorpus(t *testing.T, smallDocs, longChunks int) (*store.Store, int, int) {
	t.Helper()
	s, _ := setup(t)
	docs := make([]core.Document, 0, smallDocs+2)

	docs = append(docs, parsed(t, "goal.md", "---\ncategory: target\nyear: 2025\n---\n# Small Goal\nTARGET_CODE_99 concise target file.\n"))

	var longBody strings.Builder
	longBody.WriteString("---\ncategory: manual\nyear: 2025\n---\n# Long Manual\n")
	for i := 0; i < longChunks; i++ {
		fmt.Fprintf(&longBody, "## Section %03d\nLONG_COMMON_44 routine paragraph %d for multi-chunk long file benchmark.\n", i, i)
		if i == longChunks*3/4 {
			longBody.WriteString("LONG_NEEDLE_55 specific diagnostic code in deep section.\n")
		}
	}
	docs = append(docs, parsed(t, "long_manual.md", longBody.String()))

	for i := 0; i < smallDocs; i++ {
		p := fmt.Sprintf("notes/doc_%04d.md", i)
		body := fmt.Sprintf("---\ncategory: note\nyear: 2024\n---\n# Note %d\nRoutine note body %d.\n", i, i)
		docs = append(docs, parsed(t, p, body))
	}
	chunks := b3FastPopulate(t, s, docs)
	return s, len(docs), chunks
}

func medianFloat(xs []float64) float64 {
	cp := append([]float64(nil), xs...)
	slices.Sort(cp)
	n := len(cp)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return cp[n/2]
	}
	return (cp[n/2-1] + cp[n/2]) / 2
}

func measureB3Scenario(t *testing.T, name string, scaleDocs, scaleChunks int, warmups, runs int, notes string, fn func() b3RunMetrics) b3ScenarioReport {
	t.Helper()
	for i := 0; i < warmups; i++ {
		_ = fn()
	}
	samples := make([]b3RunMetrics, 0, runs)
	totalMS := make([]float64, 0, runs)
	selectMS := make([]float64, 0, runs)
	qvMS := make([]float64, 0, runs)
	lexMS := make([]float64, 0, runs)
	hydMS := make([]float64, 0, runs)
	putMS := make([]float64, 0, runs)
	getMS := make([]float64, 0, runs)
	for i := 0; i < runs; i++ {
		m := fn()
		samples = append(samples, m)
		totalMS = append(totalMS, m.TotalMS)
		selectMS = append(selectMS, m.SelectIndexMS)
		qvMS = append(qvMS, m.QueryViewMS)
		lexMS = append(lexMS, m.LexicalMS)
		hydMS = append(hydMS, m.HydrateMS)
		putMS = append(putMS, m.PutCacheMS)
		getMS = append(getMS, m.GetCacheMS)
	}
	med := samples[runs/2]
	med.TotalMS = medianFloat(totalMS)
	med.SelectIndexMS = medianFloat(selectMS)
	med.QueryViewMS = medianFloat(qvMS)
	med.LexicalMS = medianFloat(lexMS)
	med.HydrateMS = medianFloat(hydMS)
	med.PutCacheMS = medianFloat(putMS)
	med.GetCacheMS = medianFloat(getMS)

	return b3ScenarioReport{
		Scenario:      name,
		ScaleDocs:     scaleDocs,
		ScaleChunks:   scaleChunks,
		Warmups:       warmups,
		Runs:          runs,
		Median:        med,
		AllKBChunkMat: med.ViewChunksLoaded >= scaleChunks && scaleChunks > 1,
		Notes:         notes,
	}
}

func TestB3PushdownBenchmark(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping B3 scale benchmark in -short mode")
	}
	phase := os.Getenv("XRAG_B3_BENCH_PHASE")
	if phase == "" {
		phase = "current"
	}
	const warmups = 2
	const runs = 7
	off := false

	report := b3BenchReport{
		Phase:        phase,
		TimestampUTC: time.Now().UTC().Format(time.RFC3339),
		SQLiteVer:    db.Version(),
	}

	// 1. Scale sweep per SPEC §8.3: 100, 1,000, 3,000 docs.
	for _, nDocs := range []int{100, 1000, 3000} {
		s, totalDocs, totalChunks := b3ScaleCorpus(t, nDocs)
		inst := &b3Instrument{Store: s}
		eng := &core.Engine{Repo: inst, Mode: "server"}

		clearCache := func() {
			must(t, s.DB.Do(ctx, func(c *db.Conn) error { return c.Exec("DELETE FROM cache") }))
		}

		// 1a. Direct +ask single file (path eq goal.md)
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, fmt.Sprintf("n%d_direct_ask_single_file", nDocs), totalDocs, totalChunks, warmups, runs, "direct +ask with path eq goal.md (end-to-end FilteredCompactReader pushdown)", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "+ask", core.Request{
				Q:        "TARGET_CODE_99",
				Filters:  []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
				Limit:    1,
				Semantic: &off,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 1 || resp.Items[0].Path != "goal.md" {
				t.Fatalf("unexpected direct +ask result: %+v", resp)
			}
			if inst.m.ViewDocsLoaded != 1 || inst.m.ViewChunksLoaded != 1 || inst.m.DependenciesCount != 1 {
				t.Fatalf("direct +ask single file must not materialize full-KB chunks: %+v", inst.m)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 1b. First build single-file scope (files.tree) + +ask within scope
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, fmt.Sprintf("n%d_first_build_scope_and_ask", nDocs), totalDocs, totalChunks, warmups, runs, "files.tree(path eq goal.md, save_scope=required) + +ask(within)", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			tree := run(t, eng, "files.tree", core.Request{
				Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
				SaveScope: "required",
				Limit:     1,
			})
			resp := run(t, eng, "+ask", core.Request{
				Q:        "TARGET_CODE_99",
				Within:   tree.Handle,
				Limit:    1,
				Semantic: &off,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if tree.Handle == "" || resp.Returned != 1 || resp.Items[0].Path != "goal.md" {
				t.Fatalf("unexpected build+ask result: tree=%+v resp=%+v", tree, resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 1c. Reuse existing single-file scope handle + +ask
		clearCache()
		savedTree := run(t, eng, "files.tree", core.Request{
			Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
			SaveScope: "required",
			Limit:     1,
		})
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, fmt.Sprintf("n%d_reuse_scope_ask", nDocs), totalDocs, totalChunks, warmups, runs, "+ask(within existing single-file handle)", func() b3RunMetrics {
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "+ask", core.Request{
				Q:        "TARGET_CODE_99",
				Within:   savedTree.Handle,
				Limit:    1,
				Semantic: &off,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 1 || resp.Items[0].Path != "goal.md" {
				t.Fatalf("unexpected reuse +ask result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 1d. Direct files.tree single file (SelectIndex)
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, fmt.Sprintf("n%d_direct_tree_single_file", nDocs), totalDocs, totalChunks, warmups, runs, "files.tree with path eq goal.md (SelectIndex)", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "files.tree", core.Request{
				Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
				SaveScope: "required",
				Limit:     1,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 1 || resp.Total.Value == nil || *resp.Total.Value != 1 {
				t.Fatalf("unexpected files.tree result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 1e. Direct search.keyword single file (SelectIndex)
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, fmt.Sprintf("n%d_direct_keyword_single_file", nDocs), totalDocs, totalChunks, warmups, runs, "search.keyword with path eq goal.md (SelectIndex)", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "search.keyword", core.Request{
				Q:       "TARGET_CODE_99",
				Filters: []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
				Limit:   1,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 1 || resp.Total.Value == nil || *resp.Total.Value != 1 {
				t.Fatalf("unexpected search.keyword result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 1f. Direct search.keyword directory prefix with boundary check (target vs target-old)
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, fmt.Sprintf("n%d_direct_keyword_prefix_dir", nDocs), totalDocs, totalChunks, warmups, runs, "search.keyword with path prefix target (excludes target-old)", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "search.keyword", core.Request{
				Q:       "DIR_TARGET_88",
				Filters: []core.Filter{{Field: "path", Op: "prefix", Value: "target"}},
				Limit:   10,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 1 || resp.Items[0].Path != "target/dir_goal.md" || resp.Total.Value == nil || *resp.Total.Value != 1 {
				t.Fatalf("prefix boundary failed: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 1g. Direct store QueryViewFiltered single file (vs unfiltered QueryView baseline!)
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, fmt.Sprintf("n%d_store_query_view_single_file", nDocs), totalDocs, totalChunks, warmups, runs, "store.QueryViewFiltered(path eq goal.md) vs before unfiltered QueryView", func() b3RunMetrics {
			var st store.QueryStats
			start := time.Now()
			v, err := s.QueryViewFiltered(store.WithQueryStats(ctx, &st), []string{"demo"}, nil, []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}}, false)
			must(t, err)
			ms := time.Since(start).Seconds() * 1000
			if len(v.Documents) != 1 || v.Documents[0].Path != "goal.md" {
				t.Fatalf("unexpected QueryViewFiltered result: %+v", v.Documents)
			}
			chunks := 0
			for _, d := range v.Documents {
				chunks += len(d.Chunks)
			}
			return b3RunMetrics{
				TotalMS:            ms,
				QueryViewMS:        ms,
				ViewDocsLoaded:     len(v.Documents),
				ViewChunksLoaded:   chunks,
				CatalogRowsScanned: st.CatalogRowsScanned,
				QueryDocsLoaded:    st.QueryDocsLoaded,
				StoreChunksLoaded:  st.ChunksMaterialized,
				DependenciesCount:  len(v.Documents),
			}
		}))

		// 1h. Direct store QueryViewFiltered directory prefix (target vs target-old)
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, fmt.Sprintf("n%d_store_query_view_prefix_dir", nDocs), totalDocs, totalChunks, warmups, runs, "store.QueryViewFiltered(path prefix target, excludes target-old)", func() b3RunMetrics {
			var st store.QueryStats
			start := time.Now()
			v, err := s.QueryViewFiltered(store.WithQueryStats(ctx, &st), []string{"demo"}, nil, []core.Filter{{Field: "path", Op: "prefix", Value: "target"}}, false)
			must(t, err)
			ms := time.Since(start).Seconds() * 1000
			if len(v.Documents) != 1 || v.Documents[0].Path != "target/dir_goal.md" {
				t.Fatalf("unexpected prefix QueryViewFiltered result: %+v", v.Documents)
			}
			chunks := 0
			for _, d := range v.Documents {
				chunks += len(d.Chunks)
			}
			return b3RunMetrics{
				TotalMS:            ms,
				QueryViewMS:        ms,
				ViewDocsLoaded:     len(v.Documents),
				ViewChunksLoaded:   chunks,
				CatalogRowsScanned: st.CatalogRowsScanned,
				QueryDocsLoaded:    st.QueryDocsLoaded,
				StoreChunksLoaded:  st.ChunksMaterialized,
				DependenciesCount:  len(v.Documents),
			}
		}))
	}

	// 2. Wide filter & zero-match cases at N = 1,000 docs.
	{
		s, totalDocs, totalChunks := b3ScaleCorpus(t, 1000)
		inst := &b3Instrument{Store: s}
		eng := &core.Engine{Repo: inst, Mode: "server"}
		clearCache := func() {
			must(t, s.DB.Do(ctx, func(c *db.Conn) error { return c.Exec("DELETE FROM cache") }))
		}

		// 2a. Wide filter: path prefix general (~50% = 498 docs), files.tree
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "wide_n1000_tree_prefix_50pct", totalDocs, totalChunks, warmups, runs, "wide files.tree path prefix general (~50% corpus)", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "files.tree", core.Request{
				Filters:   []core.Filter{{Field: "path", Op: "prefix", Value: "general"}},
				Limit:     10,
				SaveScope: "auto",
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 10 || resp.Total.Value == nil || *resp.Total.Value != 498 {
				t.Fatalf("unexpected wide tree prefix result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 2b. Wide filter: fields.category eq general (~50% = 498 docs), search.keyword
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "wide_n1000_keyword_field_50pct", totalDocs, totalChunks, warmups, runs, "wide search.keyword fields.category eq general (~50% corpus)", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "search.keyword", core.Request{
				Q:       "WIDE_COMMON_TOKEN",
				Filters: []core.Filter{{Field: "fields.category", Op: "eq", Value: "general"}},
				Limit:   10,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 10 || resp.Total.Value == nil || *resp.Total.Value != 498 {
				t.Fatalf("unexpected wide keyword field result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 2c. Wide filter: fields.category eq general (~50% = 498 docs), +ask
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "wide_n1000_ask_field_50pct", totalDocs, totalChunks, warmups, runs, "wide +ask fields.category eq general (~50% corpus)", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "+ask", core.Request{
				Q:        "WIDE_COMMON_TOKEN",
				Filters:  []core.Filter{{Field: "fields.category", Op: "eq", Value: "general"}},
				Limit:    10,
				Semantic: &off,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 10 {
				t.Fatalf("unexpected wide +ask result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 2c-store. Wide filter at store layer: QueryViewFiltered(fields.category eq general)
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "wide_n1000_store_query_view_field_50pct", totalDocs, totalChunks, warmups, runs, "store.QueryViewFiltered(fields.category eq general, ~50% corpus)", func() b3RunMetrics {
			var st store.QueryStats
			start := time.Now()
			v, err := s.QueryViewFiltered(store.WithQueryStats(ctx, &st), []string{"demo"}, nil, []core.Filter{{Field: "fields.category", Op: "eq", Value: "general"}}, false)
			must(t, err)
			ms := time.Since(start).Seconds() * 1000
			if len(v.Documents) != 498 {
				t.Fatalf("expected 498 docs, got %d", len(v.Documents))
			}
			chunks := 0
			for _, d := range v.Documents {
				chunks += len(d.Chunks)
			}
			return b3RunMetrics{
				TotalMS:            ms,
				QueryViewMS:        ms,
				ViewDocsLoaded:     len(v.Documents),
				ViewChunksLoaded:   chunks,
				CatalogRowsScanned: st.CatalogRowsScanned,
				QueryDocsLoaded:    st.QueryDocsLoaded,
				StoreChunksLoaded:  st.ChunksMaterialized,
				DependenciesCount:  len(v.Documents),
			}
		}))

		// 2d. Zero-match keyword in existing file (MUST preserve clean.md dependency!)
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "zero_n1000_keyword_in_existing_file", totalDocs, totalChunks, warmups, runs, "zero-match search.keyword in clean.md (must retain clean.md dependency)", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "search.keyword", core.Request{
				Q:       "ABSENT_ZERO_TOKEN_77",
				Filters: []core.Filter{{Field: "path", Op: "eq", Value: "clean.md"}},
				Limit:   10,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 0 || resp.Total.Value == nil || *resp.Total.Value != 0 || inst.m.DependenciesCount != 1 {
				t.Fatalf("unexpected zero-match keyword result or lost dependency: resp=%+v deps=%d", resp, inst.m.DependenciesCount)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 2e. Zero-match files.tree on missing path
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "zero_n1000_tree_missing_path", totalDocs, totalChunks, warmups, runs, "zero-match files.tree path eq does_not_exist.md", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "files.tree", core.Request{
				Filters: []core.Filter{{Field: "path", Op: "eq", Value: "does_not_exist.md"}},
				Limit:   10,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 0 || resp.Total.Value == nil || *resp.Total.Value != 0 {
				t.Fatalf("unexpected zero-match tree result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 2f. Zero-match files.tree on existing field with unmatched value
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "zero_n1000_tree_unmatched_field", totalDocs, totalChunks, warmups, runs, "zero-match files.tree fields.category eq nonexistent_val", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "files.tree", core.Request{
				Filters: []core.Filter{{Field: "fields.category", Op: "eq", Value: "nonexistent_val"}},
				Limit:   10,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 0 || resp.Total.Value == nil || *resp.Total.Value != 0 {
				t.Fatalf("unexpected zero-match field tree result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 2g. Zero-match +ask in existing file
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "zero_n1000_ask_in_existing_file", totalDocs, totalChunks, warmups, runs, "zero-match +ask in clean.md", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "+ask", core.Request{
				Q:        "ABSENT_ZERO_TOKEN_77",
				Filters:  []core.Filter{{Field: "path", Op: "eq", Value: "clean.md"}},
				Limit:    10,
				Semantic: &off,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 0 {
				t.Fatalf("unexpected zero-match +ask result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 2h. Zero-match QueryViewFiltered on missing path
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "zero_n1000_store_query_view_missing_path", totalDocs, totalChunks, warmups, runs, "store.QueryViewFiltered(path eq does_not_exist.md)", func() b3RunMetrics {
			var st store.QueryStats
			start := time.Now()
			v, err := s.QueryViewFiltered(store.WithQueryStats(ctx, &st), []string{"demo"}, nil, []core.Filter{{Field: "path", Op: "eq", Value: "does_not_exist.md"}}, false)
			must(t, err)
			ms := time.Since(start).Seconds() * 1000
			if len(v.Documents) != 0 {
				t.Fatalf("expected 0 docs, got %d", len(v.Documents))
			}
			return b3RunMetrics{
				TotalMS:            ms,
				QueryViewMS:        ms,
				CatalogRowsScanned: st.CatalogRowsScanned,
				QueryDocsLoaded:    st.QueryDocsLoaded,
				StoreChunksLoaded:  st.ChunksMaterialized,
			}
		}))
	}

	// 3. Multi-chunk long file (500 small docs + 1 goal.md + 1 200-chunk long_manual.md = 502 docs, 702 chunks).
	{
		s, totalDocs, totalChunks := b3MultiChunkCorpus(t, 500, 200)
		inst := &b3Instrument{Store: s}
		eng := &core.Engine{Repo: inst, Mode: "server"}
		clearCache := func() {
			must(t, s.DB.Do(ctx, func(c *db.Conn) error { return c.Exec("DELETE FROM cache") }))
		}

		// 3a. Direct +ask targeting the 200-chunk long file
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "multichunk_direct_ask_long_file", totalDocs, totalChunks, warmups, runs, "direct +ask targeting 200-chunk long_manual.md", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "+ask", core.Request{
				Q:        "LONG_NEEDLE_55",
				Filters:  []core.Filter{{Field: "path", Op: "eq", Value: "long_manual.md"}},
				Limit:    1,
				Semantic: &off,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 1 || resp.Items[0].Path != "long_manual.md" {
				t.Fatalf("unexpected multichunk long +ask result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 3b. First build scope + +ask targeting 200-chunk long file
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "multichunk_first_build_and_ask_long", totalDocs, totalChunks, warmups, runs, "files.tree(long_manual.md) + +ask(within)", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			tree := run(t, eng, "files.tree", core.Request{
				Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "long_manual.md"}},
				SaveScope: "required",
				Limit:     1,
			})
			resp := run(t, eng, "+ask", core.Request{
				Q:        "LONG_NEEDLE_55",
				Within:   tree.Handle,
				Limit:    1,
				Semantic: &off,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 1 || resp.Items[0].Path != "long_manual.md" {
				t.Fatalf("unexpected multichunk build+ask result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 3c. Direct search.keyword targeting 200-chunk long file (with per_file=1)
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "multichunk_keyword_long_per_file", totalDocs, totalChunks, warmups, runs, "search.keyword LONG_COMMON_44 on 200-chunk long_manual.md with per_file=1", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "search.keyword", core.Request{
				Q:       "LONG_COMMON_44",
				Filters: []core.Filter{{Field: "path", Op: "eq", Value: "long_manual.md"}},
				PerFile: 1,
				Limit:   1,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 1 || resp.Total.Value == nil || *resp.Total.Value != 200 {
				t.Fatalf("unexpected multichunk keyword per_file result: %+v", resp)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 3d. Direct +ask targeting small goal.md alongside 200-chunk long_manual.md
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "multichunk_direct_ask_small_file", totalDocs, totalChunks, warmups, runs, "direct +ask targeting 1-chunk goal.md alongside 200-chunk long_manual.md", func() b3RunMetrics {
			clearCache()
			inst.reset()
			start := time.Now()
			resp := run(t, eng, "+ask", core.Request{
				Q:        "TARGET_CODE_99",
				Filters:  []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
				Limit:    1,
				Semantic: &off,
			})
			inst.m.TotalMS = time.Since(start).Seconds() * 1000
			if resp.Returned != 1 || resp.Items[0].Path != "goal.md" {
				t.Fatalf("unexpected multichunk small +ask result: %+v", resp)
			}
			if inst.m.ViewDocsLoaded != 1 || inst.m.ViewChunksLoaded != 1 {
				t.Fatalf("direct +ask on small goal.md must not materialize 200-chunk long_manual.md: %+v", inst.m)
			}
			inst.m.Returned = resp.Returned
			inst.m.TotalValue = resp.Total.Value
			return inst.m
		}))

		// 3e. Store QueryViewFiltered targeting small goal.md (proves 200-chunk long_manual.md is never materialized)
		report.Scenarios = append(report.Scenarios, measureB3Scenario(t, "multichunk_store_query_view_small_file", totalDocs, totalChunks, warmups, runs, "store.QueryViewFiltered(path eq goal.md) avoids 200-chunk long_manual.md", func() b3RunMetrics {
			var st store.QueryStats
			start := time.Now()
			v, err := s.QueryViewFiltered(store.WithQueryStats(ctx, &st), []string{"demo"}, nil, []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}}, false)
			must(t, err)
			ms := time.Since(start).Seconds() * 1000
			if len(v.Documents) != 1 || len(v.Documents[0].Chunks) != 1 {
				t.Fatalf("expected 1 doc / 1 chunk, got %+v", v.Documents)
			}
			return b3RunMetrics{
				TotalMS:            ms,
				QueryViewMS:        ms,
				ViewDocsLoaded:     1,
				ViewChunksLoaded:   1,
				CatalogRowsScanned: st.CatalogRowsScanned,
				QueryDocsLoaded:    st.QueryDocsLoaded,
				StoreChunksLoaded:  st.ChunksMaterialized,
				DependenciesCount:  1,
			}
		}))
	}

	// Print a readable summary table.
	t.Logf("=== B3 Benchmark Report (phase=%s, sqlite=%s) ===", report.Phase, report.SQLiteVer)
	t.Logf("%-40s | %5s | %6s | %8s | %7s | %7s | %7s | %4s | %5s | %6s | %4s | %5s | %8s | %8s | %s",
		"scenario", "docs", "chunks", "total_ms", "sel_ms", "qv_ms", "lex_ms", "catR", "qdLd", "v_chks", "ftsQ", "deps", "res_B", "chain_B", "all_kb_chks")
	for _, sc := range report.Scenarios {
		m := sc.Median
		t.Logf("%-40s | %5d | %6d | %8.3f | %7.3f | %7.3f | %7.3f | %4d | %5d | %6d | %4d | %5d | %8d | %8d | %v",
			sc.Scenario, sc.ScaleDocs, sc.ScaleChunks, m.TotalMS, m.SelectIndexMS, m.QueryViewMS, m.LexicalMS,
			m.CatalogRowsScanned, m.QueryDocsLoaded, m.ViewChunksLoaded, m.FTSQueriesRun, m.DependenciesCount, m.ResultCacheBytes, m.TotalChainCacheByte, sc.AllKBChunkMat)
	}

	if outPath := os.Getenv("XRAG_B3_BENCH_REPORT"); outPath != "" {
		must(t, os.MkdirAll(filepath.Dir(outPath), 0755))
		b, err := json.MarshalIndent(report, "", "  ")
		must(t, err)
		must(t, os.WriteFile(outPath, b, 0600))
		t.Logf("wrote JSON benchmark report to %s", outPath)
	}
}

// TestB3EndToEndPushdownAndWithdrawalInvariants verifies that SelectIndex pushdown
// preserves A1 truncation ordering, A2a per_file scope classification, and A2c/T04
// zero-match dependency archival & corpus withdrawal invalidation.
func TestB3EndToEndPushdownAndWithdrawalInvariants(t *testing.T) {
	s, _ := setup(t)
	inst := &b3Instrument{Store: s}
	e := &core.Engine{Repo: inst, Mode: "server"}

	// Populate directory boundary + metadata + zero-match corpus.
	pub(t, s, "target/a.md", "---\nstatus: done\nyear: 2025\n---\n# Target A\nSHARED_KEY alpha\n")
	pub(t, s, "target/b.md", "---\nstatus: open\nyear: 2025\n---\n# Target B\nSHARED_KEY beta\n")
	pub(t, s, "target-old/c.md", "---\nstatus: done\nyear: 2025\n---\n# Old C\nSHARED_KEY gamma\n")
	for i := 0; i < 40; i++ {
		pub(t, s, fmt.Sprintf("noise/n%02d.md", i), "---\nstatus: done\nyear: 2024\n---\n# Noise\nSHARED_KEY SHARED_KEY SHARED_KEY\n")
	}

	// 1. Directory prefix + metadata filter executes before limit=1 truncation and scans ONLY target/ rows.
	inst.reset()
	res := run(t, e, "search.keyword", core.Request{
		Q: "SHARED_KEY",
		Filters: []core.Filter{
			{Field: "path", Op: "prefix", Value: "target"},
			{Field: "fields.status", Op: "eq", Value: "done"},
		},
		Limit: 1,
	})
	if res.Returned != 1 || res.Items[0].Path != "target/a.md" || res.Total.Value == nil || *res.Total.Value != 1 {
		t.Fatalf("prefix+field filter failed: %+v", res)
	}
	if inst.m.CatalogRowsScanned != 1 || inst.m.FTSQueriesRun != 1 {
		t.Fatalf("expected SQL pushdown to scan 1 catalog row and 1 FTS query, got %+v", inst.m)
	}

	// 2. Zero-match keyword inside directory prefix MUST keep BOTH target/a.md and target/b.md
	// as dependencies (and NOT target-old/c.md), so withdrawing target/b.md blocks archived Knowledge
	// and invalidates ReadEvidence!
	inst.reset()
	zeroDir := run(t, e, "search.keyword", core.Request{
		Q:       "ABSENT_DIR_TOKEN_XYZ",
		Filters: []core.Filter{{Field: "path", Op: "prefix", Value: "target"}},
	})
	if zeroDir.Total.Value == nil || *zeroDir.Total.Value != 0 || !zeroDir.Total.CalculationComplete {
		t.Fatalf("expected exact 0 in target/: %+v", zeroDir.Total)
	}
	if inst.m.CatalogRowsScanned != 2 || inst.m.DependenciesCount != 2 || inst.m.FTSQueriesRun != 1 {
		t.Fatalf("zero-match prefix must scan/depend on exactly 2 target/ files, got %+v", inst.m)
	}

	actor := store.WithActor(ctx, "tester")
	kZero, err := s.SaveKnowledge(actor, store.Knowledge{
		KB:    "demo",
		Title: "Zero in target/",
		Body:  "Confirmed 0 chunks in target/ directory.",
		Refs:  []string{zeroDir.SummaryRef},
	})
	must(t, err)
	b := build.Builder{Store: s}
	j := claim(t, s, "publish", map[string]any{"id": kZero.ID, "revision": kZero.Draft})
	pubRes, err := b.RunPublish(ctx, j)
	must(t, err)
	must(t, s.Finish(ctx, j, pubRes, nil))

	// Withdrawing target/b.md MUST block kZero AND invalidate summary_ref readback.
	must(t, s.Withdraw(ctx, "demo", "target/b.md"))
	gotK, err := s.Knowledge(ctx, kZero.ID, "")
	must(t, err)
	if gotK.State != "blocked" {
		t.Fatalf("withdrawing inspected zero-match prefix dependency must block derived knowledge: %+v", gotK)
	}
	_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: zeroDir.SummaryRef}, "tester")
	code(t, err, "REF_WITHDRAWN")

	// 3. Direct +ask end-to-end single-file pushdown: materializes 1 doc/1 chunk,
	// writes 1 dep, preserves known-field vs unknown-field validation across full KB,
	// and preserves B2 per-KB execution recording.
	pub(t, s, "target/only_field_elsewhere.md", "---\nonly_elsewhere: yes\n---\n# Elsewhere\nSHARED_KEY\n")
	off := false
	inst.reset()
	askRes := run(t, e, "+ask", core.Request{
		Q:        "SHARED_KEY",
		Filters:  []core.Filter{{Field: "path", Op: "eq", Value: "target/a.md"}},
		Limit:    1,
		Semantic: &off,
	})
	if askRes.Returned != 1 || askRes.Items[0].Path != "target/a.md" {
		t.Fatalf("direct +ask single-file pushdown failed: %+v", askRes)
	}
	if inst.m.ViewDocsLoaded != 1 || inst.m.ViewChunksLoaded != 1 || inst.m.DependenciesCount != 1 {
		t.Fatalf("direct +ask single-file must materialize 1 doc/1 chunk and 1 dep: %+v", inst.m)
	}
	if _, ok := askRes.Strategy["by_kb"]; !ok {
		t.Fatalf("expected B2 strategy.by_kb to remain populated: %+v", askRes.Strategy)
	}

	// Known field present on another file (not target/a.md) -> 0 hits (NOT FILTER_UNSUPPORTED).
	inst.reset()
	zeroKnown := run(t, e, "+ask", core.Request{
		Q: "SHARED_KEY",
		Filters: []core.Filter{
			{Field: "path", Op: "eq", Value: "target/a.md"},
			{Field: "fields.only_elsewhere", Op: "eq", Value: "yes"},
		},
		Semantic: &off,
	})
	if zeroKnown.Returned != 0 || inst.m.ViewDocsLoaded != 0 {
		t.Fatalf("expected 0 hits / 0 loaded docs for known field absent on target/a.md: resp=%+v stats=%+v", zeroKnown, inst.m)
	}

	// Truly unknown field combined with single-file filter -> FILTER_UNSUPPORTED.
	_, err = e.Run(ctx, "+ask", core.Request{
		Kbs: []string{"demo"},
		Q:   "SHARED_KEY",
		Filters: []core.Filter{
			{Field: "path", Op: "eq", Value: "target/a.md"},
			{Field: "fields.truly_unknown_b3", Op: "eq", Value: "x"},
		},
		Semantic: &off,
	}, "tester")
	code(t, err, "FILTER_UNSUPPORTED")

	// 4. Filtered-to-zero exact query inside a saved within handle MUST preserve
	// upstream handle dependencies so withdrawing a handle member blocks derived Knowledge!
	pub(t, s, "within_scope/x.md", "---\nstatus: open\n---\n# X\nWITHIN_ZERO_TEST\n")
	treeH := run(t, e, "files.tree", core.Request{
		Filters:   []core.Filter{{Field: "path", Op: "prefix", Value: "within_scope"}},
		SaveScope: "required",
	})
	inst.reset()
	zeroWithin := run(t, e, "files.tree", core.Request{
		Within:  treeH.Handle,
		Filters: []core.Filter{{Field: "fields.status", Op: "eq", Value: "closed"}},
	})
	if zeroWithin.Total.Value == nil || *zeroWithin.Total.Value != 0 || !zeroWithin.Total.CalculationComplete {
		t.Fatalf("expected exact 0 in filtered within tree: %+v", zeroWithin.Total)
	}
	if inst.m.ViewDocsLoaded != 0 || inst.m.DependenciesCount != 1 {
		t.Fatalf("filtered-to-zero within tree must load 0 query_documents yet retain 1 upstream handle dep: %+v", inst.m)
	}
	kWithinZero, err := s.SaveKnowledge(actor, store.Knowledge{
		KB:    "demo",
		Title: "Zero closed in within_scope",
		Body:  "Confirmed 0 closed files inside saved handle.",
		Refs:  []string{zeroWithin.SummaryRef},
	})
	must(t, err)
	j2 := claim(t, s, "publish", map[string]any{"id": kWithinZero.ID, "revision": kWithinZero.Draft})
	pubRes2, err := b.RunPublish(ctx, j2)
	must(t, err)
	must(t, s.Finish(ctx, j2, pubRes2, nil))
	must(t, s.Withdraw(ctx, "demo", "within_scope/x.md"))
	gotKW, err := s.Knowledge(ctx, kWithinZero.ID, "")
	must(t, err)
	if gotKW.State != "blocked" {
		t.Fatalf("withdrawing upstream within handle member must block filtered-to-zero derived knowledge: %+v", gotKW)
	}
	_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: zeroWithin.SummaryRef}, "tester")
	code(t, err, "REF_WITHDRAWN")
}

// supersetFilteredStore simulates a FilteredCompactReader that does NOT push down all
// predicates (returns unfiltered QueryView) to prove Engine.Run still evaluates every
// non-pushed-down predicate before candidate truncation (A1/R01).
type supersetFilteredStore struct{ *store.Store }

func (s supersetFilteredStore) QueryViewFiltered(ctx context.Context, kbs []string, refs []core.Ref, _ []core.Filter, withWiki bool) (core.View, error) {
	return s.Store.QueryView(ctx, kbs, refs, withWiki)
}

func TestB3NonPushedDownPredicateStillExecutesBeforeTruncation(t *testing.T) {
	s, _ := setup(t)
	var noise strings.Builder
	noise.WriteString("---\nkind_tag: distractor\n---\n# Noise\n")
	for i := 0; i < 501; i++ {
		fmt.Fprintf(&noise, "## N%03d\npump42 pump42 pump42 pump42 pump42\n", i)
	}
	pub(t, s, "noise.md", noise.String())
	pub(t, s, "goal.md", "---\nkind_tag: target\n---\n# Goal\npump42 "+strings.Repeat("ordinary ", 55)+"\n")

	off := false
	eng := &core.Engine{Repo: supersetFilteredStore{s}, Mode: "server"}
	resp := run(t, eng, "+ask", core.Request{
		Q:        "pump42",
		Filters:  []core.Filter{{Field: "fields.kind_tag", Op: "eq", Value: "target"}},
		Limit:    1,
		Semantic: &off,
	})
	if resp.Returned != 1 || resp.Items[0].Path != "goal.md" {
		t.Fatalf("non-pushed-down predicate failed before truncation: %+v", resp)
	}
}
