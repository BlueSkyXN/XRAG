package tests

import (
	"bytes"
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
	"github.com/BlueSkyXN/XRAG/internal/server"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func findRoute(t *testing.T, ex core.KBExecution, name string) core.RouteExecution {
	t.Helper()
	for _, rt := range ex.Routes {
		if rt.Route == name {
			return rt
		}
	}
	t.Fatalf("route %q not found in KBExecution %+v", name, ex)
	return core.RouteExecution{}
}

// B2 Step 3 / T08 tests: verify per-KB execution explanation across single-KB,
// multi-KB (executed + skipped + failed), semantic=false + independent rerank,
// external+within refusal, Diagnose (including insufficient_record and never
// inferring "no match" from absent stage IDs), DirectGroup, CLI table, and MCP consumers.
func TestB2Step3ExecutionExplanationAcrossModesAndConsumers(t *testing.T) {
	var okEmbedCalls atomic.Int32
	var okRerankCalls atomic.Int32
	okModel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/embeddings"):
			okEmbedCalls.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}],"usage":{"prompt_tokens":2,"total_tokens":2}}`))
		case strings.HasSuffix(r.URL.Path, "/rerank"):
			okRerankCalls.Add(1)
			var rr struct {
				Documents []string `json:"documents"`
			}
			_ = json.NewDecoder(r.Body).Decode(&rr)
			results := make([]map[string]any, 0, len(rr.Documents))
			for i := range rr.Documents {
				results = append(results, map[string]any{"index": i, "relevance_score": float64(len(rr.Documents)-i) / float64(len(rr.Documents)+1)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results, "usage": map[string]any{"prompt_tokens": 4, "completion_tokens": 1}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer okModel.Close()

	var failEmbedCalls atomic.Int32
	failModel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failEmbedCalls.Add(1)
		http.Error(w, "upstream embedding down", http.StatusServiceUnavailable)
	}))
	defer failModel.Close()

	var extCalls atomic.Int32
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
	}))
	defer extSrv.Close()

	s, _ := setup(t)
	must(t, s.CreateKB(ctx, "kb_exec", "Executed KB"))
	must(t, s.CreateKB(ctx, "kb_skip", "Skipped KB"))
	must(t, s.CreateKB(ctx, "kb_fail", "Failed KB"))

	okEmbedEp := adapters.Endpoint{URL: okModel.URL, Model: "embed-ok", Dimension: 2, Revision: "v1"}
	okRerankEp := adapters.Endpoint{URL: okModel.URL, Model: "rerank-ok"}
	failEmbedEp := adapters.Endpoint{URL: failModel.URL, Model: "embed-fail", Dimension: 2, Revision: "v1"}
	extCfg := adapters.ExternalConfig{ID: "peer1", URL: extSrv.URL, Kbs: []string{"remote"}}

	pubInKB(t, s, "kb_exec", "exec.md", "# Exec\n\nEXPLAINTOKEN appears in kb_exec.\n", &okEmbedEp, []float64{1, 0})
	pubInKB(t, s, "kb_skip", "skip.md", "# Skip\n\nEXPLAINTOKEN appears in kb_skip.\n", nil, nil)
	pubInKB(t, s, "kb_fail", "fail.md", "# Fail\n\nEXPLAINTOKEN appears in kb_fail.\n", &failEmbedEp, []float64{1, 0})

	_, err := s.SetKBSettings(ctx, "kb_exec", store.KBSettings{
		Providers: &adapters.Config{Embedding: &okEmbedEp, Rerank: &okRerankEp, External: []adapters.ExternalConfig{extCfg}},
	}, 0)
	must(t, err)
	_, err = s.SetKBSettings(ctx, "kb_fail", store.KBSettings{
		Providers: &adapters.Config{Embedding: &failEmbedEp},
	}, 0)
	must(t, err)
	b := &build.Builder{Store: s}

	okEmbedCalls.Store(0)
	okRerankCalls.Store(0)
	failEmbedCalls.Store(0)

	key, err := s.CreateKey(ctx, "b2-step3-admin", "admin", []string{"demo", "kb_exec", "kb_skip", "kb_fail"})
	must(t, err)
	principal, err := s.Authenticate(ctx, key)
	must(t, err)
	app := server.New(s, b, nil)
	ts := httptest.NewServer(app)
	defer ts.Close()

	keyFile := filepath.Join(t.TempDir(), "api.key")
	must(t, os.WriteFile(keyFile, []byte(key), 0600))
	cfgFile := filepath.Join(t.TempDir(), "client.json")
	cliBase := []string{"--config", cfgFile, "--server", ts.URL, "--key-file", keyFile}

	// 1. Single-KB: semantic=false with independent rerank=true (T08), plus Diagnose per_file execution_status.
	t.Run("single_kb_semantic_off_with_independent_rerank", func(t *testing.T) {
		okEmbedCalls.Store(0)
		okRerankCalls.Store(0)
		resAny, err := app.Execute(ctx, principal, "+ask", []byte(`{"kbs":["kb_exec"],"q":"EXPLAINTOKEN","semantic":false,"rerank":true,"trace":true}`))
		must(t, err)
		resp := resAny.(core.Response)
		if okEmbedCalls.Load() != 0 || okRerankCalls.Load() != 1 {
			t.Fatalf("expected 0 embed calls and 1 rerank call, got embed=%d rerank=%d", okEmbedCalls.Load(), okRerankCalls.Load())
		}
		if resp.Strategy["semantic"] != false || resp.Strategy["rerank"] != true {
			t.Fatalf("unexpected strategy flags: %+v", resp.Strategy)
		}
		for _, st := range resp.Trace {
			if st.Stage == "semantic" {
				t.Fatalf("semantic stage must not appear when semantic=false: %+v", resp.Trace)
			}
		}
		ex, ok := core.ExtractKBExecution(resp.Strategy, "kb_exec")
		if !ok || ex.Status != core.ExecStatusExecuted {
			t.Fatalf("expected executed kb_exec summary, got ok=%v %+v", ok, ex)
		}
		if !ex.Capabilities["semantic"] || !ex.Capabilities["rerank"] {
			t.Fatalf("expected semantic+rerank capabilities recorded: %+v", ex.Capabilities)
		}
		if rt := findRoute(t, ex, "keyword"); rt.Status != core.ExecStatusExecuted || rt.Count == nil || *rt.Count != 1 {
			t.Fatalf("unexpected keyword route: %+v", rt)
		}
		if rt := findRoute(t, ex, "semantic"); rt.Status != core.ExecStatusSkipped || rt.Reason != "explicit_off" {
			t.Fatalf("expected semantic skipped:explicit_off, got %+v", rt)
		}
		if rt := findRoute(t, ex, "rerank"); rt.Status != core.ExecStatusExecuted || rt.Count == nil || *rt.Count != 1 {
			t.Fatalf("expected rerank executed, got %+v", rt)
		}
		diag, err := s.Diagnose(ctx, principal, resp.QueryID, "kb_exec", "exec.md", "EXPLAINTOKEN")
		must(t, err)
		foundPerFile := false
		for _, st := range diag["stages"].([]map[string]any) {
			if st["stage"] == "per_file" {
				foundPerFile = true
				if st["execution_status"] != core.ExecStatusExecuted || st["ids_complete"] != true || st["status"] != "observed" {
					t.Fatalf("Diagnose per_file stage must report execution_status=executed and observed: %+v", st)
				}
			}
		}
		if !foundPerFile {
			t.Fatalf("Diagnose missing per_file stage: %+v", diag["stages"])
		}
	})

	// 2. Multi-KB mixed capabilities (executed + skipped) without failures.
	t.Run("multi_kb_executed_and_skipped", func(t *testing.T) {
		okEmbedCalls.Store(0)
		resAny, err := app.Execute(ctx, principal, "+ask", []byte(`{"kbs":["kb_exec","kb_skip"],"q":"EXPLAINTOKEN","trace":true}`))
		must(t, err)
		resp := resAny.(core.Response)
		if resp.Coverage.ExecutionPartial {
			t.Fatalf("mixed configured/unconfigured semantic must not be partial when configured KB succeeds: %+v", resp.Coverage)
		}
		if okEmbedCalls.Load() != 1 {
			t.Fatalf("expected 1 embed call for kb_exec, got %d", okEmbedCalls.Load())
		}
		exExec, ok := core.ExtractKBExecution(resp.Strategy, "kb_exec")
		if !ok || exExec.Status != core.ExecStatusExecuted || !exExec.Capabilities["semantic"] {
			t.Fatalf("unexpected kb_exec execution: ok=%v %+v", ok, exExec)
		}
		if rt := findRoute(t, exExec, "semantic"); rt.Status != core.ExecStatusExecuted {
			t.Fatalf("kb_exec semantic must be executed, got %+v", rt)
		}
		exSkip, ok := core.ExtractKBExecution(resp.Strategy, "kb_skip")
		if !ok || exSkip.Status != core.ExecStatusExecuted || exSkip.Capabilities["semantic"] {
			t.Fatalf("unexpected kb_skip execution: ok=%v %+v", ok, exSkip)
		}
		if rt := findRoute(t, exSkip, "semantic"); rt.Status != core.ExecStatusSkipped || rt.Reason != "not_configured" {
			t.Fatalf("kb_skip semantic must be skipped:not_configured, got %+v", rt)
		}
		if !strings.Contains(strings.Join(resp.Notes, "\n"), "semantic skipped for kb_skip: not_configured") {
			t.Fatalf("expected note explaining skipped kb_skip semantic, got %+v", resp.Notes)
		}

		// Semantic-only query across kb_exec and kb_skip gives KB-level executed vs skipped.
		semOnly, err := app.Execute(ctx, principal, "search.semantic", []byte(`{"kbs":["kb_exec","kb_skip"],"q":"EXPLAINTOKEN"}`))
		must(t, err)
		semResp := semOnly.(core.Response)
		semExec, _ := core.ExtractKBExecution(semResp.Strategy, "kb_exec")
		semSkip, _ := core.ExtractKBExecution(semResp.Strategy, "kb_skip")
		if semExec.Status != core.ExecStatusExecuted || semSkip.Status != core.ExecStatusSkipped {
			t.Fatalf("expected kb_exec=executed and kb_skip=skipped for search.semantic, got %+v / %+v", semExec, semSkip)
		}

		// Filtered multi-KB where BOTH KBs have embeddings & published vectors, but filter leaves
		// 0 in-scope documents in kb_exec2: must report skipped:no_candidates (NOT no_vector_projection).
		must(t, s.CreateKB(ctx, "kb_exec2", "Executed KB 2"))
		pubInKB(t, s, "kb_exec2", "only-in-kb2.md", "# KB2\n\nEXPLAINTOKEN appears in kb_exec2.\n", &okEmbedEp, []float64{1, 0})
		_, err = s.SetKBSettings(ctx, "kb_exec2", store.KBSettings{
			Providers: &adapters.Config{Embedding: &okEmbedEp},
		}, 0)
		must(t, err)
		keyAll, err := s.CreateKey(ctx, "b2-step3-filtered", "admin", []string{"kb_exec", "kb_exec2"})
		must(t, err)
		pAll, err := s.Authenticate(ctx, keyAll)
		must(t, err)
		filteredAny, err := app.Execute(ctx, pAll, "+ask", []byte(`{"kbs":["kb_exec","kb_exec2"],"q":"EXPLAINTOKEN","filters":[{"field":"path","op":"eq","value":"exec.md"}],"trace":true}`))
		must(t, err)
		filteredResp := filteredAny.(core.Response)
		ex2, ok := core.ExtractKBExecution(filteredResp.Strategy, "kb_exec2")
		if !ok {
			t.Fatalf("missing kb_exec2 execution summary: %+v", filteredResp.Strategy)
		}
		sem2 := findRoute(t, ex2, "semantic")
		if sem2.Status != core.ExecStatusSkipped || sem2.Reason != "no_candidates" {
			t.Fatalf("filtered-empty KB with valid vectors must report semantic skipped:no_candidates (not no_vector_projection), got %+v", sem2)
		}
		if strings.Contains(strings.Join(filteredResp.Notes, "\n"), "no_vector_projection") {
			t.Fatalf("notes must not falsely blame no_vector_projection for filtered-empty KB: %+v", filteredResp.Notes)
		}
	})

	// 3. Multi-KB executed + skipped + failed in one query, verified across Execute, Diagnose, HTTP MCP, and CLI table!
	t.Run("multi_kb_executed_skipped_failed_and_consumers", func(t *testing.T) {
		okEmbedCalls.Store(0)
		failEmbedCalls.Store(0)
		// Sorted keys order: "kb_exec:..." runs first (succeeds), "kb_fail:..." runs second (fails 503), "kb_skip" has no embedding (skipped).
		resAny, err := app.Execute(ctx, principal, "+ask", []byte(`{"kbs":["kb_exec","kb_skip","kb_fail"],"q":"EXPLAINTOKEN","trace":true}`))
		must(t, err)
		resp := resAny.(core.Response)
		if !resp.Coverage.ExecutionPartial {
			t.Fatalf("expected execution_partial=true when kb_fail embedding fails: %+v", resp.Coverage)
		}
		exExec, _ := core.ExtractKBExecution(resp.Strategy, "kb_exec")
		exSkip, _ := core.ExtractKBExecution(resp.Strategy, "kb_skip")
		exFail, _ := core.ExtractKBExecution(resp.Strategy, "kb_fail")

		if exExec.Status != core.ExecStatusExecuted || findRoute(t, exExec, "semantic").Status != core.ExecStatusExecuted {
			t.Fatalf("kb_exec must show semantic executed: %+v", exExec)
		}
		if exSkip.Status != core.ExecStatusExecuted || findRoute(t, exSkip, "semantic").Status != core.ExecStatusSkipped || findRoute(t, exSkip, "semantic").Reason != "not_configured" {
			t.Fatalf("kb_skip must show semantic skipped:not_configured: %+v", exSkip)
		}
		if exFail.Status != core.ExecStatusFailed || findRoute(t, exFail, "semantic").Status != core.ExecStatusFailed || findRoute(t, exFail, "semantic").Code != "BACKEND_UNAVAILABLE" {
			t.Fatalf("kb_fail must show semantic failed:BACKEND_UNAVAILABLE: %+v", exFail)
		}

		// Diagnose for kb_fail must clearly report failed semantic route (not "no match").
		diagFail, err := s.Diagnose(ctx, principal, resp.QueryID, "kb_fail", "fail.md", "EXPLAINTOKEN")
		must(t, err)
		if diagFail["execution_status"] != core.ExecStatusFailed || diagFail["execution_partial"] != true {
			t.Fatalf("Diagnose(kb_fail) must report failed execution: %+v", diagFail)
		}
		if !strings.Contains(diagFail["next_step"].(string), "BACKEND_UNAVAILABLE") {
			t.Fatalf("Diagnose(kb_fail) next_step should mention BACKEND_UNAVAILABLE: %+v", diagFail["next_step"])
		}

		// Diagnose for kb_skip must report skipped semantic route.
		diagSkip, err := s.Diagnose(ctx, principal, resp.QueryID, "kb_skip", "skip.md", "EXPLAINTOKEN")
		must(t, err)
		skipRoutes := diagSkip["routes"].([]core.RouteExecution)
		foundSkippedSem := false
		for _, rt := range skipRoutes {
			if rt.Route == "semantic" && rt.Status == core.ExecStatusSkipped && rt.Reason == "not_configured" {
				foundSkippedSem = true
			}
		}
		if !foundSkippedSem {
			t.Fatalf("Diagnose(kb_skip) must report semantic skipped:not_configured, got %+v", skipRoutes)
		}

		// HTTP MCP and stdio MCP consumers both receive structured per-KB explanation in strategy.by_kb.
		mcpArgs := map[string]any{
			"kbs": []string{"kb_exec", "kb_skip", "kb_fail"},
			"q":   "EXPLAINTOKEN",
		}
		for name, obj := range map[string]map[string]any{
			"http_mcp":  mcpToolStructured(t, runHTTPMCPCall(t, ts.URL, key, "ask", mcpArgs)),
			"stdio_mcp": mcpToolStructured(t, runStdioMCPCall(t, append(append([]string{}, cliBase...), "--kb", "kb_exec,kb_skip,kb_fail"), "ask", mcpArgs)),
		} {
			mcpStrat := obj["strategy"].(map[string]any)
			mcpFail, ok := core.ExtractKBExecution(mcpStrat, "kb_fail")
			if !ok || mcpFail.Status != core.ExecStatusFailed {
				t.Fatalf("%s must expose kb_fail failed status in strategy.by_kb: %+v", name, mcpStrat)
			}
			mcpSkip, ok := core.ExtractKBExecution(mcpStrat, "kb_skip")
			if !ok || findRoute(t, mcpSkip, "semantic").Status != core.ExecStatusSkipped {
				t.Fatalf("%s must expose kb_skip skipped status in strategy.by_kb: %+v", name, mcpStrat)
			}
		}

		// CLI table consumer shows per-KB execution breakdown.
		var out, errout bytes.Buffer
		err = cli.Main(append(append([]string{}, cliBase...), "--kb", "kb_exec,kb_skip,kb_fail", "+ask", "--format", "table", "EXPLAINTOKEN"), &out, &errout)
		must(t, err)
		tbl := out.String()
		if !strings.Contains(tbl, "kb kb_exec: executed") || !strings.Contains(tbl, "kb kb_skip: executed") || !strings.Contains(tbl, "semantic=skipped:not_configured") || !strings.Contains(tbl, "kb kb_fail: failed") || !strings.Contains(tbl, "semantic=failed:BACKEND_UNAVAILABLE") {
			t.Fatalf("CLI table missing per-KB execution summary:\n%s", tbl)
		}
	})

	// 4. External route + within conflict rejected with FILTER_UNSUPPORTED and recorded in Diagnose (T08).
	t.Run("external_with_within_conflict_refused_and_recorded", func(t *testing.T) {
		extCalls.Store(0)
		treeAny, err := app.Execute(ctx, principal, "files.tree", []byte(`{"kbs":["kb_exec"],"save_scope":"required"}`))
		must(t, err)
		handle := treeAny.(core.Response).Handle

		resAny, err := app.Execute(ctx, principal, "+ask", []byte(fmt.Sprintf(`{"kbs":["kb_exec"],"q":"EXPLAINTOKEN","within":%q,"external":true,"semantic":false}`, handle)))
		code(t, err, "FILTER_UNSUPPORTED")
		if extCalls.Load() != 0 {
			t.Fatalf("external provider must not be called when within is set: calls=%d", extCalls.Load())
		}
		failedResp := resAny.(core.Response)
		diag, err := s.Diagnose(ctx, principal, failedResp.QueryID, "kb_exec", "exec.md", "EXPLAINTOKEN")
		must(t, err)
		if diag["execution_status"] != core.ExecStatusFailed {
			t.Fatalf("Diagnose must report failed status for external+within refusal: %+v", diag)
		}
		foundExtFail := false
		for _, rt := range diag["routes"].([]core.RouteExecution) {
			if rt.Route == "external" && rt.Status == core.ExecStatusFailed && rt.Code == "FILTER_UNSUPPORTED" && rt.Reason == "within_conflict" {
				foundExtFail = true
			}
		}
		if !foundExtFail {
			t.Fatalf("expected external failed:FILTER_UNSUPPORTED/within_conflict in Diagnose routes: %+v", diag["routes"])
		}

		// HTTP MCP also refuses external+within with isError=true and FILTER_UNSUPPORTED.
		mcpErr := mcpToolErrorCode(t, runHTTPMCPCall(t, ts.URL, key, "ask", map[string]any{
			"kbs":      []string{"kb_exec"},
			"q":        "EXPLAINTOKEN",
			"within":   handle,
			"external": true,
			"semantic": false,
		}))
		if mcpErr != "FILTER_UNSUPPORTED" {
			t.Fatalf("HTTP MCP external+within error = %q, want FILTER_UNSUPPORTED", mcpErr)
		}
	})

	// 5. Multi-KB rerank preflight failure records failed KB vs preflight_aborted sibling KB with 0 rerank calls.
	t.Run("rerank_preflight_failure_records_per_kb_status", func(t *testing.T) {
		okRerankCalls.Store(0)
		resAny, err := app.Execute(ctx, principal, "+ask", []byte(`{"kbs":["kb_exec","kb_skip"],"q":"EXPLAINTOKEN","semantic":false,"rerank":true}`))
		code(t, err, "CAPABILITY_UNAVAILABLE")
		if okRerankCalls.Load() != 0 {
			t.Fatalf("rerank preflight failure must incur 0 calls, got %d", okRerankCalls.Load())
		}
		failedResp := resAny.(core.Response)
		diagSkip, err := s.Diagnose(ctx, principal, failedResp.QueryID, "kb_skip", "skip.md", "EXPLAINTOKEN")
		must(t, err)
		if diagSkip["execution_status"] != core.ExecStatusFailed {
			t.Fatalf("kb_skip must be failed in Diagnose: %+v", diagSkip)
		}
		diagExec, err := s.Diagnose(ctx, principal, failedResp.QueryID, "kb_exec", "exec.md", "EXPLAINTOKEN")
		must(t, err)
		foundAborted := false
		for _, rt := range diagExec["routes"].([]core.RouteExecution) {
			if rt.Route == "rerank" && rt.Status == core.ExecStatusSkipped && rt.Reason == "preflight_aborted" {
				foundAborted = true
			}
		}
		if !foundAborted {
			t.Fatalf("kb_exec must record rerank skipped:preflight_aborted, got %+v", diagExec["routes"])
		}
	})

	// 6. Diagnose: legacy record without by_kb and partial/truncated stage IDs MUST return insufficient_record (never "no match").
	t.Run("diagnose_insufficient_record_never_infers_no_match", func(t *testing.T) {
		ep, err := s.Epoch(ctx)
		must(t, err)
		legacyResp := core.Response{
			SchemaVersion: "0.7-demo",
			QueryID:       core.ID("q_legacy_"),
			Action:        "+ask",
			Mode:          "server",
			Kbs:           []string{"kb_exec"},
			Items:         []core.Item{},
			Returned:      0,
			Total:         core.Unknown("chunks", "corpus"),
			Coverage:      core.Coverage{Consistency: "file_view", ScopeBasis: "corpus"},
			CacheComplete: true,
			Strategy:      map[string]any{"name": "+ask", "graph": false, "rerank": false, "external": false},
			Notes:         []string{},
			Trace: []core.Step{
				// Stage without IDs at all (published_view).
				{Stage: "published_view", Count: 50, Note: "file editions selected before retrieval"},
				// Truncated ID list (Count=40, only 2 IDs saved -> target absent from IDs!).
				{Stage: "keyword", Count: 40, IDs: []string{"other-chunk-1", "other-chunk-2"}},
			},
		}
		must(t, s.RecordQuery(ctx, principal, core.Request{Kbs: []string{"kb_exec"}, Q: "EXPLAINTOKEN"}, legacyResp, ep))

		diag, err := s.Diagnose(ctx, principal, legacyResp.QueryID, "kb_exec", "exec.md", "EXPLAINTOKEN")
		must(t, err)
		if diag["execution_status"] != core.ExecStatusInsufficientRecord {
			t.Fatalf("legacy record without by_kb must report insufficient_record, got %+v", diag["execution_status"])
		}
		kbEx := diag["kb_execution"].(core.KBExecution)
		if kbEx.Status != core.ExecStatusInsufficientRecord {
			t.Fatalf("kb_execution.Status = %q, want insufficient_record", kbEx.Status)
		}
		stages := diag["stages"].([]map[string]any)
		for _, st := range stages {
			if st["status"] != core.ExecStatusInsufficientRecord {
				t.Fatalf("stage %s with absent/truncated IDs must report insufficient_record, got %+v", st["stage"], st)
			}
			if st["ids_complete"] != false {
				t.Fatalf("stage %s must report ids_complete=false, got %+v", st["stage"], st)
			}
		}
		if !strings.Contains(diag["next_step"].(string), "insufficient") {
			t.Fatalf("legacy diagnose next_step must mention insufficient metadata: %+v", diag["next_step"])
		}
	})

	// 7. DirectGroup mixed capabilities (kb_a has embedding, kb_b does not).
	t.Run("direct_group_mixed_capabilities_and_semantic_off", func(t *testing.T) {
		_, dA, fA := direct8(t, 4)
		fA.desc["lexical_schema"] = core.LexicalSchema
		fA.desc["kb"] = "kb_a"
		for _, p := range fA.points {
			p["kb"] = "kb_a"
		}
		dA.KB = "kb_a"

		_, dB, fB := direct8(t, 4)
		fB.desc["lexical_schema"] = core.LexicalSchema
		fB.desc["kb"] = "kb_b"
		for _, p := range fB.points {
			p["kb"] = "kb_b"
		}
		dB.KB = "kb_b"
		dB.Q.Embed = nil // kb_b has NO embedding configured!

		grp := &adapters.DirectGroup{
			Readers:  map[string]*adapters.Direct{"kb_a": dA, "kb_b": dB},
			CacheDir: t.TempDir(),
		}
		eng := &core.Engine{
			Repo:     grp,
			Mode:     "direct",
			Semantic: grp,
			KBCapabilities: map[string]map[string]bool{
				"kb_a": {"semantic": true, "graph": false, "rerank": false, "external": false},
				"kb_b": {"semantic": false, "graph": false, "rerank": false, "external": false},
			},
		}

		// Default +ask: kb_a runs lexical+semantic, kb_b runs lexical and skips semantic (not_configured).
		rMixed := run(t, eng, "+ask", core.Request{Kbs: []string{"kb_a", "kb_b"}, Q: "needle", Limit: 5})
		exA, okA := core.ExtractKBExecution(rMixed.Strategy, "kb_a")
		exB, okB := core.ExtractKBExecution(rMixed.Strategy, "kb_b")
		if !okA || !okB {
			t.Fatalf("missing DirectGroup by_kb entries: %+v", rMixed.Strategy)
		}
		if findRoute(t, exA, "semantic").Status != core.ExecStatusExecuted {
			t.Fatalf("direct kb_a semantic must be executed: %+v", exA)
		}
		if findRoute(t, exB, "semantic").Status != core.ExecStatusSkipped || findRoute(t, exB, "semantic").Reason != "not_configured" {
			t.Fatalf("direct kb_b semantic must be skipped:not_configured: %+v", exB)
		}

		// semantic=false: both kb_a and kb_b record semantic skipped:explicit_off with 0 embedding calls.
		fA.requests = nil
		no := false
		rOff := run(t, eng, "+ask", core.Request{Kbs: []string{"kb_a", "kb_b"}, Q: "needle", Semantic: &no, Limit: 5})
		for _, req := range fA.requests {
			if strings.HasSuffix(req["path"].(string), "/embeddings") {
				t.Fatalf("DirectGroup semantic=false must not call embedding endpoint")
			}
		}
		for _, kb := range []string{"kb_a", "kb_b"} {
			ex, _ := core.ExtractKBExecution(rOff.Strategy, kb)
			if rt := findRoute(t, ex, "semantic"); rt.Status != core.ExecStatusSkipped || rt.Reason != "explicit_off" {
				t.Fatalf("direct %s semantic=false must record skipped:explicit_off, got %+v", kb, rt)
			}
		}
	})
}
