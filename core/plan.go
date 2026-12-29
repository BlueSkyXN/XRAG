package core

import "context"

// Baseline query defaults and candidate window bounds preserved by the baseline planner.
const (
	DefaultLimit              = 10
	MaxLimit                  = 100
	DefaultMaxChars           = 8000
	MaxMaxChars               = 200000
	DefaultCapacity           = 20000
	DefaultAskPerFile         = 3
	DefaultAskCandidateWindow = 200
	DefaultRerankHydrateLimit = 200
)

// SwitchState preserves the three-way distinction required by SPEC §3.2:
// omitted, explicitly enabled, or explicitly disabled.
type SwitchState string

const (
	SwitchOmitted SwitchState = "omitted"
	SwitchOn      SwitchState = "on"
	SwitchOff     SwitchState = "off"
)

// ResolveSwitch normalizes a tri-state *bool request switch.
func ResolveSwitch(v *bool) SwitchState {
	if v == nil {
		return SwitchOmitted
	}
	if *v {
		return SwitchOn
	}
	return SwitchOff
}

// ExecutionPath identifies which execution pipeline handles a planned query.
type ExecutionPath string

const (
	ExecutionDirectOp ExecutionPath = "direct_op"
	ExecutionIndexed  ExecutionPath = "indexed"
	ExecutionCompact  ExecutionPath = "compact"
	ExecutionSnapshot ExecutionPath = "snapshot"
)

// LexicalMode identifies which lexical recall method is planned for the query.
type LexicalMode string

const (
	LexicalNone    LexicalMode = ""
	LexicalStrict  LexicalMode = "strict"
	LexicalRelaxed LexicalMode = "relaxed"
	LexicalScoped  LexicalMode = "scoped"
)

// RouteDecision captures the baseline planning decision for an optional or required route.
type RouteDecision struct {
	Enabled bool        `json:"enabled"`
	Switch  SwitchState `json:"switch"`
	Reason  string      `json:"reason,omitempty"`
}

// PlanCapabilities summarizes the read-only capabilities available to the planner.
type PlanCapabilities struct {
	Mode          string
	HasIndexed    bool
	NativeIndex   bool
	HasCompact    bool
	HasCompactSem bool
	HasRelaxedLex bool
	HasScopedLex  bool
	HasMetadata   bool
	HasSemantic   bool
	HasGraph      bool
	HasFrontier   bool
	HasRerank     bool
	HasExternal   bool
}

// QueryPlan holds the pure, side-effect-free baseline query execution plan derived
// from the decoded request and engine capabilities.
type QueryPlan struct {
	Action          string
	Mode            string
	Request         Request
	ExecutionPath   ExecutionPath
	CanCompact      bool
	ScopedLexical   bool
	Lexical         LexicalMode
	LexicalWindow   int
	RerankWindow    int
	PerFile         int
	FusionMode      string
	Capacity        int
	Semantic        RouteDecision
	Graph           RouteDecision
	External        RouteDecision
	Rerank          RouteDecision
	Schedule        RouteDecision
	RequireComplete bool
	SaveScope       string
}

// Plan derives the baseline QueryPlan from the engine's wired capabilities without
// performing repository I/O or invoking external models.
func (e *Engine) Plan(action string, q Request) (QueryPlan, error) {
	return PlanQuery(action, q, e.capabilities(action, q), e.capacity())
}

func (e *Engine) capabilities(action string, q Request) PlanCapabilities {
	_, hasIndexed := e.Repo.(IndexedReader)
	_, hasCompact := e.Repo.(CompactReader)
	_, hasCompactSem := e.Semantic.(CompactSemantic)
	_, hasRelaxedLex := e.Repo.(RelaxedLexical)
	_, hasScopedLex := e.Repo.(ScopedLexicalReader)
	_, hasMetadata := e.Repo.(MetadataReader)
	_, hasFrontier := e.Graph.(FrontierGraph)

	nativeIndex := action == "search.keyword" || action == "files.tree"
	if selector, ok := e.Repo.(NativeIndexSelector); ok {
		nativeIndex = selector.CanSelectIndex(action, q)
	}

	return PlanCapabilities{
		Mode:          e.Mode,
		HasIndexed:    hasIndexed,
		NativeIndex:   nativeIndex,
		HasCompact:    hasCompact,
		HasCompactSem: hasCompactSem,
		HasRelaxedLex: hasRelaxedLex,
		HasScopedLex:  hasScopedLex,
		HasMetadata:   hasMetadata,
		HasSemantic:   e.Semantic != nil,
		HasGraph:      e.Graph != nil,
		HasFrontier:   hasFrontier,
		HasRerank:     e.Rerank != nil,
		HasExternal:   e.External != nil,
	}
}

// PlanQuery validates bounds and early refusals, resolves explicit switches,
// selects the execution path, and pins baseline candidate windows and per-file caps.
func PlanQuery(action string, q Request, caps PlanCapabilities, capacity int) (QueryPlan, error) {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	if q.Limit == 0 {
		q.Limit = DefaultLimit
	}
	if q.MaxChars == 0 {
		q.MaxChars = DefaultMaxChars
	}
	if q.Limit < 1 || q.Limit > MaxLimit || q.MaxChars < 1 || q.MaxChars > MaxMaxChars || q.MaxHops > 5 || q.MaxExpansions > 100000 || q.Offset < 0 || q.Length < 0 || q.PerFile < 0 {
		return QueryPlan{}, Err("INVALID_ARGUMENT", "limit or range outside allowed bounds", 400)
	}
	if err := ValidateScheduleBudget(q.ScheduleBudget); err != nil {
		return QueryPlan{}, err
	}
	if caps.Mode == "direct" && (action == "search.notes" || action == "data.aggregate") {
		return QueryPlan{}, Err("MODE_UNSUPPORTED", "whole documents require Server or local", 422)
	}
	for _, f := range q.Filters {
		switch f.Op {
		case "gt", "gte", "lt", "lte":
			if caps.Mode == "direct" {
				return QueryPlan{}, Err("MODE_UNSUPPORTED", "range filters require Server or local", 422)
			}
			if _, err := rangeFilter(nil, f); err != nil {
				return QueryPlan{}, err
			}
		}
	}
	if action == "data.aggregate" {
		if err := validateAggregate(q); err != nil {
			return QueryPlan{}, err
		}
	}
	if action == "search.notes" {
		if err := normalizeNoteQuery(&q); err != nil {
			return QueryPlan{}, err
		}
	}
	if q.CountBy != "" && (action != "search.keyword" || (q.CountBy != "files" && q.CountBy != "chunks")) {
		return QueryPlan{}, Err("INVALID_ARGUMENT", "use count_by=files or chunks with search.keyword", 400)
	}
	if q.CountBy == "files" && caps.Mode == "direct" {
		return QueryPlan{}, Err("CAPABILITY_UNAVAILABLE", "direct mode cannot count files; use Server or local", 422)
	}
	if q.GrepUnit != "" && (action != "files.grep" || (q.GrepUnit != "matches" && q.GrepUnit != "lines" && q.GrepUnit != "files")) {
		return QueryPlan{}, Err("INVALID_ARGUMENT", "use grep_unit=matches, lines or files with files.grep", 400)
	}
	if action == "files.read" && (q.Length > 100000 || q.ContextLines < 0 || q.ContextLines > 500) {
		return QueryPlan{}, Err("INVALID_ARGUMENT", "length must be at most 100000 and context_lines between 0 and 500", 400)
	}
	if q.Refs != nil && (action != "files.read" || len(q.Refs) == 0 || len(q.Refs) > MaxBatchRefs || q.Ref != "" || q.Path != "" || q.Within != "") {
		return QueryPlan{}, Err("INVALID_ARGUMENT", "provide 1 to 32 source refs without ref, path or within", 400)
	}
	if q.IncludeEvidence && action != "graph.path" && action != "graph.neighbors" {
		return QueryPlan{}, Err("INVALID_ARGUMENT", "include_evidence requires graph.path or graph.neighbors", 400)
	}

	semSwitch := ResolveSwitch(q.Semantic)
	graphSwitch := ResolveSwitch(q.Graph)
	rerankSwitch := ResolveSwitch(q.Rerank)
	externalSwitch := ResolveSwitch(q.External)
	scheduleSwitch := ResolveSwitch(q.Schedule)

	// 指定服务只收窄已有外部路线，不能隐式打开外发开关。
	if q.ExternalProviders != nil {
		if action != "search.external" && (action != "+ask" || externalSwitch != SwitchOn) {
			return QueryPlan{}, Err("INVALID_ARGUMENT", "external_providers requires search.external or +ask with external=true", 400)
		}
		if len(q.ExternalProviders) == 0 || len(q.ExternalProviders) > 32 || len(Unique(q.ExternalProviders)) != len(q.ExternalProviders) {
			return QueryPlan{}, Err("INVALID_ARGUMENT", "select 1 to 32 distinct external provider IDs", 400)
		}
		for _, id := range q.ExternalProviders {
			if !ValidKB(id) {
				return QueryPlan{}, Err("INVALID_ARGUMENT", "invalid external provider ID", 400)
			}
		}
	}

	if graphSwitch == SwitchOn && (caps.Mode == "local" || (caps.Mode == "direct" && !caps.HasGraph)) {
		return QueryPlan{}, Err("CAPABILITY_UNAVAILABLE", "selected mode has no graph reader", 422)
	}
	// These actions never have a complete total; refuse before any model or external call.
	if q.RequireComplete && (action == "search.semantic" || action == "+ask" || action == "search.external") {
		return QueryPlan{}, Err("INCOMPLETE_RESULT", "this action cannot promise a complete corpus result", 422)
	}

	canCompact := caps.HasCompact && caps.HasIndexed && action != "files.grep"
	if canCompact && caps.HasSemantic && (action == "search.semantic" || action == "+ask") {
		canCompact = caps.HasCompactSem
	}

	path := ExecutionSnapshot
	switch {
	case action == "results.page" || action == "handles.describe" || action == "files.read" || (action == "kb.discover" && caps.HasMetadata):
		path = ExecutionDirectOp
	case caps.HasIndexed && q.Within == "" && caps.NativeIndex:
		path = ExecutionIndexed
	case canCompact:
		path = ExecutionCompact
	}

	plan := QueryPlan{
		Action:          action,
		Mode:            caps.Mode,
		Request:         q,
		ExecutionPath:   path,
		CanCompact:      canCompact,
		Capacity:        capacity,
		RequireComplete: q.RequireComplete,
		SaveScope:       q.SaveScope,
		Semantic:        RouteDecision{Switch: semSwitch, Reason: "not_applicable"},
		Graph:           RouteDecision{Switch: graphSwitch, Reason: "not_applicable"},
		External:        RouteDecision{Switch: externalSwitch, Reason: "not_applicable"},
		Rerank:          RouteDecision{Switch: rerankSwitch, Reason: "not_applicable"},
		Schedule:        RouteDecision{Switch: scheduleSwitch, Reason: "not_applicable"},
	}

	switch action {
	case "search.keyword":
		plan.Lexical = LexicalStrict
		plan.ScopedLexical = q.Within != "" || len(q.Filters) > 0
		plan.PerFile = q.PerFile
	case "search.semantic":
		if caps.HasSemantic {
			plan.Semantic = RouteDecision{Enabled: true, Switch: semSwitch, Reason: "action_required"}
		} else {
			plan.Semantic = RouteDecision{Enabled: false, Switch: semSwitch, Reason: "not_configured"}
		}
	case "+ask":
		if caps.HasScopedLex {
			plan.Lexical = LexicalScoped
			plan.ScopedLexical = true
		} else if caps.HasRelaxedLex {
			plan.Lexical = LexicalRelaxed
			plan.ScopedLexical = q.Within != "" || len(q.Filters) > 0
		} else {
			plan.Lexical = LexicalStrict
			plan.ScopedLexical = q.Within != "" || len(q.Filters) > 0
		}

		if semSwitch == SwitchOff {
			plan.Semantic = RouteDecision{Enabled: false, Switch: SwitchOff, Reason: "explicit_off"}
		} else if caps.HasSemantic {
			reason := "default_enabled"
			if semSwitch == SwitchOn {
				reason = "explicit_on"
			}
			plan.Semantic = RouteDecision{Enabled: true, Switch: semSwitch, Reason: reason}
		} else {
			plan.Semantic = RouteDecision{Enabled: false, Switch: semSwitch, Reason: "not_configured"}
		}

		if graphSwitch == SwitchOn {
			plan.Graph = RouteDecision{Enabled: true, Switch: SwitchOn, Reason: "explicit_on"}
		} else if graphSwitch == SwitchOff {
			plan.Graph = RouteDecision{Enabled: false, Switch: SwitchOff, Reason: "explicit_off"}
		} else {
			plan.Graph = RouteDecision{Enabled: false, Switch: SwitchOmitted, Reason: "not_requested"}
		}

		if externalSwitch == SwitchOn {
			plan.External = RouteDecision{Enabled: true, Switch: SwitchOn, Reason: "explicit_on"}
		} else if externalSwitch == SwitchOff {
			plan.External = RouteDecision{Enabled: false, Switch: SwitchOff, Reason: "explicit_off"}
		} else {
			plan.External = RouteDecision{Enabled: false, Switch: SwitchOmitted, Reason: "not_requested"}
		}

		if rerankSwitch == SwitchOn {
			plan.Rerank = RouteDecision{Enabled: true, Switch: SwitchOn, Reason: "explicit_on"}
		} else if rerankSwitch == SwitchOff {
			plan.Rerank = RouteDecision{Enabled: false, Switch: SwitchOff, Reason: "explicit_off"}
		} else {
			plan.Rerank = RouteDecision{Enabled: false, Switch: SwitchOmitted, Reason: "not_requested"}
		}

		// Bounded scheduling (C3) is explicitly opt-in (default OFF per PRD D5).
		if scheduleSwitch == SwitchOn {
			plan.Schedule = RouteDecision{Enabled: true, Switch: SwitchOn, Reason: "explicit_on"}
		} else if scheduleSwitch == SwitchOff {
			plan.Schedule = RouteDecision{Enabled: false, Switch: SwitchOff, Reason: "explicit_off"}
		} else {
			plan.Schedule = RouteDecision{Enabled: false, Switch: SwitchOmitted, Reason: "default_off"}
		}

		if canCompact {
			plan.LexicalWindow = DefaultAskCandidateWindow
			if plan.Rerank.Enabled {
				plan.RerankWindow = DefaultRerankHydrateLimit
			}
		} else if path == ExecutionIndexed && caps.Mode == "direct" {
			plan.LexicalWindow = min(capacity, DefaultAskCandidateWindow)
		}

		plan.PerFile = q.PerFile
		if plan.PerFile == 0 {
			plan.PerFile = DefaultAskPerFile
		}

		plan.FusionMode = "rrf"
		if caps.Mode == "direct" {
			plan.FusionMode = "rrf_ranked"
		}
	case "graph.entity", "graph.neighbors", "graph.path", "graph.chunks", "+context":
		if caps.Mode == "local" {
			plan.Graph = RouteDecision{Enabled: false, Switch: graphSwitch, Reason: "mode_unsupported"}
		} else if caps.Mode == "direct" && !caps.HasGraph {
			plan.Graph = RouteDecision{Enabled: false, Switch: graphSwitch, Reason: "not_configured"}
		} else {
			plan.Graph = RouteDecision{Enabled: true, Switch: graphSwitch, Reason: "action_required"}
		}
	case "search.external":
		if !caps.HasExternal {
			plan.External = RouteDecision{Enabled: false, Switch: externalSwitch, Reason: "not_configured"}
		} else if q.Within != "" {
			plan.External = RouteDecision{Enabled: false, Switch: externalSwitch, Reason: "within_conflict"}
		} else {
			plan.External = RouteDecision{Enabled: true, Switch: externalSwitch, Reason: "action_required"}
		}
	}

	return plan, nil
}

// 只有全局确定不能执行的路线才提前拒绝。部分库缺重排配置时，
// 仍要等到取得候选，按实际命中的库做检查。
func (e *Engine) checkAskRoutes(ctx context.Context, p QueryPlan, obs *ExecutionObserver) error {
	var route, reason string
	var err error
	switch {
	case p.External.Enabled && e.External == nil:
		route, reason = "external", "not_configured"
		err = Err("CAPABILITY_UNAVAILABLE", "no external search provider configured", 422)
	case p.External.Enabled && p.Request.Within != "":
		route, reason = "external", "within_conflict"
		err = Err("FILTER_UNSUPPORTED", "within is a local scope; external federation cannot widen it", 422)
	case p.Rerank.Enabled && e.Rerank == nil:
		route, reason = "rerank", "not_configured"
		err = Err("CAPABILITY_UNAVAILABLE", "reranker is not configured", 422)
	case p.External.Enabled:
		if checker, ok := e.External.(interface {
			CheckExternalRequest(context.Context, Request) error
		}); ok {
			err = checker.CheckExternalRequest(ctx, p.Request)
			route, reason = "external", "preflight_failed"
		} else if checker, ok := e.External.(interface {
			CheckExternal(context.Context, []string) error
		}); ok {
			err = checker.CheckExternal(ctx, p.Request.Kbs)
			route, reason = "external", "preflight_failed"
		}
	}
	if err == nil {
		return nil
	}
	for _, kb := range Unique(p.Request.Kbs) {
		obs.RecordRoute(kb, RouteExecution{Route: "keyword", Status: ExecStatusSkipped, Reason: "preflight_aborted"})
		if p.Semantic.Enabled {
			obs.RecordRoute(kb, RouteExecution{Route: "semantic", Status: ExecStatusSkipped, Reason: "preflight_aborted"})
		}
		obs.RecordRoute(kb, RouteExecution{Route: route, Status: ExecStatusFailed, Reason: reason, Code: AsError(err).Code})
	}
	return err
}

// CanDirectNativeSelect reports whether a Direct Qdrant binding can execute the
// request natively via backend pushdown without falling back to the shared metadata view.
func CanDirectNativeSelect(hasQdrant bool, action string, q Request) bool {
	if !hasQdrant || q.Within != "" {
		return false
	}
	if action != "search.keyword" && action != "search.semantic" && action != "+ask" {
		return false
	}
	if action == "+ask" && (ResolveSwitch(q.Graph) == SwitchOn || ResolveSwitch(q.External) == SwitchOn || ResolveSwitch(q.Rerank) == SwitchOn || ResolveSwitch(q.Schedule) == SwitchOn) {
		return false
	}
	for _, f := range q.Filters {
		if f.Op != "eq" && f.Op != "in" {
			return false
		}
		switch vals := f.Value.(type) {
		case string, bool:
		case []any:
			for _, value := range vals {
				if _, ok := value.(string); !ok {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

// PlanDirectAsk computes the baseline plan for Direct native +ask execution.
func PlanDirectAsk(q Request, hasEmbed bool, capacity int) QueryPlan {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	semSwitch := ResolveSwitch(q.Semantic)
	sem := RouteDecision{Switch: semSwitch, Reason: "not_configured"}
	if semSwitch == SwitchOff {
		sem = RouteDecision{Enabled: false, Switch: SwitchOff, Reason: "explicit_off"}
	} else if hasEmbed {
		reason := "default_enabled"
		if semSwitch == SwitchOn {
			reason = "explicit_on"
		}
		sem = RouteDecision{Enabled: true, Switch: semSwitch, Reason: reason}
	}
	perFile := q.PerFile
	if perFile == 0 {
		perFile = DefaultAskPerFile
	}
	return QueryPlan{
		Action:        "+ask",
		Mode:          "direct",
		Request:       q,
		ExecutionPath: ExecutionIndexed,
		Lexical:       LexicalScoped,
		LexicalWindow: min(capacity, DefaultAskCandidateWindow),
		PerFile:       perFile,
		FusionMode:    "rrf_ranked",
		Capacity:      capacity,
		Semantic:      sem,
		Graph:         RouteDecision{Enabled: false, Switch: ResolveSwitch(q.Graph), Reason: "not_requested"},
		External:      RouteDecision{Enabled: false, Switch: ResolveSwitch(q.External), Reason: "not_requested"},
		Rerank:        RouteDecision{Enabled: false, Switch: ResolveSwitch(q.Rerank), Reason: "not_requested"},
		Schedule:      RouteDecision{Enabled: false, Switch: ResolveSwitch(q.Schedule), Reason: "default_off"},
	}
}

// 不同服务可以使用相同的库名和路径。外部引用只取连接身份，同一文件的分块仍共用名额。
type resultFile struct{ kb, path, provider, revision string }

func fileForLimit(it Item) resultFile {
	key := resultFile{kb: it.KB, path: it.Path}
	if it.External != nil {
		key.provider, key.revision = it.External.Provider, it.External.Revision
	}
	return key
}

// ApplyPerFile enforces a per-file candidate limit while preserving original rank order.
// When perFile <= 0, items are returned unchanged with 0 removed.
func ApplyPerFile(items []Item, perFile int) ([]Item, int) {
	if perFile <= 0 {
		return items, 0
	}
	counts := make(map[resultFile]int, len(items))
	kept := make([]Item, 0, len(items))
	for _, it := range items {
		key := fileForLimit(it)
		if counts[key] < perFile {
			kept = append(kept, it)
			counts[key]++
		}
	}
	return kept, len(items) - len(kept)
}
