package core

import (
	"context"
	"encoding/base64"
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

type Engine struct {
	Repo           Repository
	Semantic       Semantic
	Graph          GraphReader
	Rerank         Reranker
	Mode           string
	MaxItems       int
	External       ExternalSearch
	KBCapabilities map[string]map[string]bool
}

// RelaxedLexical 是 +ask 可选的词法召回接口，未实现的仓库沿用 Lexical。
type RelaxedLexical interface {
	RelaxedLexical(context.Context, View, string) ([]Ranked, error)
}

type scopeData struct {
	Refs  []Ref    `json:"refs,omitempty"`
	Files bool     `json:"files,omitempty"`
	View  View     `json:"view"`
	IDs   []string `json:"ids"`
	Basis string   `json:"basis"`
}
type resultData struct {
	ViewEpoch    int64    `json:"view_epoch"`
	Lazy         bool     `json:"lazy,omitempty"`
	Response     Response `json:"response"`
	Items        []Item   `json:"items"`
	Dependencies []Ref    `json:"dependencies,omitempty"`
	Request      Request  `json:"request"`
}

func (e *Engine) capacity() int {
	if e.MaxItems > 0 {
		return e.MaxItems
	}
	return DefaultCapacity
}
func Subset(a, b []string) bool {
	set := map[string]bool{}
	for _, v := range b {
		set[v] = true
	}
	for _, v := range a {
		if !set[v] {
			return false
		}
	}
	return true
}
func (e *Engine) load(ctx context.Context, id, kind, owner string, kbs []string) (Cache, error) {
	c, err := e.Repo.GetCache(ctx, id)
	if err != nil {
		return c, err
	}
	if c.Kind != kind || c.Owner != owner {
		return c, Err("PERMISSION_DENIED", "this result belongs to another request identity", 403)
	}
	if time.Now().Unix() >= c.Expires {
		return c, Err(strings.ToUpper(kind)+"_EXPIRED", "saved object expired; make an explicit new query", 410)
	}
	if !Subset(c.Kbs, kbs) {
		return c, Err("PERMISSION_DENIED", "saved scope exceeds current access", 403)
	}
	epoch, err := e.Repo.Epoch(ctx)
	if err != nil {
		return c, err
	}
	if epoch != c.Epoch {
		return c, Err("VIEW_INVALIDATED", "a source was withdrawn after this result was created", 409)
	}
	return c, nil
}
func (e *Engine) Run(ctx context.Context, action string, q Request, owner string) (resp Response, retErr error) {
	if l, ok := e.Repo.(OperationLeaser); ok {
		leaseCtx, release, err := l.BeginOperation(ctx)
		if err != nil {
			return Response{}, err
		}
		defer release()
		ctx = leaseCtx
	}
	start := time.Now()
	resp = Response{SchemaVersion: "0.7-demo", QueryID: ID("q_"), Action: action, Mode: e.Mode, Kbs: q.Kbs, Items: []Item{}, Notes: []string{}, CacheComplete: true, Strategy: map[string]any{"name": action, "graph": false, "rerank": false, "external": false}}
	obs := NewExecutionObserver(q.Kbs)
	e.seedCapabilities(obs, q.Kbs)
	ctx = WithExecutionObserver(ctx, obs)
	isDirectOp := action == "results.page" || action == "handles.describe" || action == "files.read" || action == "kb.discover"
	defer func() {
		if retErr != nil && !isDirectOp {
			e.recordErrorFallback(obs, action, q, retErr)
			attachExecution(&resp, obs, action, e.Mode, q, retErr)
		}
	}()
	plan, planErr := e.Plan(action, q)
	if planErr != nil {
		if AsError(planErr).Code == "CAPABILITY_UNAVAILABLE" && Bool(q.Graph) {
			reason := "not_configured"
			if e.Mode == "local" {
				reason = "mode_unsupported"
			}
			for _, kb := range Unique(q.Kbs) {
				obs.RecordRoute(kb, RouteExecution{Route: "graph", Status: ExecStatusFailed, Reason: reason, Code: "CAPABILITY_UNAVAILABLE"})
			}
		} else if AsError(planErr).Code == "INCOMPLETE_RESULT" {
			route := primaryRouteForAction(action)
			for _, kb := range Unique(q.Kbs) {
				obs.RecordRoute(kb, RouteExecution{Route: route, Status: ExecStatusFailed, Reason: "require_complete", Code: "INCOMPLETE_RESULT"})
			}
		}
		return resp, planErr
	}
	q = plan.Request
	if action == "+ask" {
		if err := e.checkAskRoutes(ctx, plan, obs); err != nil {
			return resp, err
		}
	}
	if action == "results.page" {
		return e.Page(ctx, q, owner)
	}
	if action == "handles.describe" {
		c, er := e.load(ctx, q.ID, "handle", owner, q.Kbs)
		if er != nil {
			return resp, er
		}
		var h scopeData
		if er = json.Unmarshal(c.Data, &h); er != nil {
			return resp, er
		}
		resp.Data = map[string]any{"handle": q.ID, "members": scopeMembers(h), "set_semantics": h.Basis, "expires_at": c.Expires}
		resp.Total = Count(scopeMembers(h), scopeUnit(h), h.Basis)
		resp.Coverage = Coverage{ScopeBasis: h.Basis, Consistency: consistency(e.Mode)}
		return resp, nil
	}
	if action == "files.read" {
		if q.Refs != nil {
			return e.readBatch(ctx, q, resp)
		}
		return e.read(ctx, q, owner, resp)
	}
	if action == "kb.discover" && plan.ExecutionPath == ExecutionDirectOp {
		m := e.Repo.(MetadataReader)
		data, err := m.Discover(ctx, q.Kbs)
		if err != nil {
			return resp, err
		}
		data["version"] = Version
		data["document_queries"] = e.Mode == "server" || e.Mode == "local"
		data["semantic"] = e.Semantic != nil
		data["graph"] = e.Mode == "server" || e.Graph != nil
		data["external"] = e.External != nil
		data["investigation_in_core"] = false
		resp.Data = data
		resp.Total = Unknown("files", "registered metadata")
		resp.Coverage = Coverage{Consistency: consistency(e.Mode), ScopeBasis: "corpus"}
		return resp, nil
	}
	if plan.ExecutionPath == ExecutionIndexed {
		return e.indexed(ctx, plan, owner, resp, e.Repo.(IndexedReader))
	}
	var view View
	var externalScope *IndexSelection
	var err error
	qr, _ := e.Repo.(CompactReader)
	fqr, hasFilteredCompact := e.Repo.(FilteredCompactReader)
	canCompact := plan.CanCompact
	filtersPreValidated := false
	catalogOnly := false
	if q.Within == "" {
		if reader, ok := e.Repo.(interface {
			AggregateView(context.Context, []string, []Filter) (View, error)
		}); ok && canCompact && action == "data.aggregate" {
			view, err = reader.AggregateView(ctx, q.Kbs, q.Filters)
			filtersPreValidated, catalogOnly = true, true
		} else if canCompact {
			if hasFilteredCompact && len(q.Filters) > 0 {
				view, err = fqr.QueryViewFiltered(ctx, q.Kbs, nil, q.Filters, action == "+context")
				filtersPreValidated = true
			} else if reader, ok := qr.(interface {
				ExternalScope(context.Context, []string) (IndexSelection, error)
			}); ok && e.Mode == "server" && action == "search.external" && len(q.Filters) == 0 {
				// 纯外部查询只需要本地版本依赖和块数。带筛选条件时仍由原路径校验字段和范围。
				scope, scopeErr := reader.ExternalScope(ctx, q.Kbs)
				if scopeErr != nil {
					return resp, scopeErr
				}
				externalScope = &scope
				view = View{Origin: scope.Origin, Epoch: scope.Epoch, Compact: true}
			} else {
				view, err = qr.QueryView(ctx, q.Kbs, nil, action == "+context")
			}
		} else if reader, ok := e.Repo.(interface {
			SnapshotFiltered(context.Context, []string, []Filter) (View, error)
		}); ok && e.Mode == "local" && len(q.Filters) > 0 && action != "scope.expand" && action != "kb.discover" {
			view, err = reader.SnapshotFiltered(ctx, q.Kbs, q.Filters)
		} else {
			view, err = e.Repo.Snapshot(ctx, q.Kbs)
		}
		if err != nil {
			return resp, err
		}
	}
	resp.Coverage = Coverage{Consistency: consistency(e.Mode), ScopeBasis: "corpus"}
	allowed := map[string]bool{}
	basis := "corpus"
	withinWholeFiles := false
	var withinRefs []Ref
	if q.Within != "" {
		c, er := e.load(ctx, q.Within, "handle", owner, q.Kbs)
		if er != nil {
			return resp, er
		}
		var h scopeData
		if er = json.Unmarshal(c.Data, &h); er != nil {
			return resp, er
		}
		withinWholeFiles = scopeIsWholeFiles(h)
		if e.Mode == "local" && !withinWholeFiles {
			h.View = chunkScopeView(h.View, h.IDs)
		}
		if len(h.Refs) > 0 {
			withinRefs = h.Refs
			ir, ok := e.Repo.(IndexedReader)
			if !ok {
				return resp, Err("CAPABILITY_UNAVAILABLE", "saved scope requires indexed reader", 422)
			}
			if canCompact {
				if hasFilteredCompact && len(q.Filters) > 0 {
					h.View, er = fqr.QueryViewFiltered(ctx, q.Kbs, h.Refs, q.Filters, action == "+context")
					filtersPreValidated = true
				} else {
					h.View, er = qr.QueryView(ctx, q.Kbs, h.Refs, action == "+context")
				}
			} else {
				h.View, er = ir.ViewFromReferences(ctx, h.Refs)
			}
			if er != nil {
				return resp, er
			}
			if withinWholeFiles {
				for _, d := range h.View.Documents {
					for _, ch := range d.Chunks {
						h.IDs = append(h.IDs, ch.ID)
					}
				}
			}
		}
		if validator, ok := e.Repo.(interface {
			ValidateView(context.Context, View) error
		}); ok {
			if er := validator.ValidateView(ctx, h.View); er != nil {
				return resp, er
			}
		}
		view = h.View
		basis = h.Basis
		for _, id := range h.IDs {
			allowed[id] = true
		}
	}
	chunks := map[string]Chunk{}
	files := map[string]*fileGroup{}
	allKB := map[string]bool{}
	fileScope := (q.Within == "" || withinWholeFiles) && e.Mode != "direct"
	countDocuments := action == "data.aggregate" && fileScope
	for _, d := range view.Documents {
		allKB[d.KB] = true
		if countDocuments || len(d.Chunks) == 0 {
			if !fileScope {
				continue
			}
			matches, er := MatchesFilters(Chunk{KB: d.KB, Path: d.Path, Title: d.Title, Fields: d.Fields}, q.Filters)
			if er != nil {
				return resp, er
			}
			if !matches {
				continue
			}
			if countDocuments {
				files[docIdentityKey(d)] = &fileGroup{doc: d}
				continue
			}
		}
		fkey := docIdentityKey(d)
		fg, ok := files[fkey]
		if !ok {
			fg = &fileGroup{doc: d}
			files[fkey] = fg
		}
		fg.totalChunks += len(d.Chunks)
		for _, c := range d.Chunks {
			if q.Within != "" && !allowed[c.ID] {
				continue
			}
			matches, er := MatchesFilters(c, q.Filters)
			if er != nil {
				return resp, er
			}
			if matches {
				chunks[c.ID] = c
				fg.chunkIDs = append(fg.chunkIDs, c.ID)
			}
		}
	}
	// Reject unknown registered fields rather than returning a misleading empty result.
	// FilteredCompactReader already validates unknown fields against the full KB/refs scope.
	if !filtersPreValidated {
		for _, f := range q.Filters {
			if strings.HasPrefix(f.Field, "fields.") {
				found := false
				for _, d := range view.Documents {
					if _, ok := d.Fields[strings.TrimPrefix(f.Field, "fields.")]; ok {
						found = true
					}
				}
				if !found {
					return resp, Err("FILTER_UNSUPPORTED", "unknown field: "+f.Field, 422)
				}
			}
		}
	}
	if !view.Compact && len(chunks) > plan.Capacity {
		return resp, Err("VIEW_TOO_LARGE", "view exceeds configured item limit; narrow the knowledge bases", 422)
	}
	resp.Coverage.ScopeBasis = basis
	selected := []string{}
	uncappedTotal := -1
	items := []Item{}
	unit := "chunks"
	complete := true
	treeWholeFiles := false
	matchedFileKeys := map[string]bool{}
	trace := []Step{{Stage: "published_view", Count: len(chunks), Note: "file editions selected before retrieval"}}
	if countDocuments {
		if catalogOnly {
			resp.Strategy["execution"] = "file_catalog_aggregate"
		}
		trace = []Step{{Stage: "file_catalog", Count: len(files), Status: ExecStatusExecuted}}
	} else if view.Compact {
		resp.Strategy["execution"] = "metadata_projection_then_page_hydration"
		// 两个阶段均报告已发布范围的块数，不因省略本地块的加载而变成零。
		if externalScope != nil {
			trace[0].Count = externalScope.Total
		}
		trace = append(trace, Step{Stage: "query_projection", Count: trace[0].Count, Note: "chunk metadata and graph supports; corpus text and vectors are not in the View"})
	}
	appendRanks := func(rs []Ranked, label string) []Item {
		out := []Item{}
		for _, r := range rs {
			if c, ok := chunks[r.ID]; ok {
				it := ChunkItem(c, view.Origin)
				it.Score = r.Score
				it.Ranking = label
				out = append(out, it)
			}
		}
		return out
	}
	switch action {
	case "kb.discover":
		fields := map[string]bool{}
		n := 0
		for _, d := range view.Documents {
			for k := range d.Fields {
				fields[k] = true
			}
			n += len(d.Chunks)
		}
		fs := []string{}
		for k := range fields {
			fs = append(fs, k)
		}
		sort.Strings(fs)
		resp.Data = map[string]any{"version": Version, "origin_id": view.Origin, "documents": len(view.Documents), "chunks": n, "fields": fs, "semantic": e.Semantic != nil, "graph": e.Mode == "server" || e.Graph != nil, "graph_backend": "explicit supports, or configured Neo4j", "keyword": map[string]any{"server": "SQLite FTS5 BM25, character/bigram fallback", "local": "scan heuristic", "direct": "Qdrant payload text filtering"}[e.Mode], "knowledge_write": e.Mode == "server", "investigation_in_core": false, "wiki_generation": "requires configured chat endpoint", "mode_limits": "MD/TXT; +ask retrieves, does not answer"}
		resp.Data.(map[string]any)["document_queries"] = e.Mode == "server" || e.Mode == "local"
		resp.Total = Count(len(view.Documents), "files", basis)
		return resp, nil
	case "data.aggregate":
		unit = "groups"
		if basis == "candidate" && q.RequireComplete {
			return resp, Err("INCOMPLETE_RESULT", "a candidate handle cannot provide complete document counts; filter the corpus or use a complete file scope", 422)
		}
		var byKB map[string]int
		items, resp.Data, byKB, err = aggregateFiles(q, view.Origin, files, chunks, fileScope)
		if err != nil {
			return resp, err
		}
		recordPerKBCounts(obs, q.Kbs, "aggregate_files", byKB)
		trace = append(trace, Step{Stage: "group_documents", Count: len(items), Status: ExecStatusExecuted})
	case "search.notes", "files.tree":
		unit = "files"
		keys := orderedFiles(files)
		if action == "search.notes" && view.Compact {
			if err := e.prepareNotes(ctx, view.Origin, files, keys); err != nil {
				return resp, err
			}
		}
		var target backlinkTarget
		if action == "search.notes" && q.LinkedTo != "" && len(keys) > 0 {
			target, err = e.backlinkTarget(ctx, q)
			if err != nil {
				return resp, err
			}
		}
		allComplete := fileScope
		for _, k := range keys {
			fg := files[k]
			var item Item
			if action == "search.notes" {
				hit, match := matchNote(q, target, view.Origin, fg, chunks, fileScope)
				if match == noteMiss {
					continue
				}
				if match == noteCandidate {
					complete = false
				}
				item = hit
			} else {
				item = fileItem(fg.doc, view.Origin)
				if !fileScope || len(fg.chunkIDs) != fg.totalChunks {
					// 块范围只能签发入选块的引用。目录条目仍按文件去重。
					c := chunks[fg.chunkIDs[0]]
					item.Ref = EncodeRef(chunkRef(view.Origin, c))
					item.LineStart, item.LineEnd = c.LineStart, c.LineEnd
				}
			}
			if len(fg.chunkIDs) != fg.totalChunks {
				allComplete = false
			}
			matchedFileKeys[k] = true
			selected = append(selected, fg.chunkIDs...)
			items = append(items, item)
		}
		treeWholeFiles = len(items) > 0 && allComplete
		if action == "search.notes" {
			if !complete {
				resp.Notes = append(resp.Notes, ambiguousBacklinkNote)
			}
			sort.SliceStable(items, func(i, j int) bool { return items[i].Score > items[j].Score })
			recordPerKBCounts(obs, q.Kbs, "notes", countItemsByKB(items))
			trace = append(trace, Step{Stage: "note_metadata", Count: len(items), Status: ExecStatusExecuted})
		} else {
			recordPerKBCounts(obs, q.Kbs, "files_tree", countItemsByKB(items))
		}
	case "files.grep":
		pattern := q.Pattern
		if pattern == "" {
			pattern = q.Q
		}
		if pattern == "" || len(pattern) > 512 {
			return resp, Err("INVALID_ARGUMENT", "a regex of 1..512 bytes is required", 400)
		}
		re, er := regexp.Compile(pattern)
		if er != nil {
			return resp, Err("INVALID_ARGUMENT", "invalid RE2 regular expression", 400)
		}
		matcher := grepMatcher{re: re}
		unit = q.GrepUnit
		if unit == "" {
			unit = "matches"
		}
		treeWholeFiles = unit == "files" && fileScope
		canSave := true
		for _, d := range view.Documents {
			key := docIdentityKey(d)
			fg := files[key]
			if fg == nil || matchedFileKeys[key] || (fg.totalChunks > 0 && len(fg.chunkIDs) == 0) {
				continue
			}
			whole := fileScope && len(fg.chunkIDs) == fg.totalChunks
			hits, er := matcher.document(ctx, d, view.Origin, chunks, whole, unit, plan.Capacity-len(items))
			if er != nil {
				return resp, er
			}
			if len(hits) == 0 {
				continue
			}
			if unit == "files" {
				// 首个命中行供核实，续查范围沿用命中文件原本可见的部分。
				matchedFileKeys[key] = true
				treeWholeFiles = treeWholeFiles && whole
				if q.SaveScope != "none" {
					selected = append(selected, fg.chunkIDs...)
				}
			} else if q.SaveScope != "none" {
				ids, covered := grepChunks(d.Chunks, hits, chunks)
				selected = append(selected, ids...)
				canSave = canSave && covered
			}
			if unit == "lines" {
				hits = slices.CompactFunc(hits, func(a, b Item) bool { return a.LineStart == b.LineStart })
			}
			items = append(items, hits...)
		}
		if !canSave {
			if q.SaveScope == "required" {
				return resp, Err("CAPABILITY_UNAVAILABLE", "some matches fall outside indexed chunks; read their refs or use a file scope", 422)
			}
			selected = nil
			resp.Notes = append(resp.Notes, "Some matches fall outside indexed chunks. Read the match refs directly; no partial handle was saved.")
		}
		sortItems(items)
		recordPerKBCounts(obs, q.Kbs, "files_grep", countItemsByKB(items))
	case "search.keyword", "search.semantic", "+ask":
		if strings.TrimSpace(q.Q) == "" {
			return resp, Err("INVALID_ARGUMENT", "q is required", 400)
		}
		if action == "search.semantic" {
			if e.Semantic == nil {
				for _, kb := range Unique(q.Kbs) {
					obs.RecordRoute(kb, RouteExecution{Route: "semantic", Status: ExecStatusFailed, Reason: "not_configured", Code: "CAPABILITY_UNAVAILABLE"})
				}
				return resp, Err("CAPABILITY_UNAVAILABLE", "configure an embedding endpoint before semantic search", 422)
			}
			rs, er := e.Semantic.Search(ctx, subsetView(view, chunks), q.Q)
			if er != nil {
				for _, kb := range Unique(q.Kbs) {
					if !obs.HasRoute(kb, "semantic") {
						obs.RecordRoute(kb, RouteExecution{Route: "semantic", Status: ExecStatusFailed, Reason: "backend_error", Code: AsError(er).Code})
					}
				}
				return resp, er
			}
			items = appendRanks(rs, e.Semantic.Label())
			recordMissingPerKBCounts(obs, q.Kbs, "semantic", countItemsByKB(items))
			trace = append(trace, Step{Stage: "semantic", Count: len(items), IDs: itemIDs(items, 30), Status: ExecStatusExecuted})
			resp.Strategy["semantic"] = true
			complete = false
			resp.Coverage.Approximate = true
		} else {
			var er error
			if plan.Lexical == LexicalScoped {
				selection, er := e.Repo.(ScopedLexicalReader).SelectLexical(ctx, subsetView(view, chunks), q.Q)
				if er != nil {
					for _, kb := range Unique(q.Kbs) {
						if !obs.HasRoute(kb, "keyword") {
							obs.RecordRoute(kb, RouteExecution{Route: "keyword", Status: ExecStatusFailed, Reason: "backend_error", Code: AsError(er).Code})
						}
					}
					return resp, er
				}
				items = selection.Items
				resp.Notes = append(resp.Notes, selection.Notes...)
				complete = false
			} else {
				lexical := e.Repo.Lexical
				if plan.Lexical == LexicalRelaxed {
					lexical = e.Repo.(RelaxedLexical).RelaxedLexical
				}
				lexicalView := view
				if plan.ScopedLexical {
					lexicalView = subsetView(view, chunks)
				}
				rs, er := lexical(ctx, lexicalView, q.Q)
				if er != nil {
					for _, kb := range Unique(q.Kbs) {
						if !obs.HasRoute(kb, "keyword") {
							obs.RecordRoute(kb, RouteExecution{Route: "keyword", Status: ExecStatusFailed, Reason: "backend_error", Code: AsError(er).Code})
						}
					}
					return resp, er
				}
				items = appendRanks(rs, "bm25")
				if e.Mode == "local" {
					for i := range items {
						items[i].Ranking = "scan_heuristic"
					}
				}
				if e.Mode == "direct" {
					complete = false
					for i := range items {
						items[i].Ranking = "none"
					}
				}
			}
			recordMissingPerKBCounts(obs, q.Kbs, "keyword", countItemsByKB(items))
			trace = append(trace, Step{Stage: "keyword", Count: len(items), IDs: itemIDs(items, 30), Status: ExecStatusExecuted})
			if action == "+ask" {
				complete = false
				var rawLexScores map[string]float64
				if plan.Schedule.Enabled && len(items) > 0 {
					rawLexScores = make(map[string]float64, len(items))
					for _, it := range items {
						if it.ChunkID != "" {
							rawLexScores[it.ChunkID] = it.Score
						}
					}
				}
				if view.Compact && plan.LexicalWindow > 0 && len(items) > plan.LexicalWindow {
					items = items[:plan.LexicalWindow]
					trace = append(trace, Step{Stage: "keyword_candidate_window", Count: len(items), Note: fmt.Sprintf("hybrid retrieval uses at most %d lexical candidates; not an exhaustive result", plan.LexicalWindow)})
				}
				routes := [][]Item{tagRoute(items, "keyword")}
				semExecuted := false
				if plan.Semantic.Enabled {
					rs, er := e.Semantic.Search(ctx, subsetView(view, chunks), q.Q)
					if er != nil {
						resp.Coverage.ExecutionPartial = true
						resp.Notes = append(resp.Notes, "semantic branch unavailable: "+AsError(er).Code)
						for _, kb := range Unique(q.Kbs) {
							if !obs.HasRoute(kb, "semantic") {
								obs.RecordRoute(kb, RouteExecution{Route: "semantic", Status: ExecStatusFailed, Reason: "backend_error", Code: AsError(er).Code})
							}
						}
					} else {
						sem := tagRoute(appendRanks(rs, e.Semantic.Label()), "semantic")
						recordMissingPerKBCounts(obs, q.Kbs, "semantic", countItemsByKB(sem))
						semExecuted = true
						routes = append(routes, sem)
						trace = append(trace, Step{Stage: "semantic", Count: len(sem), IDs: itemIDs(sem, 30), Status: ExecStatusExecuted})
						if len(Unique(q.Kbs)) > 1 {
							byKB := obs.ByKB(q.Kbs)
							skipped := []string{}
							for _, kb := range Unique(q.Kbs) {
								for _, rt := range byKB[kb].Routes {
									if rt.Route == "semantic" && rt.Status == ExecStatusSkipped {
										skipped = append(skipped, fmt.Sprintf("semantic skipped for %s: %s", kb, rt.Reason))
									}
								}
							}
							sort.Strings(skipped)
							resp.Notes = append(resp.Notes, skipped...)
						}
					}
				} else {
					for _, kb := range Unique(q.Kbs) {
						obs.RecordRoute(kb, RouteExecution{Route: "semantic", Status: ExecStatusSkipped, Reason: plan.Semantic.Reason})
					}
					if e.Semantic == nil {
						resp.Notes = append(resp.Notes, "Semantic is not configured; this run uses lexical retrieval.")
					}
				}
				resp.Strategy["semantic"] = semExecuted
				if plan.Graph.Enabled {
					if e.Mode == "local" {
						for _, kb := range Unique(q.Kbs) {
							obs.RecordRoute(kb, RouteExecution{Route: "graph", Status: ExecStatusFailed, Reason: "mode_unsupported", Code: "MODE_UNSUPPORTED"})
						}
						return resp, Err("MODE_UNSUPPORTED", "local mode has no graph index", 422)
					}
					supports, er := e.supports(ctx, view, chunks)
					if er != nil {
						for _, kb := range Unique(q.Kbs) {
							obs.RecordRoute(kb, RouteExecution{Route: "graph", Status: ExecStatusFailed, Reason: "backend_error", Code: AsError(er).Code})
						}
						return resp, er
					}
					g := []Item{}
					seen := map[string]bool{}
					for _, s := range supports {
						if strings.Contains(strings.ToLower(q.Q), strings.ToLower(s.From)) || strings.Contains(strings.ToLower(q.Q), strings.ToLower(s.To)) {
							if !seen[s.ChunkID] {
								g = append(g, ChunkItem(chunks[s.ChunkID], view.Origin))
								seen[s.ChunkID] = true
							}
						}
					}
					sortItems(g)
					recordPerKBCounts(obs, q.Kbs, "graph", countItemsByKB(g))
					routes = append(routes, tagRoute(g, "graph"))
					resp.Strategy["graph"] = true
					trace = append(trace, Step{Stage: "graph_supplement", Count: len(g), Status: ExecStatusExecuted})
				} else {
					for _, kb := range Unique(q.Kbs) {
						obs.RecordRoute(kb, RouteExecution{Route: "graph", Status: ExecStatusSkipped, Reason: plan.Graph.Reason})
					}
				}
				if plan.External.Enabled {
					ext, er := e.External.SearchExternal(ctx, q)
					if er != nil {
						for _, kb := range Unique(q.Kbs) {
							if !obs.HasRoute(kb, "external") {
								obs.RecordRoute(kb, RouteExecution{Route: "external", Status: ExecStatusFailed, Reason: "backend_error", Code: AsError(er).Code})
							}
						}
						return resp, er
					}
					recordMissingPerKBCounts(obs, q.Kbs, "external", countItemsByKB(ext))
					routes = append(routes, tagRoute(ext, "external"))
					resp.Strategy["external"] = true
					resp.Coverage.Consistency = "mixed_live"
					trace = append(trace, Step{Stage: "external", Count: len(ext), Status: ExecStatusExecuted})
				} else {
					for _, kb := range Unique(q.Kbs) {
						obs.RecordRoute(kb, RouteExecution{Route: "external", Status: ExecStatusSkipped, Reason: plan.External.Reason})
					}
				}
				resp.Strategy["ranked_routes"] = len(routes)
				if plan.FusionMode == "rrf_ranked" {
					items = FuseRanked(routes)
				} else {
					items = Fuse(routes)
				}
				trace = append(trace, Step{Stage: "fusion", Count: len(items), IDs: itemIDs(items, 30), Status: ExecStatusExecuted})
				if (e.Mode == "local" || e.Mode == "server") && !plan.Graph.Enabled && !plan.External.Enabled {
					var n int
					items, n, er = e.navigate(ctx, q.Q, view, items, files, chunks)
					if er != nil {
						return resp, er
					}
					if n > 0 {
						recordPerKBCounts(obs, q.Kbs, "exact_name", countItemsByKB(items[:n]))
						trace = append(trace, Step{Stage: "exact_name", Count: n, IDs: itemIDs(items[:n], 30), Status: ExecStatusExecuted})
					}
				}
				if (e.Mode == "local" || e.Mode == "server") && !plan.Rerank.Enabled && !plan.Graph.Enabled && !plan.External.Enabled {
					if n := preferCodeHeadings(q.Q, items, chunks); n > 0 {
						trace = append(trace, Step{Stage: "exact_code_heading", Count: n, IDs: itemIDs(items[:n], 30), Status: ExecStatusExecuted})
					}
				}
				if plan.Rerank.Enabled {
					if view.Compact {
						if plan.RerankWindow > 0 && len(items) > plan.RerankWindow {
							items = items[:plan.RerankWindow]
						}
						items, er = e.Repo.(IndexedReader).HydrateItems(ctx, items)
						if er != nil {
							for _, kb := range Unique(q.Kbs) {
								obs.RecordRoute(kb, RouteExecution{Route: "rerank", Status: ExecStatusFailed, Reason: "hydration_error", Code: AsError(er).Code})
							}
							return resp, er
						}
					}
					items, er = e.Rerank.Rank(ctx, q.Q, items)
					if er != nil {
						for _, kb := range Unique(q.Kbs) {
							if !obs.HasRoute(kb, "rerank") {
								obs.RecordRoute(kb, RouteExecution{Route: "rerank", Status: ExecStatusFailed, Reason: "backend_error", Code: AsError(er).Code})
							}
						}
						return resp, er
					}
					rrCounts := countItemsByKB(items)
					for _, kb := range Unique(q.Kbs) {
						if !obs.HasRoute(kb, "rerank") {
							if n := rrCounts[kb]; n > 0 {
								obs.RecordRoute(kb, RouteExecution{Route: "rerank", Status: ExecStatusExecuted, Count: IntPtr(n)})
							} else {
								obs.RecordRoute(kb, RouteExecution{Route: "rerank", Status: ExecStatusSkipped, Reason: "no_candidates"})
							}
						}
					}
					resp.Strategy["rerank"] = true
					trace = append(trace, Step{Stage: "rerank", Count: len(items), IDs: itemIDs(items, 100), Status: ExecStatusExecuted})
				} else {
					for _, kb := range Unique(q.Kbs) {
						obs.RecordRoute(kb, RouteExecution{Route: "rerank", Status: ExecStatusSkipped, Reason: plan.Rerank.Reason})
					}
				}
				q.PerFile = plan.PerFile
				kept, removed := ApplyPerFile(items, plan.PerFile)
				trace = append(trace, Step{Stage: "per_file", Count: len(kept), Note: fmt.Sprintf("removed %d candidates by per-file limit", removed), IDs: itemIDs(kept, 100), Status: ExecStatusExecuted})
				items = kept
				if plan.Schedule.Enabled {
					schedItems, schedReport, schedSteps, schedNote := e.runBoundedSchedule(ctx, scheduleInput{
						Plan:             plan,
						Request:          q,
						View:             view,
						Chunks:           chunks,
						WithinWholeFiles: withinWholeFiles,
						BaselineItems:    items,
						RawLexScores:     rawLexScores,
						RankedRoutes:     len(routes),
						SemExecuted:      semExecuted,
					})
					items = schedItems
					resp.Strategy["schedule"] = schedReport
					trace = append(trace, schedSteps...)
					if schedNote != "" {
						resp.Notes = append(resp.Notes, schedNote)
					}
					schedStatus := ExecStatusSkipped
					if schedReport.StepsExecuted > 0 {
						schedStatus = ExecStatusExecuted
					}
					for _, kb := range Unique(q.Kbs) {
						obs.RecordRoute(kb, RouteExecution{
							Route:  "schedule",
							Status: schedStatus,
							Reason: schedReport.StopReason,
							Count:  IntPtr(schedReport.AddedCandidates),
						})
					}
				}
			}
		}
	case "graph.entity", "graph.neighbors", "graph.path", "graph.chunks", "+context":
		if e.Mode == "local" {
			for _, kb := range Unique(q.Kbs) {
				obs.RecordRoute(kb, RouteExecution{Route: "graph", Status: ExecStatusFailed, Reason: "mode_unsupported", Code: "MODE_UNSUPPORTED"})
			}
			return resp, Err("MODE_UNSUPPORTED", "local mode scans documents; it does not construct graph indexes", 422)
		}
		if e.Mode == "direct" && e.Graph == nil {
			for _, kb := range Unique(q.Kbs) {
				obs.RecordRoute(kb, RouteExecution{Route: "graph", Status: ExecStatusFailed, Reason: "not_configured", Code: "CAPABILITY_UNAVAILABLE"})
			}
			return resp, Err("CAPABILITY_UNAVAILABLE", "direct graph queries require a Neo4j connection", 422)
		}
		var ss []Support
		var er error
		if fg, ok := e.Graph.(FrontierGraph); ok && (action == "graph.path" || action == "graph.neighbors") {
			ss, er = fg.QuerySupports(ctx, action, q, subsetView(view, chunks), chunks)
			trace = append(trace, Step{Stage: "graph_frontier", Count: len(ss), Note: "adjacency fetched per reached frontier; support filters precede traversal", Status: ExecStatusExecuted})
		} else {
			ss, er = e.supports(ctx, view, chunks)
		}
		if er != nil {
			for _, kb := range Unique(q.Kbs) {
				obs.RecordRoute(kb, RouteExecution{Route: "graph", Status: ExecStatusFailed, Reason: "backend_error", Code: AsError(er).Code})
			}
			return resp, er
		}
		items, unit, complete, er = GraphQuery(action, q, view, chunks, ss)
		if er != nil {
			for _, kb := range Unique(q.Kbs) {
				obs.RecordRoute(kb, RouteExecution{Route: "graph", Status: ExecStatusFailed, Reason: "query_error", Code: AsError(er).Code})
			}
			return resp, er
		}
		recordPerKBCounts(obs, q.Kbs, "graph", countItemsByKB(items))
		if action == "graph.path" {
			resp.Notes = append(resp.Notes, "Paths are bounded by the requested hop/expansion limits, not an exhaustive business relation catalog.")
		}
		if !complete {
			resp.Coverage.ExecutionPartial = true
			resp.Notes = append(resp.Notes, "Bounded graph traversal: not a claim about every path in the graph.")
		}
		for _, it := range items {
			for _, s := range it.Edges {
				selected = append(selected, s.ChunkID)
			}
		}
	case "search.external":
		if e.External == nil {
			for _, kb := range Unique(q.Kbs) {
				obs.RecordRoute(kb, RouteExecution{Route: "external", Status: ExecStatusFailed, Reason: "not_configured", Code: "CAPABILITY_UNAVAILABLE"})
			}
			return resp, Err("CAPABILITY_UNAVAILABLE", "no external search provider configured", 422)
		}
		if q.Within != "" {
			for _, kb := range Unique(q.Kbs) {
				obs.RecordRoute(kb, RouteExecution{Route: "external", Status: ExecStatusFailed, Reason: "within_conflict", Code: "FILTER_UNSUPPORTED"})
			}
			return resp, Err("FILTER_UNSUPPORTED", "local scope handles cannot be applied to a different retrieval service", 422)
		}
		var er error
		items, er = e.External.SearchExternal(ctx, q)
		if er != nil {
			for _, kb := range Unique(q.Kbs) {
				if !obs.HasRoute(kb, "external") {
					obs.RecordRoute(kb, RouteExecution{Route: "external", Status: ExecStatusFailed, Reason: "backend_error", Code: AsError(er).Code})
				}
			}
			return resp, er
		}
		recordMissingPerKBCounts(obs, q.Kbs, "external", countItemsByKB(items))
		trace = append(trace, Step{Stage: "external", Count: len(items), Status: ExecStatusExecuted})
		unit = "external_results"
		complete = false
		resp.Coverage.Consistency = "upstream_live"
		resp.Strategy["external"] = true
	case "scope.expand":
		if q.Within == "" {
			return resp, Err("INVALID_ARGUMENT", "within is required for expansion", 400)
		}
		names := map[string]bool{}
		for _, c := range chunks {
			for _, n := range Mentions(c) {
				names[n] = true
			}
		}
		var newView View
		var er error
		if canCompact {
			newView, er = qr.QueryView(ctx, q.Kbs, nil, false)
		} else {
			newView, er = e.Repo.Snapshot(ctx, q.Kbs)
		}
		if er != nil {
			return resp, er
		}
		chunks = map[string]Chunk{}
		for _, d := range newView.Documents {
			for _, c := range d.Chunks {
				matches, er := MatchesFilters(c, q.Filters)
				if er != nil {
					return resp, er
				}
				if !matches {
					continue
				}
				for _, n := range Mentions(c) {
					if names[n] {
						chunks[c.ID] = c
						break
					}
				}
			}
		}
		for _, c := range chunks {
			items = append(items, ChunkItem(c, newView.Origin))
		}
		sortItems(items)
		recordPerKBCounts(obs, q.Kbs, "scope_expand", countItemsByKB(items))
		view = newView
		basis = "expanded"
		resp.Coverage.ScopeBasis = basis
		resp.Notes = append(resp.Notes, "Scope was explicitly expanded to mentions in the selected knowledge bases.")
	default:
		return resp, Err("MODE_UNSUPPORTED", "unknown or unimplemented action: "+action, 422)
	}
	trimmed := false
	if q.CountBy == "files" {
		// 统计全部匹配的文件版，保留原始块作为翻页和续查的单位。
		for _, it := range items {
			matchedFileKeys[refFileIdentityKey(Ref{KB: it.KB, Path: it.Path, Edition: it.Edition, FileHash: it.FileHash})] = true
		}
		resp.MatchedChunks = IntPtr(len(items))
		unit = "files"
	}
	if action == "search.keyword" && plan.PerFile > 0 {
		uncappedTotal = len(items)
		kept, removed := ApplyPerFile(items, plan.PerFile)
		if removed > 0 {
			trimmed = true
			if complete {
				resp.Notes = append(resp.Notes, "per_file limits selected results, not the complete keyword count")
			}
		}
		items = kept
	}
	if len(items) > plan.Capacity {
		return resp, Err("RESULT_TOO_LARGE", "result cache capacity exceeded; narrow the scope", 422)
	}
	for _, it := range items {
		if it.ChunkID != "" {
			selected = append(selected, it.ChunkID)
		}
		if it.Kind == "entity" {
			for id, c := range chunks {
				for _, name := range Mentions(c) {
					if EntityID(c.KB, name) == it.EntityID {
						selected = append(selected, id)
					}
				}
			}
		}
	}
	selected = Unique(selected)
	cls := classifyScope(action, basis, complete, resp.Coverage.Approximate, trimmed)
	resp.Coverage.ScopeBasis = cls.MetricBasis
	if complete {
		rawTotal := len(items)
		if uncappedTotal >= 0 {
			rawTotal = uncappedTotal
		}
		if q.CountBy == "files" {
			rawTotal = len(matchedFileKeys)
		}
		resp.Total = Count(rawTotal, unit, cls.MetricBasis)
	} else {
		resp.Total = Unknown(unit, cls.MetricBasis)
	}
	if q.RequireComplete && !complete {
		if action == "search.notes" {
			return resp, Err("INCOMPLETE_RESULT", "A Wiki link has two possible targets. Run without require_complete to inspect the candidate links.", 422)
		}
		return resp, Err("INCOMPLETE_RESULT", "this action cannot promise a complete corpus result", 422)
	}
	resultID := ID("rs_")
	for i := range items {
		if items[i].Ref == "" {
			items[i].Ref = EncodeRef(Ref{Origin: view.Origin, ResultID: resultID, Index: i})
		}
	}
	handleCount := len(selected)
	if treeWholeFiles {
		handleCount = len(items)
	}
	if q.SaveScope != "none" && handleCount > 0 {
		if handleCount > plan.Capacity {
			if q.SaveScope == "required" {
				return resp, Err("HANDLE_TOO_LARGE", "scope exceeds saved member limit", 422)
			}
		} else {
			var h scopeData
			if treeWholeFiles {
				if _, indexed := e.Repo.(IndexedReader); view.Compact || (indexed && action == "files.grep" && e.Mode == "server") {
					refs := make([]Ref, 0, len(items))
					for _, it := range items {
						r, er := DecodeRef(it.Ref)
						if er != nil {
							return resp, er
						}
						// files.grep 的行引用只用于展示，整文件范围固定到该文件版。
						if action == "files.grep" {
							r.RangeStart, r.RangeEnd = nil, nil
						}
						refs = append(refs, r)
					}
					h = scopeData{Refs: refs, Basis: cls.HandleBasis, Files: true}
				} else {
					h = scopeData{View: filterViewDocs(view, matchedFileKeys), IDs: selected, Basis: cls.HandleBasis, Files: true}
				}
			} else {
				h = scopeData{View: view, IDs: selected, Basis: cls.HandleBasis}
				if e.Mode == "local" {
					h.View = chunkScopeView(view, selected)
				}
				if _, indexed := e.Repo.(IndexedReader); view.Compact || (e.Mode == "server" && indexed) {
					h.View = View{}
					for _, id := range selected {
						if c, ok := chunks[id]; ok {
							h.Refs = append(h.Refs, Ref{Origin: view.Origin, KB: c.KB, Path: c.Path, Edition: c.Edition, FileHash: c.FileHash, ChunkID: c.ID})
						}
					}
				}
			}
			c := Cache{Kind: "handle", Owner: owner, Expires: time.Now().Add(24 * time.Hour).Unix(), Epoch: view.Epoch, Kbs: q.Kbs, Data: json.RawMessage(JSON(h))}
			resp.Handle = ID("h_")
			if er := e.Repo.PutCache(ctx, resp.Handle, c); er != nil {
				return resp, er
			}
			resp.SavedScope = describeSavedScope(h, cls.Trimmed)
		}
	}
	epoch, er := e.Repo.Epoch(ctx)
	if er != nil {
		return resp, er
	}
	if epoch != view.Epoch {
		return resp, Err("VIEW_INVALIDATED", "source withdrawn during query", 409)
	}
	resp.ResultID = resultID
	resp.SummaryRef = EncodeRef(Ref{Origin: view.Origin, ResultID: resultID, Index: -1})
	attachExecution(&resp, obs, action, e.Mode, q, nil)
	if q.Trace {
		trace = append(trace, Step{Stage: "result", Count: len(items), DurationMS: time.Since(start).Milliseconds()})
		resp.Trace = trace
	}
	deps := []Ref{}
	chunkEvidence := (action == "data.aggregate" || action == "search.notes") && !fileScope && q.Within != ""
	// Local 没有证据归档。翻页和统计回读只需要冻结结果和实际签发的引用。
	if externalScope != nil {
		deps = externalScope.Dependencies
	} else if e.Mode != "local" {
		for _, d := range view.Documents {
			if chunkEvidence {
				for _, ch := range d.Chunks {
					if _, ok := chunks[ch.ID]; ok {
						deps = append(deps, chunkRef(view.Origin, ch))
					}
				}
			} else {
				deps = append(deps, documentRef(view.Origin, d))
			}
		}
	}
	// When a filtered query on a pinned scope yields an exact zero-document view,
	// retain the pinned file editions so archived zero-match claims remain tied to
	// withdrawal invalidation of their upstream scope (A2c/T04).
	if len(deps) == 0 && len(withinRefs) > 0 && complete {
		seenDep := map[string]bool{}
		for _, r := range withinRefs {
			if chunkEvidence {
				deps = append(deps, r)
			} else if !seenDep[r.Edition] {
				seenDep[r.Edition] = true
				deps = append(deps, Ref{Origin: r.Origin, KB: r.KB, Path: r.Path, Edition: r.Edition, FileHash: r.FileHash})
			}
		}
	}
	if view.Compact {
		for i := range items {
			if items[i].External == nil && (items[i].Kind == "chunk" || items[i].Kind == "wiki") {
				items[i].Text = ""
			}
		}
	}
	frozen := resultData{Response: resp, Items: items, Dependencies: deps, Request: q, Lazy: view.Compact, ViewEpoch: view.Epoch}
	if er = e.Repo.PutCache(ctx, resultID, Cache{Kind: "result", Owner: owner, Expires: time.Now().Add(10 * time.Minute).Unix(), Epoch: view.Epoch, Kbs: q.Kbs, Data: json.RawMessage(JSON(frozen))}); er != nil {
		return resp, er
	}
	return e.resultPage(ctx, frozen, 0, q.Limit, q.MaxChars)
}
type fileGroup struct {
	doc         Document
	totalChunks int
	chunkIDs    []string
}

func consistency(mode string) string {
	if mode == "local" {
		return "filesystem_live"
	}
	if mode == "direct" {
		return "direct_live"
	}
	return "file_view"
}
func subsetView(v View, ch map[string]Chunk) View {
	out := v
	out.Documents = nil
	for _, d := range v.Documents {
		dd := d
		dd.Chunks = nil
		for _, c := range d.Chunks {
			if _, ok := ch[c.ID]; ok {
				dd.Chunks = append(dd.Chunks, c)
			}
		}
		if len(dd.Chunks) > 0 {
			out.Documents = append(out.Documents, dd)
		}
	}
	return out
}
func sortItems(items []Item) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.KB != b.KB {
			return a.KB < b.KB
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.LineStart != b.LineStart {
			return a.LineStart < b.LineStart
		}
		return a.ChunkID < b.ChunkID
	})
}
func itemIDs(items []Item, n int) []string {
	out := []string{}
	for _, it := range items {
		out = append(out, it.ChunkID)
		if len(out) >= n {
			break
		}
	}
	return out
}

// tagRoute records which +ask branch produced each candidate, so a fused result can
// say whether keyword, semantic, graph or external retrieval found it.
func tagRoute(items []Item, route string) []Item {
	out := make([]Item, len(items))
	for i, it := range items {
		it.Routes = []string{route}
		out[i] = it
	}
	return out
}
func mergeRoutes(a, b []string) []string {
	out := append([]string{}, a...)
	for _, r := range b {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}
func Fuse(routes [][]Item) []Item {
	m := map[string]Item{}
	for _, r := range routes {
		for i, it := range r {
			key := itemKey(it)
			old, ok := m[key]
			if !ok {
				old = it
				old.Score = 0
			} else {
				old.Routes = mergeRoutes(old.Routes, it.Routes)
			}
			old.Score += 1 / (60 + float64(i+1))
			old.Ranking = "rrf"
			m[key] = old
		}
	}
	out := []Item{}
	for _, it := range m {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score == out[j].Score {
			return itemKey(out[i]) < itemKey(out[j])
		}
		return out[i].Score > out[j].Score
	})
	return out
}

// FuseRanked 只融合有相关性排序的条目，再补入旧文本索引的无排序结果。
func FuseRanked(routes [][]Item) []Item {
	ranked := [][]Item{}
	unranked := []Item{}
	for _, route := range routes {
		part := []Item{}
		for _, it := range route {
			if it.Ranking == "none" {
				unranked = append(unranked, it)
			} else {
				part = append(part, it)
			}
		}
		if len(part) > 0 {
			ranked = append(ranked, part)
		}
	}
	out := Fuse(ranked)
	seen := map[string]bool{}
	for _, it := range out {
		seen[itemKey(it)] = true
	}
	for _, it := range unranked {
		if !seen[itemKey(it)] {
			out = append(out, it)
			seen[itemKey(it)] = true
		}
	}
	return out
}

type cursorData struct {
	R      string `json:"r"`
	Offset int    `json:"o"`
}

func page(d resultData, offset, limit, maxChars int) Response {
	r := d.Response
	r.Items = []Item{}
	chars := 0
	end := offset
	for end < len(d.Items) && len(r.Items) < limit {
		it := d.Items[end]
		n := utf8.RuneCountInString(it.Text)
		remaining := maxChars - chars
		if remaining <= 0 {
			break
		}
		if n > remaining {
			it.Text = string([]rune(it.Text)[:remaining])
			it.More = true
			n = remaining
		}
		r.Items = append(r.Items, it)
		chars += n
		end++
	}
	r.Returned = len(r.Items)
	r.Coverage.DisplayTruncated = end < len(d.Items)
	for _, it := range r.Items {
		if it.More {
			r.Coverage.DisplayTruncated = true
		}
	}
	if end < len(d.Items) {
		r.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(JSON(cursorData{r.ResultID, end})))
	} else {
		r.NextCursor = ""
	}
	return r
}
func (e *Engine) Page(ctx context.Context, q Request, owner string) (Response, error) {
	var zero Response
	cur := cursorData{R: q.ResultID}
	if q.Cursor != "" {
		b, er := base64.RawURLEncoding.DecodeString(q.Cursor)
		if er != nil || json.Unmarshal(b, &cur) != nil {
			return zero, Err("INVALID_ARGUMENT", "invalid cursor", 400)
		}
		if q.ResultID != "" && cur.R != q.ResultID {
			return zero, Err("HANDLE_SCOPE_MISMATCH", "cursor belongs to another result", 409)
		}
	}
	c, er := e.load(ctx, cur.R, "result", owner, q.Kbs)
	if er != nil {
		return zero, er
	}
	var d resultData
	if er = json.Unmarshal(c.Data, &d); er != nil {
		return zero, er
	}
	if cur.Offset < 0 || cur.Offset > len(d.Items) {
		return zero, Err("INVALID_ARGUMENT", "invalid cursor offset", 400)
	}
	if q.Limit == 0 {
		q.Limit = DefaultLimit
	}
	if q.MaxChars == 0 {
		q.MaxChars = DefaultMaxChars
	}
	d.ViewEpoch = c.Epoch
	return e.resultPage(ctx, d, cur.Offset, q.Limit, q.MaxChars)
}
func (e *Engine) read(ctx context.Context, q Request, owner string, resp Response) (Response, error) {
	var ref Ref
	var err error
	if q.Ref != "" {
		if q.Path != "" {
			return resp, Err("INVALID_ARGUMENT", "provide ref or path, not both", 400)
		}
		ref, err = DecodeRef(q.Ref)
		if err != nil {
			return resp, err
		}
		if ref.ResultID != "" {
			if ar, ok := e.Repo.(EvidenceReader); ok {
				data, found, er := ar.ReadEvidence(ctx, q.Ref, owner, q.Kbs)
				if er != nil {
					return resp, er
				}
				if found {
					resp.Data = data
					resp.Total = Count(1, "evidence", "archived result")
					resp.Coverage = Coverage{Consistency: consistency(e.Mode), ScopeBasis: "enumerated"}
					return resp, nil
				}
			}
			origin := ""
			if ir, ok := e.Repo.(IndexedReader); ok {
				origin = ir.OriginID()
			} else if reader, ok := e.Repo.(interface {
				ResultOrigin([]string) (string, error)
			}); ok {
				origin, err = reader.ResultOrigin(q.Kbs)
				if err != nil {
					return resp, err
				}
			} else {
				v, ve := e.Repo.Snapshot(ctx, q.Kbs)
				if ve != nil {
					return resp, ve
				}
				origin = v.Origin
			}
			if ref.Origin != origin {
				return resp, Err("REF_ORIGIN_MISMATCH", "reference from a different data origin", 409)
			}
			c, er := e.load(ctx, ref.ResultID, "result", owner, q.Kbs)
			if er != nil {
				return resp, er
			}
			var d resultData
			if er = json.Unmarshal(c.Data, &d); er != nil {
				return resp, er
			}
			if ref.Index == -1 {
				summary := map[string]any{"kind": "aggregate", "metric": d.Response.Total, "coverage": d.Response.Coverage, "result_id": ref.ResultID, "query_id": d.Response.QueryID}
				if d.Response.Action == "data.aggregate" {
					summary["data"] = d.Response.Data
				}
				resp.Data = summary
				resp.Total = Count(1, "metrics", "saved result")
				resp.Coverage = Coverage{Consistency: consistency(e.Mode), ScopeBasis: "enumerated"}
				return resp, nil
			}
			if ref.Index < 0 || ref.Index >= len(d.Items) {
				return resp, Err("REF_GONE", "result member not found", 410)
			}
			it := d.Items[ref.Index]
			resp.Coverage = Coverage{Consistency: consistency(e.Mode), ScopeBasis: "enumerated"}
			if it.External != nil {
				if e.External == nil {
					return resp, Err("CAPABILITY_UNAVAILABLE", "original external provider is unavailable", 422)
				}
				// 回读沿用签发引用时的本地库范围，不从本次请求附带的其他库寻找同名服务。
				q.Kbs = c.Kbs
				data, er := e.readPeer(ctx, *it.External, q, &resp.Coverage)
				if er != nil {
					return resp, er
				}
				resp.Data = data
			} else {
				resp.Data = it
			}
			resp.Total = Count(1, "results", "saved result")
			return resp, nil
		}
	} else {
		if len(q.Kbs) != 1 || q.Path == "" {
			return resp, Err("INVALID_ARGUMENT", "path read requires one kb", 400)
		}
		if ir, ok := e.Repo.(IndexedReader); ok {
			ref, err = ir.CurrentReference(ctx, q.Kbs[0], q.Path)
			if err != nil {
				return resp, err
			}
		} else {
			v, er := e.Repo.Snapshot(ctx, q.Kbs)
			if er != nil {
				return resp, er
			}
			for _, d := range v.Documents {
				if d.Path == q.Path {
					ref = Ref{Origin: v.Origin, KB: d.KB, Path: d.Path, Edition: d.Edition, FileHash: d.FileHash}
					break
				}
			}
		}
		if ref.Edition == "" {
			return resp, Err("REF_GONE", "file is not published", 410)
		}
	}
	data, err := readSource(ctx, e.Repo.Read, ref, q)
	if err != nil {
		return resp, err
	}
	resp.Data = data
	resp.Total = Count(1, "files", "reference")
	resp.Coverage = Coverage{DisplayTruncated: data.NextOffset != nil, Consistency: consistency(e.Mode), ScopeBasis: "enumerated"}
	return resp, nil
}

func readSource(ctx context.Context, read ReferenceReader, ref Ref, q Request) (ReadData, error) {
	if !Subset([]string{ref.KB}, q.Kbs) {
		return ReadData{}, Err("PERMISSION_DENIED", "reference outside selected knowledge bases", 403)
	}
	d, ch, fresh, er := read(ctx, ref)
	if er != nil {
		return ReadData{}, er
	}
	text := d.Body
	kind := "document"
	if ch != nil {
		text = ch.Text
		kind = "chunk"
	}
	if ch != nil && ch.TextMissing {
		return ReadData{}, Err("TEXT_UNAVAILABLE", "graph provenance exists but no text backend is configured for it", 422)
	}
	if ref.RangeStart != nil && ref.RangeEnd != nil {
		rr := []rune(text)
		lo, hi := *ref.RangeStart, *ref.RangeEnd
		if lo < 0 || hi < lo || hi > len(rr) {
			return ReadData{}, Err("REF_GONE", "invalid saved content range", 410)
		}
		text = string(rr[lo:hi])
		kind = "document_range"
	}
	rs := []rune(text)
	if q.Length == 0 {
		q.Length = 8000
	}
	if q.Offset > len(rs) {
		return ReadData{}, Err("INVALID_ARGUMENT", "invalid read range", 400)
	}
	end := q.Offset + q.Length
	if end > len(rs) {
		end = len(rs)
	}
	var next *int
	if end < len(rs) {
		n := end
		next = &n
	}
	data := ReadData{Ref: EncodeRef(ref), KB: ref.KB, Path: ref.Path, Edition: ref.Edition, Text: string(rs[q.Offset:end]), Offset: q.Offset, Length: end - q.Offset, TotalChars: len(rs), NextOffset: next, Freshness: fresh, Availability: "available", FileHash: ref.FileHash, Kind: kind}
	if q.ContextLines > 0 {
		if ch != nil {
			data.Window = lineWindow(d.Body, ch.LineStart, ch.LineEnd, q.ContextLines)
		} else if ref.RangeStart != nil && ref.RangeEnd != nil {
			start, end := rangeLines(d.Body, *ref.RangeStart, *ref.RangeEnd)
			data.Window = lineWindow(d.Body, start, end, q.ContextLines)
		}
	}
	return data, nil
}

// lineWindow cuts whole lines around a cited range from the edition body. It returns nil
// when the body is not stored with the chunk (direct backends) or the range does not fit.
func lineWindow(body string, start, end, context int) *ReadWindow {
	if body == "" || start < 1 || end < start {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	if len(lines) > 1 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if end > len(lines) {
		return nil
	}
	lo, hi := max(1, start-context), min(len(lines), end+context)
	return &ReadWindow{LineStart: lo, LineEnd: hi, CiteStart: start, CiteEnd: end, TotalLines: len(lines), Text: strings.Join(lines[lo-1:hi], "\n")}
}

// rangeLines converts a saved rune range (files.grep matches) to 1-based line numbers.
func rangeLines(body string, lo, hi int) (int, int) {
	rr := []rune(body)
	if lo < 0 || hi < lo || hi > len(rr) {
		return 0, 0
	}
	last := max(lo, hi-1)
	start := 1 + strings.Count(string(rr[:lo]), "\n")
	return start, start + strings.Count(string(rr[lo:last]), "\n")
}
func (e *Engine) supports(ctx context.Context, v View, ch map[string]Chunk) ([]Support, error) {
	ss := []Support{}
	if e.Graph != nil {
		var er error
		ss, er = e.Graph.Supports(ctx, subsetView(v, ch))
		if er != nil {
			return nil, er
		}
	} else {
		for _, d := range v.Documents {
			ss = append(ss, d.Supports...)
		}
	}
	out := []Support{}
	seen := map[string]bool{}
	for _, s := range ss {
		if _, ok := ch[s.ChunkID]; ok && !seen[s.ID] {
			out = append(out, s)
			if len(out) > 20000 {
				return nil, Err("GRAPH_BUDGET_EXCEEDED", "raw support set exceeds 20000; narrow the query scope", 422)
			}
			seen[s.ID] = true
		}
	}
	return out, nil
}
func Cosine(a, b []float64) (float64, error) {
	if len(a) != len(b) || len(a) == 0 {
		return 0, Err("MODEL_MISMATCH", "vector dimensions differ", 409)
	}
	dot, aa, bb := 0., 0., 0.
	for i := range a {
		if math.IsNaN(a[i]) || math.IsInf(a[i], 0) || math.IsNaN(b[i]) || math.IsInf(b[i], 0) {
			return 0, Err("MODEL_MISMATCH", "non-finite vector", 409)
		}
		dot += a[i] * b[i]
		aa += a[i] * a[i]
		bb += b[i] * b[i]
	}
	if aa == 0 || bb == 0 {
		return 0, Err("MODEL_MISMATCH", "zero vector", 409)
	}
	return dot / math.Sqrt(aa*bb), nil
}
func Debug(v any) string { return fmt.Sprint(v) }

func MatchesFilters(c Chunk, filters []Filter) (bool, error) {
	for _, f := range filters {
		ok, e := MatchFilter(c, f)
		if e != nil {
			return false, e
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}
func itemKey(it Item) string {
	if it.External != nil {
		return "external:" + JSON(it.External)
	}
	if it.ChunkID != "" {
		return it.KB + ":" + it.Edition + ":" + it.ChunkID
	}
	return it.Ref + ":" + it.Kind + ":" + it.ID
}

func (e *Engine) seedCapabilities(obs *ExecutionObserver, kbs []string) {
	if obs == nil {
		return
	}
	defaultCaps := map[string]bool{
		"semantic": e.Semantic != nil,
		"graph":    e.Mode == "server" || e.Graph != nil,
		"rerank":   e.Rerank != nil,
		"external": e.External != nil,
	}
	for _, kb := range Unique(kbs) {
		if e.KBCapabilities != nil {
			if specific, ok := e.KBCapabilities[kb]; ok {
				obs.SetCapabilities(kb, specific)
				continue
			}
		}
		obs.SetCapabilities(kb, defaultCaps)
	}
}

func (e *Engine) recordErrorFallback(obs *ExecutionObserver, action string, q Request, err error) {
	if obs == nil || err == nil {
		return
	}
	route := primaryRouteForAction(action)
	if route == "" {
		return
	}
	code := AsError(err).Code
	for _, kb := range Unique(q.Kbs) {
		if !obs.HasRoute(kb, route) {
			obs.RecordRoute(kb, RouteExecution{Route: route, Status: ExecStatusFailed, Code: code})
		}
	}
}

func primaryRouteForAction(action string) string {
	switch action {
	case "search.keyword", "+ask":
		return "keyword"
	case "search.semantic":
		return "semantic"
	case "search.external":
		return "external"
	case "files.tree":
		return "files_tree"
	case "search.notes":
		return "notes"
	case "data.aggregate":
		return "aggregate_files"
	case "files.grep":
		return "files_grep"
	case "scope.expand":
		return "scope_expand"
	case "graph.entity", "graph.neighbors", "graph.path", "graph.chunks", "+context":
		return "graph"
	default:
		return ""
	}
}

func countItemsByKB(items []Item) map[string]int {
	counts := map[string]int{}
	for _, it := range items {
		kb := it.KB
		if it.External != nil && it.External.BindingKB != "" {
			kb = it.External.BindingKB
		}
		if kb != "" {
			counts[kb]++
		}
	}
	return counts
}

func recordPerKBCounts(obs *ExecutionObserver, kbs []string, route string, counts map[string]int) {
	if obs == nil {
		return
	}
	for _, kb := range Unique(kbs) {
		n := counts[kb]
		obs.RecordRoute(kb, RouteExecution{Route: route, Status: ExecStatusExecuted, Count: IntPtr(n)})
	}
}

func recordMissingPerKBCounts(obs *ExecutionObserver, kbs []string, route string, counts map[string]int) {
	if obs == nil {
		return
	}
	for _, kb := range Unique(kbs) {
		if obs.HasRoute(kb, route) {
			continue
		}
		n := counts[kb]
		obs.RecordRoute(kb, RouteExecution{Route: route, Status: ExecStatusExecuted, Count: IntPtr(n)})
	}
}

func shouldAttachExecution(action, mode string, q Request, resp Response, runErr error) bool {
	if q.Trace || runErr != nil || resp.Coverage.ExecutionPartial || len(Unique(q.Kbs)) > 1 {
		return true
	}
	switch action {
	case "+ask", "search.semantic", "search.external":
		return true
	}
	return mode != "local"
}

func attachExecution(resp *Response, obs *ExecutionObserver, action, mode string, q Request, runErr error) {
	if resp == nil || obs == nil {
		return
	}
	if !shouldAttachExecution(action, mode, q, *resp, runErr) {
		return
	}
	byKB := obs.ByKB(q.Kbs)
	if len(byKB) > 0 {
		resp.Strategy["by_kb"] = byKB
	}
}
