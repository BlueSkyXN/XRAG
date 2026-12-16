package tests

import (
	"fmt"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/evaluation"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/server"
)

// TestB1DailyAppExecuteMatchesDailyEvalAndComparesPerFile100 verifies SPEC T07 end-to-end
// through server.App.Execute (normal daily entry), Builder.RunDailyEval, and Builder.RunEval.
func TestB1DailyAppExecuteMatchesDailyEvalAndComparesPerFile100(t *testing.T) {
	s, _ := setup(t)

	var noise strings.Builder
	for i := 1; i <= 5; i++ {
		if i > 1 {
			noise.WriteString("\n")
		}
		fmt.Fprintf(&noise, "## S%d\npump42 pump42 pump42 pump42 pump42 part%d\n", i, i)
	}
	pub(t, s, "manual/noise.md", noise.String())

	filler := make([]string, 55)
	for i := range filler {
		filler[i] = fmt.Sprintf("word%02d", i)
	}
	pub(t, s, "manual/target.md", "## Answer\npump42 target_anchor "+strings.Join(filler, " ")+"\n")

	key, err := s.CreateKey(ctx, "reader", "reader", []string{"demo"})
	must(t, err)
	principal, err := s.Authenticate(ctx, key)
	must(t, err)
	b := &build.Builder{Store: s}
	app := server.New(s, b, nil)

	set, err := s.SaveEvalSet(ctx, evaluation.Set{
		KB:   "demo",
		Name: "b1-t07-per-file",
		Cases: []evaluation.Case{{
			ID:       "t07-per-file",
			Question: "pump42",
			Expected: []evaluation.Expected{{Path: "manual/target.md", Anchor: "target_anchor"}},
		}},
	})
	must(t, err)
	req := evaluation.Request{Set: set, Strategies: []string{"ask"}, K: 5}

	// 1) Normal App.Execute with daily defaults (per_file omitted -> 3) vs RunDailyEval.
	rawDefault, err := app.Execute(ctx, principal, "+ask", []byte(`{"kbs":["demo"],"q":"pump42","limit":5,"trace":true}`))
	must(t, err)
	respDefault := rawDefault.(core.Response)
	dailyDefault, err := b.RunDailyEval(ctx, "demo", principal.ID, req)
	must(t, err)

	if respDefault.Returned != 4 || respDefault.Items[3].Path != "manual/target.md" {
		t.Fatalf("App.Execute daily default must rank target 4th: %+v", respDefault.Items)
	}
	rowDefault := dailyDefault.Rows[0]
	if rowDefault.Score.FirstRank != 4 || rowDefault.Score.Hit != 1 || rowDefault.Score.ReciprocalRank != 0.25 {
		t.Fatalf("RunDailyEval default must rank target 4th: %+v", rowDefault.Score)
	}
	if len(respDefault.Items) != len(rowDefault.Items) {
		t.Fatalf("item count mismatch: app=%d eval=%d", len(respDefault.Items), len(rowDefault.Items))
	}
	for i := range respDefault.Items {
		if respDefault.Items[i].ChunkID != rowDefault.Items[i].ChunkID || respDefault.Items[i].Path != rowDefault.Items[i].Path {
			t.Fatalf("daily item %d diverged: app=%+v eval=%+v", i, respDefault.Items[i], rowDefault.Items[i])
		}
	}

	// 2) Normal App.Execute with explicit per_file=100 vs RunEvalWithOptions(daily, per_file=100) vs RunEval(algorithm_experiment).
	raw100, err := app.Execute(ctx, principal, "+ask", []byte(`{"kbs":["demo"],"q":"pump42","limit":5,"per_file":100,"max_chars":200000,"trace":true}`))
	must(t, err)
	resp100 := raw100.(core.Response)
	daily100, err := b.RunEvalWithOptions(ctx, "demo", principal.ID, req, evaluation.RunOptions{
		Mode:      evaluation.ModeDailyBehavior,
		PerFile:   100,
		MaxChars:  200000,
		SaveScope: "none",
	})
	must(t, err)
	j := claim(t, s, "eval", req)
	algoOut, err := b.RunEval(ctx, j)
	must(t, err)
	algo := algoOut.(evaluation.Report)

	if resp100.Returned != 5 {
		t.Fatalf("expected 5 items under per_file=100, got %d", resp100.Returned)
	}
	for _, it := range resp100.Items {
		if it.Path != "manual/noise.md" {
			t.Fatalf("expected target to fall out of top 5 under per_file=100, got %+v", resp100.Items)
		}
	}
	if daily100.Rows[0].Score.Hit != 0 || algo.Rows[0].Score.Hit != 0 {
		t.Fatalf("per_file=100 evals must miss target in top 5: daily100=%+v algo=%+v", daily100.Rows[0].Score, algo.Rows[0].Score)
	}
	for i := range resp100.Items {
		if resp100.Items[i].ChunkID != daily100.Rows[0].Items[i].ChunkID || resp100.Items[i].ChunkID != algo.Rows[0].Items[i].ChunkID {
			t.Fatalf("aligned per_file=100 item %d diverged: app=%s daily100=%s algo=%s",
				i, resp100.Items[i].ChunkID, daily100.Rows[0].Items[i].ChunkID, algo.Rows[0].Items[i].ChunkID)
		}
	}

	// 3) Confirm identical-parameter alignment before different-parameter diff.
	if cmpAligned := evaluation.CompareReports(daily100, algo); !cmpAligned.SameCorpus || !cmpAligned.Aligned {
		t.Fatalf("aligned per_file=100 comparison failed: %+v", cmpAligned)
	}
	cmpDiff := evaluation.CompareReports(dailyDefault, algo)
	if !cmpDiff.SameCorpus || cmpDiff.SameParameters || cmpDiff.Aligned || cmpDiff.Rows[0].Change != "hit_lost" {
		t.Fatalf("different-parameter comparison unexpected: %+v", cmpDiff)
	}
}

// TestB1CompactCandidateWindowTraceMatchesProfile verifies the recorded candidate window
// (200 in daily compact QueryView vs uncapped in frozen_snapshot) matches runtime trace.
func TestB1CompactCandidateWindowTraceMatchesProfile(t *testing.T) {
	s, _ := setup(t)
	var doc strings.Builder
	for i := 1; i <= 205; i++ {
		if i > 1 {
			doc.WriteString("\n")
		}
		fmt.Fprintf(&doc, "## Chunk%03d\nwindowprobe entry%03d\n", i, i)
	}
	pub(t, s, "manual/many.md", doc.String())

	set, err := s.SaveEvalSet(ctx, evaluation.Set{
		KB:   "demo",
		Name: "b1-candidate-window",
		Cases: []evaluation.Case{{
			ID:       "window-205",
			Question: "windowprobe",
			Expected: []evaluation.Expected{{Path: "manual/many.md", Anchor: "windowprobe"}},
		}},
	})
	must(t, err)
	b := &build.Builder{Store: s}
	req := evaluation.Request{Set: set, Strategies: []string{"ask"}, K: 5}

	daily, err := b.RunDailyEval(ctx, "demo", "tester", req)
	must(t, err)
	algo, err := b.RunEvalWithOptions(ctx, "demo", "tester", req, evaluation.AlgorithmExperimentOptions())
	must(t, err)

	hasWindowStep := func(steps []core.Step) (bool, int) {
		for _, st := range steps {
			if st.Stage == "keyword_candidate_window" {
				return true, st.Count
			}
		}
		return false, 0
	}
	dailyHas, dailyCount := hasWindowStep(daily.Rows[0].Trace)
	algoHas, _ := hasWindowStep(algo.Rows[0].Trace)
	if !dailyHas || dailyCount != 200 || daily.Profile.CandidateWindow.CompactKeywordCap != 200 {
		t.Fatalf("daily mode must apply and record 200 compact candidate window: has=%v count=%d profile=%+v", dailyHas, dailyCount, daily.Profile)
	}
	if algoHas || algo.Profile.CandidateWindow.CompactKeywordCap != 0 {
		t.Fatalf("algorithm frozen_snapshot mode must not apply 200 compact window: has=%v profile=%+v", algoHas, algo.Profile)
	}
}
