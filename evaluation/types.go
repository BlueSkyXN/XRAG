// Package evaluation scores explicit human expectations. It never invents
// ground truth from model answers and keeps empty-result cases separate.
package evaluation

import (
	"fmt"
	"github.com/BlueSkyXN/XRAG/core"
	"sort"
	"strings"
)

const (
	ModeAlgorithmExperiment = "algorithm_experiment"
	ModeDailyBehavior       = "daily_behavior"

	PartialFailureFailZero      = "fail_zero"
	PartialFailureScoreDegraded = "score_degraded"
)

type Expected struct {
	Path   string `json:"path"`
	Anchor string `json:"anchor,omitempty"`
}
type Case struct {
	ID            string     `json:"id"`
	Question      string     `json:"question"`
	Expected      []Expected `json:"expected"`
	ExpectedEmpty bool       `json:"expected_empty"`
}
type Set struct {
	Family   string `json:"family,omitempty"`
	Purpose  string `json:"purpose,omitempty"`
	ID       string `json:"id,omitempty"`
	KB       string `json:"kb"`
	Name     string `json:"name"`
	Revision string `json:"revision,omitempty"`
	Cases    []Case `json:"cases"`
}
type Request struct {
	Set        Set      `json:"set"`
	Strategies []string `json:"strategies"`
	K          int      `json:"k"`
}
type CandidateWindow struct {
	RelaxedLexicalPerDict int `json:"relaxed_lexical_per_dict,omitempty"`
	CompactKeywordCap     int `json:"compact_keyword_cap,omitempty"`
	RerankHydrateCap      int `json:"rerank_hydrate_cap,omitempty"`
	StrictLexicalLimit    int `json:"strict_lexical_limit,omitempty"`
}
type CorpusVersion struct {
	ViewEpoch     int64  `json:"view_epoch"`
	ManifestHash  string `json:"manifest_hash"`
	SettingsHash  string `json:"settings_hash"`
	DocumentCount int    `json:"document_count"`
	ChunkCount    int    `json:"chunk_count"`
}
type ExecutionProfile struct {
	Mode                 string          `json:"mode"`
	ExecutionPath        string          `json:"execution_path"`
	RequestAssembly      string          `json:"request_assembly"`
	K                    int             `json:"k"`
	PerFile              int             `json:"per_file"`
	EffectivePerFile     map[string]int  `json:"effective_per_file,omitempty"`
	MaxChars             int             `json:"max_chars"`
	EffectiveMaxChars    int             `json:"effective_max_chars"`
	SaveScope            string          `json:"save_scope,omitempty"`
	CandidateWindow      CandidateWindow `json:"candidate_window"`
	PartialFailurePolicy string          `json:"partial_failure_policy"`
	Corpus               CorpusVersion   `json:"corpus"`
}
type RunOptions struct {
	Mode                 string `json:"mode,omitempty"`
	PerFile              int    `json:"per_file,omitempty"`
	MaxChars             int    `json:"max_chars,omitempty"`
	SaveScope            string `json:"save_scope,omitempty"`
	PartialFailurePolicy string `json:"partial_failure_policy,omitempty"`
}

func AlgorithmExperimentOptions() RunOptions {
	return RunOptions{
		Mode:                 ModeAlgorithmExperiment,
		PerFile:              100,
		MaxChars:             200000,
		SaveScope:            "none",
		PartialFailurePolicy: PartialFailureFailZero,
	}
}

func DailyBehaviorOptions() RunOptions {
	return RunOptions{
		Mode:                 ModeDailyBehavior,
		PartialFailurePolicy: PartialFailureScoreDegraded,
	}
}

type Score struct {
	Hit            float64  `json:"hit"`
	FileHit        float64  `json:"file_hit,omitempty"`
	Recall         float64  `json:"recall"`
	AllMatched     bool     `json:"all_matched,omitempty"`
	FirstRank      int      `json:"first_rank,omitempty"`
	ReciprocalRank float64  `json:"reciprocal_rank"`
	EmptyCorrect   bool     `json:"empty_correct"`
	Matched        []string `json:"matched_paths"`
	Missed         []string `json:"missed_paths"`
}
type Row struct {
	CaseID           string         `json:"case_id"`
	Question         string         `json:"question"`
	ExpectedEmpty    bool           `json:"expected_empty"`
	Strategy         string         `json:"strategy"`
	QueryID          string         `json:"query_id"`
	ExecutionPath    string         `json:"execution_path,omitempty"`
	PerFile          int            `json:"per_file,omitempty"`
	MaxChars         int            `json:"max_chars,omitempty"`
	Returned         int            `json:"returned,omitempty"`
	DisplayTruncated bool           `json:"display_truncated,omitempty"`
	HasNextPage      bool           `json:"has_next_page,omitempty"`
	ExecutionPartial bool           `json:"execution_partial,omitempty"`
	Notes            []string       `json:"notes,omitempty"`
	Score            Score          `json:"score"`
	DurationMS       int64          `json:"duration_ms"`
	Items            []core.Item    `json:"items"`
	Trace            []core.Step    `json:"trace"`
	Error            *core.Error    `json:"error,omitempty"`
	Actual           map[string]any `json:"actual_strategy"`
}
type Summary struct {
	Strategy          string   `json:"strategy"`
	Cases             int      `json:"cases"`
	Positives         int      `json:"positives"`
	Negatives         int      `json:"negatives"`
	Errors            int      `json:"errors"`
	PartialExecutions int      `json:"partial_executions,omitempty"`
	HitAtK            float64  `json:"hit_at_k"`
	FileHitAtK        float64  `json:"file_hit_at_k,omitempty"`
	RecallAtK         float64  `json:"recall_at_k"`
	FullMatchRate     float64  `json:"full_match_rate,omitempty"`
	MRR               float64  `json:"mrr"`
	NegativeAccuracy  *float64 `json:"negative_accuracy"`
	P50MS             int64    `json:"p50_ms"`
	P95MS             int64    `json:"p95_ms"`
}
type Pair struct {
	A     string   `json:"a"`
	B     string   `json:"b"`
	OnlyA []string `json:"only_a"`
	OnlyB []string `json:"only_b"`
}
type Report struct {
	Family       string            `json:"family,omitempty"`
	Purpose      string            `json:"purpose,omitempty"`
	SetID        string            `json:"set_id"`
	SetRevision  string            `json:"set_revision"`
	KB           string            `json:"kb"`
	K            int               `json:"k"`
	ViewEpoch    int64             `json:"view_epoch"`
	ManifestHash string            `json:"manifest_hash"`
	SettingsHash string            `json:"settings_hash"`
	Profile      *ExecutionProfile `json:"profile,omitempty"`
	Rows         []Row             `json:"rows"`
	Summaries    []Summary         `json:"summaries"`
	Pairs        []Pair            `json:"pairs"`
	Notes        []string          `json:"notes"`
}
type RowDiff struct {
	Strategy   string   `json:"strategy"`
	CaseID     string   `json:"case_id"`
	FirstRankA int      `json:"first_rank_a"`
	FirstRankB int      `json:"first_rank_b"`
	HitA       float64  `json:"hit_a"`
	HitB       float64  `json:"hit_b"`
	RecallA    float64  `json:"recall_a"`
	RecallB    float64  `json:"recall_b"`
	ItemIDsA   []string `json:"item_ids_a"`
	ItemIDsB   []string `json:"item_ids_b"`
	OrderMatch bool     `json:"order_match"`
	ErrorA     string   `json:"error_a,omitempty"`
	ErrorB     string   `json:"error_b,omitempty"`
	PartialA   bool     `json:"partial_a,omitempty"`
	PartialB   bool     `json:"partial_b,omitempty"`
	Change     string   `json:"change"`
}
type Comparison struct {
	SameCorpus     bool      `json:"same_corpus"`
	SameParameters bool      `json:"same_parameters"`
	ParameterDiffs []string  `json:"parameter_diffs"`
	Aligned        bool      `json:"aligned"`
	Rows           []RowDiff `json:"rows"`
}

var Strategies = []string{"keyword", "semantic", "ask", "ask_lexical", "ask_graph", "ask_rerank"}

func ValidateSet(s Set) error {
	if s.Family != "" && !core.ValidKB(s.Family) {
		return core.Err("INVALID_ARGUMENT", "family must be a short slug", 400)
	}
	if s.Purpose != "" && s.Purpose != "development" && s.Purpose != "holdout" {
		return core.Err("INVALID_ARGUMENT", "purpose is development or holdout", 400)
	}
	questions := map[string]bool{}
	for _, c := range s.Cases {
		q := strings.ToLower(strings.Join(strings.Fields(c.Question), " "))
		if questions[q] {
			return core.Err("EVAL_DUPLICATE_QUESTION", "duplicate normalized question within dataset", 400)
		}
		questions[q] = true
	}

	if !core.ValidKB(s.KB) || strings.TrimSpace(s.Name) == "" || len(s.Name) > 160 || len(s.Cases) == 0 || len(s.Cases) > 100 {
		return core.Err("INVALID_ARGUMENT", "evaluation needs KB, name and 1..100 cases", 400)
	}
	ids := map[string]bool{}
	for _, c := range s.Cases {
		if !core.ValidKB(c.ID) || ids[c.ID] || strings.TrimSpace(c.Question) == "" || len(c.Question) > 2000 {
			return core.Err("INVALID_ARGUMENT", "each case needs a distinct short id and question", 400)
		}
		ids[c.ID] = true
		if c.ExpectedEmpty {
			if len(c.Expected) > 0 {
				return core.Err("INVALID_ARGUMENT", "expected_empty and expected targets cannot both be set", 400)
			}
		} else if len(c.Expected) == 0 || len(c.Expected) > 20 {
			return core.Err("INVALID_ARGUMENT", "positive cases require 1..20 explicit expected targets", 400)
		}
		targets := map[string]bool{}
		for _, x := range c.Expected {
			if _, e := core.CleanPath(x.Path); e != nil {
				return e
			}
			key := core.JSON(x)
			if targets[key] || len(x.Anchor) > 2000 {
				return core.Err("INVALID_ARGUMENT", "duplicate or oversized expected target", 400)
			}
			targets[key] = true
		}
	}
	return nil
}
func ValidateOptions(o RunOptions) (RunOptions, error) {
	if o.Mode == "" {
		o.Mode = ModeAlgorithmExperiment
	}
	switch o.Mode {
	case ModeAlgorithmExperiment:
		if o.PerFile == 0 {
			o.PerFile = 100
		}
		if o.MaxChars == 0 {
			o.MaxChars = 200000
		}
		if o.SaveScope == "" {
			o.SaveScope = "none"
		}
		if o.PartialFailurePolicy == "" {
			o.PartialFailurePolicy = PartialFailureFailZero
		}
	case ModeDailyBehavior:
		if o.PartialFailurePolicy == "" {
			o.PartialFailurePolicy = PartialFailureScoreDegraded
		}
	default:
		return o, core.Err("INVALID_ARGUMENT", "unknown evaluation mode: "+o.Mode, 400)
	}
	if o.PerFile < 0 || o.PerFile > 100 {
		return o, core.Err("INVALID_ARGUMENT", "per_file must be in 0..100", 400)
	}
	if o.MaxChars < 0 || o.MaxChars > 200000 {
		return o, core.Err("INVALID_ARGUMENT", "max_chars must be in 0..200000", 400)
	}
	if o.SaveScope != "" && o.SaveScope != "auto" && o.SaveScope != "required" && o.SaveScope != "none" {
		return o, core.Err("INVALID_ARGUMENT", "invalid save_scope: "+o.SaveScope, 400)
	}
	if o.PartialFailurePolicy != PartialFailureFailZero && o.PartialFailurePolicy != PartialFailureScoreDegraded {
		return o, core.Err("INVALID_ARGUMENT", "invalid partial_failure_policy: "+o.PartialFailurePolicy, 400)
	}
	return o, nil
}

func ScoreCase(c Case, items []core.Item, k int) Score {
	s := Score{Matched: []string{}, Missed: []string{}}
	if k >= 0 && k < len(items) {
		items = items[:k]
	}
	if c.ExpectedEmpty {
		s.EmptyCorrect = len(items) == 0
		return s
	}
	expectedPaths := map[string]bool{}
	first := 0
	for _, x := range c.Expected {
		expectedPaths[x.Path] = true
		rank := 0
		for i, it := range items {
			if it.Path == x.Path && (x.Anchor == "" || strings.Contains(it.Text, x.Anchor)) {
				rank = i + 1
				break
			}
		}
		if rank > 0 {
			s.Matched = append(s.Matched, x.Path)
			if first == 0 || rank < first {
				first = rank
			}
		} else {
			s.Missed = append(s.Missed, x.Path)
		}
	}
	for _, it := range items {
		if expectedPaths[it.Path] {
			s.FileHit = 1
			break
		}
	}
	if first > 0 {
		s.Hit = 1
		s.FirstRank = first
		s.ReciprocalRank = 1 / float64(first)
	}
	if len(c.Expected) > 0 {
		s.Recall = float64(len(s.Matched)) / float64(len(c.Expected))
		s.AllMatched = len(s.Missed) == 0
	}
	return s
}

func itemIdentity(it core.Item) string {
	if it.ChunkID != "" {
		return it.KB + ":" + it.Path + "#" + it.ChunkID
	}
	return fmt.Sprintf("%s:%s:%d:%s", it.KB, it.Path, it.LineStart, it.ID)
}

func rowItemIDs(items []core.Item) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, itemIdentity(it))
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func CompareReports(a, b Report) Comparison {
	cmp := Comparison{
		SameCorpus: a.KB == b.KB &&
			a.SetID == b.SetID &&
			a.SetRevision == b.SetRevision &&
			a.ViewEpoch == b.ViewEpoch &&
			a.ManifestHash == b.ManifestHash &&
			a.SettingsHash == b.SettingsHash,
		ParameterDiffs: []string{},
		Rows:           []RowDiff{},
	}
	if a.K != b.K {
		cmp.ParameterDiffs = append(cmp.ParameterDiffs, fmt.Sprintf("k: %d vs %d", a.K, b.K))
	}
	if a.Profile != nil && b.Profile != nil {
		pa, pb := a.Profile, b.Profile
		if pa.Mode != pb.Mode {
			cmp.ParameterDiffs = append(cmp.ParameterDiffs, fmt.Sprintf("mode: %s vs %s", pa.Mode, pb.Mode))
		}
		if pa.ExecutionPath != pb.ExecutionPath {
			cmp.ParameterDiffs = append(cmp.ParameterDiffs, fmt.Sprintf("execution_path: %s vs %s", pa.ExecutionPath, pb.ExecutionPath))
		}
		if pa.RequestAssembly != pb.RequestAssembly {
			cmp.ParameterDiffs = append(cmp.ParameterDiffs, fmt.Sprintf("request_assembly: %s vs %s", pa.RequestAssembly, pb.RequestAssembly))
		}
		if core.JSON(pa.EffectivePerFile) != core.JSON(pb.EffectivePerFile) {
			cmp.ParameterDiffs = append(cmp.ParameterDiffs, fmt.Sprintf("effective_per_file: %s vs %s", core.JSON(pa.EffectivePerFile), core.JSON(pb.EffectivePerFile)))
		}
		if pa.EffectiveMaxChars != pb.EffectiveMaxChars {
			cmp.ParameterDiffs = append(cmp.ParameterDiffs, fmt.Sprintf("effective_max_chars: %d vs %d", pa.EffectiveMaxChars, pb.EffectiveMaxChars))
		}
		if pa.CandidateWindow != pb.CandidateWindow {
			cmp.ParameterDiffs = append(cmp.ParameterDiffs, fmt.Sprintf("candidate_window: %s vs %s", core.JSON(pa.CandidateWindow), core.JSON(pb.CandidateWindow)))
		}
		if pa.PartialFailurePolicy != pb.PartialFailurePolicy {
			cmp.ParameterDiffs = append(cmp.ParameterDiffs, fmt.Sprintf("partial_failure_policy: %s vs %s", pa.PartialFailurePolicy, pb.PartialFailurePolicy))
		}
	} else if (a.Profile == nil) != (b.Profile == nil) {
		cmp.ParameterDiffs = append(cmp.ParameterDiffs, "profile presence differs")
	}
	cmp.SameParameters = len(cmp.ParameterDiffs) == 0

	type rowKey struct{ strategy, caseID string }
	byA := map[rowKey]Row{}
	byB := map[rowKey]Row{}
	keys := []rowKey{}
	seen := map[rowKey]bool{}
	for _, r := range a.Rows {
		k := rowKey{r.Strategy, r.CaseID}
		byA[k] = r
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, r := range b.Rows {
		k := rowKey{r.Strategy, r.CaseID}
		byB[k] = r
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].strategy != keys[j].strategy {
			return keys[i].strategy < keys[j].strategy
		}
		return keys[i].caseID < keys[j].caseID
	})
	allAligned := cmp.SameCorpus && len(keys) > 0
	for _, k := range keys {
		ra, okA := byA[k]
		rb, okB := byB[k]
		idsA := rowItemIDs(ra.Items)
		idsB := rowItemIDs(rb.Items)
		errA, errB := "", ""
		if ra.Error != nil {
			errA = ra.Error.Code
		}
		if rb.Error != nil {
			errB = rb.Error.Code
		}
		orderMatch := okA && okB && errA == errB && ra.ExecutionPartial == rb.ExecutionPartial && equalStrings(idsA, idsB)
		change := "same"
		if !okA || !okB {
			change = "missing_row"
		} else if errA != errB {
			change = "error_changed"
		} else if ra.Score.Hit != rb.Score.Hit {
			if rb.Score.Hit > ra.Score.Hit {
				change = "hit_gained"
			} else {
				change = "hit_lost"
			}
		} else if ra.Score.Recall != rb.Score.Recall {
			if rb.Score.Recall > ra.Score.Recall {
				change = "recall_up"
			} else {
				change = "recall_down"
			}
		} else if ra.Score.FirstRank != rb.Score.FirstRank {
			change = "rank_shifted"
		} else if !orderMatch {
			change = "order_changed"
		}
		if !orderMatch || ra.Score.FirstRank != rb.Score.FirstRank || ra.Score.Hit != rb.Score.Hit || ra.Score.Recall != rb.Score.Recall {
			allAligned = false
		}
		cmp.Rows = append(cmp.Rows, RowDiff{
			Strategy:   k.strategy,
			CaseID:     k.caseID,
			FirstRankA: ra.Score.FirstRank,
			FirstRankB: rb.Score.FirstRank,
			HitA:       ra.Score.Hit,
			HitB:       rb.Score.Hit,
			RecallA:    ra.Score.Recall,
			RecallB:    rb.Score.Recall,
			ItemIDsA:   idsA,
			ItemIDsB:   idsB,
			OrderMatch: orderMatch,
			ErrorA:     errA,
			ErrorB:     errB,
			PartialA:   ra.ExecutionPartial,
			PartialB:   rb.ExecutionPartial,
			Change:     change,
		})
	}
	cmp.Aligned = allAligned
	return cmp
}
