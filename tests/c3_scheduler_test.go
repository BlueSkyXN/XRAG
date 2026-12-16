package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/contracts"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/cli"
	"github.com/BlueSkyXN/XRAG/internal/server"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func boolP(v bool) *bool { return &v }
func intP(v int) *int    { return &v }

// TestC3BoundedSchedulingServerAndLocal verifies R12/T12 across both Server (SQLite
// FTS5 + compact projection + B3 pushdown) and Local modes:
// - default OFF baseline reproducibility
// - bounded code/ID variant supplement (C1 + PRD D4 homograph guard)
// - bounded same-version contextual readback (C2 + v1->v2 historical isolation)
// - every required stop/guard scenario: no_new_evidence, ambiguous, budget_exhausted,
//   model_disabled, out_of_scope (partial within, empty scope, KB boundary, local SCOPE_CHANGED),
//   and loop/max-1-step guard.
func TestC3BoundedSchedulingServerAndLocal(t *testing.T) {
	logGapV1 := `---
title: "现场案例：运行记录中断"
---
# 现场案例：运行记录中断

## 现象
设备连续运行约两周后，后台再也看不到新的运行记录，但设备本身工作正常。

## 原因
写入队列被长期占满，后续条目全部被丢弃；队列满时设备只上报一次告警。

## 处理
清理存储空间并调低采样频率后，运行记录恢复。
`
	logGapV2 := strings.Replace(logGapV1, "写入队列被长期占满", "新版改写原因：磁盘自动休眠", 1)

	docs := map[string]string{
		"codes/errors.md": `---
title: "采集网关错误码"
---
# 采集网关错误码

## E203
E203 表示日志写入队列已满，新的记录会被丢弃。

## E2030
E2030 表示远程采集服务握手失败，和 E203 无关。

## E2031
E2031 表示采集证书已过期。

## E-417
E-417 是旧版固件的编号写法，表示时钟同步失败。
`,
		"codes/legacy-scan.md": `---
title: "旧手册扫描件摘录"
---
# 旧手册扫描件摘录

扫描件把错误码写成全角字符：Ｅ２０３ 出现时表示缓冲区已满，需要清理旧日志。
`,
		"codes/homograph.md": `---
title: "同形异义编号样本"
---
# 同形异义编号样本

## 硬件模块 M-10
模块 M-10 用于采集网关的电源隔离。

## 扫描件模块 Ｍ－１０
扫描件把模块写成全角 Ｍ－１０，与电源隔离模块相同。

## 机械螺栓 M10
紧固件 M10 为公制十毫米螺栓，与电源模块无关。
`,
		"codes/long-negatives.md": `---
title: "长编号干扰样本"
---
# 长编号干扰样本

仅含长编号：XE203 E203A E203_1 PRE_E203 E203-1 E203.1 v1.E203 E203E203 Ｅ２０３０ E-417-2 2025-E-417。
`,
		"cases/log-gap.md": logGapV1,
		"cases/restricted.md": `---
title: "受限分段文档"
---
# 受限分段文档

## 现象
受限案例的现象线索：采样延迟突然升高。

## 原因
受限内部原因SECRET99：仅授权全文件范围时才可阅读。
`,
		"cases/single-phen.md": `---
title: "无邻段原因样本"
---
# 无邻段原因样本

## 现象
独立孤立现象：指示灯偶尔闪烁一下。
`,
		"cases/ambig-a.md": `---
title: "歧义案例甲"
---
# 歧义案例甲

## 现象
未知闪烁告警码频繁出现，界面卡顿无法刷新。

## 原因
歧义原因甲：通道一拥塞。
`,
		"cases/ambig-b.md": `---
title: "歧义案例乙"
---
# 歧义案例乙

## 现象
未知闪烁告警码频繁出现，界面卡顿无法刷新。

## 原因
歧义原因乙：通道二拥塞。
`,
	}

	s, srvEngine := setup(t)
	must(t, s.CreateKB(ctx, "other", "Other KB"))
	pubInKB(t, s, "other", "other-secret.md", "# Other KB Secret\n\n跨库隔离样本：Ｅ２０３ 与 E-417 仅存于 other 库。\n", nil, nil)

	localRoot := t.TempDir()
	for rel, content := range docs {
		pub(t, s, rel, content)
		full := filepath.Join(localRoot, filepath.FromSlash(rel))
		must(t, os.MkdirAll(filepath.Dir(full), 0755))
		must(t, os.WriteFile(full, []byte(content), 0600))
	}
	localRepo := &adapters.Local{Root: localRoot, Origin: "local-c3", KB: "demo", CacheDir: t.TempDir()}
	localEngine := &core.Engine{Repo: localRepo, Mode: "local"}

	engines := []struct {
		name   string
		engine *core.Engine
	}{
		{name: "server", engine: srvEngine},
		{name: "local", engine: localEngine},
	}

	for _, tc := range engines {
		t.Run(tc.name, func(t *testing.T) {
			eng := tc.engine

			// 1. Default OFF equivalence: schedule omitted vs schedule=false match identically with NO strategy.schedule.
			baseOmitted := run(t, eng, "+ask", core.Request{Q: "为什么后台看不到新的运行记录", Limit: 5, Trace: true})
			baseExplicitOff := run(t, eng, "+ask", core.Request{Q: "为什么后台看不到新的运行记录", Limit: 5, Trace: true, Schedule: boolP(false)})
			if _, exists := baseOmitted.Strategy["schedule"]; exists {
				t.Fatalf("default +ask must not emit strategy.schedule: %+v", baseOmitted.Strategy)
			}
			if _, exists := baseExplicitOff.Strategy["schedule"]; exists {
				t.Fatalf("schedule=false +ask must not emit strategy.schedule: %+v", baseExplicitOff.Strategy)
			}
			if !reflect.DeepEqual(extractIDs(baseOmitted.Items), extractIDs(baseExplicitOff.Items)) {
				t.Fatalf("schedule omitted vs false diverged: %v vs %v", extractIDs(baseOmitted.Items), extractIDs(baseExplicitOff.Items))
			}

			// 2. Positive C1 code variant (exact miss -> fullwidth_and_hyphen): E417 recovers & promotes ## E-417 to rank 1.
			e417Base := run(t, eng, "+ask", core.Request{Q: "E417 是什么错误", Limit: 5, Trace: true})
			e417Sched := run(t, eng, "+ask", core.Request{Q: "E417 是什么错误", Limit: 5, Trace: true, Schedule: boolP(true)})
			rep, ok := core.ExtractScheduleReport(e417Sched.Strategy)
			if !ok || !rep.Enabled || rep.StopReason != core.ScheduleStopCompleted || rep.FollowUpAction != core.ScheduleActionCodeVariant {
				t.Fatalf("E417 schedule report = %+v (ok=%v)", rep, ok)
			}
			if rep.StepsExecuted != 1 || rep.ModelCallsUsed != 0 || rep.CodeVariantMode != "fullwidth_and_hyphen" {
				t.Fatalf("unexpected E417 schedule execution metrics: %+v", rep)
			}
			if e417Sched.Returned == 0 || !strings.Contains(e417Sched.Items[0].Text, "E-417 是旧版固件的编号写法") {
				t.Fatalf("expected E-417 promoted to rank 1, baseline top=%q scheduled top=%+v", firstText(e417Base.Items), e417Sched.Items)
			}
			// Must NOT match long negative E-417-2 or 2025-E-417, and must NOT cross into "other" KB.
			for _, it := range e417Sched.Items {
				if it.KB != "demo" {
					t.Fatalf("KB boundary violated: got %q", it.KB)
				}
				if it.Path == "codes/long-negatives.md" {
					t.Fatalf("long negative code leaked into results: %+v", it)
				}
			}

			// Explicit allow_hyphen_variants=false on E417 stays hyphen-strict -> no_new_evidence.
			e417Strict := run(t, eng, "+ask", core.Request{
				Q:              "E417 是什么错误",
				Limit:          5,
				Schedule:       boolP(true),
				ScheduleBudget: &core.ScheduleBudget{AllowHyphenVariants: boolP(false)},
			})
			repStrict, _ := core.ExtractScheduleReport(e417Strict.Strategy)
			if repStrict.StopReason != core.ScheduleStopNoNewEvidence || repStrict.CodeVariantMode != "fullwidth_only" {
				t.Fatalf("expected strict no_new_evidence for E417 with allow_hyphen_variants=false, got %+v", repStrict)
			}

			// 3. Positive C1 fullwidth supplement: E203 keeps errors.md at rank 1 and supplements/promotes legacy-scan.md (Ｅ２０３).
			e203Sched := run(t, eng, "+ask", core.Request{Q: "E203 含义", Limit: 5, Trace: true, Schedule: boolP(true)})
			rep203, _ := core.ExtractScheduleReport(e203Sched.Strategy)
			if rep203.StopReason != core.ScheduleStopCompleted || rep203.CodeVariantMode != "fullwidth_only" || rep203.AddedCandidates < 1 {
				t.Fatalf("expected E203 fullwidth supplement added>=1, got %+v", rep203)
			}
			// Also check when legacy-scan.md was already in baseline (via "错误") and gets promoted right after exact E203.
			e203Promo := run(t, eng, "+ask", core.Request{Q: "E203 是什么错误", Limit: 5, Trace: true, Schedule: boolP(true)})
			rep203Promo, _ := core.ExtractScheduleReport(e203Promo.Strategy)
			if rep203Promo.StopReason != core.ScheduleStopCompleted || (rep203Promo.AddedCandidates+rep203Promo.PromotedCandidates) < 1 {
				t.Fatalf("expected E203 fullwidth promote/add completed, got %+v", rep203Promo)
			}
			if e203Sched.Items[0].Path != "codes/errors.md" || !strings.Contains(e203Sched.Items[0].Text, "E203 表示日志写入队列已满") {
				t.Fatalf("expected exact E203 kept at rank 1, got %+v", e203Sched.Items[0])
			}
			foundLegacy := false
			for _, it := range e203Sched.Items {
				if it.KB != "demo" {
					t.Fatalf("KB boundary violated on E203: %+v", it)
				}
				if it.Path == "codes/long-negatives.md" && sliceContains(it.Routes, "c3_code_variant") {
					t.Fatalf("extended long ID falsely matched by c3_code_variant on E203: %+v", it)
				}
				if it.Path == "codes/legacy-scan.md" && strings.Contains(it.Text, "Ｅ２０３") {
					foundLegacy = true
				}
			}
			if !foundLegacy {
				t.Fatalf("expected legacy-scan.md (Ｅ２０３) supplemented in %+v", e203Sched.Items)
			}

			// 4. PRD D4 homograph protection: M-10 (exact hit exists) uses fullwidth_only -> recovers Ｍ－１０ and EXCLUDES M10 bolt!
			m10Sched := run(t, eng, "+ask", core.Request{Q: "M-10", Limit: 5, Schedule: boolP(true)})
			repM10, _ := core.ExtractScheduleReport(m10Sched.Strategy)
			if repM10.CodeVariantMode != "fullwidth_only" || repM10.StopReason != core.ScheduleStopCompleted || repM10.AddedCandidates < 1 {
				t.Fatalf("expected M-10 fullwidth_only completed with added>=1, got %+v", repM10)
			}
			hasFWModule := false
			for _, it := range m10Sched.Items {
				if strings.Contains(it.Text, "Ｍ－１０") {
					hasFWModule = true
				}
				if strings.Contains(it.Text, "公制十毫米螺栓") {
					t.Fatalf("homograph M10 bolt falsely returned for M-10 query: %+v", it)
				}
			}
			if !hasFWModule {
				t.Fatalf("expected fullwidth Ｍ－１０ recovered for M-10 query, got %+v", m10Sched.Items)
			}
			// Explicit allow_hyphen_variants=true override recovers M10 too (demonstrating D4 opt-in knob).
			m10Loose := run(t, eng, "+ask", core.Request{
				Q:              "M-10",
				Limit:          5,
				Schedule:       boolP(true),
				ScheduleBudget: &core.ScheduleBudget{AllowHyphenVariants: boolP(true)},
			})
			repM10Loose, _ := core.ExtractScheduleReport(m10Loose.Strategy)
			if repM10Loose.CodeVariantMode != "fullwidth_and_hyphen" || repM10Loose.StopReason != core.ScheduleStopCompleted {
				t.Fatalf("expected M-10 explicit allow_hyphen_variants=true completed, got %+v", repM10Loose)
			}
			hasBolt := false
			for _, it := range m10Loose.Items {
				if strings.Contains(it.Text, "公制十毫米螺栓") {
					hasBolt = true
				}
			}
			if !hasBolt {
				t.Fatalf("expected explicit allow_hyphen_variants=true to include M10, got %+v", m10Loose.Items)
			}

			// 5. Positive C2 contextual readback: fuzzy-02 recovers ## 原因 at rank 2 without duplicating raw text in strategy.
			if strings.Contains(firstText(baseOmitted.Items), "写入队列被长期占满") {
				t.Fatalf("fixture sanity: baseline fuzzy-02 should land on phenomenon only")
			}
			fuzzySched := run(t, eng, "+ask", core.Request{Q: "为什么后台看不到新的运行记录", Limit: 5, Trace: true, Schedule: boolP(true)})
			repFuzzy, ok := core.ExtractScheduleReport(fuzzySched.Strategy)
			if !ok || repFuzzy.StopReason != core.ScheduleStopCompleted || repFuzzy.FollowUpAction != core.ScheduleActionContextReadback {
				t.Fatalf("fuzzy-02 schedule report = %+v", repFuzzy)
			}
			if repFuzzy.StepsExecuted != 1 || repFuzzy.CallsUsed != 1 || repFuzzy.ModelCallsUsed != 0 || repFuzzy.ExtraCharsUsed <= 0 || repFuzzy.AddedCandidates != 1 {
				t.Fatalf("unexpected fuzzy-02 schedule stats: %+v", repFuzzy)
			}
			if len(fuzzySched.Items) < 2 || !strings.Contains(fuzzySched.Items[1].Text, "写入队列被长期占满") || !sliceContains(fuzzySched.Items[1].Routes, "c3_context_readback") {
				t.Fatalf("expected cause chunk at rank 2, got %+v", fuzzySched.Items)
			}
			// SPEC §6.2: strategy must NOT duplicate unnecessary raw document text.
			if strings.Contains(core.JSON(fuzzySched.Strategy), "写入队列被长期占满") {
				t.Fatalf("strategy must not embed raw document body text: %s", core.JSON(fuzzySched.Strategy))
			}
			// Trace must record schedule_decision and schedule_followup cleanly.
			hasDecision, hasFollowup := false, false
			for _, st := range fuzzySched.Trace {
				if st.Stage == "schedule_decision" && st.Status == core.ExecStatusExecuted {
					hasDecision = true
				}
				if st.Stage == "schedule_followup" && st.Status == core.ExecStatusExecuted {
					hasFollowup = true
				}
			}
			if !hasDecision || !hasFollowup {
				t.Fatalf("expected schedule_decision & schedule_followup trace steps, got %+v", fuzzySched.Trace)
			}

			// 6. Stop scenario: no_new_evidence (both code variant miss & single-chunk phenomenon).
			e9999 := run(t, eng, "+ask", core.Request{Q: "E9999 是什么错误", Limit: 5, Schedule: boolP(true)})
			rep9999, _ := core.ExtractScheduleReport(e9999.Strategy)
			if rep9999.StopReason != core.ScheduleStopNoNewEvidence || rep9999.StepsExecuted != 1 || !rep9999.FallbackToBaseline {
				t.Fatalf("E9999 expected no_new_evidence, got %+v", rep9999)
			}
			singlePhen := run(t, eng, "+ask", core.Request{Q: "为什么指示灯偶尔闪烁一下", Limit: 5, Schedule: boolP(true)})
			repSingle, _ := core.ExtractScheduleReport(singlePhen.Strategy)
			if repSingle.StopReason != core.ScheduleStopNoNewEvidence || !repSingle.FallbackToBaseline {
				t.Fatalf("single-chunk phenomenon expected no_new_evidence, got %+v", repSingle)
			}

			// 7. Stop scenario: ambiguous (multi-code AND tied cross-file phenomenon hits).
			multiCode := run(t, eng, "+ask", core.Request{Q: "E203 和 E417 的区别", Limit: 5, Schedule: boolP(true)})
			repMulti, _ := core.ExtractScheduleReport(multiCode.Strategy)
			if repMulti.StopReason != core.ScheduleStopAmbiguous || repMulti.CallsUsed != 0 || repMulti.StepsExecuted != 0 {
				t.Fatalf("multi-code expected ambiguous with 0 calls, got %+v", repMulti)
			}
			ambigPhen := run(t, eng, "+ask", core.Request{Q: "为什么未知闪烁告警码频繁出现界面卡顿无法刷新", Limit: 5, Schedule: boolP(true)})
			repAmbig, _ := core.ExtractScheduleReport(ambigPhen.Strategy)
			if repAmbig.StopReason != core.ScheduleStopAmbiguous || repAmbig.CallsUsed != 0 || repAmbig.StepsExecuted != 0 {
				t.Fatalf("tied cross-file phenomenon expected ambiguous with 0 calls, got %+v (items=%+v)", repAmbig, ambigPhen.Items)
			}

			// 8. Stop scenario: budget_exhausted (max_steps=0, max_calls=0, max_chars=5, per_file=1).
			for _, btc := range []struct {
				name   string
				req    core.Request
			}{
				{"max_steps_0", core.Request{Q: "为什么后台看不到新的运行记录", Limit: 5, Schedule: boolP(true), ScheduleBudget: &core.ScheduleBudget{MaxSteps: intP(0)}}},
				{"max_calls_0", core.Request{Q: "E417 是什么错误", Limit: 5, Schedule: boolP(true), ScheduleBudget: &core.ScheduleBudget{MaxCalls: intP(0)}}},
				{"max_chars_small", core.Request{Q: "为什么后台看不到新的运行记录", Limit: 5, Schedule: boolP(true), ScheduleBudget: &core.ScheduleBudget{MaxChars: intP(5)}}},
				{"per_file_1", core.Request{Q: "为什么后台看不到新的运行记录", Limit: 5, PerFile: 1, Schedule: boolP(true)}},
			} {
				r := run(t, eng, "+ask", btc.req)
				sr, _ := core.ExtractScheduleReport(r.Strategy)
				if sr.StopReason != core.ScheduleStopBudgetExhausted || !sr.FallbackToBaseline {
					t.Fatalf("%s: expected budget_exhausted fallback, got %+v", btc.name, sr)
				}
			}

			// 9. Stop scenario: out_of_scope (partial-chunk within handle MUST NOT expose SECRET99; empty filter scope).
			partialKW := run(t, eng, "search.keyword", core.Request{Q: "现象线索", SaveScope: "required"})
			if partialKW.Handle == "" || partialKW.Returned != 1 {
				t.Fatalf("expected 1-chunk handle, got %+v", partialKW)
			}
			partialAsk := run(t, eng, "+ask", core.Request{Q: "为什么采样延迟突然升高", Within: partialKW.Handle, Limit: 5, Schedule: boolP(true)})
			repPartial, _ := core.ExtractScheduleReport(partialAsk.Strategy)
			if repPartial.StopReason != core.ScheduleStopOutOfScope || repPartial.StopDetail != "partial_chunk_within_scope" || repPartial.CallsUsed != 0 || repPartial.StepsExecuted != 0 {
				t.Fatalf("partial-chunk within must stop out_of_scope with 0 calls, got %+v", repPartial)
			}
			for _, it := range partialAsk.Items {
				if strings.Contains(it.Text, "SECRET99") {
					t.Fatalf("partial-chunk within leaked SECRET99: %+v", it)
				}
			}
			// Contrast: whole-file within handle verifies unit=files and succeeds safely!
			wholeTree := run(t, eng, "files.tree", core.Request{
				Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "cases/restricted.md"}},
				SaveScope: "required",
			})
			wholeAsk := run(t, eng, "+ask", core.Request{Q: "为什么采样延迟突然升高", Within: wholeTree.Handle, Limit: 5, Schedule: boolP(true)})
			repWhole, _ := core.ExtractScheduleReport(wholeAsk.Strategy)
			if repWhole.StopReason != core.ScheduleStopCompleted || len(wholeAsk.Items) < 2 || !strings.Contains(wholeAsk.Items[1].Text, "SECRET99") {
				t.Fatalf("whole-file within should allow verified readback, got rep=%+v items=%+v", repWhole, wholeAsk.Items)
			}

			// Empty allowed scope stops out_of_scope and never widens.
			emptyScope := run(t, eng, "+ask", core.Request{
				Q:        "E417 是什么错误",
				Filters:  []core.Filter{{Field: "path", Op: "eq", Value: "cases/does-not-exist.md"}},
				Schedule: boolP(true),
			})
			repEmpty, _ := core.ExtractScheduleReport(emptyScope.Strategy)
			if emptyScope.Returned != 0 || repEmpty.StopReason != core.ScheduleStopOutOfScope || repEmpty.CallsUsed != 0 {
				t.Fatalf("empty scope must stop out_of_scope with 0 results, got returned=%d rep=%+v", emptyScope.Returned, repEmpty)
			}

			// 10. Stop scenario: model_disabled (0-hit natural language query with semantic=false / unconfigured).
			zeroNL := run(t, eng, "+ask", core.Request{Q: "为什么量子纠缠坍缩", Semantic: boolP(false), Schedule: boolP(true)})
			repMD, _ := core.ExtractScheduleReport(zeroNL.Strategy)
			if repMD.StopReason != core.ScheduleStopModelDisabled || repMD.ModelCallsUsed != 0 || repMD.CallsUsed != 0 || zeroNL.Returned != 0 {
				t.Fatalf("expected model_disabled on 0-hit semantic=false query, got returned=%d rep=%+v", zeroNL.Returned, repMD)
			}

			// 11. Non-regression: require_complete=true refused early; search.keyword exact count untouched.
			_, err := eng.Run(ctx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "E417", RequireComplete: true, Schedule: boolP(true)}, "owner")
			code(t, err, "INCOMPLETE_RESULT")
			kwExact := run(t, eng, "search.keyword", core.Request{Q: "E203", RequireComplete: true})
			if !kwExact.Total.CalculationComplete || kwExact.Total.Accuracy != "exact" || kwExact.Total.Value == nil || *kwExact.Total.Value < 1 {
				t.Fatalf("search.keyword exact count regressed: %+v", kwExact.Total)
			}
		})
	}

	// 12. Server same-version historical isolation: pin whole-file handle on v1, publish v2,
	//     run +ask(within=v1Handle, schedule=true) -> readback MUST stay on v1 (freshness=historical, zero v2 leak).
	t.Run("server_same_version_historical_readback_isolation", func(t *testing.T) {
		wholeV1 := run(t, srvEngine, "files.tree", core.Request{
			Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "cases/log-gap.md"}},
			SaveScope: "required",
		})
		pub(t, s, "cases/log-gap.md", logGapV2)

		histAsk := run(t, srvEngine, "+ask", core.Request{
			Q:        "为什么后台看不到新的运行记录",
			Within:   wholeV1.Handle,
			Limit:    5,
			Schedule: boolP(true),
		})
		rep, _ := core.ExtractScheduleReport(histAsk.Strategy)
		if rep.StopReason != core.ScheduleStopCompleted || rep.Readback == nil || rep.Readback.Freshness != "historical" {
			t.Fatalf("expected historical same-version readback, got %+v", rep)
		}
		if len(histAsk.Items) < 2 || !strings.Contains(histAsk.Items[1].Text, "写入队列被长期占满") {
			t.Fatalf("expected v1 cause text in historical readback, got %+v", histAsk.Items)
		}
		for _, it := range histAsk.Items {
			if strings.Contains(it.Text, "磁盘自动休眠") {
				t.Fatalf("v2 text leaked into v1 historical readback: %+v", it)
			}
		}
	})

	// 13. Local file modification invalidates saved handle with SCOPE_CHANGED cleanly.
	t.Run("local_file_change_rejects_stale_scope", func(t *testing.T) {
		wholeLoc, err := localEngine.Run(ctx, "files.tree", core.Request{
			Kbs:       []string{"demo"},
			Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "cases/log-gap.md"}},
			SaveScope: "required",
		}, "owner")
		must(t, err)
		must(t, os.WriteFile(filepath.Join(localRoot, "cases", "log-gap.md"), []byte(logGapV2), 0600))
		_, err = localEngine.Run(ctx, "+ask", core.Request{
			Kbs:      []string{"demo"},
			Q:        "为什么后台看不到新的运行记录",
			Within:   wholeLoc.Handle,
			Schedule: boolP(true),
		}, "owner")
		code(t, err, "SCOPE_CHANGED")
	})
}

// TestC3ModelDisabledA1A3DiagnoseAndEntrypoints verifies:
// - model_disabled guarantees 0 embedding and 0 rerank calls on real HTTP mock endpoints
// - A1 501-distractor scoped recall + B3 pushdown + C3 schedule=true
// - A3 cross-KB rerank preflight still invokes 0 rerank calls when schedule=true
// - Diagnose compatibility on recorded scheduled queries
// - HTTP MCP, stdio MCP, Server HTTP, and CLI (--schedule & --data) end-to-end
// - contracts/response.schema.json validation on scheduled responses
func TestC3ModelDisabledA1A3DiagnoseAndEntrypoints(t *testing.T) {
	var embedCalls atomic.Int32
	var rerankCalls atomic.Int32
	mockModels := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/embeddings"):
			embedCalls.Add(1)
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			data := make([]map[string]any, 0, len(req.Input))
			for i := range req.Input {
				data = append(data, map[string]any{"index": i, "embedding": []float64{1, 0}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "usage": map[string]any{"prompt_tokens": 2, "total_tokens": 2}})
		case strings.HasSuffix(r.URL.Path, "/rerank"):
			rerankCalls.Add(1)
			var req struct {
				Documents []string `json:"documents"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			res := make([]map[string]any, 0, len(req.Documents))
			for i := range req.Documents {
				res = append(res, map[string]any{"index": i, "relevance_score": float64(len(req.Documents)-i) / float64(len(req.Documents)+1)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": res})
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockModels.Close()

	s, _ := setup(t)
	must(t, s.CreateKB(ctx, "no_rerank", "KB without rerank"))
	embedEp := adapters.Endpoint{URL: mockModels.URL, Model: "embed-c3", Dimension: 2, Revision: "v1"}
	rerankEp := adapters.Endpoint{URL: mockModels.URL, Model: "rerank-c3"}

	logGap := "---\ntitle: \"现场案例：运行记录中断\"\n---\n# 现场案例：运行记录中断\n\n## 现象\n设备连续运行约两周后，后台再也看不到新的运行记录，但设备本身工作正常。\n\n## 原因\n写入队列被长期占满，后续条目全部被丢弃。\n\n## 处理\n清理存储空间并调低采样频率后，运行记录恢复。\n"
	errorsDoc := "---\ntitle: \"采集网关错误码\"\n---\n# 采集网关错误码\n\n## E203\nE203 表示日志写入队列已满。\n\n## E-417\nE-417 是旧版固件的编号写法，表示时钟同步失败。\n"
	legacyDoc := "---\ntitle: \"旧手册扫描件\"\n---\n# 旧手册扫描件\n\n扫描件记录：Ｅ２０３ 出现时表示缓冲区已满。\n"

	pubInKB(t, s, "demo", "cases/log-gap.md", logGap, &embedEp, []float64{1, 0})
	pubInKB(t, s, "demo", "codes/errors.md", errorsDoc, &embedEp, []float64{1, 0})
	pubInKB(t, s, "demo", "codes/legacy-scan.md", legacyDoc, &embedEp, []float64{1, 0})
	pubInKB(t, s, "no_rerank", "other.md", "# Other\n\nE203 appears in no_rerank KB.\n", nil, nil)

	// A1 501-distractor fixture alongside goal.md (combined A1 + B3 + C3 check).
	var noise strings.Builder
	noise.WriteString("# Distractors\n\n")
	for i := 0; i < 501; i++ {
		fmt.Fprintf(&noise, "## N%03d\npump42 pump42 pump42 pump42 pump42\n\n", i)
	}
	pubInKB(t, s, "demo", "noise/many.md", noise.String(), &embedEp, []float64{1, 0})
	pubInKB(t, s, "demo", "target/goal.md", "# Goal\n\nUnique low-score hit pump42 with padding "+strings.Repeat("word ", 55)+"and fullwidth Ｅ２０３.\n", &embedEp, []float64{1, 0})

	_, err := s.SetKBSettings(ctx, "demo", store.KBSettings{
		Providers: &adapters.Config{Embedding: &embedEp, Rerank: &rerankEp},
	}, 0)
	must(t, err)

	b := &build.Builder{Store: s}
	key, err := s.CreateKey(ctx, "c3-admin", "admin", []string{"demo", "no_rerank"})
	must(t, err)
	principal, err := s.Authenticate(ctx, key)
	must(t, err)
	app := server.New(s, b, nil)
	ts := httptest.NewServer(app)
	defer ts.Close()

	// 1. model_disabled: semantic=false + schedule=true MUST incur 0 embedding & 0 rerank calls!
	t.Run("semantic_off_zero_model_calls_across_all_followups", func(t *testing.T) {
		embedCalls.Store(0)
		rerankCalls.Store(0)

		for _, payload := range []string{
			`{"kbs":["demo"],"q":"E417 是什么错误","semantic":false,"schedule":true,"trace":true}`,
			`{"kbs":["demo"],"q":"为什么后台看不到新的运行记录","semantic":false,"schedule":true,"trace":true}`,
			`{"kbs":["demo"],"q":"为什么量子纠缠消失","semantic":false,"schedule":true,"trace":true}`,
		} {
			resAny, err := app.Execute(ctx, principal, "+ask", []byte(payload))
			must(t, err)
			resp := resAny.(core.Response)
			sr, ok := core.ExtractScheduleReport(resp.Strategy)
			if !ok || sr.ModelCallsUsed != 0 {
				t.Fatalf("expected 0 model calls in schedule report, got %+v", sr)
			}
			// Validate output strictly conforms to contracts/response.schema.json.
			var asAny any
			must(t, json.Unmarshal([]byte(core.JSON(resp)), &asAny))
			if err := contracts.Validate(contracts.Output(), asAny); err != nil {
				t.Fatalf("response failed response.schema.json validation: %v", err)
			}
		}
		if embedCalls.Load() != 0 || rerankCalls.Load() != 0 {
			t.Fatalf("semantic=false + schedule=true leaked model calls: embed=%d rerank=%d", embedCalls.Load(), rerankCalls.Load())
		}

		// require_complete=true + schedule=true also makes 0 model calls.
		_, err := app.Execute(ctx, principal, "+ask", []byte(`{"kbs":["demo"],"q":"E417","require_complete":true,"schedule":true}`))
		code(t, err, "INCOMPLETE_RESULT")
		if embedCalls.Load() != 0 || rerankCalls.Load() != 0 {
			t.Fatalf("require_complete refusal leaked model calls: embed=%d rerank=%d", embedCalls.Load(), rerankCalls.Load())
		}
	})

	// 2. A1 + B3 + C3 combination: 501 distractors with path eq target/goal.md + schedule=true.
	t.Run("a1_b3_c3_scoped_recall_combination", func(t *testing.T) {
		resAny, err := app.Execute(ctx, principal, "+ask", []byte(`{"kbs":["demo"],"q":"pump42","semantic":false,"schedule":true,"filters":[{"field":"path","op":"eq","value":"target/goal.md"}]}`))
		must(t, err)
		resp := resAny.(core.Response)
		if resp.Returned != 1 || resp.Items[0].Path != "target/goal.md" {
			t.Fatalf("A1+B3+C3 scoped recall failed: %+v", resp.Items)
		}
	})

	// 3. A3 + C3 combination: cross-KB rerank preflight with schedule=true still incurs 0 rerank calls.
	t.Run("a3_rerank_preflight_zero_calls_with_schedule", func(t *testing.T) {
		rerankCalls.Store(0)
		_, err := app.Execute(ctx, principal, "+ask", []byte(`{"kbs":["demo","no_rerank"],"q":"E203","semantic":false,"rerank":true,"schedule":true}`))
		code(t, err, "CAPABILITY_UNAVAILABLE")
		if rerankCalls.Load() != 0 {
			t.Fatalf("A3 rerank preflight violated with schedule=true: rerankCalls=%d", rerankCalls.Load())
		}
	})

	// 4. Diagnose compatibility on recorded scheduled query.
	t.Run("diagnose_records_schedule_stages_cleanly", func(t *testing.T) {
		resAny, err := app.Execute(ctx, principal, "+ask", []byte(`{"kbs":["demo"],"q":"为什么后台看不到新的运行记录","semantic":false,"schedule":true,"trace":true}`))
		must(t, err)
		resp := resAny.(core.Response)
		diag, err := s.Diagnose(ctx, principal, resp.QueryID, "demo", "cases/log-gap.md", "写入队列被长期占满")
		must(t, err)
		if diag["reran_query"] != false || diag["model_calls"] != 0 {
			t.Fatalf("Diagnose must not rerun query or call models: %+v", diag)
		}
		stages := diag["stages"].([]map[string]any)
		foundSchedDecision, foundSchedFollowup := false, false
		for _, st := range stages {
			if st["stage"] == "schedule_decision" && st["execution_status"] == core.ExecStatusExecuted {
				foundSchedDecision = true
			}
			if st["stage"] == "schedule_followup" && st["execution_status"] == core.ExecStatusExecuted {
				foundSchedFollowup = true
			}
		}
		if !foundSchedDecision || !foundSchedFollowup {
			t.Fatalf("Diagnose missing executed schedule stages: %+v", stages)
		}
	})

	// 5. HTTP MCP, stdio MCP (Server + Local), and CLI (--schedule & --data) entrypoints.
	t.Run("http_mcp_stdio_mcp_and_cli_entrypoints", func(t *testing.T) {
		// Verify MCP tools/list advertises schedule & schedule_budget on ask.
		listReq, _ := http.NewRequest("POST", ts.URL+"/mcp?toolsets=core,graph,files,utility", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		listReq.Header.Set("Authorization", "Bearer "+key)
		listReq.Header.Set("Content-Type", "application/json")
		listReq.Header.Set("Accept", "application/json")
		listResp, err := http.DefaultClient.Do(listReq)
		must(t, err)
		defer listResp.Body.Close()
		var listBody struct {
			Result struct {
				Tools []struct {
					Name        string         `json:"name"`
					InputSchema map[string]any `json:"inputSchema"`
				} `json:"tools"`
			} `json:"result"`
		}
		must(t, json.NewDecoder(listResp.Body).Decode(&listBody))
		foundAskSchema := false
		for _, tool := range listBody.Result.Tools {
			if tool.Name == "ask" {
				props := tool.InputSchema["properties"].(map[string]any)
				if _, ok := props["schedule"]; !ok {
					t.Fatal("MCP ask tool schema missing schedule property")
				}
				if _, ok := props["schedule_budget"]; !ok {
					t.Fatal("MCP ask tool schema missing schedule_budget property")
				}
				foundAskSchema = true
			}
		}
		if !foundAskSchema {
			t.Fatal("ask tool not found in MCP tools/list")
		}

		// HTTP MCP call with schedule=true.
		httpObj := mcpToolStructured(t, runHTTPMCPCall(t, ts.URL, key, "ask", map[string]any{
			"kbs":      []string{"demo"},
			"q":        "为什么后台看不到新的运行记录",
			"semantic": false,
			"schedule": true,
			"trace":    true,
		}))
		httpSR, ok := core.ExtractScheduleReport(httpObj["strategy"].(map[string]any))
		if !ok || httpSR.StopReason != core.ScheduleStopCompleted || httpSR.AddedCandidates != 1 {
			t.Fatalf("HTTP MCP schedule failed: %+v", httpSR)
		}
		// HTTP MCP rejects invalid schedule_budget (max_steps=2).
		if errCode := mcpToolErrorCode(t, runHTTPMCPCall(t, ts.URL, key, "ask", map[string]any{
			"kbs":             []string{"demo"},
			"q":               "E203",
			"schedule":        true,
			"schedule_budget": map[string]any{"max_steps": 2},
		})); errCode != "INVALID_ARGUMENT" {
			t.Fatalf("HTTP MCP expected INVALID_ARGUMENT for max_steps=2, got %q", errCode)
		}

		// stdio MCP (server profile) + stdio MCP (local directory) + CLI --schedule.
		keyFile := filepath.Join(t.TempDir(), "api.key")
		must(t, os.WriteFile(keyFile, []byte(key), 0600))
		cfgFile := filepath.Join(t.TempDir(), "client.json")
		cliBase := []string{"--config", cfgFile, "--server", ts.URL, "--key-file", keyFile, "--kb", "demo"}

		stdioSrvObj := mcpToolStructured(t, runStdioMCPCall(t, cliBase, "ask", map[string]any{
			"kbs":      []string{"demo"},
			"q":        "E417 是什么错误",
			"semantic": false,
			"schedule": true,
		}))
		stdioSrvSR, ok := core.ExtractScheduleReport(stdioSrvObj["strategy"].(map[string]any))
		if !ok || stdioSrvSR.StopReason != core.ScheduleStopCompleted || stdioSrvSR.FollowUpAction != core.ScheduleActionCodeVariant {
			t.Fatalf("stdio MCP (server) schedule failed: %+v", stdioSrvSR)
		}

		// Local directory for stdio MCP + CLI --local --schedule.
		localDir := t.TempDir()
		must(t, os.MkdirAll(filepath.Join(localDir, "cases"), 0755))
		must(t, os.WriteFile(filepath.Join(localDir, "cases", "log-gap.md"), []byte(logGap), 0600))
		localCfg := filepath.Join(t.TempDir(), "local-client.json")
		localBase := []string{"--config", localCfg, "--local", localDir, "--kb", "demo"}

		stdioLocObj := mcpToolStructured(t, runStdioMCPCall(t, localBase, "ask", map[string]any{
			"kbs":      []string{"demo"},
			"q":        "为什么后台看不到新的运行记录",
			"schedule": true,
		}))
		stdioLocSR, ok := core.ExtractScheduleReport(stdioLocObj["strategy"].(map[string]any))
		if !ok || stdioLocSR.StopReason != core.ScheduleStopCompleted || stdioLocSR.FollowUpAction != core.ScheduleActionContextReadback {
			t.Fatalf("stdio MCP (local) schedule failed: %+v", stdioLocSR)
		}

		// CLI +ask --schedule (both server and local) + CLI table rendering.
		var out, errout bytes.Buffer
		must(t, cli.Main(append(append([]string{}, cliBase...), "+ask", "--schedule", "--data", `{"semantic":false}`, "E417 是什么错误"), &out, &errout))
		var cliResp core.Response
		must(t, json.Unmarshal(out.Bytes(), &cliResp))
		cliSR, ok := core.ExtractScheduleReport(cliResp.Strategy)
		if !ok || cliSR.StopReason != core.ScheduleStopCompleted || len(cliResp.Items) == 0 || !strings.Contains(cliResp.Items[0].Text, "E-417") {
			t.Fatalf("CLI server --schedule failed: rep=%+v items=%+v", cliSR, cliResp.Items)
		}

		out.Reset()
		errout.Reset()
		must(t, cli.Main(append(append([]string{}, localBase...), "+ask", "--schedule", "为什么后台看不到新的运行记录"), &out, &errout))
		var cliLocResp core.Response
		must(t, json.Unmarshal(out.Bytes(), &cliLocResp))
		cliLocSR, ok := core.ExtractScheduleReport(cliLocResp.Strategy)
		if !ok || cliLocSR.StopReason != core.ScheduleStopCompleted || len(cliLocResp.Items) < 2 || !strings.Contains(cliLocResp.Items[1].Text, "写入队列被长期占满") {
			t.Fatalf("CLI local --schedule failed: rep=%+v items=%+v", cliLocSR, cliLocResp.Items)
		}
	})
}

func extractIDs(items []core.Item) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.ChunkID)
	}
	return out
}

func firstText(items []core.Item) string {
	if len(items) == 0 {
		return ""
	}
	return items[0].Text
}

func sliceContains(xs []string, target string) bool {
	for _, x := range xs {
		if x == target {
			return true
		}
	}
	return false
}
