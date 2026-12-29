package core

import "slices"

// ForOutput 仅在向客户端交付时精简结果。分页、统计归档和服务端诊断保留原始数据。
func (r Response) ForOutput(compact bool) Response {
	if !compact || r.Failure != nil {
		return r
	}
	// 调用方已处理本次请求的 trace。冻结结果可能还带着首次查询的诊断。
	r.Trace = nil
	r.Items = slices.Clone(r.Items)
	for i := range r.Items {
		it := &r.Items[i]
		if it.Ref == "" || it.External != nil {
			continue
		}
		switch it.Kind {
		case "chunk", "wiki", "match", "file":
			// 原始 ref 已固定版本和块身份。保留文件位置、字段、排序来源和截断标记。
			it.ID, it.ChunkID, it.ChunkKey, it.FileHash = "", "", "", ""
			it.Score = 0
			if it.TextAvailable != nil && *it.TextAvailable {
				it.TextAvailable = nil
			}
		}
	}
	// 保留异常路线和跨库诊断，避免把执行失败或缺失记录解释为零命中。
	info := map[string]any{}
	for _, key := range []string{"semantic", "graph", "rerank", "external"} {
		if value, ok := r.Strategy[key]; ok && (value == true || r.Action == "+ask") {
			info[key] = value
		}
	}
	if !r.CacheComplete {
		for _, key := range []string{"cached_members", "selected_total"} {
			if value, ok := r.Strategy[key]; ok {
				info[key] = value
			}
		}
	}
	if byKB, ok := ExtractKBExecutions(r.Strategy); ok {
		for _, entry := range byKB {
			keep := len(byKB) > 1 || r.Coverage.ExecutionPartial || entry.Status == ExecStatusFailed || entry.Status == ExecStatusInsufficientRecord
			for _, route := range entry.Routes {
				keep = keep || route.Status == ExecStatusFailed || route.Status == ExecStatusInsufficientRecord || route.Reason == "pgvector_stale_sqlite_exact"
			}
			if keep {
				info["by_kb"] = byKB
				break
			}
		}
	}
	if s, ok := ExtractScheduleReport(r.Strategy); ok {
		// 步骤中的目标引用和预算配置在诊断模式可见，普通补查保留停止原因与实际用量。
		report := map[string]any{
			"enabled": s.Enabled, "mode": s.Mode, "follow_up_action": s.FollowUpAction,
			"trigger": s.Trigger, "stop_reason": s.StopReason, "stop_detail": s.StopDetail,
			"fallback_to_baseline": s.FallbackToBaseline, "steps_executed": s.StepsExecuted,
			"calls_used": s.CallsUsed, "model_calls_used": s.ModelCallsUsed, "extra_chars_used": s.ExtraCharsUsed,
			"added_candidates": s.AddedCandidates, "promoted_candidates": s.PromotedCandidates,
		}
		if s.NextStep != "" {
			report["next_step"] = s.NextStep
		}
		if s.Readback != nil {
			report["readback"] = s.Readback
		}
		if s.CodeVariantMode != "" {
			report["code_variant_mode"] = s.CodeVariantMode
		}
		info["schedule"] = report
	}
	r.Strategy = info
	return r
}
