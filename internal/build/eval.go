package build

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/BlueSkyXN/XRAG/contracts"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/evaluation"
	"github.com/BlueSkyXN/XRAG/internal/store"
	"sort"
	"strings"
	"time"
)

// Query algorithms are unchanged. Only the view is frozen for all paired runs.
// The shared per-KB job lock excludes builds and knowledge publishes during evaluation.
type frozenRepo struct {
	core.Repository
	View core.View
}

func (r frozenRepo) Snapshot(ctx context.Context, kbs []string) (core.View, error) {
	return r.View, nil
}

func (r frozenRepo) RelaxedLexical(ctx context.Context, view core.View, q string) ([]core.Ranked, error) {
	if relaxed, ok := r.Repository.(core.RelaxedLexical); ok {
		return relaxed.RelaxedLexical(ctx, view, q)
	}
	return r.Repository.Lexical(ctx, view, q)
}

func (b *Builder) RunEval(ctx context.Context, j store.Job) (any, error) {
	var req evaluation.Request
	if e := json.Unmarshal(j.Payload, &req); e != nil {
		return nil, e
	}
	return b.runEval(ctx, j.KB, j.Owner, j.ID, req, evaluation.AlgorithmExperimentOptions(), func() error {
		return b.Store.CheckJob(ctx, j)
	})
}

// RunDailyEval runs evaluation through normal daily request assembly (contracts.Decode)
// and normal EngineFor assembly on the current stable published corpus version.
func (b *Builder) RunDailyEval(ctx context.Context, kb, owner string, req evaluation.Request) (evaluation.Report, error) {
	return b.RunEvalWithOptions(ctx, kb, owner, req, evaluation.DailyBehaviorOptions())
}

// RunEvalWithOptions runs either algorithm_experiment (frozen snapshot) or daily_behavior
// (normal daily request and engine assembly) with explicitly recorded parameters.
func (b *Builder) RunEvalWithOptions(ctx context.Context, kb, owner string, req evaluation.Request, opts evaluation.RunOptions) (evaluation.Report, error) {
	return b.runEval(ctx, kb, owner, "", req, opts, nil)
}

func strategyAction(strategy string) string {
	switch strategy {
	case "keyword":
		return "search.keyword"
	case "semantic":
		return "search.semantic"
	default:
		return "+ask"
	}
}

func effectivePerFile(action string, opts evaluation.RunOptions) int {
	if action == "search.semantic" {
		return 0
	}
	if opts.PerFile > 0 {
		return opts.PerFile
	}
	if action == "+ask" {
		return 3
	}
	return 0
}

func effectiveMaxChars(opts evaluation.RunOptions) int {
	if opts.MaxChars > 0 {
		return opts.MaxChars
	}
	return 8000
}

func effectiveSaveScope(opts evaluation.RunOptions) string {
	if opts.SaveScope != "" {
		return opts.SaveScope
	}
	if opts.Mode == evaluation.ModeAlgorithmExperiment {
		return "none"
	}
	return "auto"
}

func viewManifest(v core.View) (string, int) {
	manifest := make([]string, 0, len(v.Documents))
	chunks := 0
	for _, d := range v.Documents {
		manifest = append(manifest, d.Path+":"+d.Edition+":"+d.FileHash)
		chunks += len(d.Chunks)
	}
	sort.Strings(manifest)
	return core.Hash(manifest), chunks
}

func buildEvalRequest(kb, strategy, question string, k int, opts evaluation.RunOptions) (string, core.Request, error) {
	action := strategyAction(strategy)
	if opts.Mode == evaluation.ModeDailyBehavior {
		payload := map[string]any{
			"kbs":   []string{kb},
			"q":     question,
			"limit": k,
			"trace": true,
		}
		if opts.MaxChars > 0 {
			payload["max_chars"] = opts.MaxChars
		}
		if opts.PerFile > 0 && action != "search.semantic" {
			payload["per_file"] = opts.PerFile
		}
		if opts.SaveScope != "" {
			payload["save_scope"] = opts.SaveScope
		}
		switch strategy {
		case "ask_lexical":
			payload["semantic"] = false
		case "ask_graph":
			payload["graph"] = true
		case "ask_rerank":
			payload["rerank"] = true
		}
		spec, ok := contracts.Find(action)
		if !ok {
			return "", core.Request{}, core.Err("MODE_UNSUPPORTED", "action not implemented: "+action, 422)
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return "", core.Request{}, err
		}
		q, err := contracts.Decode(spec, raw)
		return action, q, err
	}
	no, yes := false, true
	q := core.Request{
		Kbs:             []string{kb},
		Q:               question,
		Limit:           k,
		MaxChars:        opts.MaxChars,
		PerFile:         opts.PerFile,
		SaveScope:       opts.SaveScope,
		Trace:           true,
		Graph:           &no,
		Rerank:          &no,
		External:        &no,
		RequireComplete: false,
	}
	switch strategy {
	case "ask_lexical":
		q.Semantic = &no
	case "ask_graph":
		q.Graph = &yes
	case "ask_rerank":
		q.Rerank = &yes
	}
	return action, q, nil
}

func (b *Builder) runEval(ctx context.Context, kb, owner, jobID string, req evaluation.Request, opts evaluation.RunOptions, checkJob func() error) (evaluation.Report, error) {
	opts, err := evaluation.ValidateOptions(opts)
	if err != nil {
		return evaluation.Report{}, err
	}
	var scoped *Builder
	if opts.Mode == evaluation.ModeDailyBehavior {
		scoped, err = b.ForQuery(ctx, kb)
	} else {
		scoped, err = b.ForKB(ctx, kb)
	}
	if err != nil {
		return evaluation.Report{}, err
	}
	b = scoped
	ctx = b.MeterContext(ctx, kb, jobID, owner)

	if e := evaluation.ValidateSet(req.Set); e != nil {
		return evaluation.Report{}, e
	}
	if req.Set.KB != kb || req.K < 1 || req.K > 50 || len(req.Strategies) == 0 || len(req.Strategies) > 5 {
		return evaluation.Report{}, core.Err("INVALID_ARGUMENT", "evaluation request outside limits", 400)
	}
	for _, s := range req.Strategies {
		if !core.Subset([]string{s}, evaluation.Strategies) {
			return evaluation.Report{}, core.Err("INVALID_ARGUMENT", "unknown evaluation strategy", 400)
		}
	}
	v, e := b.Store.Snapshot(ctx, []string{kb})
	if e != nil {
		return evaluation.Report{}, e
	}
	// Stale labels fail explicitly instead of disappearing from the denominator.
	docs := map[string]string{}
	for _, d := range v.Documents {
		docs[d.Path] = d.Body
	}
	manifestHash, chunkCount := viewManifest(v)
	for _, c := range req.Set.Cases {
		for _, x := range c.Expected {
			body, ok := docs[x.Path]
			if !ok || x.Anchor != "" && !strings.Contains(body, x.Anchor) {
				return evaluation.Report{}, core.Err("EVAL_DATASET_INVALID", "expected path/anchor not in published view: "+c.ID+" / "+x.Path, 422)
			}
		}
	}

	perFileByStrategy := map[string]int{}
	for _, s := range req.Strategies {
		perFileByStrategy[s] = effectivePerFile(strategyAction(s), opts)
	}
	profile := &evaluation.ExecutionProfile{
		Mode:                 opts.Mode,
		ExecutionPath:        "frozen_snapshot",
		RequestAssembly:      "eval_override",
		K:                    req.K,
		PerFile:              opts.PerFile,
		EffectivePerFile:     perFileByStrategy,
		MaxChars:             opts.MaxChars,
		EffectiveMaxChars:    effectiveMaxChars(opts),
		SaveScope:            effectiveSaveScope(opts),
		CandidateWindow:      evaluation.CandidateWindow{RelaxedLexicalPerDict: 500, StrictLexicalLimit: 50000},
		PartialFailurePolicy: opts.PartialFailurePolicy,
		Corpus: evaluation.CorpusVersion{
			ViewEpoch:     v.Epoch,
			ManifestHash:  manifestHash,
			SettingsHash:  b.Settings(),
			DocumentCount: len(v.Documents),
			ChunkCount:    chunkCount,
		},
	}
	notes := []string{
		"Human expectations are supplied, not generated. This is a small diagnostic dataset, not a production quality claim.",
		"All strategies share the captured file editions. The per-KB job lock blocks XRAG builds/publishes; withdrawals stop the run. External model nondeterminism and independent backend changes cannot be frozen.",
		"Errors count as zero in positive-case metrics; expected-empty cases have a separate accuracy. Query results are capped at k before scoring; no per-file diversity cutoff.",
		"Output snippets/trace are bounded. Raw model costs are not inferred from duration.",
	}
	if opts.Mode == evaluation.ModeDailyBehavior {
		profile.ExecutionPath = "daily_engine"
		profile.RequestAssembly = "contracts_decode"
		profile.CandidateWindow = evaluation.CandidateWindow{
			RelaxedLexicalPerDict: 500,
			CompactKeywordCap:     200,
			RerankHydrateCap:      200,
			StrictLexicalLimit:    50000,
		}
		notes = []string{
			"Human expectations are supplied, not generated. This run uses normal daily request decoding and EngineFor assembly.",
			fmt.Sprintf("Execution profile: mode=%s path=%s k=%d per_file=%d max_chars=%d partial_failure=%s manifest=%s", profile.Mode, profile.ExecutionPath, profile.K, profile.PerFile, profile.EffectiveMaxChars, profile.PartialFailurePolicy, manifestHash),
			"Published corpus epoch and manifest hash are checked before and after execution so all strategies run against the same stable corpus version.",
			"Output snippets/trace are bounded. Raw model costs are not inferred from duration.",
		}
	}

	report := evaluation.Report{
		Family:       req.Set.Family,
		Purpose:      req.Set.Purpose,
		SetID:        req.Set.ID,
		SetRevision:  req.Set.Revision,
		KB:           kb,
		K:            req.K,
		ViewEpoch:    v.Epoch,
		ManifestHash: manifestHash,
		SettingsHash: b.Settings(),
		Profile:      profile,
		Rows:         []evaluation.Row{},
		Summaries:    []evaluation.Summary{},
		Pairs:        []evaluation.Pair{},
		Notes:        notes,
	}
	engine, e := b.EngineFor(ctx, []string{kb})
	if e != nil {
		return evaluation.Report{}, e
	}
	if opts.Mode == evaluation.ModeAlgorithmExperiment {
		engine.Repo = frozenRepo{Repository: b.Store, View: v}
	}
	for _, strategy := range req.Strategies {
		for _, c := range req.Set.Cases {
			if checkJob != nil {
				if e = checkJob(); e != nil {
					return evaluation.Report{}, e
				}
			}
			ep, e := b.Store.Epoch(ctx)
			if e != nil {
				return evaluation.Report{}, e
			}
			if ep != v.Epoch {
				return evaluation.Report{}, core.Err("VIEW_INVALIDATED", "source withdrawn during evaluation", 409)
			}
			action, q, reqErr := buildEvalRequest(kb, strategy, c.Question, req.K, opts)
			if reqErr != nil {
				return evaluation.Report{}, reqErr
			}
			started := time.Now()
			r, runErr := engine.Run(ctx, action, q, owner)
			partial := r.Coverage.ExecutionPartial
			if runErr == nil && partial && opts.PartialFailurePolicy == evaluation.PartialFailureFailZero {
				runErr = core.Err("EVAL_EXECUTION_PARTIAL", "selected strategy did not complete all required routes", 422)
			}
			execPath := profile.ExecutionPath
			if r.Strategy != nil {
				if observed, ok := r.Strategy["execution"].(string); ok && observed != "" {
					execPath = observed
				}
			}
			row := evaluation.Row{
				CaseID:           c.ID,
				Question:         c.Question,
				ExpectedEmpty:    c.ExpectedEmpty,
				Strategy:         strategy,
				QueryID:          r.QueryID,
				ExecutionPath:    execPath,
				PerFile:          effectivePerFile(action, opts),
				MaxChars:         effectiveMaxChars(opts),
				Returned:         r.Returned,
				DisplayTruncated: r.Coverage.DisplayTruncated,
				HasNextPage:      r.NextCursor != "",
				ExecutionPartial: partial,
				Notes:            append([]string(nil), r.Notes...),
				DurationMS:       time.Since(started).Milliseconds(),
				Items:            []core.Item{},
				Trace:            r.Trace,
				Actual:           r.Strategy,
			}
			if runErr != nil {
				row.Error = core.AsError(runErr)
				row.Score = evaluation.Score{Matched: []string{}, Missed: []string{}}
			} else {
				row.Score = evaluation.ScoreCase(c, r.Items, req.K)
				for _, it := range r.Items {
					it.Text = ""
					it.Fields = nil
					it.Edges = nil
					it.Refs = nil
					row.Items = append(row.Items, it)
				}
			}
			report.Rows = append(report.Rows, row)
		}
	}
	ep, e := b.Store.Epoch(ctx)
	if e != nil {
		return evaluation.Report{}, e
	}
	if ep != v.Epoch {
		return evaluation.Report{}, core.Err("VIEW_INVALIDATED", "source withdrawn during evaluation", 409)
	}
	if opts.Mode == evaluation.ModeDailyBehavior {
		afterView, err := b.Store.QueryView(ctx, []string{kb}, nil, false)
		if err != nil {
			return evaluation.Report{}, err
		}
		afterHash, _ := viewManifest(afterView)
		if afterHash != manifestHash {
			return evaluation.Report{}, core.Err("VIEW_INVALIDATED", "published corpus changed during daily evaluation", 409)
		}
	}
	for _, strategy := range req.Strategies {
		sum := evaluation.Summary{Strategy: strategy}
		times := []int64{}
		correct := 0
		for _, r := range report.Rows {
			if r.Strategy != strategy {
				continue
			}
			sum.Cases++
			times = append(times, r.DurationMS)
			if r.Error != nil {
				sum.Errors++
			}
			if r.ExecutionPartial {
				sum.PartialExecutions++
			}
			if r.ExpectedEmpty {
				sum.Negatives++
				if r.Score.EmptyCorrect && r.Error == nil {
					correct++
				}
			} else {
				sum.Positives++
				sum.HitAtK += r.Score.Hit
				sum.FileHitAtK += r.Score.FileHit
				sum.RecallAtK += r.Score.Recall
				if r.Score.AllMatched {
					sum.FullMatchRate++
				}
				sum.MRR += r.Score.ReciprocalRank
			}
		}
		if sum.Positives > 0 {
			sum.HitAtK /= float64(sum.Positives)
			sum.FileHitAtK /= float64(sum.Positives)
			sum.RecallAtK /= float64(sum.Positives)
			sum.FullMatchRate /= float64(sum.Positives)
			sum.MRR /= float64(sum.Positives)
		}
		if sum.Negatives > 0 {
			x := float64(correct) / float64(sum.Negatives)
			sum.NegativeAccuracy = &x
		}
		sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
		if len(times) > 0 {
			sum.P50MS = times[(len(times)-1)/2]
			sum.P95MS = times[(len(times)*95+99)/100-1]
		}
		report.Summaries = append(report.Summaries, sum)
	}
	for i, a := range req.Strategies {
		for _, b := range req.Strategies[i+1:] {
			pair := evaluation.Pair{A: a, B: b, OnlyA: []string{}, OnlyB: []string{}}
			for _, c := range req.Set.Cases {
				if c.ExpectedEmpty {
					continue
				}
				ha, hb := false, false
				for _, r := range report.Rows {
					if r.CaseID == c.ID {
						if r.Strategy == a {
							ha = r.Score.Hit > 0
						}
						if r.Strategy == b {
							hb = r.Score.Hit > 0
						}
					}
				}
				if ha && !hb {
					pair.OnlyA = append(pair.OnlyA, c.ID)
				}
				if hb && !ha {
					pair.OnlyB = append(pair.OnlyB, c.ID)
				}
			}
			report.Pairs = append(report.Pairs, pair)
		}
	}
	return report, nil
}
