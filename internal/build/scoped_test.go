package build

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func openScopedTestStore(t *testing.T, kbs ...string) *store.Store {
	t.Helper()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, kb := range kbs {
		if err := s.CreateKB(context.Background(), kb, kb); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func newReverseRerankServer(t *testing.T, onCall func(docs []string)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rerank" {
			http.Error(w, "unexpected path: "+r.URL.Path, http.StatusNotFound)
			return
		}
		var req struct {
			Model     string   `json:"model"`
			Query     string   `json:"query"`
			Documents []string `json:"documents"`
			TopN      int      `json:"top_n"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		calls.Add(1)
		if onCall != nil {
			onCall(req.Documents)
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
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 2},
		})
	}))
	t.Cleanup(ts.Close)
	return ts, &calls
}

func TestScopedRerankPreflightTwoKBsZeroCalls(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name       string
		configured string
		missing    string
	}{
		{name: "configured_lexicographically_first", configured: "demo", missing: "other"},
		{name: "missing_lexicographically_first", configured: "demo", missing: "alpha"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := openScopedTestStore(t, tc.configured, tc.missing)
			ts, calls := newReverseRerankServer(t, nil)
			ep := adapters.Endpoint{URL: ts.URL, Model: "rerank-sim"}
			if _, err := s.SetKBSettings(ctx, tc.configured, store.KBSettings{
				Providers: &adapters.Config{Rerank: &ep},
			}, 0); err != nil {
				t.Fatal(err)
			}

			r := scopedRerank{Builder: &Builder{Store: s}}
			cfgItem := core.Item{KB: tc.configured, Ref: "ref_" + tc.configured, Text: "configured candidate"}
			missItem := core.Item{KB: tc.missing, Ref: "ref_" + tc.missing, Text: "missing candidate"}

			orders := [][]core.Item{
				{cfgItem, missItem},
				{missItem, cfgItem},
			}
			for oi, order := range orders {
				calls.Store(0)
				for iter := 0; iter < 24; iter++ {
					_, err := r.Rank(ctx, "组件B", order)
					if err == nil || core.AsError(err).Code != "CAPABILITY_UNAVAILABLE" {
						t.Fatalf("order=%d iter=%d: want CAPABILITY_UNAVAILABLE, got %v", oi, iter, err)
					}
					if !strings.Contains(err.Error(), tc.missing) {
						t.Fatalf("order=%d iter=%d: error should name missing kb %q, got %v", oi, iter, tc.missing, err)
					}
				}
				if got := calls.Load(); got != 0 {
					t.Fatalf("order=%d: preflight must fail before invoking any reranker; got %d calls across 24 runs", oi, got)
				}
			}

			report, err := s.BudgetReport(ctx, tc.configured)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(core.JSON(report), `"operation":"rerank"`) {
				t.Fatalf("preflight failure must not record rerank metering: %s", core.JSON(report))
			}
		})
	}

	t.Run("missing_credential_fails_before_invoking_other_kb", func(t *testing.T) {
		s := openScopedTestStore(t, "alpha", "beta", "gamma")
		ts, calls := newReverseRerankServer(t, nil)
		validEp := adapters.Endpoint{URL: ts.URL, Model: "rerank-ok"}
		missingKeyEp := adapters.Endpoint{URL: ts.URL, Model: "rerank-key", Key: "env:XRAG_TEST_ABSENT_RERANK_KEY"}
		if _, err := s.SetKBSettings(ctx, "alpha", store.KBSettings{Providers: &adapters.Config{Rerank: &validEp}}, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetKBSettings(ctx, "beta", store.KBSettings{Providers: &adapters.Config{Rerank: &missingKeyEp}}, 0); err != nil {
			t.Fatal(err)
		}
		r := scopedRerank{Builder: &Builder{Store: s}}
		_, err := r.Rank(ctx, "q", []core.Item{
			{KB: "alpha", Ref: "ra", Text: "a"},
			{KB: "beta", Ref: "rb", Text: "b"},
		})
		if err == nil || core.AsError(err).Code != "CREDENTIAL_UNAVAILABLE" {
			t.Fatalf("want CREDENTIAL_UNAVAILABLE, got %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("missing credential in beta must not call alpha reranker, got %d calls", calls.Load())
		}
		// When gamma also participates and has Rerank==nil, CAPABILITY_UNAVAILABLE still takes precedence with 0 calls.
		_, err = r.Rank(ctx, "q", []core.Item{
			{KB: "beta", Ref: "rb", Text: "b"},
			{KB: "gamma", Ref: "rg", Text: "g"},
		})
		if err == nil || core.AsError(err).Code != "CAPABILITY_UNAVAILABLE" {
			t.Fatalf("want CAPABILITY_UNAVAILABLE when gamma lacks rerank config, got %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("expected 0 rerank calls, got %d", calls.Load())
		}
	})
}

func TestScopedRerankExternalBindingKB(t *testing.T) {
	ctx := context.Background()
	s := openScopedTestStore(t, "demo", "other")
	ts, calls := newReverseRerankServer(t, nil)
	ep := adapters.Endpoint{URL: ts.URL, Model: "rerank-sim"}
	if _, err := s.SetKBSettings(ctx, "demo", store.KBSettings{
		Providers: &adapters.Config{Rerank: &ep},
	}, 0); err != nil {
		t.Fatal(err)
	}
	r := scopedRerank{Builder: &Builder{Store: s}}

	t.Run("external_bound_to_unconfigured_kb_blocks_all_rerank_calls", func(t *testing.T) {
		calls.Store(0)
		localDemo := core.Item{KB: "demo", Ref: "ref_local", Text: "local demo text"}
		extOther := core.Item{
			KB:       "remote_upstream_kb",
			Ref:      "ref_ext_other",
			Text:     "external text bound to other",
			External: &core.ExternalReference{Provider: "peer", BindingKB: "other", UpstreamRef: "up_1"},
		}
		for _, order := range [][]core.Item{{localDemo, extOther}, {extOther, localDemo}} {
			for iter := 0; iter < 24; iter++ {
				_, err := r.Rank(ctx, "query", order)
				if err == nil || core.AsError(err).Code != "CAPABILITY_UNAVAILABLE" {
					t.Fatalf("want CAPABILITY_UNAVAILABLE, got %v", err)
				}
				if !strings.Contains(err.Error(), "other") {
					t.Fatalf("expected error to reference BindingKB other, got %v", err)
				}
			}
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("expected 0 rerank calls when external item binds unconfigured KB, got %d", got)
		}
	})

	t.Run("external_bound_to_configured_kb_groups_with_bound_kb", func(t *testing.T) {
		calls.Store(0)
		localDemo := core.Item{KB: "demo", Ref: "ref_a", Text: "local demo text"}
		extDemo := core.Item{
			KB:       "remote_upstream_kb",
			Ref:      "ref_b",
			Text:     "external text bound to demo",
			External: &core.ExternalReference{Provider: "peer", BindingKB: "demo", UpstreamRef: "up_2"},
		}
		got, err := r.Rank(ctx, "query", []core.Item{localDemo, extDemo})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected exactly 1 rerank call for shared demo binding, got %d", calls.Load())
		}
		if len(got) != 2 || got[0].Ref != "ref_b" || got[1].Ref != "ref_a" {
			t.Fatalf("unexpected reversed rerank result: %+v", got)
		}
		if got[0].External == nil || got[0].External.BindingKB != "demo" || got[0].KB != "remote_upstream_kb" {
			t.Fatalf("external metadata must be preserved: %+v", got[0])
		}
	})
}

func TestScopedRerankUsesPreflightResolvedBindingsInStableOrder(t *testing.T) {
	ctx := context.Background()
	s := openScopedTestStore(t, "alpha", "beta")

	var mu sync.Mutex
	invoked := []string{}

	var trapCalls atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trapCalls.Add(1)
		http.Error(w, "trap endpoint must not be called", http.StatusInternalServerError)
	}))
	t.Cleanup(trap.Close)

	tsB, callsB := newReverseRerankServer(t, func([]string) {
		mu.Lock()
		invoked = append(invoked, "beta")
		mu.Unlock()
	})
	epB := adapters.Endpoint{URL: tsB.URL, Model: "rerank-beta"}

	var mutateErr error
	tsA, callsA := newReverseRerankServer(t, func([]string) {
		mu.Lock()
		invoked = append(invoked, "alpha")
		mu.Unlock()
		// Mutate beta's persisted settings mid-flight: invocation loop must reuse
		// the binding resolved during preflight rather than re-reading beta.
		_, mutateErr = s.SetKBSettings(ctx, "beta", store.KBSettings{
			Providers: &adapters.Config{Rerank: &adapters.Endpoint{URL: trap.URL, Model: "trap"}},
		}, 1)
	})
	epA := adapters.Endpoint{URL: tsA.URL, Model: "rerank-alpha"}

	if _, err := s.SetKBSettings(ctx, "alpha", store.KBSettings{Providers: &adapters.Config{Rerank: &epA}}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetKBSettings(ctx, "beta", store.KBSettings{Providers: &adapters.Config{Rerank: &epB}}, 0); err != nil {
		t.Fatal(err)
	}

	r := scopedRerank{Builder: &Builder{Store: s}}
	// Pass beta before alpha to prove group invocation order is sorted by KB ID.
	items := []core.Item{
		{KB: "beta", Ref: "ref_b_1", Text: "beta first"},
		{KB: "beta", Ref: "ref_b_2", Text: "beta second"},
		{KB: "alpha", Ref: "ref_a_1", Text: "alpha first"},
	}
	got, err := r.Rank(ctx, "query", items)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if mutateErr != nil {
		t.Fatalf("failed to mutate beta settings during alpha call: %v", mutateErr)
	}
	if callsA.Load() != 1 || callsB.Load() != 1 || trapCalls.Load() != 0 {
		t.Fatalf("expected alpha=1, beta=1, trap=0; got alpha=%d beta=%d trap=%d", callsA.Load(), callsB.Load(), trapCalls.Load())
	}
	if strings.Join(invoked, ",") != "alpha,beta" {
		t.Fatalf("expected stable invocation order alpha,beta; got %v", invoked)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 items, got %d", len(got))
	}
	// Rank 0 from alpha ("ref_a_1") and rank 0 from beta ("ref_b_2" after reversal)
	// tie at 1/61 and must be ordered by Ref ascending; rank 1 from beta ("ref_b_1") is 1/62.
	wantRefs := []string{"ref_a_1", "ref_b_2", "ref_b_1"}
	wantScores := []float64{1.0 / 61.0, 1.0 / 61.0, 1.0 / 62.0}
	for i := range wantRefs {
		if got[i].Ref != wantRefs[i] {
			t.Fatalf("item[%d].Ref = %q, want %q (all=%+v)", i, got[i].Ref, wantRefs[i], got)
		}
		if math.Abs(got[i].Score-wantScores[i]) > 1e-12 {
			t.Fatalf("item[%d].Score = %v, want %v", i, got[i].Score, wantScores[i])
		}
		if got[i].Ranking != "rerank_rank_fusion" {
			t.Fatalf("item[%d].Ranking = %q, want rerank_rank_fusion", i, got[i].Ranking)
		}
	}
}

func TestScopedRerankEmptyCandidates(t *testing.T) {
	ctx := context.Background()
	s := openScopedTestStore(t, "demo", "other")
	ts, calls := newReverseRerankServer(t, nil)
	ep := adapters.Endpoint{URL: ts.URL, Model: "rerank-sim"}
	if _, err := s.SetKBSettings(ctx, "demo", store.KBSettings{Providers: &adapters.Config{Rerank: &ep}}, 0); err != nil {
		t.Fatal(err)
	}
	r := scopedRerank{Builder: &Builder{Store: s}}
	for _, in := range [][]core.Item{nil, {}} {
		got, err := r.Rank(ctx, "query", in)
		if err != nil {
			t.Fatalf("unexpected error for empty items: %v", err)
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("expected empty non-nil slice, got %#v", got)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("empty candidates must make 0 rerank calls, got %d", calls.Load())
	}
}

func TestScopedRerankSingleKBAndRuntimeFailure(t *testing.T) {
	ctx := context.Background()
	s := openScopedTestStore(t, "alpha", "beta")

	tsOK, callsOK := newReverseRerankServer(t, nil)
	var failCalls atomic.Int32
	tsFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failCalls.Add(1)
		http.Error(w, "upstream failure", http.StatusInternalServerError)
	}))
	t.Cleanup(tsFail.Close)

	epOK := adapters.Endpoint{URL: tsOK.URL, Model: "rerank-ok"}
	epFail := adapters.Endpoint{URL: tsFail.URL, Model: "rerank-fail"}
	if _, err := s.SetKBSettings(ctx, "alpha", store.KBSettings{Providers: &adapters.Config{Rerank: &epOK}}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetKBSettings(ctx, "beta", store.KBSettings{Providers: &adapters.Config{Rerank: &epFail}}, 0); err != nil {
		t.Fatal(err)
	}
	r := scopedRerank{Builder: &Builder{Store: s}}

	// Single KB success.
	got, err := r.Rank(ctx, "q", []core.Item{
		{KB: "alpha", Ref: "r1", Text: "first"},
		{KB: "alpha", Ref: "r2", Text: "second"},
	})
	if err != nil {
		t.Fatalf("single KB rerank failed: %v", err)
	}
	if callsOK.Load() != 1 || len(got) != 2 || got[0].Ref != "r2" || got[1].Ref != "r1" {
		t.Fatalf("unexpected single KB result: calls=%d got=%+v", callsOK.Load(), got)
	}

	// Single KB runtime failure.
	_, err = r.Rank(ctx, "q", []core.Item{{KB: "beta", Ref: "rb", Text: "boom"}})
	if err == nil || core.AsError(err).Code != "BACKEND_UNAVAILABLE" {
		t.Fatalf("want BACKEND_UNAVAILABLE, got %v", err)
	}
	if failCalls.Load() != 1 {
		t.Fatalf("expected 1 failed runtime call, got %d", failCalls.Load())
	}

	// Two configured KBs where second fails at runtime: preflight passes for both,
	// alpha invokes (1), beta invokes (1) and returns BACKEND_UNAVAILABLE.
	callsOK.Store(0)
	failCalls.Store(0)
	_, err = r.Rank(ctx, "q", []core.Item{
		{KB: "beta", Ref: "rb", Text: "boom"},
		{KB: "alpha", Ref: "ra", Text: "ok"},
	})
	if err == nil || core.AsError(err).Code != "BACKEND_UNAVAILABLE" {
		t.Fatalf("want BACKEND_UNAVAILABLE, got %v", err)
	}
	if callsOK.Load() != 1 || failCalls.Load() != 1 {
		t.Fatalf("runtime failure should occur after preflight; got alpha=%d beta=%d", callsOK.Load(), failCalls.Load())
	}
}

func TestScopedRerankMeteringAndBudgetExhaustion(t *testing.T) {
	ctx := context.Background()
	s := openScopedTestStore(t, "alpha", "beta")
	ts, calls := newReverseRerankServer(t, nil)
	ep := adapters.Endpoint{URL: ts.URL, Model: "rerank-sim"}

	if _, err := s.SetKBSettings(ctx, "alpha", store.KBSettings{
		Providers: &adapters.Config{Rerank: &ep},
		Budget:    store.BudgetPolicy{MaxTokens: 1},
	}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetKBSettings(ctx, "beta", store.KBSettings{
		Providers: &adapters.Config{Rerank: &ep},
	}, 0); err != nil {
		t.Fatal(err)
	}
	r := scopedRerank{Builder: &Builder{Store: s}}

	t.Run("per_kb_budget_exhausted_before_send", func(t *testing.T) {
		calls.Store(0)
		_, err := r.Rank(ctx, "query", []core.Item{{KB: "alpha", Ref: "ra", Text: "too many bytes for max_tokens=1"}})
		if err == nil || core.AsError(err).Code != "BUDGET_EXCEEDED" {
			t.Fatalf("want BUDGET_EXCEEDED, got %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("budget exhaustion must stop before HTTP send, got %d calls", calls.Load())
		}
	})

	t.Run("existing_meter_context_is_reused_across_groups", func(t *testing.T) {
		calls.Store(0)
		meter := &store.Meter{
			Store:  s,
			KB:     "alpha",
			Run:    "shared_run_1",
			Owner:  "eval",
			Policy: store.BudgetPolicy{MaxCalls: 1},
		}
		mctx := adapters.WithMeter(ctx, meter)
		_, err := r.Rank(mctx, "query", []core.Item{
			{KB: "alpha", Ref: "ra", Text: "alpha text"},
			{KB: "beta", Ref: "rb", Text: "beta text"},
		})
		if err == nil || core.AsError(err).Code != "BUDGET_EXCEEDED" {
			t.Fatalf("want BUDGET_EXCEEDED on second group with shared MaxCalls=1 meter, got %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 rerank call before shared meter exhaustion, got %d", calls.Load())
		}
	})
}
