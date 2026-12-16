package evaluation

import (
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
)

func TestScoreCaseMultiTargetAndNegative(t *testing.T) {
	c := Case{
		ID:       "code-06",
		Question: "E203 出现时要做什么",
		Expected: []Expected{
			{Path: "codes/errors.md", Anchor: "E203 表示日志写入队列已满"},
			{Path: "codes/legacy-scan.md", Anchor: "Ｅ２０３ 出现时表示缓冲区已满"},
		},
	}
	// Duplicate hits on target 1 must only yield 1/2 recall and AllMatched=false.
	partial := ScoreCase(c, []core.Item{
		{Path: "codes/errors.md", Text: "E203 表示日志写入队列已满"},
		{Path: "codes/errors.md", Text: "E203 表示日志写入队列已满 重复"},
	}, 5)
	if partial.Hit != 1 || partial.FileHit != 1 || partial.Recall != 0.5 || partial.AllMatched || partial.FirstRank != 1 || partial.ReciprocalRank != 1 {
		t.Fatalf("unexpected partial multi-target score: %+v", partial)
	}
	// Target 2 at rank 6 is outside k=5.
	outsideK := ScoreCase(c, []core.Item{
		{Path: "n.md", Text: "x"},
		{Path: "n.md", Text: "x"},
		{Path: "n.md", Text: "x"},
		{Path: "codes/errors.md", Text: "E203 表示日志写入队列已满"},
		{Path: "n.md", Text: "x"},
		{Path: "codes/legacy-scan.md", Text: "Ｅ２０３ 出现时表示缓冲区已满"},
	}, 5)
	if outsideK.Hit != 1 || outsideK.Recall != 0.5 || outsideK.AllMatched || outsideK.FirstRank != 4 || outsideK.ReciprocalRank != 0.25 {
		t.Fatalf("unexpected rank-4 score: %+v", outsideK)
	}
	// Both targets within top 5 -> Recall=1, AllMatched=true.
	both := ScoreCase(c, []core.Item{
		{Path: "n.md", Text: "x"},
		{Path: "codes/errors.md", Text: "E203 表示日志写入队列已满"},
		{Path: "codes/legacy-scan.md", Text: "Ｅ２０３ 出现时表示缓冲区已满"},
	}, 5)
	if both.Hit != 1 || both.Recall != 1 || !both.AllMatched || both.FirstRank != 2 || both.ReciprocalRank != 0.5 {
		t.Fatalf("unexpected complete score: %+v", both)
	}
	// Right file but wrong section anchor -> FileHit=1, Hit=0.
	wrongAnchor := ScoreCase(c, []core.Item{
		{Path: "codes/errors.md", Text: "E2030 表示远程采集服务握手失败"},
	}, 5)
	if wrongAnchor.FileHit != 1 || wrongAnchor.Hit != 0 || wrongAnchor.Recall != 0 || wrongAnchor.AllMatched || wrongAnchor.FirstRank != 0 {
		t.Fatalf("unexpected wrong-anchor score: %+v", wrongAnchor)
	}
	// Expected-empty case.
	empty := Case{ID: "absent-01", Question: "E9999", ExpectedEmpty: true}
	if !ScoreCase(empty, nil, 5).EmptyCorrect {
		t.Fatal("expected empty hit to be EmptyCorrect")
	}
	if ScoreCase(empty, []core.Item{{Path: "a.md", Text: "x"}}, 5).EmptyCorrect {
		t.Fatal("expected non-empty result on expected_empty to fail")
	}
}

func TestValidateOptionsDefaultsAndBounds(t *testing.T) {
	algo, err := ValidateOptions(RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if algo.Mode != ModeAlgorithmExperiment || algo.PerFile != 100 || algo.MaxChars != 200000 || algo.SaveScope != "none" || algo.PartialFailurePolicy != PartialFailureFailZero {
		t.Fatalf("unexpected algorithm defaults: %+v", algo)
	}
	daily, err := ValidateOptions(DailyBehaviorOptions())
	if err != nil {
		t.Fatal(err)
	}
	if daily.Mode != ModeDailyBehavior || daily.PerFile != 0 || daily.MaxChars != 0 || daily.PartialFailurePolicy != PartialFailureScoreDegraded {
		t.Fatalf("unexpected daily defaults: %+v", daily)
	}
	if _, err := ValidateOptions(RunOptions{Mode: "bogus"}); err == nil {
		t.Fatal("expected unknown mode to fail")
	}
	if _, err := ValidateOptions(RunOptions{Mode: ModeDailyBehavior, PerFile: 101}); err == nil {
		t.Fatal("expected per_file > 100 to fail")
	}
	if _, err := ValidateOptions(RunOptions{Mode: ModeDailyBehavior, PartialFailurePolicy: "bad"}); err == nil {
		t.Fatal("expected invalid partial failure policy to fail")
	}
}

func TestCompareReportsAlignedVsDiff(t *testing.T) {
	baseProfile := &ExecutionProfile{
		Mode:                 ModeDailyBehavior,
		ExecutionPath:        "daily_engine",
		RequestAssembly:      "contracts_decode",
		K:                    5,
		PerFile:              0,
		EffectivePerFile:     map[string]int{"ask": 3},
		EffectiveMaxChars:    8000,
		CandidateWindow:      CandidateWindow{RelaxedLexicalPerDict: 500, CompactKeywordCap: 200, RerankHydrateCap: 200, StrictLexicalLimit: 50000},
		PartialFailurePolicy: PartialFailureScoreDegraded,
	}
	a := Report{
		KB: "demo", SetID: "s1", SetRevision: "r1", K: 5, ViewEpoch: 1, ManifestHash: "m1", SettingsHash: "cfg1",
		Profile: baseProfile,
		Rows: []Row{{
			Strategy: "ask", CaseID: "c1",
			Score: Score{Hit: 1, Recall: 1, FirstRank: 4, ReciprocalRank: 0.25},
			Items: []core.Item{{KB: "demo", Path: "noise.md", ChunkID: "n1"}, {KB: "demo", Path: "target.md", ChunkID: "t1"}},
		}},
	}
	bSame := a
	cmpSame := CompareReports(a, bSame)
	if !cmpSame.SameCorpus || !cmpSame.SameParameters || !cmpSame.Aligned || len(cmpSame.Rows) != 1 || cmpSame.Rows[0].Change != "same" {
		t.Fatalf("expected identical reports to align: %+v", cmpSame)
	}

	otherProfile := *baseProfile
	otherProfile.EffectivePerFile = map[string]int{"ask": 100}
	bDiff := Report{
		KB: "demo", SetID: "s1", SetRevision: "r1", K: 5, ViewEpoch: 1, ManifestHash: "m1", SettingsHash: "cfg1",
		Profile: &otherProfile,
		Rows: []Row{{
			Strategy: "ask", CaseID: "c1",
			Score: Score{Hit: 0, Recall: 0, FirstRank: 0, ReciprocalRank: 0},
			Items: []core.Item{{KB: "demo", Path: "noise.md", ChunkID: "n1"}, {KB: "demo", Path: "noise.md", ChunkID: "n2"}},
		}},
	}
	cmpDiff := CompareReports(a, bDiff)
	if !cmpDiff.SameCorpus || cmpDiff.SameParameters || cmpDiff.Aligned || len(cmpDiff.ParameterDiffs) == 0 {
		t.Fatalf("expected parameter diff: %+v", cmpDiff)
	}
	if cmpDiff.Rows[0].Change != "hit_lost" || cmpDiff.Rows[0].FirstRankA != 4 || cmpDiff.Rows[0].FirstRankB != 0 {
		t.Fatalf("unexpected row diff: %+v", cmpDiff.Rows[0])
	}
}
