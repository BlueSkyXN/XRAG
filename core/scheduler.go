package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Bounded scheduling (C3 / R12 / T12) hard ceilings and default budgets.
const (
	HardMaxScheduleSteps         = 1
	DefaultScheduleMaxSteps      = 1
	DefaultScheduleMaxCalls      = 1
	DefaultScheduleMaxChars      = 1200
	DefaultScheduleMaxModelCalls = 0
	DefaultScheduleContextLines  = 4
	MaxScheduleContextLines      = 20
	MaxScheduleMaxChars          = 20000
	MaxScheduleVariantHydrate    = 32
	ScheduleModeBoundedV1        = "bounded_v1"
)

// Canonical bounded scheduling stop reasons (SPEC §6.2, T12).
const (
	ScheduleStopNotTriggered    = "not_triggered"
	ScheduleStopCompleted       = "completed"
	ScheduleStopNoNewEvidence   = "no_new_evidence"
	ScheduleStopAmbiguous       = "ambiguous"
	ScheduleStopBudgetExhausted = "budget_exhausted"
	ScheduleStopModelDisabled   = "model_disabled"
	ScheduleStopOutOfScope      = "out_of_scope"
	ScheduleStopLoopGuard       = "loop_guard"
)

// Canonical bounded follow-up action names.
const (
	ScheduleActionNone            = "none"
	ScheduleActionCodeVariant     = "code_variant_supplement"
	ScheduleActionContextReadback = "context_readback"
)

// ScheduleBudget carries optional per-request bounds when bounded scheduling
// (schedule=true) is explicitly enabled on +ask.
type ScheduleBudget struct {
	MaxSteps            *int  `json:"max_steps,omitempty"`
	MaxCalls            *int  `json:"max_calls,omitempty"`
	MaxChars            *int  `json:"max_chars,omitempty"`
	MaxModelCalls       *int  `json:"max_model_calls,omitempty"`
	ContextLines        *int  `json:"context_lines,omitempty"`
	AllowHyphenVariants *bool `json:"allow_hyphen_variants,omitempty"`
}

// EffectiveScheduleBudget records the concrete bounds applied during a run.
type EffectiveScheduleBudget struct {
	MaxSteps            int   `json:"max_steps"`
	MaxCalls            int   `json:"max_calls"`
	MaxChars            int   `json:"max_chars"`
	MaxModelCalls       int   `json:"max_model_calls"`
	ContextLines        int   `json:"context_lines"`
	AllowHyphenVariants *bool `json:"allow_hyphen_variants,omitempty"`
}

// ScheduleStep records one deterministic decision or bounded follow-up step.
type ScheduleStep struct {
	Step         int      `json:"step"`
	Action       string   `json:"action"`
	Decision     string   `json:"decision"` // executed | skipped | stopped | fallback
	Trigger      string   `json:"trigger,omitempty"`
	StopReason   string   `json:"stop_reason,omitempty"`
	Detail       string   `json:"detail,omitempty"`
	Signature    string   `json:"signature,omitempty"`
	CallsUsed    int      `json:"calls_used"`
	CharsUsed    int      `json:"chars_used"`
	ModelCalls   int      `json:"model_calls"`
	BaselineHits int      `json:"baseline_hits"`
	AddedHits    int      `json:"added_hits"`
	PromotedHits int      `json:"promoted_hits,omitempty"`
	DurationMS   int64    `json:"duration_ms"`
	TargetRefs   []string `json:"target_refs,omitempty"`
}

// ScheduleReadback captures verified same-version contextual readback provenance
// without duplicating raw document text inside strategy or query history.
type ScheduleReadback struct {
	Ref           string `json:"ref"`
	KB            string `json:"kb"`
	Path          string `json:"path"`
	Edition       string `json:"edition_id"`
	FileHash      string `json:"file_hash"`
	Freshness     string `json:"freshness,omitempty"`
	LineStart     int    `json:"line_start"`
	LineEnd       int    `json:"line_end"`
	CiteStart     int    `json:"cite_start"`
	CiteEnd       int    `json:"cite_end"`
	TotalLines    int    `json:"total_lines"`
	ExtraChars    int    `json:"extra_chars"`
	AddedChunkID  string `json:"added_chunk_id,omitempty"`
	AddedChunkRef string `json:"added_chunk_ref,omitempty"`
}

// ScheduleReport is stored under strategy["schedule"] ONLY when schedule=true.
type ScheduleReport struct {
	Enabled             bool                    `json:"enabled"`
	Mode                string                  `json:"mode"`
	MaxFollowUpSteps    int                     `json:"max_follow_up_steps"`
	StepsExecuted       int                     `json:"steps_executed"`
	FollowUpAction      string                  `json:"follow_up_action"`
	Trigger             string                  `json:"trigger,omitempty"`
	StopReason          string                  `json:"stop_reason"`
	StopDetail          string                  `json:"stop_detail,omitempty"`
	FallbackToBaseline  bool                    `json:"fallback_to_baseline"`
	Budget              EffectiveScheduleBudget `json:"budget"`
	CallsUsed           int                     `json:"calls_used"`
	ExtraCharsUsed      int                     `json:"extra_chars_used"`
	ModelCallsUsed      int                     `json:"model_calls_used"`
	DisabledModelRoutes []string                `json:"disabled_model_routes,omitempty"`
	BaselineCandidates  int                     `json:"baseline_candidates"`
	FinalCandidates     int                     `json:"final_candidates"`
	AddedCandidates     int                     `json:"added_candidates"`
	PromotedCandidates  int                     `json:"promoted_candidates,omitempty"`
	CodeVariantTarget   string                  `json:"code_variant_target,omitempty"`
	CodeVariantMode     string                  `json:"code_variant_mode,omitempty"`
	Readback            *ScheduleReadback       `json:"readback,omitempty"`
	Steps               []ScheduleStep          `json:"steps"`
	NextStep            string                  `json:"next_step,omitempty"`
}

// ValidateScheduleBudget rejects out-of-range explicit budget inputs before execution.
func ValidateScheduleBudget(b *ScheduleBudget) error {
	if b == nil {
		return nil
	}
	if b.MaxSteps != nil && (*b.MaxSteps < 0 || *b.MaxSteps > HardMaxScheduleSteps) {
		return Err("INVALID_ARGUMENT", "schedule_budget.max_steps must be between 0 and 1", 400)
	}
	if b.MaxCalls != nil && (*b.MaxCalls < 0 || *b.MaxCalls > 4) {
		return Err("INVALID_ARGUMENT", "schedule_budget.max_calls must be between 0 and 4", 400)
	}
	if b.MaxChars != nil && (*b.MaxChars < 0 || *b.MaxChars > MaxScheduleMaxChars) {
		return Err("INVALID_ARGUMENT", "schedule_budget.max_chars must be between 0 and 20000", 400)
	}
	if b.MaxModelCalls != nil && (*b.MaxModelCalls < 0 || *b.MaxModelCalls > 0) {
		return Err("INVALID_ARGUMENT", "schedule_budget.max_model_calls must be 0 for bounded deterministic scheduling", 400)
	}
	if b.ContextLines != nil && (*b.ContextLines < 1 || *b.ContextLines > MaxScheduleContextLines) {
		return Err("INVALID_ARGUMENT", "schedule_budget.context_lines must be between 1 and 20", 400)
	}
	return nil
}

// ResolveScheduleBudget applies defaults and enforces the hard 1-step ceiling.
func ResolveScheduleBudget(b *ScheduleBudget) EffectiveScheduleBudget {
	eff := EffectiveScheduleBudget{
		MaxSteps:      DefaultScheduleMaxSteps,
		MaxCalls:      DefaultScheduleMaxCalls,
		MaxChars:      DefaultScheduleMaxChars,
		MaxModelCalls: DefaultScheduleMaxModelCalls,
		ContextLines:  DefaultScheduleContextLines,
	}
	if b == nil {
		return eff
	}
	if b.MaxSteps != nil {
		eff.MaxSteps = min(*b.MaxSteps, HardMaxScheduleSteps)
		if eff.MaxSteps < 0 {
			eff.MaxSteps = 0
		}
	}
	if b.MaxCalls != nil {
		eff.MaxCalls = max(0, *b.MaxCalls)
	}
	if b.MaxChars != nil {
		eff.MaxChars = max(0, *b.MaxChars)
	}
	if b.MaxModelCalls != nil {
		eff.MaxModelCalls = max(0, *b.MaxModelCalls)
	}
	if b.ContextLines != nil && *b.ContextLines > 0 {
		eff.ContextLines = min(*b.ContextLines, MaxScheduleContextLines)
	}
	if b.AllowHyphenVariants != nil {
		v := *b.AllowHyphenVariants
		eff.AllowHyphenVariants = &v
	}
	return eff
}

// ExtractScheduleReport decodes strategy["schedule"] from either an in-memory
// ScheduleReport or a JSON-decoded map[string]any.
func ExtractScheduleReport(strategy map[string]any) (ScheduleReport, bool) {
	if strategy == nil {
		return ScheduleReport{}, false
	}
	raw, ok := strategy["schedule"]
	if !ok || raw == nil {
		return ScheduleReport{}, false
	}
	if direct, ok := raw.(ScheduleReport); ok {
		return direct, true
	}
	if ptr, ok := raw.(*ScheduleReport); ok && ptr != nil {
		return *ptr, true
	}
	var out ScheduleReport
	if err := jsonUnmarshalAny(raw, &out); err != nil || !out.Enabled {
		return ScheduleReport{}, false
	}
	return out, true
}

func jsonUnmarshalAny(raw any, dst any) error {
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

// ---------- C1 code/ID boundary matching (R10/T10 + D4 homograph guard) ----------

const (
	schedHyphenChars = `-－‐‑–−`
	schedIDClass     = `[A-Za-z0-9_Ａ-Ｚａ-ｚ０-９＿]`
	schedSepClass    = `[-－‐‑–−._．]`
)

var (
	schedExtTokenRE = regexp.MustCompile(schedIDClass + `+(?:` + schedSepClass + `+` + schedIDClass + `+)*`)
	schedPureCodeRE = regexp.MustCompile(`^[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*$`)
	schedSegmentRE  = regexp.MustCompile(`[A-Za-z]+|[0-9]+`)
)

// NormalizeCodeText folds fullwidth ASCII letters/digits/hyphens/underscore/dot
// to halfwidth ASCII without broad NFKC normalization.
func NormalizeCodeText(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		switch {
		case r >= 0xFF10 && r <= 0xFF19:
			b.WriteRune('0' + (r - 0xFF10))
		case r >= 0xFF21 && r <= 0xFF3A:
			b.WriteRune('A' + (r - 0xFF21))
		case r >= 0xFF41 && r <= 0xFF5A:
			b.WriteRune('a' + (r - 0xFF41))
		case r == '－' || r == '‐' || r == '‑' || r == '–' || r == '−':
			b.WriteRune('-')
		case r == '＿':
			b.WriteRune('_')
		case r == '．':
			b.WriteRune('.')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func toFullwidthCodeText(norm string) string {
	var b strings.Builder
	b.Grow(len(norm) * 3)
	for _, r := range norm {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(0xFF10 + (r - '0'))
		case r >= 'A' && r <= 'Z':
			b.WriteRune(0xFF21 + (r - 'A'))
		case r >= 'a' && r <= 'z':
			b.WriteRune(0xFF41 + (r - 'a'))
		case r == '-':
			b.WriteRune('－')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ExtractCodeIdentifiers returns distinct standalone alphanumeric/hyphen codes
// (minimum minAlnum alphanumeric characters, containing both letters and digits).
// Underscore- or dot-joined tokens (e.g. v1.E203, PRE_E203) are excluded.
func ExtractCodeIdentifiers(text string, minAlnum int) []string {
	if minAlnum <= 0 {
		minAlnum = 3
	}
	matches := schedExtTokenRE.FindAllString(text, -1)
	out := []string{}
	seen := map[string]bool{}
	for _, raw := range matches {
		norm := NormalizeCodeText(raw)
		if !schedPureCodeRE.MatchString(norm) {
			continue
		}
		alnum := strings.ReplaceAll(norm, "-", "")
		if len(alnum) < minAlnum {
			continue
		}
		hasLetter, hasDigit := false, false
		for _, ch := range alnum {
			if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
				hasLetter = true
			} else if ch >= '0' && ch <= '9' {
				hasDigit = true
			}
		}
		if !hasLetter || !hasDigit {
			continue
		}
		key := strings.ToUpper(norm)
		if !seen[key] {
			seen[key] = true
			out = append(out, raw)
		}
	}
	return out
}

// CodeVariantSpec compiles bounded RE2 verification for one code identifier.
type CodeVariantSpec struct {
	Code                string
	Normalized          string
	Segments            []string
	CorePattern         string
	AllowFullwidth      bool
	AllowHyphenVariants bool
	CaseInsensitive     bool
	coreRE              *regexp.Regexp
}

func codeCharClass(ch rune, allowFullwidth, caseInsensitive bool) string {
	if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
		u := rune(strings.ToUpper(string(ch))[0])
		l := rune(strings.ToLower(string(ch))[0])
		chars := []rune{}
		add := func(r rune) {
			if !slices.Contains(chars, r) {
				chars = append(chars, r)
			}
		}
		if caseInsensitive {
			add(u)
			add(l)
		} else {
			add(ch)
		}
		if allowFullwidth {
			if caseInsensitive {
				add(u + 0xFEE0)
				add(l + 0xFEE0)
			} else {
				add(ch + 0xFEE0)
			}
		}
		if len(chars) == 1 {
			return string(chars[0])
		}
		return "[" + string(chars) + "]"
	}
	if ch >= '0' && ch <= '9' {
		if allowFullwidth {
			return "[" + string(ch) + string(ch+0xFEE0) + "]"
		}
		return string(ch)
	}
	return regexp.QuoteMeta(string(ch))
}

// BuildCodeVariantSpec constructs a bounded identifier verifier for code.
func BuildCodeVariantSpec(code string, allowFullwidth, allowHyphenVariants, caseInsensitive bool) (CodeVariantSpec, error) {
	raw := strings.TrimSpace(code)
	norm := NormalizeCodeText(raw)
	if !schedPureCodeRE.MatchString(norm) {
		return CodeVariantSpec{}, fmt.Errorf("not a bounded alphanumeric/hyphen code: %q", code)
	}
	alnum := strings.ReplaceAll(norm, "-", "")
	hasLetter, hasDigit := false, false
	for _, r := range alnum {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
			hasLetter = true
		} else if r >= '0' && r <= '9' {
			hasDigit = true
		}
	}
	if !hasLetter || !hasDigit {
		return CodeVariantSpec{}, fmt.Errorf("code must contain both letters and digits: %q", code)
	}

	hyphenParts := strings.Split(norm, "-")
	segments := []string{}
	explicitHyphenAfter := []bool{}
	for pIdx, part := range hyphenParts {
		subSegs := schedSegmentRE.FindAllString(part, -1)
		for sIdx, seg := range subSegs {
			segments = append(segments, seg)
			isLastInPart := sIdx == len(subSegs)-1
			isLastPart := pIdx == len(hyphenParts)-1
			if !(isLastInPart && isLastPart) {
				explicitHyphenAfter = append(explicitHyphenAfter, isLastInPart)
			}
		}
	}

	hyphenCls := "-"
	if allowFullwidth {
		hyphenCls = "[" + schedHyphenChars + "]"
	}
	var pieces strings.Builder
	for idx, seg := range segments {
		for _, ch := range seg {
			pieces.WriteString(codeCharClass(ch, allowFullwidth, caseInsensitive))
		}
		if idx < len(explicitHyphenAfter) {
			if allowHyphenVariants {
				pieces.WriteString(hyphenCls + "?")
			} else if explicitHyphenAfter[idx] {
				pieces.WriteString(hyphenCls)
			}
		}
	}

	corePattern := pieces.String()
	re, err := regexp.Compile(`^(?:` + corePattern + `)$`)
	if err != nil {
		return CodeVariantSpec{}, err
	}
	return CodeVariantSpec{
		Code:                raw,
		Normalized:          norm,
		Segments:            segments,
		CorePattern:         corePattern,
		AllowFullwidth:      allowFullwidth,
		AllowHyphenVariants: allowHyphenVariants,
		CaseInsensitive:     caseInsensitive,
		coreRE:              re,
	}, nil
}

// HasBoundedCodeMatch reports whether text contains at least one standalone
// extended token matching spec (rejecting adjacent longer IDs like E2030/XE203/E203_1).
func (s CodeVariantSpec) HasBoundedCodeMatch(text string) bool {
	if s.coreRE == nil || text == "" {
		return false
	}
	for _, tok := range schedExtTokenRE.FindAllString(text, -1) {
		if s.coreRE.MatchString(tok) {
			return true
		}
	}
	return false
}

// BuildVariantLexicalQuery generates distinct variant lexical surface forms for
// code, excluding exact forms already covered by baseline tokenization.
func BuildVariantLexicalQuery(spec CodeVariantSpec) string {
	baseTerms := map[string]bool{}
	for _, t := range Terms(spec.Code, true) {
		baseTerms[t] = true
	}

	candidates := []string{}
	addForm := func(form string) {
		form = strings.TrimSpace(form)
		if form == "" {
			return
		}
		ts := Unique(Terms(form, true))
		if len(ts) == 0 {
			return
		}
		// Keep form only if at least one token differs from baseline code tokens.
		diff := false
		for _, t := range ts {
			if !baseTerms[t] {
				diff = true
				break
			}
		}
		if !diff {
			return
		}
		if !slices.Contains(candidates, form) {
			candidates = append(candidates, form)
		}
	}

	norm := spec.Normalized
	addForm(norm)
	if spec.AllowFullwidth {
		addForm(toFullwidthCodeText(norm))
		if strings.Contains(norm, "-") {
			// Non-ASCII hyphens split tokens in core.Terms (e.g., "E－417" -> ["e","417"]).
			addForm(strings.ReplaceAll(norm, "-", " "))
		}
	}
	if spec.AllowHyphenVariants {
		stripped := strings.ReplaceAll(norm, "-", "")
		addForm(stripped)
		if spec.AllowFullwidth {
			addForm(toFullwidthCodeText(stripped))
		}
		if len(spec.Segments) > 1 {
			hyphenated := strings.Join(spec.Segments, "-")
			addForm(hyphenated)
			if spec.AllowFullwidth {
				addForm(toFullwidthCodeText(hyphenated))
				addForm(strings.Join(spec.Segments, " "))
			}
		}
	}
	return strings.Join(candidates, " ")
}

// ---------- C2 causal/phenomenon & ambiguity detection (pure) ----------

var (
	causeQueryCues = []string{
		"为什么", "为何", "原因", "根因", "why", "cause", "root cause",
	}
	actionQueryCues = []string{
		"怎么处理", "如何处理", "怎么办", "怎么解决", "如何解决",
		"处理方法", "措施", "排查", "解决", "怎么修复", "如何修复",
		"how to fix", "remediation", "troubleshoot",
	}
	phenomenonCues = []string{
		"现象", "症状", "故障现象", "异常现象", "问题描述", "symptom", "phenomenon", "observation",
	}
	causeSectionCues = []string{
		"原因", "根因", "cause", "root cause",
	}
	actionSectionCues = []string{
		"处理", "措施", "解决", "修复", "处置", "整改", "resolution", "remediation", "fix", "mitigation",
	}
	causeOrActionCues = append(append([]string{}, causeSectionCues...), actionSectionCues...)
)

func queryTargetSectionCues(q string) (isCausalOrAction bool, wantCues []string) {
	lower := strings.ToLower(strings.TrimSpace(q))
	if lower == "" {
		return false, nil
	}
	wantCause := containsAnyCue(lower, causeQueryCues)
	wantAction := containsAnyCue(lower, actionQueryCues)
	switch {
	case wantCause && wantAction:
		return true, causeOrActionCues
	case wantCause:
		return true, causeSectionCues
	case wantAction:
		return true, actionSectionCues
	default:
		return false, nil
	}
}

func isCausalOrActionQuery(q string) bool {
	ok, _ := queryTargetSectionCues(q)
	return ok
}

func containsAnyCue(s string, cues []string) bool {
	lower := strings.ToLower(s)
	for _, cue := range cues {
		if strings.Contains(lower, cue) {
			return true
		}
	}
	return false
}

func isPhenomenonChunk(c Chunk, text string) bool {
	if len(c.Heading) > 0 {
		lastHeading := c.Heading[len(c.Heading)-1]
		if containsAnyCue(lastHeading, causeOrActionCues) {
			return false
		}
		if containsAnyCue(lastHeading, phenomenonCues) {
			return true
		}
		return false
	}
	// Plain text / headingless fallback when chunk text is loaded.
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	firstLine := trimmed
	if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 {
		firstLine = trimmed[:idx]
	}
	if containsAnyCue(firstLine, causeOrActionCues) {
		return false
	}
	return containsAnyCue(firstLine, phenomenonCues)
}

// detectReadbackAmbiguity checks whether top-1 is ambiguous across distinct files
// (fused score tie, cross-route disagreement, or near-tied raw lexical score).
func detectReadbackAmbiguity(items []Item, rawLexScores map[string]float64, rankedRoutes int) (bool, string) {
	if len(items) < 2 {
		return false, ""
	}
	top := items[0]
	var other *Item
	for i := 1; i < len(items); i++ {
		if items[i].KB != top.KB || items[i].Path != top.Path {
			other = &items[i]
			break
		}
	}
	if other == nil {
		return false, ""
	}
	if math.Abs(top.Score-other.Score) < 1e-9 {
		return true, "tied_cross_file_candidates"
	}
	if rankedRoutes >= 2 && len(top.Routes) == 1 && len(other.Routes) == 1 && top.Routes[0] != other.Routes[0] {
		return true, "cross_route_file_disagreement"
	}
	if len(top.Routes) <= 1 && rawLexScores != nil {
		topRaw, ok1 := rawLexScores[top.ChunkID]
		otherRaw, ok2 := rawLexScores[other.ChunkID]
		if ok1 && ok2 && topRaw > 0 && otherRaw >= topRaw*0.98 {
			return true, "near_tied_lexical_candidates"
		}
	}
	return false, ""
}

// ---------- loop / repeat guard & invariant verifier ----------

type scheduleGuard struct {
	seenSignatures map[string]bool
	stepsExecuted  int
	maxSteps       int
}

func newScheduleGuard(q string, maxSteps int) *scheduleGuard {
	if maxSteps > HardMaxScheduleSteps {
		maxSteps = HardMaxScheduleSteps
	}
	if maxSteps < 0 {
		maxSteps = 0
	}
	g := &scheduleGuard{
		seenSignatures: map[string]bool{},
		maxSteps:       maxSteps,
	}
	normQ := strings.ToLower(strings.Join(strings.Fields(q), " "))
	if normQ != "" {
		g.seenSignatures["baseline_ask:"+normQ] = true
		g.seenSignatures["lexical:"+normQ] = true
	}
	return g
}

func (g *scheduleGuard) checkBeforeStep(sig string) (bool, string, string) {
	if g.stepsExecuted >= HardMaxScheduleSteps {
		return false, ScheduleStopLoopGuard, "hard_step_limit_reached"
	}
	if g.stepsExecuted >= g.maxSteps {
		return false, ScheduleStopBudgetExhausted, "max_steps_exhausted"
	}
	if sig == "" || g.seenSignatures[sig] {
		return false, ScheduleStopLoopGuard, "duplicate_action_signature"
	}
	g.seenSignatures[sig] = true
	return true, "", ""
}

func (g *scheduleGuard) markExecuted() {
	g.stepsExecuted++
}

func verifyScheduledItems(candidate []Item, chunks map[string]Chunk, allowedKBs []string, origin string, perFile, capacity int) error {
	if len(candidate) > capacity {
		return fmt.Errorf("candidate count %d exceeds capacity %d", len(candidate), capacity)
	}
	per := map[string]int{}
	seen := map[string]bool{}
	for _, it := range candidate {
		key := itemKey(it)
		if seen[key] {
			return fmt.Errorf("duplicate item %s", key)
		}
		seen[key] = true
		if perFile > 0 {
			pfKey := it.KB + ":" + it.Path
			per[pfKey]++
			if per[pfKey] > perFile {
				return fmt.Errorf("per_file limit %d exceeded for %s", perFile, pfKey)
			}
		}
		if it.External != nil {
			continue
		}
		if it.KB != "" && !Subset([]string{it.KB}, allowedKBs) {
			return fmt.Errorf("item KB %q outside allowed KBs", it.KB)
		}
		if it.ChunkID != "" {
			ch, ok := chunks[it.ChunkID]
			if !ok {
				return fmt.Errorf("chunk %q outside allowed scope", it.ChunkID)
			}
			if ch.KB != it.KB || ch.Path != it.Path || ch.Edition != it.Edition || ch.FileHash != it.FileHash {
				return fmt.Errorf("chunk identity mismatch for %q", it.ChunkID)
			}
		}
		if it.Ref != "" {
			r, err := DecodeRef(it.Ref)
			if err != nil {
				return fmt.Errorf("invalid ref: %w", err)
			}
			if r.Origin != origin || (it.KB != "" && r.KB != it.KB) || (it.Edition != "" && r.Edition != it.Edition) {
				return fmt.Errorf("ref origin/edition mismatch")
			}
		}
	}
	return nil
}

// ---------- Engine bounded scheduler execution ----------

type scheduleInput struct {
	Plan             QueryPlan
	Request          Request
	View             View
	Chunks           map[string]Chunk
	WithinWholeFiles bool
	BaselineItems    []Item
	RawLexScores     map[string]float64
	RankedRoutes     int
	SemExecuted      bool
	Guard            *scheduleGuard
}

func disabledModelRoutesForPlan(plan QueryPlan) []string {
	out := []string{}
	if !plan.Semantic.Enabled {
		out = append(out, "semantic:"+plan.Semantic.Reason)
	}
	if !plan.Rerank.Enabled {
		out = append(out, "rerank:"+plan.Rerank.Reason)
	}
	return out
}

func (e *Engine) runBoundedSchedule(ctx context.Context, in scheduleInput) ([]Item, ScheduleReport, []Step, string) {
	budget := ResolveScheduleBudget(in.Request.ScheduleBudget)
	baseline := append([]Item(nil), in.BaselineItems...)
	disabledModels := disabledModelRoutesForPlan(in.Plan)

	guard := in.Guard
	if guard == nil {
		guard = newScheduleGuard(in.Request.Q, budget.MaxSteps)
	}

	report := ScheduleReport{
		Enabled:             true,
		Mode:                ScheduleModeBoundedV1,
		MaxFollowUpSteps:    min(budget.MaxSteps, HardMaxScheduleSteps),
		FollowUpAction:      ScheduleActionNone,
		StopReason:          ScheduleStopNotTriggered,
		Budget:              budget,
		DisabledModelRoutes: disabledModels,
		BaselineCandidates:  len(baseline),
		FinalCandidates:     len(baseline),
		Steps:               []ScheduleStep{},
	}

	finish := func(finalItems []Item, stopReason, detail, nextStep string, fallback bool, stepRec ScheduleStep, dur time.Duration) ([]Item, ScheduleReport, []Step, string) {
		report.StopReason = stopReason
		report.StopDetail = detail
		report.NextStep = nextStep
		report.FallbackToBaseline = fallback
		report.StepsExecuted = guard.stepsExecuted

		// Post-execution invariant safety net: ANY violation rolls back cleanly to baseline.
		if !fallback {
			if guard.stepsExecuted > HardMaxScheduleSteps || report.ModelCallsUsed > budget.MaxModelCalls ||
				(in.Plan.Semantic.Switch == SwitchOff && report.ModelCallsUsed > 0) {
				finalItems = baseline
				report.FallbackToBaseline = true
				report.StopReason = ScheduleStopLoopGuard
				report.StopDetail = "invariant_violation_fallback"
				report.AddedCandidates = 0
				report.PromotedCandidates = 0
				report.Readback = nil
			} else if err := verifyScheduledItems(finalItems, in.Chunks, in.Request.Kbs, in.View.Origin, in.Plan.PerFile, in.Plan.Capacity); err != nil {
				finalItems = baseline
				report.FallbackToBaseline = true
				report.StopReason = ScheduleStopOutOfScope
				report.StopDetail = "scope_invariant_fallback: " + err.Error()
				report.AddedCandidates = 0
				report.PromotedCandidates = 0
				report.Readback = nil
			}
		}

		report.FinalCandidates = len(finalItems)
		stepRec.StopReason = report.StopReason
		if stepRec.Detail == "" {
			stepRec.Detail = report.StopDetail
		}
		stepRec.DurationMS = dur.Milliseconds()
		report.Steps = append(report.Steps, stepRec)

		traceStatus := ExecStatusSkipped
		if report.StepsExecuted > 0 {
			traceStatus = ExecStatusExecuted
		}
		traceSteps := []Step{
			{
				Stage:      "schedule_decision",
				Count:      len(baseline),
				DurationMS: dur.Milliseconds(),
				Status:     traceStatus,
				Reason:     report.StopReason,
				Note:       fmt.Sprintf("action=%s stop=%s detail=%s calls=%d extra_chars=%d model_calls=%d", report.FollowUpAction, report.StopReason, report.StopDetail, report.CallsUsed, report.ExtraCharsUsed, report.ModelCallsUsed),
			},
		}
		if report.StepsExecuted > 0 {
			traceSteps = append(traceSteps, Step{
				Stage:      "schedule_followup",
				Count:      len(finalItems),
				IDs:        itemIDs(finalItems, 30),
				DurationMS: dur.Milliseconds(),
				Status:     ExecStatusExecuted,
				Reason:     report.StopReason,
				Note:       fmt.Sprintf("%s added=%d promoted=%d fallback=%v", report.FollowUpAction, report.AddedCandidates, report.PromotedCandidates, report.FallbackToBaseline),
			})
		}

		note := ""
		switch report.StopReason {
		case ScheduleStopCompleted:
			note = fmt.Sprintf("bounded schedule (%s): completed (+%d added, %d promoted, %d extra chars, 0 model calls)", report.FollowUpAction, report.AddedCandidates, report.PromotedCandidates, report.ExtraCharsUsed)
		case ScheduleStopOutOfScope, ScheduleStopBudgetExhausted, ScheduleStopAmbiguous, ScheduleStopModelDisabled, ScheduleStopLoopGuard, ScheduleStopNoNewEvidence:
			note = fmt.Sprintf("bounded schedule stopped (%s): %s", report.StopReason, report.StopDetail)
		}
		return finalItems, report, traceSteps, note
	}

	stepStart := time.Now()

	// 1. Inspect query & baseline facts to select at most ONE candidate follow-up action.
	codes := ExtractCodeIdentifiers(in.Request.Q, 3)

	// Multiple distinct code IDs in one query -> ambiguous which code to expand.
	if len(codes) > 1 {
		report.FollowUpAction = ScheduleActionCodeVariant
		report.Trigger = "multiple_codes_detected"
		return finish(
			baseline,
			ScheduleStopAmbiguous,
			"multiple_code_identifiers",
			"Query contains multiple code identifiers; run targeted search_keyword or files_grep per code.",
			true,
			ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
			time.Since(stepStart),
		)
	}

	// Priority 1: Single bounded code/ID variant supplement (C1 + PRD D4).
	if len(codes) == 1 {
		code := codes[0]
		report.FollowUpAction = ScheduleActionCodeVariant
		report.Trigger = "single_code_identifier"
		report.CodeVariantTarget = code

		// Empty allowed scope MUST NEVER widen or fall back to unfiltered view.
		if len(in.Chunks) == 0 {
			return finish(
				baseline,
				ScheduleStopOutOfScope,
				"empty_allowed_scope",
				"Allowed scope has 0 chunks; refine filters or within scope explicitly.",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}

		// Budget check BEFORE any follow-up I/O.
		if budget.MaxSteps < 1 {
			return finish(
				baseline,
				ScheduleStopBudgetExhausted,
				"max_steps_exhausted",
				"Increase schedule_budget.max_steps to 1 to permit one bounded follow-up.",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}
		if budget.MaxCalls < 1 {
			return finish(
				baseline,
				ScheduleStopBudgetExhausted,
				"max_calls_exhausted",
				"Increase schedule_budget.max_calls to permit one bounded variant lookup.",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}
		if budget.MaxChars == 0 {
			return finish(
				baseline,
				ScheduleStopBudgetExhausted,
				"max_chars_exhausted",
				"Increase schedule_budget.max_chars to permit bounded code variant supplement.",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}

		exactSpec, err := BuildCodeVariantSpec(code, false, false, true)
		if err != nil {
			return finish(
				baseline,
				ScheduleStopNotTriggered,
				"code_not_expandable",
				"",
				false,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "skipped", Trigger: report.Trigger, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}

		// Inspect already-returned baseline items to count exact spelling matches (for PRD D4 homograph safety).
		exactMatchedKeys, err := e.findBaselineExactCodeMatches(ctx, in.View, baseline, exactSpec, max(in.Request.Limit, 10))
		if err != nil {
			return finish(
				baseline,
				ScheduleStopOutOfScope,
				"baseline_hydration_error: "+AsError(err).Code,
				"",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "fallback", Trigger: report.Trigger, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}

		allowHyphen := len(exactMatchedKeys) == 0
		if budget.AllowHyphenVariants != nil {
			allowHyphen = *budget.AllowHyphenVariants
		}
		if allowHyphen {
			report.CodeVariantMode = "fullwidth_and_hyphen"
		} else {
			report.CodeVariantMode = "fullwidth_only"
		}

		variantSpec, err := BuildCodeVariantSpec(code, true, allowHyphen, true)
		if err != nil {
			return finish(
				baseline,
				ScheduleStopNotTriggered,
				"variant_spec_invalid",
				"",
				false,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "skipped", Trigger: report.Trigger, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}
		variantQuery := BuildVariantLexicalQuery(variantSpec)
		sig := "code_variant:" + strings.ToLower(strings.Join(strings.Fields(variantQuery), " "))
		if strings.TrimSpace(variantQuery) == "" {
			sig = "lexical:" + strings.ToLower(strings.Join(strings.Fields(in.Request.Q), " "))
		}
		if ok, stopReason, detail := guard.checkBeforeStep(sig); !ok {
			return finish(
				baseline,
				stopReason,
				detail,
				"",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "stopped", Trigger: report.Trigger, Signature: sig, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}

		// Execute 1 bounded deterministic lexical variant lookup strictly inside allowed chunks.
		guard.markExecuted()
		report.CallsUsed++
		variantItems, err := e.runBoundedCodeVariantLookup(ctx, in.View, in.Chunks, variantQuery, variantSpec)
		if err != nil {
			codeErr := AsError(err).Code
			stop := ScheduleStopNoNewEvidence
			if isScopeErrorCode(codeErr) {
				stop = ScheduleStopOutOfScope
			}
			return finish(
				baseline,
				stop,
				"variant_lookup_error: "+codeErr,
				"",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "fallback", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}

		if len(variantItems) == 0 {
			return finish(
				baseline,
				ScheduleStopNoNewEvidence,
				"no_variant_matches_in_scope",
				"No bounded spelling variants matched within the allowed scope.",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "executed", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}

		merged, added, promoted, extraChars, targetRefs, budgetClipped := mergeCodeVariantItems(baseline, variantItems, exactMatchedKeys, in.Plan.PerFile, budget.MaxChars)
		report.ExtraCharsUsed = extraChars
		report.AddedCandidates = added
		report.PromotedCandidates = promoted

		if budgetClipped && added == 0 && promoted == 0 {
			return finish(
				baseline,
				ScheduleStopBudgetExhausted,
				"max_chars_exhausted",
				"Increase schedule_budget.max_chars to include matched variant candidates.",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "stopped", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, CharsUsed: extraChars, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}
		if added == 0 && promoted == 0 {
			return finish(
				baseline,
				ScheduleStopNoNewEvidence,
				"variants_already_ranked_in_baseline",
				"",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "executed", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, CharsUsed: extraChars, BaselineHits: len(baseline)},
				time.Since(stepStart),
			)
		}

		return finish(
			merged,
			ScheduleStopCompleted,
			fmt.Sprintf("code=%s mode=%s added=%d promoted=%d", code, report.CodeVariantMode, added, promoted),
			"",
			false,
			ScheduleStep{
				Step:         1,
				Action:       ScheduleActionCodeVariant,
				Decision:     "executed",
				Trigger:      report.Trigger,
				Signature:    sig,
				CallsUsed:    report.CallsUsed,
				CharsUsed:    extraChars,
				BaselineHits: len(baseline),
				AddedHits:    added,
				PromotedHits: promoted,
				TargetRefs:   targetRefs,
			},
			time.Since(stepStart),
		)
	}

	// Priority 2: Bounded same-version contextual readback when asking cause/action
	// and the top hit lands on a phenomenon section (SPEC §6.2, C2/T11).
	if wantReadback, targetCues := queryTargetSectionCues(in.Request.Q); wantReadback && len(baseline) > 0 && baseline[0].External == nil && baseline[0].Kind == "chunk" && baseline[0].ChunkID != "" && baseline[0].Ref != "" {
		topHit := baseline[0]
		topChunk, ok := in.Chunks[topHit.ChunkID]
		topText := topHit.Text
		if ok && len(topChunk.Heading) == 0 && topText == "" && in.View.Compact {
			if ir, hasIR := e.Repo.(IndexedReader); hasIR {
				if hydrated, err := ir.HydrateItems(ctx, []Item{topHit}); err == nil && len(hydrated) == 1 {
					topText = hydrated[0].Text
				}
			}
		}
		if ok && isPhenomenonChunk(topChunk, topText) {
			report.FollowUpAction = ScheduleActionContextReadback
			report.Trigger = "causal_query_on_phenomenon_hit"

			// Check if adjacent target section (cause for "why", action for "how to fix") in the ±contextLines window is already returned.
			if adjacentCauseAlreadyReturned(baseline, in.Request.Limit, topChunk, in.Chunks, budget.ContextLines, targetCues) {
				return finish(
					baseline,
					ScheduleStopNotTriggered,
					"adjacent_context_already_in_baseline",
					"",
					false,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "skipped", Trigger: report.Trigger, BaselineHits: len(baseline)},
					time.Since(stepStart),
				)
			}

			// Ambiguity guard BEFORE any readback call (wrong-file risk).
			if amb, ambDetail := detectReadbackAmbiguity(baseline, in.RawLexScores, in.RankedRoutes); amb {
				return finish(
					baseline,
					ScheduleStopAmbiguous,
					ambDetail,
					"Top candidates are ambiguous across files; inspect hits explicitly via files_read.",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
					time.Since(stepStart),
				)
			}

			// Scope guard BEFORE any readback call (C2/T11/T12).
			// Partial-chunk within handles CANNOT verify that surrounding lines stay inside allowed chunks.
			if in.Request.Within != "" && !in.WithinWholeFiles {
				return finish(
					baseline,
					ScheduleStopOutOfScope,
					"partial_chunk_within_scope",
					"Within handle restricts to partial chunks; contextual readback stopped to avoid crossing chunk boundaries.",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
					time.Since(stepStart),
				)
			}
			if e.Mode == "direct" {
				return finish(
					baseline,
					ScheduleStopOutOfScope,
					"direct_mode_body_unavailable",
					"Direct mode stores chunks only; full file body is unavailable for line-window readback.",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
					time.Since(stepStart),
				)
			}
			if !Subset([]string{topHit.KB}, in.Request.Kbs) {
				return finish(
					baseline,
					ScheduleStopOutOfScope,
					"kb_boundary_violation",
					"",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
					time.Since(stepStart),
				)
			}
			ref, err := DecodeRef(topHit.Ref)
			if err != nil || ref.Origin != in.View.Origin || ref.KB != topHit.KB || ref.Path != topHit.Path || ref.Edition != topHit.Edition || ref.FileHash != topHit.FileHash || ref.ChunkID != topHit.ChunkID {
				return finish(
					baseline,
					ScheduleStopOutOfScope,
					"unverified_ref_identity",
					"",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
					time.Since(stepStart),
				)
			}

			// Budget guard BEFORE calling e.Repo.Read.
			if in.Plan.PerFile == 1 {
				return finish(
					baseline,
					ScheduleStopBudgetExhausted,
					"per_file_1_blocks_same_file_readback",
					"Caller capped per_file=1; call files_read with context_lines=4 on top hit ref or raise per_file.",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
					time.Since(stepStart),
				)
			}
			if budget.MaxSteps < 1 {
				return finish(
					baseline,
					ScheduleStopBudgetExhausted,
					"max_steps_exhausted",
					"Increase schedule_budget.max_steps to 1 to permit bounded contextual readback.",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
					time.Since(stepStart),
				)
			}
			if budget.MaxCalls < 1 {
				return finish(
					baseline,
					ScheduleStopBudgetExhausted,
					"max_calls_exhausted",
					"Increase schedule_budget.max_calls to permit bounded contextual readback.",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
					time.Since(stepStart),
				)
			}
			if budget.MaxChars <= 0 {
				return finish(
					baseline,
					ScheduleStopBudgetExhausted,
					"max_chars_exhausted",
					"Increase schedule_budget.max_chars to permit bounded contextual readback.",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)},
					time.Since(stepStart),
				)
			}

			sig := fmt.Sprintf("context_readback:%s:%s:%s:%d", topHit.KB, topHit.Edition, topHit.ChunkID, budget.ContextLines)
			if ok, stopReason, detail := guard.checkBeforeStep(sig); !ok {
				return finish(
					baseline,
					stopReason,
					detail,
					"",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, Signature: sig, BaselineHits: len(baseline)},
					time.Since(stepStart),
				)
			}

			// Execute 1 bounded same-version readback via pinned Ref.
			guard.markExecuted()
			report.CallsUsed++
			doc, ch, freshness, err := e.Repo.Read(ctx, ref)
			if err != nil {
				codeErr := AsError(err).Code
				return finish(
					baseline,
					ScheduleStopOutOfScope,
					"readback_error: "+codeErr,
					"Pinned reference could not be read at the same version; start a new query if needed.",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "fallback", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, BaselineHits: len(baseline), TargetRefs: []string{topHit.Ref}},
					time.Since(stepStart),
				)
			}
			if ch == nil || doc.KB != topHit.KB || doc.Path != topHit.Path || doc.Edition != topHit.Edition || doc.FileHash != topHit.FileHash || ch.ID != topHit.ChunkID {
				return finish(
					baseline,
					ScheduleStopOutOfScope,
					"same_version_verification_failed",
					"Readback edition/hash did not match pinned hit; discarded to prevent cross-version leakage.",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "fallback", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, BaselineHits: len(baseline), TargetRefs: []string{topHit.Ref}},
					time.Since(stepStart),
				)
			}

			win := lineWindow(doc.Body, ch.LineStart, ch.LineEnd, budget.ContextLines)
			if win == nil || strings.TrimSpace(win.Text) == "" {
				return finish(
					baseline,
					ScheduleStopNoNewEvidence,
					"window_unavailable",
					"",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "executed", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, BaselineHits: len(baseline), TargetRefs: []string{topHit.Ref}},
					time.Since(stepStart),
				)
			}

			extraChars := max(0, utf8.RuneCountInString(win.Text)-utf8.RuneCountInString(ch.Text))
			if extraChars == 0 {
				return finish(
					baseline,
					ScheduleStopNoNewEvidence,
					"no_surrounding_lines",
					"",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "executed", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, BaselineHits: len(baseline), TargetRefs: []string{topHit.Ref}},
					time.Since(stepStart),
				)
			}
			if extraChars > budget.MaxChars {
				report.ExtraCharsUsed = extraChars
				return finish(
					baseline,
					ScheduleStopBudgetExhausted,
					fmt.Sprintf("max_chars_exhausted: window requires %d extra chars > budget %d", extraChars, budget.MaxChars),
					"Increase schedule_budget.max_chars or call files_read explicitly on the top hit ref.",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, CharsUsed: extraChars, BaselineHits: len(baseline), TargetRefs: []string{topHit.Ref}},
					time.Since(stepStart),
				)
			}

			// Select the best adjacent allowed chunk overlapping the verified ±N line window.
			adjChunk := selectAdjacentWindowChunk(doc.Chunks, *ch, *win, in.Chunks, baseline, targetCues)
			if adjChunk == nil {
				return finish(
					baseline,
					ScheduleStopNoNewEvidence,
					"no_new_adjacent_chunk_in_window",
					"",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "executed", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, CharsUsed: extraChars, BaselineHits: len(baseline), TargetRefs: []string{topHit.Ref}},
					time.Since(stepStart),
				)
			}

			adjItem := ChunkItem(*adjChunk, in.View.Origin)
			adjItem.Routes = []string{"c3_context_readback"}
			adjItem.Ranking = "c3_context_readback"
			adjItem.Score = topHit.Score

			report.ExtraCharsUsed = extraChars
			rb := &ScheduleReadback{
				Ref:           topHit.Ref,
				KB:            doc.KB,
				Path:          doc.Path,
				Edition:       doc.Edition,
				FileHash:      doc.FileHash,
				Freshness:     freshness,
				LineStart:     win.LineStart,
				LineEnd:       win.LineEnd,
				CiteStart:     win.CiteStart,
				CiteEnd:       win.CiteEnd,
				TotalLines:    win.TotalLines,
				ExtraChars:    extraChars,
				AddedChunkID:  adjChunk.ID,
				AddedChunkRef: adjItem.Ref,
			}
			report.Readback = rb

			merged := make([]Item, 0, len(baseline)+1)
			merged = append(merged, baseline[0], adjItem)
			merged = append(merged, baseline[1:]...)
			merged, _ = ApplyPerFile(merged, in.Plan.PerFile)
			if len(merged) > in.Plan.Capacity {
				merged = merged[:in.Plan.Capacity]
			}

			report.AddedCandidates = 1
			return finish(
				merged,
				ScheduleStopCompleted,
				fmt.Sprintf("same_version_window_lines=%d..%d added_chunk=%s", win.LineStart, win.LineEnd, adjChunk.ID),
				"",
				false,
				ScheduleStep{
					Step:         1,
					Action:       ScheduleActionContextReadback,
					Decision:     "executed",
					Trigger:      report.Trigger,
					Signature:    sig,
					CallsUsed:    report.CallsUsed,
					CharsUsed:    extraChars,
					BaselineHits: len(baseline),
					AddedHits:    1,
					TargetRefs:   []string{topHit.Ref, adjItem.Ref},
				},
				time.Since(stepStart),
			)
		}
	}

	// Priority 3: Baseline returned 0 hits and no deterministic follow-up applies.
	if len(baseline) == 0 {
		if len(in.Chunks) == 0 {
			return finish(
				baseline,
				ScheduleStopOutOfScope,
				"empty_allowed_scope",
				"Allowed scope has 0 chunks; refine filters or within scope explicitly.",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionNone, Decision: "stopped", Trigger: "zero_baseline_hits", BaselineHits: 0},
				time.Since(stepStart),
			)
		}
		if !in.Plan.Semantic.Enabled {
			detail := "semantic_" + in.Plan.Semantic.Reason
			return finish(
				baseline,
				ScheduleStopModelDisabled,
				detail,
				"Lexical recall returned 0 candidates and semantic model retrieval is disabled; no model calls were made.",
				true,
				ScheduleStep{Step: 1, Action: ScheduleActionNone, Decision: "stopped", Trigger: "zero_baseline_hits_model_disabled", BaselineHits: 0},
				time.Since(stepStart),
			)
		}
		return finish(
			baseline,
			ScheduleStopNoNewEvidence,
			"zero_baseline_hits_no_deterministic_followup",
			"No deterministic follow-up action applies; rephrase query or broaden filters explicitly.",
			true,
			ScheduleStep{Step: 1, Action: ScheduleActionNone, Decision: "stopped", Trigger: "zero_baseline_hits", BaselineHits: 0},
			time.Since(stepStart),
		)
	}

	// Default: baseline already returned clear hits and no bounded follow-up was triggered.
	return finish(
		baseline,
		ScheduleStopNotTriggered,
		"baseline_sufficient_no_trigger",
		"",
		false,
		ScheduleStep{Step: 1, Action: ScheduleActionNone, Decision: "skipped", BaselineHits: len(baseline)},
		time.Since(stepStart),
	)
}

func isScopeErrorCode(code string) bool {
	switch code {
	case "PERMISSION_DENIED", "SCOPE_CHANGED", "REF_GONE", "REF_WITHDRAWN", "REF_ORIGIN_MISMATCH", "VIEW_INVALIDATED", "HANDLE_EXPIRED", "HANDLE_SCOPE_MISMATCH":
		return true
	default:
		return false
	}
}

func (e *Engine) findBaselineExactCodeMatches(ctx context.Context, view View, baseline []Item, exactSpec CodeVariantSpec, checkLimit int) (map[string]bool, error) {
	matched := map[string]bool{}
	if len(baseline) == 0 {
		return matched, nil
	}
	n := min(len(baseline), checkLimit)
	subset := append([]Item(nil), baseline[:n]...)
	if view.Compact {
		if ir, ok := e.Repo.(IndexedReader); ok {
			needHydrate := []Item{}
			needIdx := []int{}
			for i, it := range subset {
				if it.External == nil && it.ChunkID != "" && it.Text == "" {
					needHydrate = append(needHydrate, it)
					needIdx = append(needIdx, i)
				}
			}
			if len(needHydrate) > 0 {
				hydrated, err := ir.HydrateItems(ctx, needHydrate)
				if err != nil {
					return nil, err
				}
				for j, idx := range needIdx {
					if j < len(hydrated) {
						subset[idx].Text = hydrated[j].Text
					}
				}
			}
		}
	}
	for _, it := range subset {
		if exactSpec.HasBoundedCodeMatch(it.Title + "\n" + it.Text) {
			matched[itemKey(it)] = true
		}
	}
	return matched, nil
}

func (e *Engine) runBoundedCodeVariantLookup(ctx context.Context, view View, chunks map[string]Chunk, variantQuery string, spec CodeVariantSpec) ([]Item, error) {
	scoped := subsetView(view, chunks)
	if len(scoped.Documents) == 0 {
		return nil, nil
	}
	var rawItems []Item
	if slr, ok := e.Repo.(ScopedLexicalReader); ok {
		sel, err := slr.SelectLexical(ctx, scoped, variantQuery)
		if err != nil {
			return nil, err
		}
		for _, it := range sel.Items {
			if _, ok := chunks[it.ChunkID]; ok {
				rawItems = append(rawItems, it)
			}
		}
	} else {
		var rs []Ranked
		var err error
		if rl, ok := e.Repo.(RelaxedLexical); ok {
			rs, err = rl.RelaxedLexical(ctx, scoped, variantQuery)
		} else {
			rs, err = e.Repo.Lexical(ctx, scoped, variantQuery)
		}
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			if c, ok := chunks[r.ID]; ok {
				it := ChunkItem(c, view.Origin)
				it.Score = r.Score
				rawItems = append(rawItems, it)
			}
		}
	}
	if len(rawItems) == 0 {
		return nil, nil
	}
	if len(rawItems) > MaxScheduleVariantHydrate {
		rawItems = rawItems[:MaxScheduleVariantHydrate]
	}
	if view.Compact {
		if ir, ok := e.Repo.(IndexedReader); ok {
			hydrated, err := ir.HydrateItems(ctx, rawItems)
			if err != nil {
				return nil, err
			}
			rawItems = hydrated
		}
	}
	verified := []Item{}
	for _, it := range rawItems {
		if spec.HasBoundedCodeMatch(it.Title + "\n" + it.Text) {
			it.Routes = []string{"c3_code_variant"}
			it.Ranking = "c3_code_variant"
			verified = append(verified, it)
		}
	}
	return verified, nil
}

func mergeCodeVariantItems(baseline, variantItems []Item, exactMatchedKeys map[string]bool, perFile, maxChars int) ([]Item, int, int, int, []string, bool) {
	baseIndex := map[string]int{}
	for i, it := range baseline {
		baseIndex[itemKey(it)] = i
	}
	variantByKey := map[string]Item{}
	variantOrder := []string{}
	for _, vit := range variantItems {
		k := itemKey(vit)
		if _, exists := variantByKey[k]; !exists {
			variantByKey[k] = vit
			variantOrder = append(variantOrder, k)
		}
	}

	extraChars := 0
	budgetClipped := false
	addedKeys := map[string]bool{}
	targetRefs := []string{}

	acceptedVariants := []Item{}
	for _, k := range variantOrder {
		vit := variantByKey[k]
		if idx, inBase := baseIndex[k]; inBase {
			// Already in baseline: preserve baseline item metadata/score and tag variant route.
			b := baseline[idx]
			b.Routes = mergeRoutes(b.Routes, []string{"c3_code_variant"})
			acceptedVariants = append(acceptedVariants, b)
			if b.Ref != "" {
				targetRefs = append(targetRefs, b.Ref)
			}
			continue
		}
		chars := utf8.RuneCountInString(vit.Text)
		if maxChars > 0 && extraChars+chars > maxChars {
			budgetClipped = true
			continue
		}
		extraChars += chars
		addedKeys[k] = true
		acceptedVariants = append(acceptedVariants, vit)
		if vit.Ref != "" {
			targetRefs = append(targetRefs, vit.Ref)
		}
	}

	if len(acceptedVariants) == 0 {
		return baseline, 0, 0, extraChars, targetRefs, budgetClipped
	}

	merged := make([]Item, 0, len(baseline)+len(acceptedVariants))
	seen := map[string]bool{}
	push := func(it Item) {
		k := itemKey(it)
		if !seen[k] {
			seen[k] = true
			merged = append(merged, it)
		}
	}

	if len(exactMatchedKeys) == 0 {
		// Exact code missed in baseline (e.g., E417 -> E-417): place verified variant hits first.
		for _, vit := range acceptedVariants {
			push(vit)
		}
		for _, bit := range baseline {
			push(bit)
		}
	} else {
		// Exact code matched in baseline (e.g., E203 -> Ｅ２０３): keep exact matches first,
		// place variant matches right after them, then remaining baseline items.
		for _, bit := range baseline {
			if exactMatchedKeys[itemKey(bit)] {
				if _, isVar := variantByKey[itemKey(bit)]; isVar {
					bit.Routes = mergeRoutes(bit.Routes, []string{"c3_code_variant"})
				}
				push(bit)
			}
		}
		for _, vit := range acceptedVariants {
			push(vit)
		}
		for _, bit := range baseline {
			push(bit)
		}
	}

	if perFile > 0 {
		merged, _ = ApplyPerFile(merged, perFile)
	}

	// Count genuinely added or rank-promoted items in the final merged list.
	added, promoted := 0, 0
	for newIdx, it := range merged {
		k := itemKey(it)
		if addedKeys[k] {
			added++
		} else if oldIdx, inBase := baseIndex[k]; inBase {
			if _, isVar := variantByKey[k]; isVar && newIdx < oldIdx {
				promoted++
			}
		}
	}
	return merged, added, promoted, extraChars, targetRefs, budgetClipped
}

func adjacentCauseAlreadyReturned(baseline []Item, limit int, topChunk Chunk, allowed map[string]Chunk, ctxLines int, targetCues []string) bool {
	if limit <= 0 {
		limit = DefaultLimit
	}
	if len(targetCues) == 0 {
		targetCues = causeOrActionCues
	}
	topN := min(len(baseline), min(limit, 5))
	winLo := max(1, topChunk.LineStart-ctxLines)
	winHi := topChunk.LineEnd + ctxLines

	inBaseline := map[string]bool{}
	for i := 0; i < topN; i++ {
		if baseline[i].ChunkID != "" {
			inBaseline[baseline[i].ChunkID] = true
		}
	}
	adjacentTotal := 0
	adjacentPresent := 0
	for id, c := range allowed {
		if id == topChunk.ID || c.KB != topChunk.KB || c.Path != topChunk.Path || c.Edition != topChunk.Edition {
			continue
		}
		if c.LineEnd < winLo || c.LineStart > winHi {
			continue
		}
		// Ignore title-only chunks before the phenomenon chunk.
		if c.LineEnd < topChunk.LineStart && len(c.Heading) <= 1 {
			continue
		}
		adjacentTotal++
		if inBaseline[id] {
			adjacentPresent++
			if len(c.Heading) > 0 && containsAnyCue(c.Heading[len(c.Heading)-1], targetCues) {
				return true
			}
		}
	}
	return adjacentTotal > 0 && adjacentTotal == adjacentPresent
}

func selectAdjacentWindowChunk(docChunks []Chunk, citeChunk Chunk, win ReadWindow, allowed map[string]Chunk, baseline []Item, targetCues []string) *Chunk {
	if len(targetCues) == 0 {
		targetCues = causeOrActionCues
	}
	inBase := map[string]bool{}
	for _, it := range baseline {
		if it.ChunkID != "" {
			inBase[it.ChunkID] = true
		}
	}
	type candidate struct {
		chunk Chunk
		score int
	}
	cands := []candidate{}
	for _, c := range docChunks {
		if c.ID == citeChunk.ID || inBase[c.ID] {
			continue
		}
		if _, ok := allowed[c.ID]; !ok {
			continue
		}
		if c.LineEnd < win.LineStart || c.LineStart > win.LineEnd {
			continue
		}
		// Skip pure H1 document title headers preceding the phenomenon section.
		trimmed := strings.TrimSpace(c.Text)
		if trimmed == "" {
			continue
		}
		if c.LineEnd < citeChunk.LineStart && strings.HasPrefix(trimmed, "# ") && !strings.Contains(trimmed, "\n") {
			continue
		}
		sc := 0
		if c.LineStart >= citeChunk.LineEnd {
			sc += 10 // prefer following section (cause/action typically follows phenomenon)
		}
		if len(c.Heading) > 0 && containsAnyCue(c.Heading[len(c.Heading)-1], targetCues) {
			sc += 30
		} else if len(c.Heading) > 0 && containsAnyCue(c.Heading[len(c.Heading)-1], causeOrActionCues) {
			sc += 15
		} else if containsAnyCue(trimmed, targetCues) {
			sc += 8
		}
		cands = append(cands, candidate{chunk: c, score: sc})
	}
	if len(cands) == 0 {
		return nil
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].chunk.LineStart < cands[j].chunk.LineStart
	})
	best := cands[0].chunk
	return &best
}
