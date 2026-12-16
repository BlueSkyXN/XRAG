package core

import "testing"

func TestResolveSwitch(t *testing.T) {
	yes, no := true, false
	if got := ResolveSwitch(nil); got != SwitchOmitted {
		t.Fatalf("nil switch = %q, want %q", got, SwitchOmitted)
	}
	if got := ResolveSwitch(&yes); got != SwitchOn {
		t.Fatalf("true switch = %q, want %q", got, SwitchOn)
	}
	if got := ResolveSwitch(&no); got != SwitchOff {
		t.Fatalf("false switch = %q, want %q", got, SwitchOff)
	}
}

func TestPlanQueryDefaultsBoundsAndEarlyRefusals(t *testing.T) {
	caps := PlanCapabilities{Mode: "server", HasIndexed: true, HasCompact: true, HasCompactSem: true, HasSemantic: true, HasGraph: true, HasRerank: true, HasExternal: true}

	plan, err := PlanQuery("+ask", Request{Q: "hello"}, caps, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plan.Request.Limit != DefaultLimit || plan.Request.MaxChars != DefaultMaxChars || plan.Capacity != DefaultCapacity {
		t.Fatalf("defaults not applied: %+v", plan)
	}
	if plan.PerFile != DefaultAskPerFile {
		t.Fatalf("+ask default PerFile = %d, want %d", plan.PerFile, DefaultAskPerFile)
	}
	if plan.ExecutionPath != ExecutionCompact || !plan.CanCompact {
		t.Fatalf("expected compact execution path, got %+v", plan)
	}
	if plan.LexicalWindow != DefaultAskCandidateWindow {
		t.Fatalf("expected compact lexical window %d, got %d", DefaultAskCandidateWindow, plan.LexicalWindow)
	}
	if !plan.Semantic.Enabled || plan.Semantic.Switch != SwitchOmitted || plan.Semantic.Reason != "default_enabled" {
		t.Fatalf("unexpected semantic decision: %+v", plan.Semantic)
	}
	if plan.Rerank.Enabled || plan.RerankWindow != 0 {
		t.Fatalf("rerank should be disabled by default: %+v", plan)
	}

	// Bounds checks.
	for _, bad := range []Request{
		{Limit: 101},
		{Limit: -1},
		{MaxChars: 200001},
		{MaxHops: 6},
		{MaxExpansions: 100001},
		{Offset: -1},
		{Length: -1},
		{PerFile: -1},
	} {
		if _, err := PlanQuery("+ask", bad, caps, 0); err == nil || AsError(err).Code != "INVALID_ARGUMENT" {
			t.Fatalf("expected INVALID_ARGUMENT for %+v, got %v", bad, err)
		}
	}

	// Graph refused on local and direct without graph reader.
	yes := true
	if _, err := PlanQuery("+ask", Request{Q: "x", Graph: &yes}, PlanCapabilities{Mode: "local"}, 0); err == nil || AsError(err).Code != "CAPABILITY_UNAVAILABLE" {
		t.Fatalf("expected CAPABILITY_UNAVAILABLE for local graph, got %v", err)
	}
	if _, err := PlanQuery("+ask", Request{Q: "x", Graph: &yes}, PlanCapabilities{Mode: "direct", HasGraph: false}, 0); err == nil || AsError(err).Code != "CAPABILITY_UNAVAILABLE" {
		t.Fatalf("expected CAPABILITY_UNAVAILABLE for direct without graph, got %v", err)
	}

	// RequireComplete refused before any execution for always-incomplete actions.
	for _, action := range []string{"+ask", "search.semantic", "search.external"} {
		if _, err := PlanQuery(action, Request{Q: "x", RequireComplete: true}, caps, 0); err == nil || AsError(err).Code != "INCOMPLETE_RESULT" {
			t.Fatalf("action %s: expected INCOMPLETE_RESULT, got %v", action, err)
		}
	}
}

func TestPlanQuerySwitchesWindowsAndExecutionPaths(t *testing.T) {
	yes, no := true, false
	serverCaps := PlanCapabilities{
		Mode:          "server",
		HasIndexed:    true,
		NativeIndex:   true,
		HasCompact:    true,
		HasCompactSem: true,
		HasRelaxedLex: true,
		HasMetadata:   true,
		HasSemantic:   true,
		HasGraph:      true,
		HasRerank:     true,
		HasExternal:   true,
	}

	// search.keyword without within -> indexed path.
	p, err := PlanQuery("search.keyword", Request{Q: "E203", PerFile: 2}, serverCaps, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if p.ExecutionPath != ExecutionIndexed || p.PerFile != 2 || p.Capacity != 5000 || p.Lexical != LexicalStrict {
		t.Fatalf("unexpected keyword indexed plan: %+v", p)
	}

	// search.keyword with within -> compact path + scoped lexical view.
	p, err = PlanQuery("search.keyword", Request{Q: "E203", Within: "h_1"}, serverCaps, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if p.ExecutionPath != ExecutionCompact || !p.ScopedLexical || p.PerFile != 0 {
		t.Fatalf("unexpected scoped keyword plan: %+v", p)
	}

	// +ask with semantic=false and rerank=true on compact server.
	askCaps := serverCaps
	askCaps.NativeIndex = false
	p, err = PlanQuery("+ask", Request{Q: "why", Semantic: &no, Rerank: &yes, PerFile: 5}, askCaps, 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.Semantic.Enabled || p.Semantic.Switch != SwitchOff || p.Semantic.Reason != "explicit_off" {
		t.Fatalf("semantic=false must disable semantic: %+v", p.Semantic)
	}
	if !p.Rerank.Enabled || p.Rerank.Switch != SwitchOn || p.RerankWindow != DefaultRerankHydrateLimit {
		t.Fatalf("rerank=true on compact must set RerankWindow=%d: %+v", DefaultRerankHydrateLimit, p)
	}
	if p.PerFile != 5 || p.Lexical != LexicalRelaxed || p.FusionMode != "rrf" {
		t.Fatalf("unexpected +ask plan: %+v", p)
	}

	// Non-CompactSemantic falls back to snapshot path even when repo supports CompactReader.
	nonCompactSem := askCaps
	nonCompactSem.HasCompactSem = false
	p, err = PlanQuery("+ask", Request{Q: "why"}, nonCompactSem, 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.ExecutionPath != ExecutionSnapshot || p.CanCompact || p.LexicalWindow != 0 {
		t.Fatalf("non-CompactSemantic must fall back to snapshot: %+v", p)
	}

	// files.grep never uses compact path.
	grepCaps := serverCaps
	grepCaps.NativeIndex = false
	p, err = PlanQuery("files.grep", Request{Pattern: "E203"}, grepCaps, 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.ExecutionPath != ExecutionSnapshot || p.CanCompact {
		t.Fatalf("files.grep must use snapshot: %+v", p)
	}

	// Direct-op actions use ExecutionDirectOp.
	for _, action := range []string{"results.page", "handles.describe", "files.read", "kb.discover"} {
		p, err = PlanQuery(action, Request{}, serverCaps, 0)
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if p.ExecutionPath != ExecutionDirectOp {
			t.Fatalf("%s: got path %q, want %q", action, p.ExecutionPath, ExecutionDirectOp)
		}
	}
}

func TestCanDirectNativeSelectAndPlanDirectAsk(t *testing.T) {
	yes, no := true, false
	if CanDirectNativeSelect(false, "+ask", Request{Q: "x"}) {
		t.Fatal("cannot native select without Qdrant")
	}
	if CanDirectNativeSelect(true, "+ask", Request{Q: "x", Within: "h_1"}) {
		t.Fatal("cannot native select with within")
	}
	if CanDirectNativeSelect(true, "+ask", Request{Q: "x", Rerank: &yes}) {
		t.Fatal("cannot native select +ask with rerank")
	}
	if CanDirectNativeSelect(true, "+ask", Request{Q: "x", Graph: &yes}) {
		t.Fatal("cannot native select +ask with graph")
	}
	if CanDirectNativeSelect(true, "+ask", Request{Q: "x", External: &yes}) {
		t.Fatal("cannot native select +ask with external")
	}
	if CanDirectNativeSelect(true, "+ask", Request{Q: "x", Filters: []Filter{{Field: "path", Op: "prefix", Value: "a"}}}) {
		t.Fatal("cannot native select prefix filter")
	}
	if !CanDirectNativeSelect(true, "+ask", Request{Q: "x", Semantic: &no, Filters: []Filter{{Field: "path", Op: "eq", Value: "a.md"}}}) {
		t.Fatal("expected eq string filter to allow native select")
	}
	if !CanDirectNativeSelect(true, "search.semantic", Request{Q: "x", Filters: []Filter{{Field: "path", Op: "in", Value: []any{"a.md", "b.md"}}}}) {
		t.Fatal("expected in []string filter to allow native select")
	}

	// PlanDirectAsk.
	pOn := PlanDirectAsk(Request{Q: "needle"}, true, 500)
	if !pOn.Semantic.Enabled || pOn.LexicalWindow != DefaultAskCandidateWindow || pOn.PerFile != DefaultAskPerFile || pOn.FusionMode != "rrf_ranked" {
		t.Fatalf("unexpected PlanDirectAsk (embed on): %+v", pOn)
	}
	pOff := PlanDirectAsk(Request{Q: "needle", Semantic: &no, PerFile: 1}, true, 50)
	if pOff.Semantic.Enabled || pOff.Semantic.Reason != "explicit_off" || pOff.LexicalWindow != 50 || pOff.PerFile != 1 {
		t.Fatalf("unexpected PlanDirectAsk (semantic off): %+v", pOff)
	}
	pNoEmbed := PlanDirectAsk(Request{Q: "needle"}, false, 1000)
	if pNoEmbed.Semantic.Enabled || pNoEmbed.Semantic.Reason != "not_configured" {
		t.Fatalf("unexpected PlanDirectAsk (no embed): %+v", pNoEmbed)
	}
}

func TestApplyPerFilePreservesOrderAndIdentity(t *testing.T) {
	items := []Item{
		{KB: "demo", Path: "a.md", ChunkID: "c1"},
		{KB: "demo", Path: "a.md", ChunkID: "c2"},
		{KB: "demo", Path: "b.md", ChunkID: "c3"},
		{KB: "demo", Path: "a.md", ChunkID: "c4"},
		{KB: "other", Path: "a.md", ChunkID: "c5"},
	}
	kept, removed := ApplyPerFile(items, 2)
	if removed != 1 || len(kept) != 4 {
		t.Fatalf("kept=%d removed=%d", len(kept), removed)
	}
	want := []string{"c1", "c2", "c3", "c5"}
	for i, id := range want {
		if kept[i].ChunkID != id {
			t.Fatalf("kept[%d] = %q, want %q", i, kept[i].ChunkID, id)
		}
	}
	// Empty slice remains non-nil.
	empty, removed := ApplyPerFile([]Item{}, 3)
	if empty == nil || len(empty) != 0 || removed != 0 {
		t.Fatalf("unexpected empty result: %#v removed=%d", empty, removed)
	}
	// perFile <= 0 is a no-op.
	same, removed := ApplyPerFile(items, 0)
	if len(same) != len(items) || removed != 0 {
		t.Fatalf("perFile=0 should be no-op: len=%d removed=%d", len(same), removed)
	}
}
