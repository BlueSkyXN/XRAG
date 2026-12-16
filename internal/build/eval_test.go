package build

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/contracts"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/evaluation"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

// 隐藏可选接口，以验证内层只实现 Repository 时仍执行严格检索。
type strictFrozenTestRepo struct{ core.Repository }

func openEvalTestStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateKB(ctx, "demo", "Demo"); err != nil {
		t.Fatal(err)
	}
	return s
}

func publishEvalDoc(t *testing.T, s *store.Store, path, body string) core.Document {
	t.Helper()
	ctx := context.Background()
	doc, err := core.Parse("demo", path, body, core.ID("ed_"), "manual")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Stage(ctx, doc); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(ctx, doc, store.Job{}, "", ""); err != nil {
		t.Fatal(err)
	}
	return doc
}

func runDailyQueryDirect(t *testing.T, b *Builder, action string, payload map[string]any) (core.Response, error) {
	t.Helper()
	ctx := context.Background()
	spec, ok := contracts.Find(action)
	if !ok {
		t.Fatalf("unknown contract action: %s", action)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := contracts.Decode(spec, raw)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := b.EngineFor(ctx, req.Kbs)
	if err != nil {
		t.Fatal(err)
	}
	return eng.Run(ctx, action, req, "tester")
}

func itemChunkIDs(items []core.Item) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.KB+":"+it.Path+"#"+it.ChunkID)
	}
	return out
}

func TestFrozenRepoRelaxedLexical(t *testing.T) {
	ctx := context.Background()
	s := openEvalTestStore(t)
	publishEvalDoc(t, s, "manual/errors.md", "日志丢失可能发生在队列满时。")
	view, err := s.Snapshot(ctx, []string{"demo"})
	if err != nil {
		t.Fatal(err)
	}
	// 冻结后新增的匹配文件不能进入本次检索范围。
	publishEvalDoc(t, s, "manual/later.md", "日志丢失可能发生在队列满时。")
	for _, tc := range []struct {
		name string
		repo core.Repository
		want int
	}{
		{"delegates to relaxed Store", s, 1},
		{"falls back to strict repository", strictFrozenTestRepo{s}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := core.Engine{Repo: frozenRepo{Repository: tc.repo, View: view}, Mode: "server"}
			query := core.Request{Kbs: []string{"demo"}, Q: "日志丢失怎么排查", Limit: 5}
			ask, err := engine.Run(ctx, "+ask", query, "tester")
			if err != nil {
				t.Fatal(err)
			}
			if ask.Returned != tc.want || (tc.want > 0 && ask.Items[0].Path != "manual/errors.md") {
				t.Fatalf("question recall: %+v", ask)
			}
			keyword, err := engine.Run(ctx, "search.keyword", query, "tester")
			if err != nil || keyword.Returned != 0 {
				t.Fatalf("strict keyword changed: %+v, %v", keyword, err)
			}
			query.Q = "日志丢失"
			short, err := engine.Run(ctx, "+ask", query, "tester")
			if err != nil || short.Returned != 1 || short.Items[0].Path != "manual/errors.md" {
				t.Fatalf("frozen scope or fallback changed: %+v, %v", short, err)
			}
		})
	}
}

// TestDailyVsAlgorithmEvalPerFileFiveNoiseOneTarget verifies SPEC T07 / 8.2:
// 5 high-scoring chunks in one file + 1 lower-scoring target chunk in another file (K=5).
// First confirms identical parameters produce aligned results between normal daily query and eval,
// then compares daily defaults (target ranks 4th) against per_file=100 (target falls out of top 5).
func TestDailyVsAlgorithmEvalPerFileFiveNoiseOneTarget(t *testing.T) {
	ctx := context.Background()
	s := openEvalTestStore(t)

	var noise strings.Builder
	for i := 1; i <= 5; i++ {
		if i > 1 {
			noise.WriteString("\n")
		}
		fmt.Fprintf(&noise, "## S%d\npump42 pump42 pump42 pump42 pump42 section%d\n", i, i)
	}
	noiseDoc := publishEvalDoc(t, s, "manual/noise.md", noise.String())
	if len(noiseDoc.Chunks) != 5 {
		t.Fatalf("expected 5 noise chunks, got %d", len(noiseDoc.Chunks))
	}

	filler := make([]string, 55)
	for i := range filler {
		filler[i] = fmt.Sprintf("fillerword%02d", i)
	}
	targetBody := "## Answer\npump42 target_anchor " + strings.Join(filler, " ") + "\n"
	targetDoc := publishEvalDoc(t, s, "manual/target.md", targetBody)
	if len(targetDoc.Chunks) != 1 {
		t.Fatalf("expected 1 target chunk, got %d", len(targetDoc.Chunks))
	}

	set, err := s.SaveEvalSet(ctx, evaluation.Set{
		KB:   "demo",
		Name: "per-file-alignment",
		Cases: []evaluation.Case{{
			ID:       "target-rank",
			Question: "pump42",
			Expected: []evaluation.Expected{{Path: "manual/target.md", Anchor: "target_anchor"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := evaluation.Request{Set: set, Strategies: []string{"ask"}, K: 5}
	b := &Builder{Store: s}

	// 1) Align identical parameters under daily defaults (per_file omitted -> 3, max_chars omitted -> 8000).
	directDefault, err := runDailyQueryDirect(t, b, "+ask", map[string]any{
		"kbs":   []string{"demo"},
		"q":     "pump42",
		"limit": 5,
		"trace": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dailyDefault, err := b.RunDailyEval(ctx, "demo", "tester", req)
	if err != nil {
		t.Fatal(err)
	}
	if len(dailyDefault.Rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(dailyDefault.Rows))
	}
	rowDaily := dailyDefault.Rows[0]
	if rowDaily.Score.FirstRank != 4 || rowDaily.Score.Hit != 1 || rowDaily.Score.ReciprocalRank != 0.25 {
		t.Fatalf("under daily defaults target must rank 4th, got %+v (items=%v)", rowDaily.Score, itemChunkIDs(rowDaily.Items))
	}
	if core.JSON(itemChunkIDs(directDefault.Items)) != core.JSON(itemChunkIDs(rowDaily.Items)) {
		t.Fatalf("daily eval items diverged from normal daily query:\ndirect=%v\neval=%v", itemChunkIDs(directDefault.Items), itemChunkIDs(rowDaily.Items))
	}
	if directDefault.Returned != 4 || rowDaily.Returned != 4 || directDefault.Items[3].Path != "manual/target.md" {
		t.Fatalf("expected 4 items with target at index 3: direct=%v eval=%v", itemChunkIDs(directDefault.Items), itemChunkIDs(rowDaily.Items))
	}

	// 2) Align identical parameters under per_file=100, max_chars=200000 across direct query, daily eval override, and built-in RunEval.
	directPerFile100, err := runDailyQueryDirect(t, b, "+ask", map[string]any{
		"kbs":       []string{"demo"},
		"q":         "pump42",
		"limit":     5,
		"per_file":  100,
		"max_chars": 200000,
		"trace":     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dailyPerFile100, err := b.RunEvalWithOptions(ctx, "demo", "tester", req, evaluation.RunOptions{
		Mode:      evaluation.ModeDailyBehavior,
		PerFile:   100,
		MaxChars:  200000,
		SaveScope: "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	job, err := s.Enqueue(ctx, "demo", "eval", "tester", "", req)
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := s.Claim(ctx)
	if err != nil || !ok || claimed.ID != job.ID {
		t.Fatalf("claim eval job failed: ok=%v err=%v", ok, err)
	}
	algoOut, err := b.RunEval(ctx, claimed)
	if err != nil {
		t.Fatal(err)
	}
	algoReport := algoOut.(evaluation.Report)

	rowDaily100 := dailyPerFile100.Rows[0]
	rowAlgo := algoReport.Rows[0]
	if rowDaily100.Score.Hit != 0 || rowDaily100.Score.FirstRank != 0 || rowAlgo.Score.Hit != 0 || rowAlgo.Score.FirstRank != 0 {
		t.Fatalf("under per_file=100 target must fall out of top 5: daily100=%+v algo=%+v", rowDaily100.Score, rowAlgo.Score)
	}
	if len(directPerFile100.Items) != 5 || len(rowDaily100.Items) != 5 || len(rowAlgo.Items) != 5 {
		t.Fatalf("expected 5 noise items under per_file=100: direct=%d daily100=%d algo=%d", len(directPerFile100.Items), len(rowDaily100.Items), len(rowAlgo.Items))
	}
	if core.JSON(itemChunkIDs(directPerFile100.Items)) != core.JSON(itemChunkIDs(rowDaily100.Items)) ||
		core.JSON(itemChunkIDs(rowDaily100.Items)) != core.JSON(itemChunkIDs(rowAlgo.Items)) {
		t.Fatalf("aligned per_file=100 runs must match:\ndirect=%v\ndaily100=%v\nalgo=%v",
			itemChunkIDs(directPerFile100.Items), itemChunkIDs(rowDaily100.Items), itemChunkIDs(rowAlgo.Items))
	}
	alignedCmp := evaluation.CompareReports(dailyPerFile100, algoReport)
	if !alignedCmp.SameCorpus || !alignedCmp.Aligned || len(alignedCmp.Rows) != 1 || !alignedCmp.Rows[0].OrderMatch {
		t.Fatalf("expected aligned comparison between daily(per_file=100) and algorithm_experiment: %+v", alignedCmp)
	}

	// 3) Compare different parameters AFTER alignment is confirmed.
	paramDiffCmp := evaluation.CompareReports(dailyDefault, algoReport)
	if !paramDiffCmp.SameCorpus || paramDiffCmp.SameParameters || paramDiffCmp.Aligned {
		t.Fatalf("expected same corpus but different parameters: %+v", paramDiffCmp)
	}
	if paramDiffCmp.Rows[0].Change != "hit_lost" || paramDiffCmp.Rows[0].FirstRankA != 4 || paramDiffCmp.Rows[0].FirstRankB != 0 {
		t.Fatalf("expected rank 4 -> miss diff: %+v", paramDiffCmp.Rows[0])
	}

	// 4) Verify every required metadata field is explicitly recorded on both profiles.
	if dailyDefault.Profile == nil || algoReport.Profile == nil {
		t.Fatalf("missing execution profile: daily=%+v algo=%+v", dailyDefault.Profile, algoReport.Profile)
	}
	if dailyDefault.Profile.Mode != evaluation.ModeDailyBehavior || algoReport.Profile.Mode != evaluation.ModeAlgorithmExperiment {
		t.Fatalf("mode mismatch: daily=%s algo=%s", dailyDefault.Profile.Mode, algoReport.Profile.Mode)
	}
	if dailyDefault.Profile.Corpus != algoReport.Profile.Corpus || dailyDefault.Profile.Corpus.DocumentCount != 2 || dailyDefault.Profile.Corpus.ChunkCount != 6 {
		t.Fatalf("corpus version mismatch: daily=%+v algo=%+v", dailyDefault.Profile.Corpus, algoReport.Profile.Corpus)
	}
	if dailyDefault.Profile.EffectivePerFile["ask"] != 3 || algoReport.Profile.EffectivePerFile["ask"] != 100 {
		t.Fatalf("effective per_file mismatch: daily=%+v algo=%+v", dailyDefault.Profile.EffectivePerFile, algoReport.Profile.EffectivePerFile)
	}
	if dailyDefault.Profile.EffectiveMaxChars != 8000 || algoReport.Profile.EffectiveMaxChars != 200000 {
		t.Fatalf("effective max_chars mismatch: daily=%d algo=%d", dailyDefault.Profile.EffectiveMaxChars, algoReport.Profile.EffectiveMaxChars)
	}
	if dailyDefault.Profile.CandidateWindow.CompactKeywordCap != 200 || algoReport.Profile.CandidateWindow.CompactKeywordCap != 0 {
		t.Fatalf("candidate window mismatch: daily=%+v algo=%+v", dailyDefault.Profile.CandidateWindow, algoReport.Profile.CandidateWindow)
	}
	if rowDaily.ExecutionPath != "metadata_projection_then_page_hydration" || rowAlgo.ExecutionPath != "frozen_snapshot" {
		t.Fatalf("execution path mismatch: daily=%s algo=%s", rowDaily.ExecutionPath, rowAlgo.ExecutionPath)
	}
	if dailyDefault.Profile.PartialFailurePolicy != evaluation.PartialFailureScoreDegraded || algoReport.Profile.PartialFailurePolicy != evaluation.PartialFailureFailZero {
		t.Fatalf("partial failure policy mismatch: daily=%s algo=%s", dailyDefault.Profile.PartialFailurePolicy, algoReport.Profile.PartialFailurePolicy)
	}
}

func TestDailyVsAlgorithmEvalPartialFailureScoring(t *testing.T) {
	ctx := context.Background()
	s := openEvalTestStore(t)
	publishEvalDoc(t, s, "manual/a.md", "# 日志\n日志样本")
	set, err := s.SaveEvalSet(ctx, evaluation.Set{
		KB:   "demo",
		Name: "partial-failure",
		Cases: []evaluation.Case{{
			ID:       "hit",
			Question: "日志",
			Expected: []evaluation.Expected{{Path: "manual/a.md", Anchor: "日志样本"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Embedding endpoint is configured and unreachable; semantic branch fails and +ask falls back to lexical with ExecutionPartial=true.
	b := &Builder{Store: s, Config: adapters.Config{Embedding: &adapters.Endpoint{URL: "http://127.0.0.1:1", Model: "m", Dimension: 2}}}
	req := evaluation.Request{Set: set, Strategies: []string{"ask", "ask_lexical"}, K: 5}

	// Normal daily query returns partial lexical fallback without top-level error.
	directAsk, err := runDailyQueryDirect(t, b, "+ask", map[string]any{"kbs": []string{"demo"}, "q": "日志", "limit": 5, "trace": true})
	if err != nil || !directAsk.Coverage.ExecutionPartial || directAsk.Returned != 1 {
		t.Fatalf("expected direct daily ask to degrade partially with lexical hit: resp=%+v err=%v", directAsk, err)
	}

	dailyReport, err := b.RunDailyEval(ctx, "demo", "tester", req)
	if err != nil {
		t.Fatal(err)
	}
	dailyBy := map[string]evaluation.Row{}
	for _, r := range dailyReport.Rows {
		dailyBy[r.Strategy] = r
	}
	if dailyBy["ask"].Error != nil || !dailyBy["ask"].ExecutionPartial || dailyBy["ask"].Score.Hit != 1 {
		t.Fatalf("daily ask should preserve degraded hit and flag ExecutionPartial: %+v", dailyBy["ask"])
	}
	if dailyBy["ask_lexical"].Error != nil || dailyBy["ask_lexical"].ExecutionPartial || dailyBy["ask_lexical"].Score.Hit != 1 {
		t.Fatalf("daily ask_lexical must skip semantic cleanly: %+v", dailyBy["ask_lexical"])
	}
	dailySum := map[string]evaluation.Summary{}
	for _, sum := range dailyReport.Summaries {
		dailySum[sum.Strategy] = sum
	}
	if dailySum["ask"].Errors != 0 || dailySum["ask"].PartialExecutions != 1 || dailySum["ask"].HitAtK != 1 {
		t.Fatalf("unexpected daily ask summary: %+v", dailySum["ask"])
	}

	// Algorithm experiment keeps existing fail_zero behavior on ExecutionPartial.
	algoReport, err := b.RunEvalWithOptions(ctx, "demo", "tester", req, evaluation.AlgorithmExperimentOptions())
	if err != nil {
		t.Fatal(err)
	}
	algoBy := map[string]evaluation.Row{}
	for _, r := range algoReport.Rows {
		algoBy[r.Strategy] = r
	}
	if algoBy["ask"].Error == nil || algoBy["ask"].Error.Code != "EVAL_EXECUTION_PARTIAL" || !algoBy["ask"].ExecutionPartial || algoBy["ask"].Score.Hit != 0 {
		t.Fatalf("algorithm experiment must fail_zero on ExecutionPartial: %+v", algoBy["ask"])
	}
	if algoBy["ask_lexical"].Error != nil || algoBy["ask_lexical"].ExecutionPartial || algoBy["ask_lexical"].Score.Hit != 1 {
		t.Fatalf("algorithm ask_lexical must succeed: %+v", algoBy["ask_lexical"])
	}

	// Aligning partial failure policy in daily mode aligns the scoring outcome with algorithm mode.
	dailyFailZero, err := b.RunEvalWithOptions(ctx, "demo", "tester", req, evaluation.RunOptions{
		Mode:                 evaluation.ModeDailyBehavior,
		PartialFailurePolicy: evaluation.PartialFailureFailZero,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmp := evaluation.CompareReports(dailyFailZero, algoReport)
	if !cmp.Aligned {
		t.Fatalf("aligning partial failure policy should align rows: %+v", cmp)
	}
}

func TestDailyEvalCharLimitAndExecutionPaths(t *testing.T) {
	ctx := context.Background()
	s := openEvalTestStore(t)
	// Publish 8 high-scoring single-chunk files (~1050 chars each = ~8400 chars > daily default 8000)
	// plus 1 lower-scoring target file (~1050 chars) so under K=10, max_chars=8000 truncates before target.
	highTerms := strings.Repeat("uniqterm ", 20)
	highPad := strings.Repeat("alpha ", 140)
	for i := 1; i <= 8; i++ {
		doc := publishEvalDoc(t, s, fmt.Sprintf("manual/big%d.md", i), fmt.Sprintf("## Big%d\n%s%s\n", i, highTerms, highPad))
		if len(doc.Chunks) != 1 {
			t.Fatalf("expected 1 chunk for big%d.md, got %d", i, len(doc.Chunks))
		}
	}
	targetPad := strings.Repeat("omega ", 150)
	targetDoc := publishEvalDoc(t, s, "manual/target.md", "## Target\nuniqterm "+targetPad+" target_char_anchor\n")
	if len(targetDoc.Chunks) != 1 {
		t.Fatalf("expected 1 chunk for target.md, got %d", len(targetDoc.Chunks))
	}

	set, err := s.SaveEvalSet(ctx, evaluation.Set{
		KB:   "demo",
		Name: "char-limit-and-paths",
		Cases: []evaluation.Case{{
			ID:       "char-cap",
			Question: "uniqterm",
			Expected: []evaluation.Expected{{Path: "manual/target.md", Anchor: "target_char_anchor"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	b := &Builder{Store: s}
	req := evaluation.Request{Set: set, Strategies: []string{"keyword", "ask"}, K: 10}

	daily, err := b.RunDailyEval(ctx, "demo", "tester", req)
	if err != nil {
		t.Fatal(err)
	}
	dailyBy := map[string]evaluation.Row{}
	for _, r := range daily.Rows {
		dailyBy[r.Strategy] = r
	}
	// Daily default max_chars=8000 truncates page 1 before rank-9 item (manual/target.md).
	if dailyBy["ask"].ExecutionPath != "metadata_projection_then_page_hydration" {
		t.Fatalf("expected compact daily ask execution path, got %s", dailyBy["ask"].ExecutionPath)
	}
	if dailyBy["keyword"].ExecutionPath != "indexed_metadata_then_page_hydration" {
		t.Fatalf("expected indexed daily keyword execution path, got %s", dailyBy["keyword"].ExecutionPath)
	}
	if !dailyBy["ask"].DisplayTruncated || !dailyBy["ask"].HasNextPage || dailyBy["ask"].Score.Hit != 0 {
		t.Fatalf("expected daily 8000-char limit to truncate before target: %+v", dailyBy["ask"])
	}

	// Raising max_chars to 200000 aligns with algorithm_experiment (all 9 items fit on page 1).
	daily200k, err := b.RunEvalWithOptions(ctx, "demo", "tester", req, evaluation.RunOptions{
		Mode:     evaluation.ModeDailyBehavior,
		MaxChars: 200000,
	})
	if err != nil {
		t.Fatal(err)
	}
	algo, err := b.RunEvalWithOptions(ctx, "demo", "tester", req, evaluation.AlgorithmExperimentOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range daily200k.Rows {
		if r.DisplayTruncated || r.HasNextPage || r.Score.Hit != 1 {
			t.Fatalf("expected 200k max_chars daily row to hit without truncation: %+v", r)
		}
	}
	for _, r := range algo.Rows {
		if r.ExecutionPath != "frozen_snapshot" || r.Score.Hit != 1 {
			t.Fatalf("expected algorithm_experiment row to hit via frozen_snapshot: %+v", r)
		}
	}
	cmp := evaluation.CompareReports(daily200k, algo)
	if !cmp.Aligned {
		t.Fatalf("expected daily(max_chars=200000) to align with algorithm_experiment: %+v", cmp)
	}
}

func TestDailyEvalMissingBuildPluginDoesNotBlockAndStaleFails(t *testing.T) {
	ctx := context.Background()
	s := openEvalTestStore(t)
	publishEvalDoc(t, s, "manual/a.md", "# A\nalpha_hit")
	// Configure a missing parser plugin on KB settings; read-only daily eval must still run via ForQuery.
	opts, err := s.KBSettings(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	opts.ParserPlugin = "missing-parser"
	if _, err := s.SetKBSettings(ctx, "demo", opts, opts.Revision); err != nil {
		t.Fatal(err)
	}
	b := &Builder{Store: s}
	goodSet := evaluation.Set{
		KB:   "demo",
		Name: "plugin-isolation",
		Cases: []evaluation.Case{{
			ID:       "ok",
			Question: "alpha_hit",
			Expected: []evaluation.Expected{{Path: "manual/a.md", Anchor: "alpha_hit"}},
		}},
	}
	rep, err := b.RunDailyEval(ctx, "demo", "tester", evaluation.Request{Set: goodSet, Strategies: []string{"ask"}, K: 5})
	if err != nil {
		t.Fatalf("daily eval must not be blocked by missing build plugin: %v", err)
	}
	if len(rep.Rows) != 1 || rep.Rows[0].Score.Hit != 1 {
		t.Fatalf("unexpected daily eval result: %+v", rep.Rows)
	}

	staleSet := evaluation.Set{
		KB:   "demo",
		Name: "stale-anchor",
		Cases: []evaluation.Case{{
			ID:       "stale",
			Question: "alpha_hit",
			Expected: []evaluation.Expected{{Path: "manual/a.md", Anchor: "nonexistent_anchor"}},
		}},
	}
	if _, err := b.RunDailyEval(ctx, "demo", "tester", evaluation.Request{Set: staleSet, Strategies: []string{"ask"}, K: 5}); err == nil || core.AsError(err).Code != "EVAL_DATASET_INVALID" {
		t.Fatalf("expected EVAL_DATASET_INVALID for stale anchor, got %v", err)
	}
}
