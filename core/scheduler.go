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
	"unicode"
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

// 两类追加操作共用相同的硬预算。判定是否需要补读时也不能越过零预算去取正文。
func (b EffectiveScheduleBudget) exhausted() (detail, next string) {
	switch {
	case b.MaxSteps == 0:
		return "max_steps_exhausted", "Increase schedule_budget.max_steps to 1 to permit one bounded follow-up."
	case b.MaxCalls == 0:
		return "max_calls_exhausted", "Increase schedule_budget.max_calls to permit one bounded follow-up."
	case b.MaxChars == 0:
		return "max_chars_exhausted", "Increase schedule_budget.max_chars to permit one bounded follow-up."
	}
	return "", ""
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

// 括号和顿号也可标注对象。只剥离数字序号，保留其余限定词供相邻小节核对。
const sectionNumeral = `[\p{N}〇零一二三四五六七八九十百千]+`
const sectionNumberPattern = `(?:` + sectionNumeral + `|\p{Ps}` + sectionNumeral + `\p{Pe})[\s\p{Zs}]*号`
const sectionLabelSeparators = ":：/／"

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
	sectionCues       = slices.Concat(phenomenonCues, causeOrActionCues)
	sectionOrdinal    = regexp.MustCompile(`^(?:第` + sectionNumeral + `[章节][.、:：]?|\p{N}+(?:\.\p{N}+)*[.、\p{Pe}\s]+|\p{Ps}` + sectionNumeral + `\p{Pe}|` + sectionNumeral + `、)\s*`)
	sectionNumberMark = regexp.MustCompile(`^` + sectionNumberPattern)
	bodyNumberMark    = regexp.MustCompile(sectionNumberPattern)
	bodyQualifier     = regexp.MustCompile(`(\p{L}+区|\p{Ps}\p{L}+\p{Pe}|\p{L}+、)[\s\p{Zs}\p{Ps}` + sectionLabelSeparators + `-]*$`)
	sectionIDPrefix   = regexp.MustCompile(`\p{L}+$`)
	sectionIDSuffix   = regexp.MustCompile(`^[\p{P}\s\p{Zs}]*(\p{L}+)`)
	sectionLetterID   = regexp.MustCompile(`^(?:[a-z]+[-_.])?[a-z]$`)
)

// 同时询问原因和措施时，必须分别核对两类依据。已找到其中一类只能消除对应的补读需求。
func queryTargetSections(q string) [][]string {
	lower := strings.ToLower(strings.TrimSpace(q))
	var targets [][]string
	if containsAnyCue(lower, causeQueryCues) {
		targets = append(targets, causeSectionCues)
	}
	if containsAnyCue(lower, actionQueryCues) {
		targets = append(targets, actionSectionCues)
	}
	return targets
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
	per := map[resultFile]int{}
	seen := map[string]bool{}
	for _, it := range candidate {
		key := itemKey(it)
		if seen[key] {
			return fmt.Errorf("duplicate item %s", key)
		}
		seen[key] = true
		if perFile > 0 {
			pfKey := fileForLimit(it)
			per[pfKey]++
			if per[pfKey] > perFile {
				return fmt.Errorf("per_file limit %d exceeded for %s:%s", perFile, it.KB, it.Path)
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
				report.FallbackToBaseline = true
				report.StopReason = ScheduleStopLoopGuard
				report.StopDetail = "invariant_violation_fallback"
			} else if err := verifyScheduledItems(finalItems, in.Chunks, in.Request.Kbs, in.View.Origin, in.Plan.PerFile, in.Plan.Capacity); err != nil {
				report.FallbackToBaseline = true
				report.StopReason = ScheduleStopOutOfScope
				report.StopDetail = "scope_invariant_fallback: " + err.Error()
			}
			if report.FallbackToBaseline {
				// 保留实际执行的调用数，撤销未交付的证据、引用和字符用量。
				finalItems = baseline
				report.AddedCandidates = 0
				report.PromotedCandidates = 0
				report.ExtraCharsUsed = 0
				report.Readback = nil
				stepRec.Decision = "fallback"
				stepRec.AddedHits, stepRec.PromotedHits, stepRec.CharsUsed = 0, 0, 0
				stepRec.TargetRefs = nil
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

		if detail, next := budget.exhausted(); detail != "" {
			return finish(baseline, ScheduleStopBudgetExhausted, detail, next, true,
				ScheduleStep{Step: 1, Action: ScheduleActionCodeVariant, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)}, time.Since(stepStart))
		}

		// Inspect already-returned baseline items to count exact spelling matches (for PRD D4 homograph safety).
		exactMatchedKeys, err := e.findBaselineExactCodeMatches(ctx, in.View, baseline, code, max(in.Request.Limit, 10))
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

		merged, added, promoted, extraChars, targetRefs, budgetClipped := mergeCodeVariantItems(baseline, variantItems, exactMatchedKeys, in.Plan.PerFile, in.Plan.Capacity, budget.MaxChars)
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
				"no_variant_added_or_promoted",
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
	if targets := queryTargetSections(in.Request.Q); len(targets) > 0 && len(baseline) > 0 && baseline[0].External == nil && baseline[0].Kind == "chunk" && baseline[0].ChunkID != "" && baseline[0].Ref != "" {
		topHit := baseline[0]
		topChunk, ok := in.Chunks[topHit.ChunkID]
		topText := topHit.Text
		if ok && len(topChunk.Heading) == 0 && topText == "" && in.View.Compact {
			if detail, next := budget.exhausted(); detail != "" {
				report.FollowUpAction = ScheduleActionContextReadback
				report.Trigger = "causal_query_requires_text"
				return finish(baseline, ScheduleStopBudgetExhausted, detail, next, true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)}, time.Since(stepStart))
			}
			if ir, hasIR := e.Repo.(IndexedReader); hasIR {
				if hydrated, err := ir.HydrateItems(ctx, []Item{topHit}); err == nil && len(hydrated) == 1 {
					topText = hydrated[0].Text
				}
			}
		}
		if ok && isPhenomenonChunk(topChunk, topText) {
			report.FollowUpAction = ScheduleActionContextReadback
			report.Trigger = "causal_query_on_phenomenon_hit"

			// 行窗口只限制补读，同一案例在窗口外已命中的依据也要保留。
			var missing [][]string
			var replacements map[string]bool
			existing := -1
			for _, cues := range targets {
				idx, matches := baselineSectionIndex(&in, topChunk, cues, budget.ContextLines, len(targets) == 1)
				if idx >= 0 {
					existing = idx
				} else {
					replacements = matches
					missing = append(missing, cues)
				}
			}
			if len(missing) == 0 {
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
			if detail, next := readbackSlotLimit(in.Plan, existing); detail != "" {
				return finish(baseline, ScheduleStopBudgetExhausted, detail, next, true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)}, time.Since(stepStart))
			}
			if detail, next := budget.exhausted(); detail != "" {
				return finish(baseline, ScheduleStopBudgetExhausted, detail, next, true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, BaselineHits: len(baseline)}, time.Since(stepStart))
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

			targetCues := slices.Concat(missing...)
			pending := replacements
			if pending == nil {
				pending = pendingNeighbors(in.View, topChunk, in.Chunks, baseline, budget.ContextLines, targetCues)
			}
			if len(pending) == 0 {
				return finish(baseline, ScheduleStopNoNewEvidence, "no_new_adjacent_chunk_in_window", "", true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "skipped", Trigger: report.Trigger, BaselineHits: len(baseline)}, time.Since(stepStart))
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
			// 精简视图可能没有正文。用这次同版回读逐类核对首轮，只给仍缺失的类别留补查名额。
			if len(baseline) > 1 {
				targetCues = targetCues[:0]
				for _, cues := range missing {
					if idx := baselineSubjectIndex(doc.Chunks, *ch, baseline, cues); idx >= 0 {
						existing = idx
					} else {
						targetCues = append(targetCues, cues...)
					}
				}
			}
			var adjChunk *Chunk
			if len(targetCues) > 0 {
				if detail, next := readbackSlotLimit(in.Plan, existing); detail != "" {
					return finish(baseline, ScheduleStopBudgetExhausted, detail, next, true,
						ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, BaselineHits: len(baseline), TargetRefs: []string{topHit.Ref}},
						time.Since(stepStart))
				}
				adjChunk = selectAdjacentWindowChunk(doc.Chunks, *ch, *win, pending, targetCues, replacements != nil)
			}
			// 行窗口可能只触及相邻块的标题；结果和后续翻页会交付整个块。
			// 窗口与新增整块分别受同一上限约束，不能仅用交叠的几行估计成本。
			if adjChunk != nil {
				extraChars = max(extraChars, utf8.RuneCountInString(adjChunk.Text))
			}
			if extraChars > budget.MaxChars {
				return finish(
					baseline,
					ScheduleStopBudgetExhausted,
					fmt.Sprintf("max_chars_exhausted: readback requires %d extra chars > budget %d", extraChars, budget.MaxChars),
					"Increase schedule_budget.max_chars or call files_read explicitly on the top hit ref.",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "stopped", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, BaselineHits: len(baseline), TargetRefs: []string{topHit.Ref}},
					time.Since(stepStart),
				)
			}

			if adjChunk == nil {
				return finish(
					baseline,
					ScheduleStopNoNewEvidence,
					"no_new_adjacent_chunk_in_window",
					"",
					true,
					ScheduleStep{Step: 1, Action: ScheduleActionContextReadback, Decision: "executed", Trigger: report.Trigger, Signature: sig, CallsUsed: report.CallsUsed, BaselineHits: len(baseline), TargetRefs: []string{topHit.Ref}},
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
			if existing >= 0 {
				merged = append(merged, baseline[existing])
				merged = append(merged, baseline[1:existing]...)
				merged = append(merged, baseline[existing+1:]...)
				if existing > 2 {
					report.PromotedCandidates = 1
				}
			} else {
				merged = append(merged, baseline[1:]...)
			}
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
					PromotedHits: report.PromotedCandidates,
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

func (e *Engine) findBaselineExactCodeMatches(ctx context.Context, view View, baseline []Item, code string, checkLimit int) (map[string]bool, error) {
	matched := map[string]bool{}
	// 核对用户输入的原写法，保留全角字符和连字符的字形与位置。
	recordMatch := func(it Item) bool {
		for _, token := range schedExtTokenRE.FindAllString(it.Title+"\n"+it.Text, -1) {
			if strings.EqualFold(token, code) {
				matched[itemKey(it)] = true
				return true
			}
		}
		return false
	}
	// 标题已确认原写法的块无需另取正文。
	var pending []Item
	for _, it := range baseline[:min(len(baseline), checkLimit)] {
		if !recordMatch(it) && view.Compact && it.External == nil && it.ChunkID != "" && it.Text == "" {
			pending = append(pending, it)
		}
	}
	if ir, ok := e.Repo.(IndexedReader); ok && len(pending) > 0 {
		hydrated, err := ir.HydrateItems(ctx, pending)
		if err != nil {
			return nil, err
		}
		for _, it := range hydrated {
			recordMatch(it)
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

func mergeCodeVariantItems(baseline, variantItems []Item, exactMatchedKeys map[string]bool, perFile, capacity, maxChars int) ([]Item, int, int, int, []string, bool) {
	baseIndex := map[string]int{}
	for i, it := range baseline {
		baseIndex[itemKey(it)] = i
	}
	variants := make(map[string]bool, len(variantItems))
	for _, it := range variantItems {
		variants[itemKey(it)] = true
	}

	// 按最终顺序分配文件名额和字符预算。跳过的块既不计费，也不写入目标引用。
	merged := make([]Item, 0, len(baseline)+len(variantItems))
	seen := map[string]bool{}
	counts := map[resultFile]int{}
	added, promoted, extraChars := 0, 0, 0
	budgetClipped := false
	var targetRefs []string
	push := func(it Item) {
		k := itemKey(it)
		file := fileForLimit(it)
		if len(merged) >= capacity || seen[k] || (perFile > 0 && counts[file] >= perFile) {
			return
		}
		if idx, inBase := baseIndex[k]; inBase {
			it = baseline[idx]
			if variants[k] {
				it.Routes = mergeRoutes(it.Routes, []string{"c3_code_variant"})
				if len(merged) < idx {
					promoted++
				}
			}
		} else {
			chars := utf8.RuneCountInString(it.Text)
			if extraChars+chars > maxChars {
				budgetClipped = true
				return
			}
			extraChars += chars
			added++
		}
		if variants[k] && it.Ref != "" {
			targetRefs = append(targetRefs, it.Ref)
		}
		seen[k] = true
		counts[file]++
		merged = append(merged, it)
	}

	// 原写法优先，再放已核实的变体，其余首轮候选保持相对顺序。
	for _, it := range baseline {
		if exactMatchedKeys[itemKey(it)] {
			push(it)
		}
	}
	for _, it := range variantItems {
		push(it)
	}
	for _, it := range baseline {
		push(it)
	}
	return merged, added, promoted, extraChars, targetRefs, budgetClipped
}

type sectionID struct{ key, suffix string }

type sectionLabel struct {
	name    string
	subject string // 与无编号标题比较时可单独对应的对象名
	ids     []sectionID
}

func (x sectionLabel) empty() bool { return x.name == "" && len(x.ids) == 0 }

func (x sectionLabel) differentName(y sectionLabel) bool {
	if x.name == y.name {
		return false
	}
	// 双方都有编号时，编号前后缀已经比较过，避免把段名修饰语和编号名称重复比较。
	if len(y.ids) == 0 && x.subject != "" {
		x.name = x.subject
	}
	if len(x.ids) == 0 && y.subject != "" {
		y.name = y.subject
	}
	return x.name != "" && y.name != "" && x.name != y.name
}

func (x sectionLabel) matches(y sectionLabel) bool {
	if len(x.ids) > 0 || len(y.ids) > 0 {
		return slices.Equal(x.ids, y.ids) && !x.differentName(y)
	}
	return x.name != "" && x.name == y.name
}

func sectionSeparator(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) }

func normalizedSectionNumber(mark string) string {
	return strings.TrimFunc(strings.TrimSuffix(mark, "号"), sectionSeparator) + "号"
}

func standaloneSectionToken(token string) bool {
	return len(token) == 1 || strings.IndexFunc(token, unicode.IsLetter) < 0
}

// “1号机现象”和“1号机原因”共用数字后的名称，段名不参与编号比较。
func sectionNumberSuffix(s string, hasPrefix, nextNeedsName bool) (string, int) {
	match := sectionIDSuffix.FindStringSubmatch(s)
	if match == nil {
		return "", 0
	}
	// “北区1 站点2”中把分开的名称留给下一编号，避免重复消费。
	if hasPrefix && nextNeedsName && match[0] != match[1] &&
		strings.TrimFunc(s[len(match[0]):], sectionSeparator) == "" && !containsAnyCue(match[1], sectionCues) {
		return "", 0
	}
	for _, cue := range sectionCues {
		if name, _, ok := strings.Cut(match[1], cue); ok {
			// “1 号泵故障现象”中的对象是“1 号泵”。原因和处理标题也可带相同修饰语。
			if strings.HasPrefix(name, "号") {
				name = strings.TrimSuffix(name, "故障")
				name = strings.TrimSuffix(name, "异常")
			}
			return name, len(match[0])
		}
	}
	return match[1], len(match[0])
}

// 按原顺序提取完整编号，同时保留未被编号及其前后缀占用的标题文字。
func sectionIdentifiers(title string) (sectionLabel, string) {
	var label sectionLabel
	var text strings.Builder
	copied := 0
	prev := 0
	spans := schedExtTokenRE.FindAllStringIndex(title, -1)
	for i, span := range spans {
		token := title[span[0]:span[1]]
		hasDigit := strings.IndexFunc(token, unicode.IsDigit) >= 0
		if !hasDigit && !sectionLetterID.MatchString(token) {
			continue
		}
		before := title[prev:span[0]]
		prev = span[1]
		start, end := span[0], span[1]
		id := sectionID{key: token}
		// 同时保留独立数字两侧的名称。“北区：1号泵”与“北区：1号阀”仅后缀不同。
		if standaloneSectionToken(token) {
			left := strings.TrimRightFunc(before, sectionSeparator)
			prefix := sectionIDPrefix.FindString(left)
			if containsAnyCue(prefix, sectionCues) {
				prefix = ""
			} else if prefix != "" {
				start -= len(before) - len(left) + len(prefix)
			}
			id.key = prefix + token
			if hasDigit {
				limit := len(title)
				nextNeedsName := false
				if i+1 < len(spans) {
					next := spans[i+1]
					limit = next[0]
					nextNeedsName = standaloneSectionToken(title[next[0]:next[1]])
				}
				suffix, used := sectionNumberSuffix(title[prev:limit], prefix != "", nextNeedsName)
				prev += used // 已用作后缀的名称不能再作为下一个数字的前缀。
				if prefix == "" && suffix == "" && span[0] == 0 {
					continue // 标题开头没有名称的数字仍按章节序号处理。
				}
				id.suffix = suffix
				if suffix != "" {
					// 扫描范围可能还包含段名，保留它以便解析“现象：…”等限定语。
					end += strings.Index(title[end:prev], suffix) + len(suffix)
				}
			} else if prefix == "" {
				continue
			}
			label.subject = prefix + id.suffix
		}
		label.ids = append(label.ids, id)
		text.WriteString(title[copied:start])
		text.WriteByte(' ')
		copied = end
	}
	if len(label.ids) == 0 {
		return label, title
	}
	if len(label.ids) > 1 {
		label.subject = "" // 多编号时不猜哪一组前后缀代表对象。
	}
	text.WriteString(title[copied:])
	return label, strings.TrimSpace(text.String())
}

// 取最早开始的段名，避免将“甲机故障现象”中的“故障”算作对象名。
// 段名在前时，允许它在分隔符之前还有修饰语，例如“原因分析：主泵”。
func siblingLabel(heading []string) sectionLabel {
	if len(heading) == 0 {
		return sectionLabel{}
	}
	title := strings.ToLower(NormalizeCodeText(strings.TrimSpace(heading[len(heading)-1])))
	// 数字后跟“号”时保留对象编号，例如“（十一）号泵”和“1 号泵”。
	// “（一）现象”和“1. 号段”仍可剥去章节序号。
	if mark := sectionNumberMark.FindString(title); mark != "" {
		title = normalizedSectionNumber(mark) + title[len(mark):]
	} else {
		title = strings.TrimPrefix(title, sectionOrdinal.FindString(title))
	}
	label, title := sectionIdentifiers(title)
	start, end := len(title), len(title)
	for _, cue := range sectionCues {
		if i := strings.Index(title, cue); i >= 0 && (i < start || i == start && i+len(cue) > end) {
			start, end = i, i+len(cue)
		}
	}
	// 段名前已有分组或错误码时，仍需保留分隔符或括号后的对象名。
	name := strings.TrimFunc(title[:start], sectionSeparator)
	after := title[end:]
	sep := strings.IndexAny(after, sectionLabelSeparators)
	if sep < 0 {
		sep = strings.IndexFunc(after, func(r rune) bool {
			return unicode.Is(unicode.Pd, r) || unicode.Is(unicode.Ps, r) || start == 0 && sectionSeparator(r)
		})
	}
	var subject string
	if sep >= 0 {
		target := strings.TrimFunc(after[sep:], sectionSeparator)
		if len(label.ids) > 0 && name != "" {
			subject = strings.Join(strings.Fields(target), " ")
		}
		name += " " + target
	}
	if strings.IndexFunc(name, unicode.IsLetter) >= 0 {
		label.name = strings.Join(strings.Fields(name), " ")
		label.subject = subject
	}
	return label
}

// 首轮命中包含多个编号时，无法断定哪个编号标识对象，保留原依据。
func conflictingSectionIDs(x, y sectionLabel) bool {
	if len(x.ids) > 0 || len(y.ids) > 0 {
		if len(x.ids) != 1 || len(y.ids) != 1 {
			return false
		}
		a, b := x.ids[0], y.ids[0]
		if a.key == b.key {
			return false // 只有后缀不同足以拒绝新增，不能据此替换已有依据。
		}
		// 数字在前时，只允许同一名称下的不同编号触发替换。裸数字本身不足以判断归属。
		i, j := strings.IndexFunc(a.key, unicode.IsLetter), strings.IndexFunc(b.key, unicode.IsLetter)
		if i < 0 || j < 0 {
			return i == j && a.suffix != "" && a.suffix == b.suffix
		}
		if i == 0 && j == 0 {
			// 设备编号和错误码可能同时成立。只用同一前缀下的编号差异判定首轮串案。
			p, q := strings.IndexFunc(a.key, unicode.IsDigit), strings.IndexFunc(b.key, unicode.IsDigit)
			if p < 0 || q < 0 {
				return p == q
			}
			return a.key[:p] == b.key[:q]
		}
		return i > 0 && j > 0 && a.key[i:] == b.key[j:]
	}
	if x.name == y.name {
		return false
	}
	// 天干作序号时，要求序号后的名称完全相同。
	const ordinals = "甲乙丙丁戊己庚辛壬癸"
	a, an := utf8.DecodeRuneInString(x.name)
	b, bn := utf8.DecodeRuneInString(y.name)
	return strings.ContainsRune(ordinals, a) && strings.ContainsRune(ordinals, b) &&
		len(x.name) > an && x.name[an:] == y.name[bn:]
}

// 父节可补齐“P-001 / 主泵现象”中缺失的编号，或“主泵 / E203 现象”中缺失的名称。
// 普通文档标题不作为所有小节的对象名。
func phenomenonLabels(top Chunk) (leaf, scoped sectionLabel) {
	h := top.Heading
	leaf = siblingLabel(h)
	scoped = leaf
	if len(h) > 1 && (len(leaf.ids) == 0 || leaf.name == "") {
		parent := siblingLabel(h[:len(h)-1])
		if len(leaf.ids) == 0 {
			scoped.ids = parent.ids
		}
		if leaf.name == "" && (len(h) > 2 || h[0] != top.Title || len(parent.ids) > 0) {
			scoped.name, scoped.subject = parent.name, parent.subject
		}
	}
	return leaf, scoped
}

func differentSectionLabels(x, y sectionLabel) bool {
	return len(x.ids) > 0 && len(y.ids) > 0 && !slices.Equal(x.ids, y.ids) ||
		x.differentName(y)
}

// 从候选的父节回溯到共同路径，不能跳过“现象 / 另一设备 / 原因”中的中间分组。
func conflictingSectionGroup(top, candidate []string, label sectionLabel, conflicts func(sectionLabel, sectionLabel) bool) bool {
	for n := len(candidate) - 1; n > 0; n-- {
		if n <= len(top) && slices.Equal(top[:n], candidate[:n]) {
			break
		}
		if conflicts(label, siblingLabel(candidate[:n])) {
			return true
		}
	}
	return false
}

// 同级只比较父路径。跨级时，较浅的标题本身可能是另一个案例，正文也归它所有。
func differentSectionParents(top, candidate, targetCues []string) bool {
	n := min(len(top), len(candidate)) - 1
	if n < 0 {
		return false
	}
	if len(candidate) < len(top) && !containsAnyCue(candidate[n], targetCues) {
		n++
	}
	return !slices.Equal(top[:n], candidate[:n])
}

// 现象较浅时，区分它自己的子节与另一个分组下的子节。
func otherSectionGroup(top, candidate, targetCues []string) string {
	n := len(top)
	if n == 0 || n >= len(candidate) {
		return ""
	}
	group := candidate[n-1]
	if strings.Contains(top[n-1], group) || containsAnyCue(group, targetCues) {
		return ""
	}
	return group
}

func baselineSectionIndex(in *scheduleInput, topChunk Chunk, targetCues []string, lines int, singleTarget bool) (int, map[string]bool) {
	fallback := -1
	leaf, scoped := phenomenonLabels(topChunk)
	// 父级信息可排除冲突，只有小节本身无限定时，才用父级身份判断能否替换首轮依据。
	label := leaf
	if leaf.empty() {
		label = scoped
	}
	for i, it := range in.BaselineItems {
		c, ok := in.Chunks[it.ChunkID]
		if !ok || it.External != nil || c.ID == topChunk.ID || c.KB != topChunk.KB || c.Path != topChunk.Path || c.Edition != topChunk.Edition {
			continue
		}
		if len(c.Heading) == 0 || !containsAnyCue(c.Heading[len(c.Heading)-1], targetCues) {
			continue
		}
		if fallback < 0 {
			fallback = i
		}
		candidate := siblingLabel(c.Heading)
		// 其他栏目中的同对象依据也属于首轮。明确冲突的案例分组仍按原规则处理。
		if scoped.matches(candidate) && !conflictingSectionGroup(topChunk.Heading, c.Heading, scoped, conflictingSectionIDs) {
			return i, nil
		}
		if differentSectionParents(topChunk.Heading, c.Heading, targetCues) {
			continue
		}
		if len(label.ids) > 1 || len(candidate.ids) > 1 ||
			!conflictingSectionIDs(label, candidate) && otherSectionGroup(topChunk.Heading, c.Heading, targetCues) == "" {
			return i, nil
		}
	}
	// 一次只能补一个块。兼问原因和处理时，保留首轮已有类别，只补缺失的另一类。
	// 即使首轮依据来自其他分组，也只允许明确匹配的段落替换它。
	if singleTarget && fallback >= 0 {
		n := len(topChunk.Heading)
		matches := pendingNeighbors(in.View, topChunk, in.Chunks, in.BaselineItems, lines, targetCues)
		for id := range matches {
			h := in.Chunks[id].Heading
			candidate := siblingLabel(h)
			// 无限定的“现象 / 原因”可由共同的案例父级或直接子节确定归属。
			shared := leaf.empty() && candidate.empty() && (len(h) == n && !label.empty() ||
				len(h) > n && n > 0 && slices.Equal(h[:n], topChunk.Heading))
			if len(h) == 0 || !containsAnyCue(h[len(h)-1], targetCues) || (!shared && !label.matches(candidate)) {
				delete(matches, id)
			}
		}
		if len(matches) > 0 {
			return -1, matches
		}
	}
	return fallback, nil
}

func readbackSlotLimit(plan QueryPlan, existing int) (detail, next string) {
	need := 2 // 现象和待补段落
	if existing >= 0 {
		need++ // 同时询问原因和措施时，保留首轮已命中的另一段。
	}
	if plan.PerFile > 0 && plan.PerFile < need {
		return fmt.Sprintf("per_file_%d_blocks_same_file_readback", plan.PerFile),
			fmt.Sprintf("Raise per_file to %d or call files_read on the top hit ref.", need)
	}
	if plan.Capacity < need {
		return "result_capacity_exhausted", "Call files_read on the top hit ref."
	}
	return "", ""
}

// 先取完整限定再比较。“6号泵、7号泵”中的“号泵”属于上一项，不能截出“泵、”作为限定。
func sectionQualifier(before string) (name string, marked bool) {
	match := bodyQualifier.FindStringSubmatch(before)
	if match == nil || sectionOrdinal.MatchString(match[1]) {
		return "", false
	}
	mark := match[1]
	name = strings.TrimFunc(mark, sectionSeparator)
	if strings.HasSuffix(mark, "、") && !strings.HasSuffix(name, "区") && utf8.RuneCountInString(name) != 1 {
		return "", false
	}
	return name, !strings.HasSuffix(mark, "区") || strings.ContainsAny(match[0][len(mark):], sectionLabelSeparators+"-")
}

// 只认本次固定版本回读中的独立标题或明确标注，不借用别的文件或普通叙述。
func declaredSectionQualifier(chunks []Chunk, name string) bool {
	for _, c := range chunks {
		if strings.Contains(c.Text, name) {
			for _, span := range bodyNumberMark.FindAllStringIndex(c.Text, -1) {
				if other, marked := sectionQualifier(c.Text[:span[0]]); marked && other == name {
					return true
				}
			}
		}
		if len(c.Heading) == 0 || !strings.Contains(c.Heading[len(c.Heading)-1], name) {
			continue
		}
		label := siblingLabel(c.Heading)
		if label.name == name {
			return true
		}
		for _, id := range label.ids {
			if strings.HasPrefix(id.suffix, "号") && strings.TrimRightFunc(id.key, unicode.IsDigit) == name {
				return true
			}
		}
	}
	return false
}

// “东北区”和“导致北区”都以“北区”结尾。没有独立分界时保留首轮，但不能据此新增归因。
func numberedBodyEvidence(body string, id sectionID, chunks []Chunk) (keepExisting, rejectNew bool) {
	number := strings.TrimLeftFunc(id.key, unicode.IsLetter)
	prefix := strings.TrimSuffix(id.key, number)
	otherDevice := false
	for _, span := range schedExtTokenRE.FindAllStringIndex(body, -1) {
		token := body[span[0]:span[1]]
		suffix := strings.TrimLeftFunc(body[span[1]:], sectionSeparator)
		if !strings.HasPrefix(suffix, id.suffix) {
			// 异区的同号设备可能是关联设备。只有缺少目标依据时，才据此阻止新增。
			label, ok := strings.CutPrefix(suffix, "号")
			first, _ := utf8.DecodeRuneInString(label)
			if prefix != "" && token == number && ok && unicode.IsLetter(first) {
				name, marked := sectionQualifier(body[:span[0]])
				if name != "" && name != prefix && (marked || !strings.HasSuffix(name, prefix)) {
					otherDevice = true
				}
			}
			continue
		}
		if token != number {
			rejectNew = true
			continue
		}
		name, marked := sectionQualifier(body[:span[0]])
		if prefix == "" || name == "" || name == prefix {
			keepExisting = true
			continue
		}
		rejectNew = true
		if !keepExisting && !marked && strings.HasSuffix(name, prefix) && !declaredSectionQualifier(chunks, name) {
			keepExisting = true
		}
	}
	return keepExisting, rejectNew || otherDevice && !keepExisting
}

func sectionBody(c Chunk) string {
	if chunkHeadingMarker(c) != "" {
		_, body, _ := strings.Cut(c.Text, "\n")
		return body
	}
	return c.Text
}

func mentionsSectionID(body string, id sectionID, chunks []Chunk) bool {
	if strings.HasPrefix(id.suffix, "号") {
		keep, _ := numberedBodyEvidence(body, id, chunks)
		return keep
	}
	mentioned, _ := sectionIdentifiers(body)
	return slices.Contains(mentioned.ids, id)
}

// 中文编号属于对象名。正文与标题按同一规则去掉编号括号，整段比较，避免把“二十一号”认成“十一号”。
func mentionsSectionName(body, name string) bool {
	mark := sectionNumberMark.FindString(name)
	if mark == "" {
		return strings.Contains(body, name)
	}
	for _, span := range bodyNumberMark.FindAllStringIndex(body, -1) {
		if normalizedSectionNumber(body[span[0]:span[1]]) == mark && strings.HasPrefix(body[span[1]:], name[len(mark):]) {
			return true
		}
	}
	return false
}

// 目标类别和对象都可以在标题或正文中。按首轮排名保留依据，不按文件中的先后顺序选择。
func baselineSubjectIndex(chunks []Chunk, top Chunk, baseline []Item, targetCues []string) int {
	_, subject := phenomenonLabels(top)
	if subject.empty() {
		return -1
	}
	hits := make(map[string]int)
	for i, it := range baseline[1:] {
		if it.External == nil && it.KB == top.KB && it.Path == top.Path && it.Edition == top.Edition {
			hits[it.ChunkID] = i + 1
		}
	}
	if len(hits) == 0 {
		return -1
	}
	best := -1
	for _, c := range chunks {
		idx, hit := hits[c.ID]
		if !hit || best >= 0 && idx >= best {
			continue
		}
		body := sectionBody(c)
		inHeading := len(c.Heading) > 0 && containsAnyCue(c.Heading[len(c.Heading)-1], targetCues)
		if !inHeading && !containsAnyCue(body, targetCues) {
			continue
		}
		if subject.matches(siblingLabel(c.Heading)) && !conflictingSectionGroup(top.Heading, c.Heading, subject, conflictingSectionIDs) {
			best = idx
			continue
		}
		body = strings.ToLower(NormalizeCodeText(body))
		if len(subject.ids) == 0 && mentionsSectionName(body, subject.name) {
			best = idx
		}
		if len(subject.ids) == 1 && mentionsSectionID(body, subject.ids[0], chunks) {
			best = idx
		}
	}
	return best
}

// 先用已加载的块位置排除已有候选。窗口内无新块时无需回读整份原文。
func pendingNeighbors(view View, top Chunk, allowed map[string]Chunk, baseline []Item, lines int, targetCues []string) map[string]bool {
	pending := map[string]bool{}
	_, scoped := phenomenonLabels(top)
	// 文档标题只约束新段落的显式限定，不能单凭标题排除首轮命中。
	subject := scoped
	if subject.empty() && len(top.Heading) == 2 {
		subject = siblingLabel(top.Heading[:1])
	}
	for _, d := range view.Documents {
		if d.KB != top.KB || d.Edition != top.Edition || d.Path != top.Path {
			continue
		}
		for _, c := range d.Chunks {
			if _, ok := allowed[c.ID]; !ok || c.LineEnd < top.LineStart-lines || c.LineStart > top.LineEnd+lines {
				continue
			}
			h := c.Heading
			if differentSectionParents(top.Heading, h, targetCues) {
				continue
			}
			if conflictingSectionGroup(top.Heading, h, scoped, differentSectionLabels) {
				continue
			}
			// 目标词在正文中时，标题仍然可以明确指向另一个对象。
			if !differentSectionLabels(subject, siblingLabel(h)) {
				pending[c.ID] = true
			}
		}
	}
	for _, it := range baseline {
		delete(pending, it.ChunkID)
	}
	return pending
}

// 文档跳过上级标题时，标题路径长度可能与实际层级不同。只认同版原文中与块标题相符的首行。
func chunkHeadingMarker(c Chunk) string {
	if len(c.Heading) == 0 {
		return ""
	}
	line, _, _ := strings.Cut(c.Text, "\n")
	marker, title, ok := strings.Cut(strings.TrimSpace(line), " ")
	if !ok || strings.Trim(marker, "#") != "" || strings.TrimSpace(title) != c.Heading[len(c.Heading)-1] {
		return ""
	}
	return marker
}

func selectAdjacentWindowChunk(docChunks []Chunk, citeChunk Chunk, win ReadWindow, pending map[string]bool, targetCues []string, replacing bool) *Chunk {
	type candidate struct {
		chunk Chunk
		score int
	}
	cands := []candidate{}
	marker := chunkHeadingMarker(citeChunk)
	_, subject := phenomenonLabels(citeChunk)
	for _, c := range docChunks {
		if !pending[c.ID] {
			continue
		}
		if c.LineEnd < win.LineStart || c.LineStart > win.LineEnd {
			continue
		}
		if len(citeChunk.Heading) != len(c.Heading) && marker != "" && marker == chunkHeadingMarker(c) {
			x, y := siblingLabel(citeChunk.Heading), siblingLabel(c.Heading)
			if differentSectionLabels(x, y) || replacing && !x.matches(y) {
				continue
			}
		}
		if group := otherSectionGroup(citeChunk.Heading, c.Heading, targetCues); group != "" && !strings.Contains(citeChunk.Text, group) {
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
		} else if containsAnyCue(trimmed, targetCues) {
			sc += 8
		} else {
			continue // 邻近本身不足以说明这一块包含所需的原因或措施。
		}
		if len(subject.ids) == 1 && strings.HasPrefix(subject.ids[0].suffix, "号") {
			// 标题已明确目标时，正文可以说明与其他设备的关联。
			body := strings.ToLower(NormalizeCodeText(c.Text))
			if _, reject := numberedBodyEvidence(body, subject.ids[0], nil); reject {
				continue
			}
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
