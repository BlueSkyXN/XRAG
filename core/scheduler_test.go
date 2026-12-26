package core

import (
	"context"
	"strings"
	"testing"
)

func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

type mockSchedRepo struct {
	view         View
	readDoc      Document
	readChunk    *Chunk
	readFresh    string
	readErr      error
	readCalls    int
	lexicalCalls int
	lexicalRes   []Ranked
	lexicalErr   error
}

func (m *mockSchedRepo) Snapshot(context.Context, []string) (View, error) { return m.view, nil }
func (m *mockSchedRepo) Read(context.Context, Ref) (Document, *Chunk, string, error) {
	m.readCalls++
	if m.readErr != nil {
		return Document{}, nil, "", m.readErr
	}
	return m.readDoc, m.readChunk, m.readFresh, nil
}
func (m *mockSchedRepo) Lexical(context.Context, View, string) ([]Ranked, error) {
	m.lexicalCalls++
	if m.lexicalErr != nil {
		return nil, m.lexicalErr
	}
	return m.lexicalRes, nil
}
func (m *mockSchedRepo) RelaxedLexical(context.Context, View, string) ([]Ranked, error) {
	m.lexicalCalls++
	if m.lexicalErr != nil {
		return nil, m.lexicalErr
	}
	return m.lexicalRes, nil
}
func (m *mockSchedRepo) PutCache(context.Context, string, Cache) error   { return nil }
func (m *mockSchedRepo) GetCache(context.Context, string) (Cache, error) { return Cache{}, nil }
func (m *mockSchedRepo) Epoch(context.Context) (int64, error)            { return 1, nil }

func TestPlanQueryScheduleSwitchAndBudgetValidation(t *testing.T) {
	caps := PlanCapabilities{
		Mode:          "server",
		HasIndexed:    true,
		HasCompact:    true,
		HasCompactSem: true,
		HasRelaxedLex: true,
		HasSemantic:   true,
	}

	// Default omitted -> OFF.
	p, err := PlanQuery("+ask", Request{Q: "E203"}, caps, 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.Schedule.Enabled || p.Schedule.Switch != SwitchOmitted || p.Schedule.Reason != "default_off" {
		t.Fatalf("expected schedule default_off, got %+v", p.Schedule)
	}

	// Explicit false -> OFF.
	p, err = PlanQuery("+ask", Request{Q: "E203", Schedule: boolPtr(false)}, caps, 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.Schedule.Enabled || p.Schedule.Switch != SwitchOff || p.Schedule.Reason != "explicit_off" {
		t.Fatalf("expected schedule explicit_off, got %+v", p.Schedule)
	}

	// Explicit true on +ask -> ON.
	p, err = PlanQuery("+ask", Request{Q: "E203", Schedule: boolPtr(true)}, caps, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Schedule.Enabled || p.Schedule.Switch != SwitchOn || p.Schedule.Reason != "explicit_on" {
		t.Fatalf("expected schedule explicit_on, got %+v", p.Schedule)
	}

	// Non-+ask actions keep schedule disabled / not_applicable (preserves strict count semantics).
	p, err = PlanQuery("search.keyword", Request{Q: "E203", Schedule: boolPtr(true)}, caps, 0)
	if err != nil {
		t.Fatal(err)
	}
	if p.Schedule.Enabled || p.Schedule.Reason != "not_applicable" {
		t.Fatalf("search.keyword must not enable schedule: %+v", p.Schedule)
	}

	// require_complete=true on +ask with schedule=true is still refused early.
	if _, err := PlanQuery("+ask", Request{Q: "E203", Schedule: boolPtr(true), RequireComplete: true}, caps, 0); err == nil || AsError(err).Code != "INCOMPLETE_RESULT" {
		t.Fatalf("expected INCOMPLETE_RESULT, got %v", err)
	}

	// Direct native pushdown stays enabled when schedule is omitted/false, bypassed when schedule=true.
	if !CanDirectNativeSelect(true, "+ask", Request{Q: "E203"}) {
		t.Fatal("default +ask should keep direct native select")
	}
	if !CanDirectNativeSelect(true, "+ask", Request{Q: "E203", Schedule: boolPtr(false)}) {
		t.Fatal("schedule=false +ask should keep direct native select")
	}
	if CanDirectNativeSelect(true, "+ask", Request{Q: "E203", Schedule: boolPtr(true)}) {
		t.Fatal("schedule=true +ask must route through shared planner")
	}

	// Budget bounds validation: zero is valid (triggers budget_exhausted); out-of-range rejected.
	if err := ValidateScheduleBudget(&ScheduleBudget{
		MaxSteps:      intPtr(0),
		MaxCalls:      intPtr(0),
		MaxChars:      intPtr(0),
		MaxModelCalls: intPtr(0),
		ContextLines:  intPtr(4),
	}); err != nil {
		t.Fatalf("zero budgets should be valid, got %v", err)
	}
	for _, bad := range []*ScheduleBudget{
		{MaxSteps: intPtr(-1)},
		{MaxSteps: intPtr(2)},
		{MaxCalls: intPtr(-1)},
		{MaxCalls: intPtr(5)},
		{MaxChars: intPtr(-1)},
		{MaxChars: intPtr(20001)},
		{MaxModelCalls: intPtr(1)},
		{MaxModelCalls: intPtr(-1)},
		{ContextLines: intPtr(0)},
		{ContextLines: intPtr(21)},
	} {
		if _, err := PlanQuery("+ask", Request{Q: "E203", Schedule: boolPtr(true), ScheduleBudget: bad}, caps, 0); err == nil || AsError(err).Code != "INVALID_ARGUMENT" {
			t.Fatalf("expected INVALID_ARGUMENT for budget %+v, got %v", bad, err)
		}
	}
}

func TestCodeIdentifierExtractionAndBoundedMatching(t *testing.T) {
	// Single extraction & exclusions.
	if got := ExtractCodeIdentifiers("E203 是什么错误", 3); len(got) != 1 || got[0] != "E203" {
		t.Fatalf("got %v, want [E203]", got)
	}
	if got := ExtractCodeIdentifiers("Ｅ－４１７ 是什么", 3); len(got) != 1 || got[0] != "Ｅ－４１７" {
		t.Fatalf("got %v, want [Ｅ－４１７]", got)
	}
	if got := ExtractCodeIdentifiers("2025 年 VSU 网关G1 固件F3 v1.E203 PRE_E203", 3); len(got) != 0 {
		t.Fatalf("expected 0 standalone codes, got %v", got)
	}
	if got := ExtractCodeIdentifiers("比较 E203 和 E417 的区别", 3); len(got) != 2 {
		t.Fatalf("expected 2 codes, got %v", got)
	}

	// Bounded matching rejects all adjacent longer IDs while matching repeated & fullwidth forms.
	spec, err := BuildCodeVariantSpec("E203", true, false, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, pos := range []string{
		"E203 表示队列满",
		"全角：Ｅ２０３ 出现时",
		"中文Ｅ２０３中文",
		"E203,E203 E203/E203 (E203) See E203.",
		"E2030,E203,E2031",
	} {
		if !spec.HasBoundedCodeMatch(pos) {
			t.Fatalf("expected bounded match for %q", pos)
		}
	}
	for _, neg := range []string{
		"E2030", "E2031", "XE203", "E203A", "E203_1", "PRE_E203",
		"E203-1", "E203.1", "v1.E203", "E203E203", "Ｅ２０３０",
	} {
		if spec.HasBoundedCodeMatch("prefix " + neg + " suffix") {
			t.Fatalf("false positive on extended token %q", neg)
		}
	}

	// PRD D4 homograph protection: M-10 (module) vs M10 (bolt).
	m10Strict, err := BuildCodeVariantSpec("M-10", true, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if m10Strict.HasBoundedCodeMatch("零件 M10 螺栓") {
		t.Fatal("hyphen-strict M-10 must reject M10 bolt")
	}
	if !m10Strict.HasBoundedCodeMatch("全角模块 Ｍ－１０") {
		t.Fatal("hyphen-strict M-10 must still recover fullwidth Ｍ－１０")
	}
	m10Loose, err := BuildCodeVariantSpec("M-10", true, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if !m10Loose.HasBoundedCodeMatch("零件 M10 螺栓") {
		t.Fatal("hyphen-loose M-10 should match M10 when explicitly enabled")
	}

	// Symmetric variant lexical query generation.
	if vq := BuildVariantLexicalQuery(spec); !strings.Contains(vq, "Ｅ２０３") {
		t.Fatalf("expected fullwidth variant in %q", vq)
	}
	fwSpec, err := BuildCodeVariantSpec("Ｅ２０３", true, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if vq := BuildVariantLexicalQuery(fwSpec); !strings.Contains(vq, "E203") {
		t.Fatalf("expected halfwidth variant in %q", vq)
	}
}

func TestAmbiguityDetection(t *testing.T) {
	// Exact fused tie across distinct files.
	tieItems := []Item{
		{KB: "demo", Path: "a.md", ChunkID: "c1", Score: 0.01639344, Routes: []string{"keyword"}},
		{KB: "demo", Path: "b.md", ChunkID: "c2", Score: 0.01639344, Routes: []string{"semantic"}},
	}
	if amb, detail := detectReadbackAmbiguity(tieItems, nil, 2); !amb || detail != "tied_cross_file_candidates" {
		t.Fatalf("expected tied_cross_file_candidates, got amb=%v detail=%q", amb, detail)
	}

	// Cross-route disagreement across distinct files.
	disagreeItems := []Item{
		{KB: "demo", Path: "a.md", ChunkID: "c1", Score: 0.0164, Routes: []string{"semantic"}},
		{KB: "demo", Path: "b.md", ChunkID: "c2", Score: 0.0161, Routes: []string{"keyword"}},
	}
	if amb, detail := detectReadbackAmbiguity(disagreeItems, nil, 2); !amb || detail != "cross_route_file_disagreement" {
		t.Fatalf("expected cross_route_file_disagreement, got amb=%v detail=%q", amb, detail)
	}

	// Near-tied raw lexical score across distinct files.
	nearTie := []Item{
		{KB: "demo", Path: "a.md", ChunkID: "c1", Score: 1.0 / 61, Routes: []string{"keyword"}},
		{KB: "demo", Path: "b.md", ChunkID: "c2", Score: 1.0 / 62, Routes: []string{"keyword"}},
	}
	if amb, detail := detectReadbackAmbiguity(nearTie, map[string]float64{"c1": 4.00, "c2": 3.96}, 1); !amb || detail != "near_tied_lexical_candidates" {
		t.Fatalf("expected near_tied_lexical_candidates, got amb=%v detail=%q", amb, detail)
	}

	// Clear lexical margin -> not ambiguous.
	if amb, detail := detectReadbackAmbiguity(nearTie, map[string]float64{"c1": 8.5, "c2": 2.1}, 1); amb {
		t.Fatalf("expected unambiguous clear margin, got detail=%q", detail)
	}

	// Same-file items -> not ambiguous.
	sameFile := []Item{
		{KB: "demo", Path: "a.md", ChunkID: "c1", Score: 0.01639344, Routes: []string{"keyword"}},
		{KB: "demo", Path: "a.md", ChunkID: "c2", Score: 0.01639344, Routes: []string{"keyword"}},
	}
	if amb, _ := detectReadbackAmbiguity(sameFile, nil, 1); amb {
		t.Fatal("same-file candidates should not be flagged as cross-file ambiguity")
	}
}

func TestScheduleGuardLoopAndStopScenarios(t *testing.T) {
	ctx := context.Background()
	origin := "orig-test"
	docBody := "---\ntitle: \"案例\"\n---\n# 案例\n\n## 现象\n后台看不到新的运行记录。\n\n## 原因\n写入队列被长期占满。\n"
	doc, err := Parse("demo", "cases/log-gap.md", docBody, "ed-v1", "test")
	if err != nil {
		t.Fatal(err)
	}
	var phenChunk, causeChunk Chunk
	for _, ch := range doc.Chunks {
		if strings.Contains(ch.Text, "看不到新的运行记录") {
			phenChunk = ch
		}
		if strings.Contains(ch.Text, "写入队列被长期占满") {
			causeChunk = ch
		}
	}
	if phenChunk.ID == "" || causeChunk.ID == "" {
		t.Fatalf("failed to locate test chunks: %+v", doc.Chunks)
	}
	view := View{Origin: origin, Epoch: 1, Mode: "server", Documents: []Document{doc}}
	chunks := map[string]Chunk{phenChunk.ID: phenChunk, causeChunk.ID: causeChunk}
	topItem := ChunkItem(phenChunk, origin)
	topItem.Score = 1.0 / 61
	topItem.Routes = []string{"keyword"}

	basePlan := QueryPlan{
		Action:   "+ask",
		Mode:     "server",
		PerFile:  DefaultAskPerFile,
		Capacity: DefaultCapacity,
		Semantic: RouteDecision{Enabled: false, Switch: SwitchOff, Reason: "explicit_off"},
		Rerank:   RouteDecision{Enabled: false, Switch: SwitchOmitted, Reason: "not_requested"},
		Schedule: RouteDecision{Enabled: true, Switch: SwitchOn, Reason: "explicit_on"},
	}

	// 1. Loop guard: pre-seeded signature or already-executed step blocks execution and falls back to baseline.
	t.Run("loop_guard_duplicate_signature", func(t *testing.T) {
		repo := &mockSchedRepo{view: view, readDoc: doc, readChunk: &phenChunk, readFresh: "current"}
		eng := &Engine{Repo: repo, Mode: "server"}
		g := newScheduleGuard("为什么后台看不到新的运行记录", 1)
		sig := "context_readback:demo:ed-v1:" + phenChunk.ID + ":4"
		g.seenSignatures[sig] = true

		got, rep, _, _ := eng.runBoundedSchedule(ctx, scheduleInput{
			Plan:          basePlan,
			Request:       Request{Kbs: []string{"demo"}, Q: "为什么后台看不到新的运行记录", Limit: 5, Schedule: boolPtr(true)},
			View:          view,
			Chunks:        chunks,
			BaselineItems: []Item{topItem},
			RankedRoutes:  1,
			Guard:         g,
		})
		if rep.StopReason != ScheduleStopLoopGuard || !rep.FallbackToBaseline || repo.readCalls != 0 || len(got) != 1 {
			t.Fatalf("expected loop_guard with 0 calls, got rep=%+v calls=%d len=%d", rep, repo.readCalls, len(got))
		}
	})

	t.Run("loop_guard_hard_step_limit", func(t *testing.T) {
		repo := &mockSchedRepo{view: view, readDoc: doc, readChunk: &phenChunk, readFresh: "current"}
		eng := &Engine{Repo: repo, Mode: "server"}
		g := newScheduleGuard("为什么后台看不到新的运行记录", 1)
		g.stepsExecuted = HardMaxScheduleSteps // simulate 1 step already executed

		got, rep, _, _ := eng.runBoundedSchedule(ctx, scheduleInput{
			Plan:          basePlan,
			Request:       Request{Kbs: []string{"demo"}, Q: "为什么后台看不到新的运行记录", Limit: 5, Schedule: boolPtr(true)},
			View:          view,
			Chunks:        chunks,
			BaselineItems: []Item{topItem},
			RankedRoutes:  1,
			Guard:         g,
		})
		if rep.StopReason != ScheduleStopLoopGuard || !rep.FallbackToBaseline || repo.readCalls != 0 || len(got) != 1 {
			t.Fatalf("expected hard step limit loop_guard, got rep=%+v calls=%d len=%d", rep, repo.readCalls, len(got))
		}
	})

	// 2. Out-of-scope: partial-chunk within handle refuses readback with 0 Read calls.
	t.Run("out_of_scope_partial_within", func(t *testing.T) {
		repo := &mockSchedRepo{view: view, readDoc: doc, readChunk: &phenChunk, readFresh: "current"}
		eng := &Engine{Repo: repo, Mode: "server"}
		got, rep, _, _ := eng.runBoundedSchedule(ctx, scheduleInput{
			Plan:             basePlan,
			Request:          Request{Kbs: []string{"demo"}, Q: "为什么后台看不到新的运行记录", Within: "h_partial", Limit: 5, Schedule: boolPtr(true)},
			View:             view,
			Chunks:           map[string]Chunk{phenChunk.ID: phenChunk},
			WithinWholeFiles: false,
			BaselineItems:    []Item{topItem},
			RankedRoutes:     1,
		})
		if rep.StopReason != ScheduleStopOutOfScope || rep.StopDetail != "partial_chunk_within_scope" || !rep.FallbackToBaseline || repo.readCalls != 0 || len(got) != 1 {
			t.Fatalf("expected out_of_scope partial_chunk_within_scope with 0 calls, got rep=%+v calls=%d len=%d", rep, repo.readCalls, len(got))
		}
	})

	// 3. Out-of-scope: Read returns mismatched edition -> discarded, fallback to baseline.
	t.Run("out_of_scope_version_mismatch", func(t *testing.T) {
		v2Doc := doc
		v2Doc.Edition = "ed-v2"
		v2Doc.FileHash = "different-hash"
		repo := &mockSchedRepo{view: view, readDoc: v2Doc, readChunk: &phenChunk, readFresh: "current"}
		eng := &Engine{Repo: repo, Mode: "server"}
		got, rep, _, _ := eng.runBoundedSchedule(ctx, scheduleInput{
			Plan:          basePlan,
			Request:       Request{Kbs: []string{"demo"}, Q: "为什么后台看不到新的运行记录", Limit: 5, Schedule: boolPtr(true)},
			View:          view,
			Chunks:        chunks,
			BaselineItems: []Item{topItem},
			RankedRoutes:  1,
		})
		if rep.StopReason != ScheduleStopOutOfScope || rep.StopDetail != "same_version_verification_failed" || !rep.FallbackToBaseline || len(got) != 1 {
			t.Fatalf("expected version mismatch fallback, got rep=%+v len=%d", rep, len(got))
		}
	})

	t.Run("rollback_discards_unverified_evidence", func(t *testing.T) {
		changed := causeChunk
		changed.Edition = "ed-changed"
		repo := &mockSchedRepo{view: view, readDoc: doc, readChunk: &phenChunk, readFresh: "current"}
		eng := &Engine{Repo: repo, Mode: "server"}
		got, rep, _, _ := eng.runBoundedSchedule(ctx, scheduleInput{
			Plan:          basePlan,
			Request:       Request{Kbs: []string{"demo"}, Q: "为什么后台看不到新的运行记录", Limit: 5, Schedule: boolPtr(true)},
			View:          view,
			Chunks:        map[string]Chunk{phenChunk.ID: phenChunk, causeChunk.ID: changed},
			BaselineItems: []Item{topItem},
			RankedRoutes:  1,
		})
		if rep.StopReason != ScheduleStopOutOfScope || !rep.FallbackToBaseline || rep.CallsUsed != 1 || len(got) != 1 || got[0].Ref != topItem.Ref {
			t.Fatalf("expected verification fallback, got %+v", rep)
		}
		step := rep.Steps[0]
		if rep.AddedCandidates != 0 || rep.ExtraCharsUsed != 0 || rep.Readback != nil || step.Decision != "fallback" || step.AddedHits != 0 || step.CharsUsed != 0 || len(step.TargetRefs) != 0 {
			t.Fatalf("unverified evidence leaked into report: %+v", rep)
		}
	})

	// 4. Out-of-scope: Direct mode chunks-only cannot perform line-window readback.
	t.Run("out_of_scope_direct_mode", func(t *testing.T) {
		repo := &mockSchedRepo{view: view, readDoc: doc, readChunk: &phenChunk, readFresh: "current"}
		eng := &Engine{Repo: repo, Mode: "direct"}
		got, rep, _, _ := eng.runBoundedSchedule(ctx, scheduleInput{
			Plan:          basePlan,
			Request:       Request{Kbs: []string{"demo"}, Q: "为什么后台看不到新的运行记录", Limit: 5, Schedule: boolPtr(true)},
			View:          view,
			Chunks:        chunks,
			BaselineItems: []Item{topItem},
			RankedRoutes:  1,
		})
		if rep.StopReason != ScheduleStopOutOfScope || repo.readCalls != 0 || len(got) != 1 {
			t.Fatalf("expected direct out_of_scope with 0 calls, got rep=%+v calls=%d", rep, repo.readCalls)
		}
	})

	// 5. Budget exhausted: max_steps=0, max_calls=0, tiny max_chars, per_file=1.
	t.Run("budget_exhausted_variants", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			budget  *ScheduleBudget
			perFile int
			wantCalls int
		}{
			{"max_steps_0", &ScheduleBudget{MaxSteps: intPtr(0)}, 3, 0},
			{"max_calls_0", &ScheduleBudget{MaxCalls: intPtr(0)}, 3, 0},
			{"max_chars_0", &ScheduleBudget{MaxChars: intPtr(0)}, 3, 0},
			{"max_chars_too_small", &ScheduleBudget{MaxChars: intPtr(5)}, 3, 1},
			{"per_file_1", nil, 1, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo := &mockSchedRepo{view: view, readDoc: doc, readChunk: &phenChunk, readFresh: "current"}
				eng := &Engine{Repo: repo, Mode: "server"}
				plan := basePlan
				plan.PerFile = tc.perFile
				got, rep, _, _ := eng.runBoundedSchedule(ctx, scheduleInput{
					Plan:          plan,
					Request:       Request{Kbs: []string{"demo"}, Q: "为什么后台看不到新的运行记录", Limit: 5, Schedule: boolPtr(true), ScheduleBudget: tc.budget},
					View:          view,
					Chunks:        chunks,
					BaselineItems: []Item{topItem},
					RankedRoutes:  1,
				})
				if rep.StopReason != ScheduleStopBudgetExhausted || !rep.FallbackToBaseline || len(got) != 1 || repo.readCalls != tc.wantCalls {
					t.Fatalf("%s: rep=%+v calls=%d wantCalls=%d len=%d", tc.name, rep, repo.readCalls, tc.wantCalls, len(got))
				}
			})
		}
	})

	// 6. Model disabled: 0 baseline hits on non-code query with semantic=false.
	t.Run("model_disabled_zero_hits", func(t *testing.T) {
		repo := &mockSchedRepo{view: view}
		eng := &Engine{Repo: repo, Mode: "server"}
		got, rep, _, _ := eng.runBoundedSchedule(ctx, scheduleInput{
			Plan:          basePlan,
			Request:       Request{Kbs: []string{"demo"}, Q: "为什么吞吐下降", Semantic: boolPtr(false), Limit: 5, Schedule: boolPtr(true)},
			View:          view,
			Chunks:        chunks,
			BaselineItems: []Item{},
			RankedRoutes:  1,
		})
		if rep.StopReason != ScheduleStopModelDisabled || rep.ModelCallsUsed != 0 || repo.readCalls != 0 || repo.lexicalCalls != 0 || len(got) != 0 {
			t.Fatalf("expected model_disabled with 0 calls, got rep=%+v", rep)
		}
	})

	// 7. Ambiguous multi-code query stops with 0 backend calls.
	t.Run("ambiguous_multi_code", func(t *testing.T) {
		repo := &mockSchedRepo{view: view}
		eng := &Engine{Repo: repo, Mode: "server"}
		got, rep, _, _ := eng.runBoundedSchedule(ctx, scheduleInput{
			Plan:          basePlan,
			Request:       Request{Kbs: []string{"demo"}, Q: "E203 和 E417 的区别", Limit: 5, Schedule: boolPtr(true)},
			View:          view,
			Chunks:        chunks,
			BaselineItems: []Item{topItem},
			RankedRoutes:  1,
		})
		if rep.StopReason != ScheduleStopAmbiguous || rep.StopDetail != "multiple_code_identifiers" || repo.lexicalCalls != 0 || len(got) != 1 {
			t.Fatalf("expected ambiguous multi-code stop with 0 calls, got rep=%+v calls=%d", rep, repo.lexicalCalls)
		}
	})

	// 8. Positive readback succeeds cleanly and records provenance without raw text in strategy.
	t.Run("positive_same_version_readback", func(t *testing.T) {
		repo := &mockSchedRepo{view: view, readDoc: doc, readChunk: &phenChunk, readFresh: "current"}
		eng := &Engine{Repo: repo, Mode: "server"}
		got, rep, steps, _ := eng.runBoundedSchedule(ctx, scheduleInput{
			Plan:          basePlan,
			Request:       Request{Kbs: []string{"demo"}, Q: "为什么后台看不到新的运行记录", Limit: 5, Schedule: boolPtr(true)},
			View:          view,
			Chunks:        chunks,
			BaselineItems: []Item{topItem},
			RankedRoutes:  1,
		})
		if rep.StopReason != ScheduleStopCompleted || rep.StepsExecuted != 1 || rep.CallsUsed != 1 || rep.ModelCallsUsed != 0 || rep.AddedCandidates != 1 {
			t.Fatalf("unexpected completed readback report: %+v", rep)
		}
		if len(got) != 2 || got[1].ChunkID != causeChunk.ID || !strings.Contains(got[1].Text, "写入队列被长期占满") {
			t.Fatalf("expected cause chunk inserted at rank 2, got %+v", got)
		}
		if rep.Readback == nil || rep.Readback.Edition != "ed-v1" || rep.Readback.AddedChunkID != causeChunk.ID || rep.Readback.ExtraChars <= 0 {
			t.Fatalf("unexpected readback provenance: %+v", rep.Readback)
		}
		if len(steps) != 2 || steps[0].Stage != "schedule_decision" || steps[1].Stage != "schedule_followup" {
			t.Fatalf("unexpected trace steps: %+v", steps)
		}
	})

	// 9. verifyScheduledItems invariant checks.
	t.Run("verify_scheduled_items_invariants", func(t *testing.T) {
		badScope := topItem
		badScope.ChunkID = "unallowed-chunk"
		if err := verifyScheduledItems([]Item{badScope}, chunks, []string{"demo"}, origin, 3, 100); err == nil {
			t.Fatal("expected error for out-of-scope chunk")
		}
		badKB := topItem
		badKB.KB = "other"
		if err := verifyScheduledItems([]Item{badKB}, chunks, []string{"demo"}, origin, 3, 100); err == nil {
			t.Fatal("expected error for out-of-KB item")
		}
		if err := verifyScheduledItems([]Item{topItem, topItem}, chunks, []string{"demo"}, origin, 3, 100); err == nil {
			t.Fatal("expected error for duplicate item")
		}
		causeItem := ChunkItem(causeChunk, origin)
		if err := verifyScheduledItems([]Item{topItem, causeItem}, chunks, []string{"demo"}, origin, 1, 100); err == nil {
			t.Fatal("expected error when per_file=1 exceeded")
		}
		if err := verifyScheduledItems([]Item{topItem, causeItem}, chunks, []string{"demo"}, origin, 3, 1); err == nil {
			t.Fatal("expected error when capacity=1 exceeded")
		}
	})
}
