package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/BlueSkyXN/XRAG/core"
)

// Diagnose uses only stored execution metadata and the explicitly selected
// current document. It does not rerun a query or call a model.
func (s *Store) Diagnose(ctx context.Context, p Principal, id, kb, path, anchor string) (map[string]any, error) {
	rs, e := s.Queries(ctx, p, id)
	if e != nil {
		return nil, e
	}
	if len(rs) != 1 {
		return nil, core.Err("RESULT_EXPIRED", "query record unavailable", 410)
	}
	r := rs[0]
	if !core.Subset([]string{kb}, r.KBs) {
		return nil, core.Err("PERMISSION_DENIED", "target KB was not in the recorded query", 403)
	}
	if _, e = core.CleanPath(path); e != nil {
		return nil, e
	}
	if len(anchor) > 2000 {
		return nil, core.Err("INVALID_ARGUMENT", "anchor too long", 400)
	}

	kbExec, hasKBExec := core.ExtractKBExecution(r.Response.Strategy, kb)
	if !hasKBExec {
		kbExec = core.KBExecution{
			KB:     kb,
			Status: core.ExecStatusInsufficientRecord,
			Note:   "recorded query has no per-KB execution summary; absent stage IDs or routes do not prove no match",
		}
	}
	routeByName := map[string]core.RouteExecution{}
	for _, rt := range kbExec.Routes {
		routeByName[rt.Route] = rt
	}

	notes := []string{
		"Missing stage IDs do not prove exclusion when the saved trace is partial or lacks stage IDs. Current document status is not retroactive proof of its state at query time.",
	}
	if !hasKBExec {
		notes = append(notes, "Per-KB execution record is absent (insufficient_record); route execution cannot be inferred from missing trace stages.")
	}

	out := map[string]any{
		"query_id":               id,
		"kb":                     kb,
		"path":                   path,
		"reran_query":            false,
		"model_calls":            0,
		"historical_execution":   true,
		"current_document_check": true,
		"execution_status":       kbExec.Status,
		"kb_execution":           kbExec,
		"routes":                 kbExec.Routes,
		"execution_partial":      r.Response.Coverage.ExecutionPartial,
		"notes":                  notes,
	}
	if len(kbExec.Capabilities) > 0 {
		out["kb_capabilities"] = kbExec.Capabilities
	}
	if r.Response.Failure != nil {
		out["query_failure"] = r.Response.Failure
	}

	ref, er := s.CurrentReference(ctx, kb, path)
	if er != nil {
		if core.AsError(er).Code == "REF_GONE" {
			out["publication"] = "not_currently_published"
			return out, nil
		}
		return out, er
	}
	doc, _, _, er := s.Read(ctx, ref)
	if er != nil {
		return nil, er
	}
	out["publication"] = "published"
	out["current_edition"] = doc.Edition
	out["anchor_present"] = anchor == "" || strings.Contains(doc.Body, anchor)
	matches, er := core.MatchesFilters(core.Chunk{KB: kb, Path: path, Title: doc.Title, Fields: doc.Fields}, r.Request.Filters)
	if er != nil {
		return nil, er
	}
	out["current_filter_match"] = matches
	out["saved_scope"] = "not_used"
	if r.Request.Within != "" {
		out["saved_scope"] = "requires_saved_handle; not inferred from current document"
	}
	visible := false
	historical := false
	ids := map[string]bool{}
	for _, c := range doc.Chunks {
		ids[c.ID] = true
	}
	for _, it := range r.Response.Items {
		if it.KB == kb && it.Path == path {
			visible = true
			if it.Edition != doc.Edition {
				historical = true
			}
			ids[it.ChunkID] = true
		}
	}
	out["returned_on_recorded_page"] = visible
	out["returned_version_differs_from_current"] = historical

	stages := []map[string]any{}
	for _, st := range r.Response.Trace {
		hit := false
		for _, cid := range st.IDs {
			hit = hit || ids[cid]
		}
		stageExec := stageExecutionStatus(st, routeByName)
		idsComplete := stageRecordsIDs(st.Stage) && len(st.IDs) == st.Count
		status := core.ExecStatusInsufficientRecord
		switch {
		case hit:
			status = "observed"
		case stageExec == core.ExecStatusSkipped:
			status = core.ExecStatusSkipped
		case stageExec == core.ExecStatusFailed:
			status = core.ExecStatusFailed
		case visible && idsComplete && st.Count > 0 && !historical && stageExec == core.ExecStatusExecuted:
			status = "not_observed_in_recorded_stage"
		default:
			status = core.ExecStatusInsufficientRecord
		}
		stages = append(stages, map[string]any{
			"stage":            st.Stage,
			"status":           status,
			"execution_status": stageExec,
			"stage_count":      st.Count,
			"recorded_ids":     len(st.IDs),
			"ids_complete":     idsComplete,
			"note":             st.Note,
		})
	}
	out["stages"] = stages

	out["next_step"] = diagnoseNextStep(matches, anchor, doc.Body, visible, kbExec, hasKBExec, r.Response.Failure)
	return out, nil
}

func stageRouteName(stage string) string {
	switch stage {
	case "keyword", "keyword_candidate_window", "index_match":
		return "keyword"
	case "semantic":
		return "semantic"
	case "graph_supplement", "graph_frontier":
		return "graph"
	case "external":
		return "external"
	case "rerank":
		return "rerank"
	default:
		return ""
	}
}

func stageRecordsIDs(stage string) bool {
	switch stage {
	case "keyword", "semantic", "fusion", "exact_name", "exact_code_heading", "rerank", "per_file":
		return true
	default:
		return false
	}
}

func stageExecutionStatus(st core.Step, routes map[string]core.RouteExecution) string {
	if route := stageRouteName(st.Stage); route != "" {
		if rec, ok := routes[route]; ok && rec.Status != "" {
			return rec.Status
		}
	}
	if st.Status != "" {
		return st.Status
	}
	if st.Stage == "error" {
		return core.ExecStatusFailed
	}
	return core.ExecStatusInsufficientRecord
}

func diagnoseNextStep(matches bool, anchor, body string, visible bool, kbExec core.KBExecution, hasKBExec bool, failure *core.Error) string {
	if !matches {
		return "The current file does not match the request filters. Check whether those filters match the intended task."
	}
	if anchor != "" && !strings.Contains(body, anchor) {
		return "Expected text is absent from the current published version; inspect the source and latest build."
	}
	if kbExec.Status == core.ExecStatusFailed {
		for _, rt := range kbExec.Routes {
			if rt.Status == core.ExecStatusFailed {
				if rt.Code != "" {
					return fmt.Sprintf("Route %s failed for KB %s (%s); check provider configuration or retry instead of assuming no match.", rt.Route, kbExec.KB, rt.Code)
				}
				return fmt.Sprintf("Route %s failed for KB %s; check provider configuration or retry instead of assuming no match.", rt.Route, kbExec.KB)
			}
		}
		if failure != nil {
			return fmt.Sprintf("Query failed (%s); do not treat the missing result as no match.", failure.Code)
		}
	}
	if visible {
		return "The file was returned on the recorded page; inspect the cited range and any output truncation."
	}
	if !hasKBExec || kbExec.Status == core.ExecStatusInsufficientRecord {
		return "Recorded execution metadata is insufficient for this KB; do not infer no match from absent stage IDs."
	}
	for _, rt := range kbExec.Routes {
		if rt.Status == core.ExecStatusSkipped && (rt.Reason == "explicit_off" || rt.Reason == "not_configured" || rt.Reason == "no_vector_projection") {
			return fmt.Sprintf("Route %s was skipped for KB %s (%s); inspect active routes or rerun with the required capability.", rt.Route, kbExec.KB, rt.Reason)
		}
	}
	return "Compare this query with a human-maintained expected case; unrecorded stages remain insufficient_record."
}
