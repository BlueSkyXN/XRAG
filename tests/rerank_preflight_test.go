package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/server"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

type countedModelServers struct {
	embedURL    string
	rerankURL   string
	embedCalls  *atomic.Int32
	rerankCalls *atomic.Int32
}

func newCountedModelServers(t *testing.T, failRerank bool) countedModelServers {
	t.Helper()
	var embedCalls, rerankCalls atomic.Int32

	embedTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		embedCalls.Add(1)
		data := make([]map[string]any, 0, len(req.Input))
		for i := range req.Input {
			data = append(data, map[string]any{"index": i, "embedding": []float64{1, 0}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data":  data,
			"usage": map[string]any{"prompt_tokens": 5, "total_tokens": 5},
		})
	}))
	t.Cleanup(embedTS.Close)

	rerankTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rerank" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		var req struct {
			Documents []string `json:"documents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rerankCalls.Add(1)
		if failRerank {
			http.Error(w, "rerank backend unavailable", http.StatusInternalServerError)
			return
		}
		results := make([]map[string]any, 0, len(req.Documents))
		for i := len(req.Documents) - 1; i >= 0; i-- {
			results = append(results, map[string]any{
				"index":           i,
				"relevance_score": float64(i+1) / float64(len(req.Documents)+1),
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": results,
			"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 2},
		})
	}))
	t.Cleanup(rerankTS.Close)

	return countedModelServers{
		embedURL:    embedTS.URL,
		rerankURL:   rerankTS.URL,
		embedCalls:  &embedCalls,
		rerankCalls: &rerankCalls,
	}
}

func pubInKB(t *testing.T, s *store.Store, kb, path, body string, embedEp *adapters.Endpoint, vec []float64) core.Document {
	t.Helper()
	d, err := core.Parse(kb, path, body, core.ID("ed_"), "manual")
	must(t, err)
	d.Supports = core.ExplicitSupports(d)
	if embedEp != nil {
		for i := range d.Chunks {
			d.Chunks[i].Generation = embedEp.SemanticID()
			d.Chunks[i].Vector = vec
			d.Chunks[i].VectorState = "ready"
		}
		must(t, s.SaveGeneration(ctx, kb, adapters.Config{Embedding: embedEp}))
	}
	must(t, s.Stage(ctx, d))
	must(t, s.Publish(ctx, d, store.Job{}, "", ""))
	return d
}

// T05 / R05: Two KBs both hit, one lacks rerank config -> CAPABILITY_UNAVAILABLE with 0 rerank calls
// across swapped KB orders, swapped candidate orders, and both semantic OFF and semantic ON.
func TestAskCrossKBRerankPreflightZeroCalls(t *testing.T) {
	kbPairs := []struct {
		name       string
		configured string
		missing    string
	}{
		{name: "configured_first_demo_other", configured: "demo", missing: "other"},
		{name: "missing_first_alpha_demo", configured: "demo", missing: "alpha"},
	}

	for _, pair := range kbPairs {
		t.Run(pair.name, func(t *testing.T) {
			s, err := store.Open(t.TempDir())
			must(t, err)
			t.Cleanup(func() { _ = s.Close() })
			must(t, s.CreateKB(ctx, pair.configured, "Configured"))
			must(t, s.CreateKB(ctx, pair.missing, "Missing"))

			srv := newCountedModelServers(t, false)
			embEp := adapters.Endpoint{URL: srv.embedURL, Model: "embed-sim", Dimension: 2, Revision: "r1"}
			rerankEp := adapters.Endpoint{URL: srv.rerankURL, Model: "rerank-sim"}

			_, err = s.SetKBSettings(ctx, pair.configured, store.KBSettings{
				Providers: &adapters.Config{Embedding: &embEp, Rerank: &rerankEp},
			}, 0)
			must(t, err)
			// Explicitly leave pair.missing without rerank (and without embedding).
			_, err = s.SetKBSettings(ctx, pair.missing, store.KBSettings{
				Providers: &adapters.Config{},
			}, 0)
			must(t, err)

			// Candidate order A ("组件B"): configured KB has higher term density so it leads candidates.
			// Candidate order B ("故障X"): missing KB has higher term density so it leads candidates.
			pubInKB(t, s, pair.configured, "cfg_high.md", "# 拓扑\n组件B 组件B 组件B 故障排查\n\n故障X 一次提及\n", &embEp, []float64{1, 0})
			pubInKB(t, s, pair.missing, "miss_high.md", "# 记录\n组件B 一次提及\n\n故障X 故障X 故障X 详细说明\n", nil, nil)

			b := &build.Builder{Store: s}
			yes, no := true, false

			kbOrders := [][]string{
				{pair.configured, pair.missing},
				{pair.missing, pair.configured},
			}
			queries := []struct {
				name        string
				q           string
				wantFirstKB string
			}{
				{name: "configured_candidate_first", q: "组件B", wantFirstKB: pair.configured},
				{name: "missing_candidate_first", q: "故障X", wantFirstKB: pair.missing},
			}
			// Verify the fixture genuinely produces candidates from both KBs in both leading orders.
			baseEng, err := b.EngineFor(ctx, []string{pair.configured, pair.missing})
			must(t, err)
			for _, qq := range queries {
				probe := run(t, baseEng, "+ask", core.Request{
					Kbs:      []string{pair.configured, pair.missing},
					Q:        qq.q,
					Semantic: &no,
					Rerank:   &no,
					Limit:    5,
				})
				if probe.Returned != 2 || probe.Items[0].KB != qq.wantFirstKB {
					t.Fatalf("fixture probe %s: expected 2 items starting with %q, got %+v", qq.name, qq.wantFirstKB, probe.Items)
				}
			}
			semanticModes := []struct {
				name            string
				semantic        *bool
				wantEmbedPerRun int32
			}{
				{name: "semantic_off", semantic: &no, wantEmbedPerRun: 0},
				{name: "semantic_on", semantic: nil, wantEmbedPerRun: 1},
			}

			const repeats = 24
			for _, sm := range semanticModes {
				t.Run(sm.name, func(t *testing.T) {
					for _, kbs := range kbOrders {
						for _, qq := range queries {
							srv.embedCalls.Store(0)
							srv.rerankCalls.Store(0)

							eng, err := b.EngineFor(ctx, kbs)
							must(t, err)
							for i := 0; i < repeats; i++ {
								_, err = eng.Run(ctx, "+ask", core.Request{
									Kbs:      kbs,
									Q:        qq.q,
									Semantic: sm.semantic,
									Rerank:   &yes,
									Limit:    5,
								}, "tester")
								code(t, err, "CAPABILITY_UNAVAILABLE")
								if !strings.Contains(err.Error(), pair.missing) {
									t.Fatalf("kbs=%v q=%s iter=%d: error should name missing kb %q, got %v", kbs, qq.q, i, pair.missing, err)
								}
							}
							if got := srv.rerankCalls.Load(); got != 0 {
								t.Fatalf("mode=%s kbs=%v cand=%s: rerank calls = %d across %d runs, want 0", sm.name, kbs, qq.name, got, repeats)
							}
							wantEmbed := sm.wantEmbedPerRun * repeats
							if got := srv.embedCalls.Load(); got != wantEmbed {
								t.Fatalf("mode=%s kbs=%v cand=%s: embed calls = %d across %d runs, want %d", sm.name, kbs, qq.name, got, repeats, wantEmbed)
							}
						}
					}
				})
			}

			report, err := s.BudgetReport(ctx, pair.configured)
			must(t, err)
			if strings.Contains(core.JSON(report), `"operation":"rerank"`) {
				t.Fatalf("rerank preflight rejection must not record rerank budget rows: %s", core.JSON(report))
			}
		})
	}

	t.Run("global_rerank_overridden_to_empty_by_kb", func(t *testing.T) {
		s, _ := setup(t)
		must(t, s.CreateKB(ctx, "other", "Other"))
		srv := newCountedModelServers(t, false)
		rerankEp := adapters.Endpoint{URL: srv.rerankURL, Model: "rerank-global"}
		// "demo" inherits global Builder.Config.Rerank; "other" overrides Providers with empty config.
		_, err := s.SetKBSettings(ctx, "other", store.KBSettings{Providers: &adapters.Config{}}, 0)
		must(t, err)
		pubInKB(t, s, "demo", "a.md", "# A\n组件B 继承全局重排", nil, nil)
		pubInKB(t, s, "other", "b.md", "# B\n组件B 覆盖后无重排", nil, nil)

		b := &build.Builder{Store: s, Config: adapters.Config{Rerank: &rerankEp}}
		yes, no := true, false
		for _, kbs := range [][]string{{"demo", "other"}, {"other", "demo"}} {
			eng, err := b.EngineFor(ctx, kbs)
			must(t, err)
			for i := 0; i < 24; i++ {
				_, err = eng.Run(ctx, "+ask", core.Request{Kbs: kbs, Q: "组件B", Semantic: &no, Rerank: &yes}, "tester")
				code(t, err, "CAPABILITY_UNAVAILABLE")
			}
		}
		if srv.rerankCalls.Load() != 0 {
			t.Fatalf("global+override preflight must make 0 rerank calls, got %d", srv.rerankCalls.Load())
		}
	})
}

// T05 / R05: Missing-config KB has 0 candidates -> configured KB queries normally and succeeds.
func TestAskCrossKBMissingRerankNoCandidatesSucceeds(t *testing.T) {
	s, _ := setup(t)
	must(t, s.CreateKB(ctx, "other", "Other"))

	srv := newCountedModelServers(t, false)
	embEp := adapters.Endpoint{URL: srv.embedURL, Model: "embed-sim", Dimension: 2, Revision: "r1"}
	rerankEp := adapters.Endpoint{URL: srv.rerankURL, Model: "rerank-sim"}

	_, err := s.SetKBSettings(ctx, "demo", store.KBSettings{
		Providers: &adapters.Config{Embedding: &embEp, Rerank: &rerankEp},
	}, 0)
	must(t, err)
	_, err = s.SetKBSettings(ctx, "other", store.KBSettings{
		Providers: &adapters.Config{},
	}, 0)
	must(t, err)

	pubInKB(t, s, "demo", "only_demo_a.md", "# A\nDEMOONLY_TOKEN alpha", &embEp, []float64{1, 0})
	pubInKB(t, s, "demo", "only_demo_b.md", "# B\nDEMOONLY_TOKEN beta", &embEp, []float64{0.8, 0.2})
	pubInKB(t, s, "other", "unrelated.md", "# Other\n完全无关的内容", nil, nil)

	b := &build.Builder{Store: s}
	yes, no := true, false

	for _, kbs := range [][]string{{"demo", "other"}, {"other", "demo"}} {
		eng, err := b.EngineFor(ctx, kbs)
		must(t, err)

		// Semantic OFF: 0 embedding calls, 1 rerank call, succeeds.
		srv.embedCalls.Store(0)
		srv.rerankCalls.Store(0)
		resp := run(t, eng, "+ask", core.Request{Kbs: kbs, Q: "DEMOONLY_TOKEN", Semantic: &no, Rerank: &yes, Limit: 5})
		if resp.Returned != 2 || resp.Strategy["rerank"] != true {
			t.Fatalf("kbs=%v semantic_off unexpected response: %+v", kbs, resp)
		}
		if srv.embedCalls.Load() != 0 || srv.rerankCalls.Load() != 1 {
			t.Fatalf("kbs=%v semantic_off counts: embed=%d rerank=%d, want 0, 1", kbs, srv.embedCalls.Load(), srv.rerankCalls.Load())
		}
		for _, it := range resp.Items {
			if it.KB != "demo" || it.Ranking != "rerank_rank_fusion" {
				t.Fatalf("unexpected item: %+v", it)
			}
		}

		// Semantic ON: 1 embedding call, 1 rerank call, succeeds.
		srv.embedCalls.Store(0)
		srv.rerankCalls.Store(0)
		resp = run(t, eng, "+ask", core.Request{Kbs: kbs, Q: "DEMOONLY_TOKEN", Rerank: &yes, Limit: 5})
		if resp.Returned != 2 || resp.Strategy["rerank"] != true {
			t.Fatalf("kbs=%v semantic_on unexpected response: %+v", kbs, resp)
		}
		if srv.embedCalls.Load() != 1 || srv.rerankCalls.Load() != 1 {
			t.Fatalf("kbs=%v semantic_on counts: embed=%d rerank=%d, want 1, 1", kbs, srv.embedCalls.Load(), srv.rerankCalls.Load())
		}
	}
}

// T05 / R05: Single KB success, empty candidate list, runtime rerank service failure, and budget exhaustion.
func TestAskRerankLifecycleAndErrors(t *testing.T) {
	yes, no := true, false

	t.Run("single_kb_success_and_empty_candidates", func(t *testing.T) {
		s, _ := setup(t)
		must(t, s.CreateKB(ctx, "other", "Other"))
		srv := newCountedModelServers(t, false)
		embEp := adapters.Endpoint{URL: srv.embedURL, Model: "embed-sim", Dimension: 2, Revision: "r1"}
		rerankEp := adapters.Endpoint{URL: srv.rerankURL, Model: "rerank-sim"}
		_, err := s.SetKBSettings(ctx, "demo", store.KBSettings{
			Providers: &adapters.Config{Embedding: &embEp, Rerank: &rerankEp},
		}, 0)
		must(t, err)
		pubInKB(t, s, "demo", "a.md", "# A\nSINGLE_NEEDLE first", &embEp, []float64{1, 0})
		pubInKB(t, s, "demo", "b.md", "# B\nSINGLE_NEEDLE second", &embEp, []float64{0.9, 0.1})

		b := &build.Builder{Store: s}
		eng, err := b.EngineFor(ctx, []string{"demo"})
		must(t, err)

		// Single KB, semantic OFF.
		r := run(t, eng, "+ask", core.Request{Kbs: []string{"demo"}, Q: "SINGLE_NEEDLE", Semantic: &no, Rerank: &yes, Limit: 5})
		if r.Returned != 2 || r.Strategy["rerank"] != true || srv.embedCalls.Load() != 0 || srv.rerankCalls.Load() != 1 {
			t.Fatalf("single KB semantic_off: returned=%d embed=%d rerank=%d", r.Returned, srv.embedCalls.Load(), srv.rerankCalls.Load())
		}

		// Single KB, semantic ON.
		srv.embedCalls.Store(0)
		srv.rerankCalls.Store(0)
		r = run(t, eng, "+ask", core.Request{Kbs: []string{"demo"}, Q: "SINGLE_NEEDLE", Rerank: &yes, Limit: 5})
		if r.Returned != 2 || r.Strategy["rerank"] != true || srv.embedCalls.Load() != 1 || srv.rerankCalls.Load() != 1 {
			t.Fatalf("single KB semantic_on: returned=%d embed=%d rerank=%d", r.Returned, srv.embedCalls.Load(), srv.rerankCalls.Load())
		}

		// Empty candidates (semantic OFF) across both demo and unconfigured other: 0 items, 0 rerank calls.
		srv.embedCalls.Store(0)
		srv.rerankCalls.Store(0)
		engBoth, err := b.EngineFor(ctx, []string{"demo", "other"})
		must(t, err)
		empty := run(t, engBoth, "+ask", core.Request{Kbs: []string{"demo", "other"}, Q: "ABSENT_QUERY_XYZ", Semantic: &no, Rerank: &yes, Limit: 5})
		if empty.Returned != 0 || srv.embedCalls.Load() != 0 || srv.rerankCalls.Load() != 0 {
			t.Fatalf("empty candidates: returned=%d embed=%d rerank=%d", empty.Returned, srv.embedCalls.Load(), srv.rerankCalls.Load())
		}
	})

	t.Run("runtime_rerank_service_failure", func(t *testing.T) {
		s, _ := setup(t)
		srv := newCountedModelServers(t, true)
		rerankEp := adapters.Endpoint{URL: srv.rerankURL, Model: "rerank-fail"}
		_, err := s.SetKBSettings(ctx, "demo", store.KBSettings{
			Providers: &adapters.Config{Rerank: &rerankEp},
		}, 0)
		must(t, err)
		pubInKB(t, s, "demo", "a.md", "# A\nRUNTIME_FAIL_NEEDLE", nil, nil)

		b := &build.Builder{Store: s}
		eng, err := b.EngineFor(ctx, []string{"demo"})
		must(t, err)
		_, err = eng.Run(ctx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "RUNTIME_FAIL_NEEDLE", Semantic: &no, Rerank: &yes}, "tester")
		code(t, err, "BACKEND_UNAVAILABLE")
		if srv.rerankCalls.Load() != 1 {
			t.Fatalf("runtime failure should have invoked configured reranker once, got %d", srv.rerankCalls.Load())
		}
	})

	t.Run("budget_exhaustion_token_and_run_call_limits", func(t *testing.T) {
		s, _ := setup(t)
		srv := newCountedModelServers(t, false)
		embEp := adapters.Endpoint{URL: srv.embedURL, Model: "embed-sim", Dimension: 2, Revision: "r1"}
		rerankEp := adapters.Endpoint{URL: srv.rerankURL, Model: "rerank-sim"}
		pubInKB(t, s, "demo", "a.md", "# A\nBUDGET_NEEDLE document body", &embEp, []float64{1, 0})

		// MaxTokens=1 stops rerank before HTTP send.
		_, err := s.SetKBSettings(ctx, "demo", store.KBSettings{
			Providers: &adapters.Config{Embedding: &embEp, Rerank: &rerankEp},
			Budget:    store.BudgetPolicy{MaxTokens: 1},
		}, 0)
		must(t, err)
		b := &build.Builder{Store: s}
		eng, err := b.EngineFor(ctx, []string{"demo"})
		must(t, err)
		_, err = eng.Run(ctx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "BUDGET_NEEDLE", Semantic: &no, Rerank: &yes}, "tester")
		code(t, err, "BUDGET_EXCEEDED")
		if srv.rerankCalls.Load() != 0 || srv.embedCalls.Load() != 0 {
			t.Fatalf("token budget exhaustion must prevent send: embed=%d rerank=%d", srv.embedCalls.Load(), srv.rerankCalls.Load())
		}

		// MaxCalls=1 with semantic ON in a single request run: embedding consumes the 1 call,
		// then rerank fails with BUDGET_EXCEEDED before sending.
		_, err = s.SetKBSettings(ctx, "demo", store.KBSettings{
			Providers: &adapters.Config{Embedding: &embEp, Rerank: &rerankEp},
			Budget:    store.BudgetPolicy{MaxCalls: 1},
		}, 1)
		must(t, err)
		eng, err = b.EngineFor(ctx, []string{"demo"})
		must(t, err)
		reqCtx := adapters.WithRequestID(ctx, "req_budget_call_1")
		_, err = eng.Run(reqCtx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "BUDGET_NEEDLE", Rerank: &yes}, "tester")
		code(t, err, "BUDGET_EXCEEDED")
		if srv.embedCalls.Load() != 1 || srv.rerankCalls.Load() != 0 {
			t.Fatalf("run MaxCalls=1 should allow embed=1 and block rerank=0, got embed=%d rerank=%d", srv.embedCalls.Load(), srv.rerankCalls.Load())
		}
	})
}

// T05 / R05: Requests provably doomed before recall (require_complete=true on always-incomplete
// actions: search.semantic, +ask, search.external) must make 0 embedding, 0 rerank, and 0 external calls.
func TestRequireCompleteDoomedBeforeRecallZeroModelAndExternalCalls(t *testing.T) {
	up, _ := setup(t)
	pub(t, up, "up.md", "# External\nDOOMED_NEEDLE upstream")
	peerKey, err := up.CreateKey(ctx, "peer", "reader", []string{"demo"})
	must(t, err)
	t.Setenv("XRAG_TEST_A3_PEER", peerKey)

	var extCalls atomic.Int32
	upApp := server.New(up, &build.Builder{Store: up}, nil)
	extTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extCalls.Add(1)
		upApp.ServeHTTP(w, r)
	}))
	t.Cleanup(extTS.Close)

	s, _ := setup(t)
	srv := newCountedModelServers(t, false)
	embEp := adapters.Endpoint{URL: srv.embedURL, Model: "embed-sim", Dimension: 2, Revision: "r1"}
	rerankEp := adapters.Endpoint{URL: srv.rerankURL, Model: "rerank-sim"}
	_, err = s.SetKBSettings(ctx, "demo", store.KBSettings{
		Providers: &adapters.Config{
			Embedding: &embEp,
			Rerank:    &rerankEp,
			External:  []adapters.ExternalConfig{{ID: "peer", URL: extTS.URL, Key: "env:XRAG_TEST_A3_PEER", Kbs: []string{"demo"}}},
		},
	}, 0)
	must(t, err)
	pubInKB(t, s, "demo", "local.md", "# Local\nDOOMED_NEEDLE local", &embEp, []float64{1, 0})

	b := &build.Builder{Store: s}
	eng, err := b.EngineFor(ctx, []string{"demo"})
	must(t, err)

	yes := true
	actions := []struct {
		action string
		req    core.Request
	}{
		{action: "search.semantic", req: core.Request{Kbs: []string{"demo"}, Q: "DOOMED_NEEDLE", RequireComplete: true}},
		{action: "+ask", req: core.Request{Kbs: []string{"demo"}, Q: "DOOMED_NEEDLE", Rerank: &yes, External: &yes, RequireComplete: true}},
		{action: "search.external", req: core.Request{Kbs: []string{"demo"}, Q: "DOOMED_NEEDLE", RequireComplete: true}},
	}
	for _, tc := range actions {
		_, err := eng.Run(ctx, tc.action, tc.req, "tester")
		code(t, err, "INCOMPLETE_RESULT")
	}
	if srv.embedCalls.Load() != 0 || srv.rerankCalls.Load() != 0 || extCalls.Load() != 0 {
		t.Fatalf("doomed require_complete requests must make zero calls: embed=%d rerank=%d external=%d",
			srv.embedCalls.Load(), srv.rerankCalls.Load(), extCalls.Load())
	}
}

func TestAskInvalidRoutesStopBeforeEmbeddingOrPeer(t *testing.T) {
	s, _ := setup(t)
	model := newCountedModelServers(t, false)
	var peerCalls atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		peerCalls.Add(1)
		_ = json.NewEncoder(w).Encode(core.Response{Items: []core.Item{}})
	}))
	defer peer.Close()
	ep := adapters.Endpoint{URL: model.embedURL, Model: "embed-sim", Dimension: 2, Revision: "r1"}
	pubInKB(t, s, "demo", "a.md", "lookup", &ep, []float64{1, 0})
	kbs := []string{"demo"}
	b := build.Builder{Store: s, Config: adapters.Config{Embedding: &ep}}
	e, err := b.EngineFor(ctx, kbs)
	must(t, err)
	q := core.Request{Kbs: kbs, Q: "lookup", External: boolP(true)}
	check := func(route, want string) {
		t.Helper()
		res, err := e.Run(ctx, "+ask", q, "tester")
		code(t, err, want)
		if model.embedCalls.Load() != 0 || peerCalls.Load() != 0 {
			t.Errorf("invalid %s sent %d embedding and %d peer requests", route, model.embedCalls.Load(), peerCalls.Load())
		}
		byKB, _ := core.ExtractKBExecutions(res.Strategy)
		if got := findRoute(t, byKB["demo"], route); got.Status != core.ExecStatusFailed || got.Code != want {
			t.Fatal(got)
		}
	}
	check("external", "CAPABILITY_UNAVAILABLE")
	b.Config.External = []adapters.ExternalConfig{{ID: "peer", URL: peer.URL, Kbs: kbs}}
	e, err = b.EngineFor(ctx, kbs)
	must(t, err)
	q.Within = run(t, e, "files.tree", core.Request{SaveScope: "required"}).Handle
	check("external", "FILTER_UNSUPPORTED")
	q.Within, q.Rerank = "", boolP(true)
	check("rerank", "CAPABILITY_UNAVAILABLE")
	must(t, s.CreateKB(ctx, "other", "Other"))
	_, err = s.SetKBSettings(ctx, "other", store.KBSettings{Providers: &adapters.Config{External: []adapters.ExternalConfig{{ID: "peer", URL: peer.URL + "/other", Kbs: kbs}}}}, 0)
	must(t, err)
	q.Kbs, q.Rerank = []string{"demo", "other"}, nil
	e, err = b.EngineFor(ctx, q.Kbs)
	must(t, err)
	check("external", "VERSION_CONFLICT")
}
