package build

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func TestQueryAssemblerIgnoresMissingBuildPluginsWhileBuildDiagnosticsReportThem(t *testing.T) {
	ctx := context.Background()
	s := openScopedTestStore(t, "parser_missing", "extractor_missing", "wrong_kind")

	embedEp := adapters.Endpoint{URL: "http://127.0.0.1:19999", Model: "embed-v1", Dimension: 2}
	rerankEp := adapters.Endpoint{URL: "http://127.0.0.1:19999", Model: "rerank-v1"}

	if _, err := s.SetKBSettings(ctx, "parser_missing", store.KBSettings{
		ParserPlugin: "ocr-parser-missing",
		Providers:    &adapters.Config{Embedding: &embedEp, Rerank: &rerankEp},
	}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetKBSettings(ctx, "extractor_missing", store.KBSettings{
		Graph:     adapters.GraphOptions{Plugin: "graph-extractor-missing"},
		Providers: &adapters.Config{Embedding: &embedEp},
	}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetKBSettings(ctx, "wrong_kind", store.KBSettings{
		ParserPlugin: "only-extractor",
	}, 0); err != nil {
		t.Fatal(err)
	}

	b := &Builder{
		Store: s,
		Config: adapters.Config{
			Plugins: map[string]adapters.PluginSpec{
				"only-extractor": {Kind: "extractor", Version: "v1", Command: []string{"true"}},
			},
		},
	}

	// Read-only query assembly succeeds across all three KBs with missing/mismatched build plugins.
	assembly, err := b.AssembleQuery(ctx, []string{"parser_missing", "extractor_missing", "wrong_kind"})
	if err != nil {
		t.Fatalf("AssembleQuery must not fail on missing build plugins: %v", err)
	}
	if !assembly.Semantic || !assembly.Rerank || assembly.External {
		t.Fatalf("unexpected assembly capabilities: semantic=%v rerank=%v external=%v", assembly.Semantic, assembly.Rerank, assembly.External)
	}
	cfgP, ok := assembly.ConfigFor("parser_missing")
	if !ok || !cfgP.HasEmbedding() || !cfgP.HasRerank() || cfgP.SettingsRevision != 1 {
		t.Fatalf("unexpected parser_missing query config: ok=%v %+v", ok, cfgP)
	}
	cfgE, ok := assembly.ConfigFor("extractor_missing")
	if !ok || !cfgE.HasEmbedding() || cfgE.HasRerank() {
		t.Fatalf("unexpected extractor_missing query config: ok=%v %+v", ok, cfgE)
	}
	cfgW, ok := assembly.ConfigFor("wrong_kind")
	if !ok || cfgW.HasEmbedding() || cfgW.HasRerank() {
		t.Fatalf("unexpected wrong_kind query config: ok=%v %+v", ok, cfgW)
	}

	// EngineFor preserves the entry point and returns a runnable read-only engine.
	eng, err := b.EngineFor(ctx, []string{"parser_missing", "extractor_missing"})
	if err != nil {
		t.Fatalf("EngineFor must not fail on missing build plugins: %v", err)
	}
	if eng.Semantic == nil || eng.Rerank == nil {
		t.Fatalf("EngineFor missing expected read-only adapters: sem=%v rerank=%v", eng.Semantic != nil, eng.Rerank != nil)
	}
	plan, err := assembly.Plan("+ask", core.Request{Kbs: []string{"parser_missing"}, Q: "test"})
	if err != nil {
		t.Fatalf("assembly.Plan failed: %v", err)
	}
	if !plan.Semantic.Enabled || plan.PerFile != core.DefaultAskPerFile {
		t.Fatalf("unexpected plan from assembly: %+v", plan)
	}

	// QueryCapabilities also succeeds without build plugins.
	qcaps, err := b.QueryAssembler().QueryCapabilities(ctx, "parser_missing")
	if err != nil {
		t.Fatalf("QueryCapabilities must not fail on missing build plugins: %v", err)
	}
	if qcaps["embedding"] != true || qcaps["rerank"] != true {
		t.Fatalf("unexpected QueryCapabilities: %+v", qcaps)
	}

	// Build diagnostics (Capabilities & ForKB) MUST still detect and report every missing build plugin.
	for _, tc := range []struct {
		kb      string
		wantSub string
	}{
		{"parser_missing", "parser plugin not found"},
		{"extractor_missing", "extractor plugin not found"},
		{"wrong_kind", "parser plugin not found"},
	} {
		if _, err := b.ForKB(ctx, tc.kb); err == nil || core.AsError(err).Code != "CAPABILITY_UNAVAILABLE" || !strings.Contains(err.Error(), tc.wantSub) {
			t.Fatalf("ForKB(%s) = %v, want CAPABILITY_UNAVAILABLE containing %q", tc.kb, err, tc.wantSub)
		}
		if _, err := b.Capabilities(ctx, tc.kb); err == nil || core.AsError(err).Code != "CAPABILITY_UNAVAILABLE" || !strings.Contains(err.Error(), tc.wantSub) {
			t.Fatalf("Capabilities(%s) = %v, want CAPABILITY_UNAVAILABLE containing %q", tc.kb, err, tc.wantSub)
		}
	}
}

func TestQueryAssemblerWholesaleProviderOverrideAndImmutability(t *testing.T) {
	ctx := context.Background()
	s := openScopedTestStore(t, "default_kb", "override_kb")

	defEmbed := adapters.Endpoint{URL: "http://127.0.0.1:10001", Model: "def-embed", Dimension: 2}
	defRerank := adapters.Endpoint{URL: "http://127.0.0.1:10002", Model: "def-rerank"}
	kbEmbed := adapters.Endpoint{URL: "http://127.0.0.1:20001", Model: "kb-embed", Dimension: 2}

	// Per CONNECTIONS.md / SPEC §2.3 #3, setting Providers on a KB replaces defaults wholesale
	// rather than merging Rerank from defaults.
	if _, err := s.SetKBSettings(ctx, "override_kb", store.KBSettings{
		Providers: &adapters.Config{Embedding: &kbEmbed},
	}, 0); err != nil {
		t.Fatal(err)
	}

	b := &Builder{
		Store: s,
		Config: adapters.Config{
			Embedding: &defEmbed,
			Rerank:    &defRerank,
			External:  []adapters.ExternalConfig{{ID: "ext1", URL: "http://127.0.0.1:10003", Kbs: []string{"remote-a"}}},
		},
	}

	assembly, err := b.AssembleQuery(ctx, []string{"default_kb", "override_kb"})
	if err != nil {
		t.Fatal(err)
	}

	defCfg, _ := assembly.ConfigFor("default_kb")
	ovCfg, _ := assembly.ConfigFor("override_kb")
	if !defCfg.HasEmbedding() || defCfg.Embedding.Model != "def-embed" || !defCfg.HasRerank() || len(defCfg.External) != 1 {
		t.Fatalf("default_kb should inherit defaults: %+v", defCfg)
	}
	if !ovCfg.HasEmbedding() || ovCfg.Embedding.Model != "kb-embed" || ovCfg.HasRerank() || ovCfg.HasExternal() {
		t.Fatalf("override_kb must replace providers wholesale (rerank/external must be empty): %+v", ovCfg)
	}

	// Mutating caller's Builder.Config or returned KBQueryConfig (including External[i].Kbs)
	// must not mutate the pinned QueryAssembly.
	b.Config.Embedding.Model = "mutated-default"
	b.Config.External[0].Kbs[0] = "mutated-remote"
	defCfg.External[0].Kbs[0] = "mutated-copy-remote"
	ovCfg.Embedding.Model = "mutated-copy"
	defAgain, _ := assembly.ConfigFor("default_kb")
	ovAgain, _ := assembly.ConfigFor("override_kb")
	if defAgain.Embedding.Model != "def-embed" || ovAgain.Embedding.Model != "kb-embed" || defAgain.External[0].Kbs[0] != "remote-a" {
		t.Fatalf("QueryAssembly was not immutable: def=%+v ov=%+v ext=%+v", defAgain.Embedding, ovAgain.Embedding, defAgain.External)
	}
}

func TestQueryAssemblyPinsPerRequestRevisionAgainstMidFlightSettingsMutation(t *testing.T) {
	ctx := context.Background()
	s := openScopedTestStore(t, "alpha")

	goodSrv, goodCalls := newReverseRerankServer(t, nil)
	var trapCalls atomic.Int32
	trapSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trapCalls.Add(1)
		http.Error(w, "mutated endpoint must not be used by already-assembled request", http.StatusInternalServerError)
	}))
	t.Cleanup(trapSrv.Close)

	goodEp := adapters.Endpoint{URL: goodSrv.URL, Model: "rerank-v1"}
	trapEp := adapters.Endpoint{URL: trapSrv.URL, Model: "rerank-v2"}
	if _, err := s.SetKBSettings(ctx, "alpha", store.KBSettings{
		Providers: &adapters.Config{Rerank: &goodEp},
	}, 0); err != nil {
		t.Fatal(err)
	}

	b := &Builder{Store: s}
	assembly, err := b.AssembleQuery(ctx, []string{"alpha"})
	if err != nil {
		t.Fatal(err)
	}
	eng := assembly.Engine()

	// Mutate persisted KB settings AFTER request assembly (simulating concurrent admin edit).
	if _, err := s.SetKBSettings(ctx, "alpha", store.KBSettings{
		Providers: &adapters.Config{Rerank: &trapEp},
	}, 1); err != nil {
		t.Fatal(err)
	}

	got, err := eng.Rerank.Rank(ctx, "q", []core.Item{{KB: "alpha", Ref: "r1", Text: "first"}, {KB: "alpha", Ref: "r2", Text: "second"}})
	if err != nil {
		t.Fatalf("assembled engine should use pinned revision 1, got error: %v", err)
	}
	if len(got) != 2 || goodCalls.Load() != 1 || trapCalls.Load() != 0 {
		t.Fatalf("expected good=1 trap=0, got good=%d trap=%d len=%d", goodCalls.Load(), trapCalls.Load(), len(got))
	}
}
