package tests

import (
	"context"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func TestScheduleOriginalCodeSpelling(t *testing.T) {
	for _, spelling := range []string{"Ｍ－１０", "M‑10"} {
		for _, e := range retrievalEngines(t, map[string]string{"module.md": "模块 " + spelling + " 用于隔离。", "bolt.md": "M10 螺栓。"}) {
			t.Run(e.Mode+"/"+spelling, func(t *testing.T) {
				req := core.Request{Q: spelling, Schedule: boolP(true), Semantic: boolP(false)}
				got := run(t, e, "+ask", req)
				rep, _ := core.ExtractScheduleReport(got.Strategy)
				if len(got.Items) != 1 || got.Items[0].Path != "module.md" || rep.CodeVariantMode != "fullwidth_only" {
					t.Fatalf("原写法已命中仍放宽连字符限制：%+v", rep)
				}
				req.ScheduleBudget = &core.ScheduleBudget{AllowHyphenVariants: boolP(true)}
				loose := run(t, e, "+ask", req)
				if len(loose.Items) != 2 || loose.Items[0].Path != "module.md" || loose.Items[1].Path != "bolt.md" {
					t.Fatalf("显式放宽时应保留原写法优先级：%+v", loose.Items)
				}
			})
		}
	}
}

func TestScheduleVariantBudgetAfterPerFile(t *testing.T) {
	for _, e := range retrievalEngines(t, map[string]string{"a.md": "## 甲\nＥ２０３\n\n## 乙\nＥ２０３", "b.md": "## 丙\nＥ２０３ 备件。"}) {
		t.Run(e.Mode, func(t *testing.T) {
			req := core.Request{Q: "E203", Schedule: boolP(true), Semantic: boolP(false), PerFile: 1, ScheduleBudget: &core.ScheduleBudget{MaxChars: intP(24)}}
			got := run(t, e, "+ask", req)
			rep, _ := core.ExtractScheduleReport(got.Strategy)
			if len(got.Items) != 2 || got.Items[0].Path == got.Items[1].Path || rep.StopReason != core.ScheduleStopCompleted || rep.AddedCandidates != 2 || rep.CallsUsed != 1 {
				t.Fatalf("同文件被裁剪的块挤占了其他文件的预算：%+v", rep)
			}
			n := utf8.RuneCountInString(got.Items[0].Text) + utf8.RuneCountInString(got.Items[1].Text)
			step := rep.Steps[0]
			if n > 24 || rep.ExtraCharsUsed != n || step.CharsUsed != n || !slices.Equal(step.TargetRefs, []string{got.Items[0].Ref, got.Items[1].Ref}) {
				t.Fatalf("预算和引用应只统计保留块：n=%d step=%+v", n, step)
			}
			if e.Mode == "server" {
				e.MaxItems, req.Limit = 1, 1
				one := run(t, e, "+ask", req)
				rep, _ = core.ExtractScheduleReport(one.Strategy)
				if one.Returned != 1 || rep.StopReason != core.ScheduleStopCompleted || rep.AddedCandidates != 1 || rep.ExtraCharsUsed != utf8.RuneCountInString(one.Items[0].Text) ||
					rep.Steps[0].AddedHits != 1 || !slices.Equal(rep.Steps[0].TargetRefs, []string{one.Items[0].Ref}) {
					t.Fatalf("容量为 1 时应保留一条已核实的变体：%+v", rep)
				}
			}
		})
	}
}

func TestSchedulePreservesLaterPageEvidence(t *testing.T) {
	const body = "## 现象\n运行中断。\n\n## 原因\n运行过程中设备掉电。\n\n## 联系人\n技术支持部门。"
	for _, e := range retrievalEngines(t, map[string]string{"gap.md": body}) {
		t.Run(e.Mode, func(t *testing.T) {
			req := core.Request{Q: "为什么运行中断", Limit: 1, PerFile: 2, Semantic: boolP(false)}
			base := run(t, e, "+ask", req)
			page := run(t, e, "results.page", core.Request{ResultID: base.ResultID, Cursor: base.NextCursor})
			if len(page.Items) != 1 || !hasAgentHitText(page.Items, "设备掉电") {
				t.Fatal("复现条件要求第二页已有原因")
			}
			req.Schedule = boolP(true)
			got := run(t, e, "+ask", req)
			rep, _ := core.ExtractScheduleReport(got.Strategy)
			next := run(t, e, "results.page", core.Request{ResultID: got.ResultID, Cursor: got.NextCursor})
			if rep.StopReason != core.ScheduleStopNotTriggered || rep.CallsUsed != 0 || rep.AddedCandidates != 0 || len(next.Items) != 1 || next.Items[0].Ref != page.Items[0].Ref {
				t.Fatalf("已有原因应保留且无需回读：%+v", rep)
			}
		})
	}
}

// 用真实的 compact 仓储对照关调度时的 I/O，排除正常分页读取。
type scheduleCountingStore struct {
	*store.Store
	hydrates, lexical, reads int
}

func (s *scheduleCountingStore) HydrateItems(ctx context.Context, items []core.Item) ([]core.Item, error) {
	s.hydrates++
	return s.Store.HydrateItems(ctx, items)
}
func (s *scheduleCountingStore) RelaxedLexical(ctx context.Context, v core.View, q string) ([]core.Ranked, error) {
	s.lexical++
	return s.Store.RelaxedLexical(ctx, v, q)
}
func (s *scheduleCountingStore) Read(ctx context.Context, ref core.Ref) (core.Document, *core.Chunk, string, error) {
	s.reads++
	return s.Store.Read(ctx, ref)
}

func TestScheduleZeroBudgetSkipsExtraIO(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "gap.txt", "现象：运行中断。")
	pub(t, s, "code.md", "模块 M-10。")
	for _, q := range []string{"为什么运行中断", "M-10"} {
		req := core.Request{Q: q, Semantic: boolP(false)}
		base := &scheduleCountingStore{Store: s}
		e.Repo = base
		initial := run(t, e, "+ask", req)
		for _, budget := range []*core.ScheduleBudget{{MaxCalls: intP(0)}, {MaxSteps: intP(0)}, {MaxChars: intP(0)}} {
			counts := &scheduleCountingStore{Store: s}
			e.Repo = counts
			req.Schedule, req.ScheduleBudget = boolP(true), budget
			got := run(t, e, "+ask", req)
			rep, _ := core.ExtractScheduleReport(got.Strategy)
			if *counts != *base || rep.StopReason != core.ScheduleStopBudgetExhausted || !rep.FallbackToBaseline || rep.CallsUsed != 0 || rep.StepsExecuted != 0 || !slices.Equal(extractIDs(initial.Items), extractIDs(got.Items)) {
				t.Fatalf("%s 零预算下回填、检索、回读次数从 (%d,%d,%d) 变为 (%d,%d,%d)，报告为 %+v", q,
					base.hydrates, base.lexical, base.reads, counts.hydrates, counts.lexical, counts.reads, rep)
			}
		}
	}
}

func TestScheduleOnlyAddsMissingSection(t *testing.T) {
	const body = "## 现象\n运行中断。\n\n## 原因\n运行过程中设备掉电。\n\n## 联系人\n技术支持部门。"
	for _, e := range retrievalEngines(t, map[string]string{"gap.md": body}) {
		t.Run(e.Mode, func(t *testing.T) {
			req := core.Request{Q: "为什么运行中断，怎么办", PerFile: 2, Semantic: boolP(false)}
			base := run(t, e, "+ask", req)
			if len(base.Items) != 2 || !hasAgentHitText(base.Items, "设备掉电") {
				t.Fatal("复现条件要求仅有现象和原因")
			}
			req.Schedule = boolP(true)
			got := run(t, e, "+ask", req)
			rep, _ := core.ExtractScheduleReport(got.Strategy)
			if rep.StopReason != core.ScheduleStopBudgetExhausted || !rep.FallbackToBaseline || rep.CallsUsed != 0 || !slices.Equal(extractIDs(base.Items), extractIDs(got.Items)) {
				t.Fatalf("每文件仅有两个名额，应保留已有原因：%+v", rep)
			}
			req.PerFile = 3
			got = run(t, e, "+ask", req)
			rep, _ = core.ExtractScheduleReport(got.Strategy)
			if rep.StopReason != core.ScheduleStopNoNewEvidence || !rep.FallbackToBaseline || rep.CallsUsed != 1 || rep.AddedCandidates != 0 || rep.Readback != nil || rep.ExtraCharsUsed != 0 || rep.Steps[0].CharsUsed != 0 || !slices.Equal(extractIDs(base.Items), extractIDs(got.Items)) {
				t.Fatalf("缺措施时不应拿联系人充数：%+v", rep)
			}
		})
	}
}

func TestScheduleKeepsEvidenceOutsideNeighborWindow(t *testing.T) {
	const body = "## 现象\n运行中断。\n\n## 处理\n重启应用。\n如仍异常请联系值班人员。\n\n## 原因\n运行过程中设备掉电。"
	for _, e := range retrievalEngines(t, map[string]string{"gap.md": body}) {
		req := core.Request{Q: "为什么运行中断，怎么办", PerFile: 2, Semantic: boolP(false)}
		base := run(t, e, "+ask", req)
		req.Schedule = boolP(true)
		got := run(t, e, "+ask", req)
		rep, _ := core.ExtractScheduleReport(got.Strategy)
		if !hasAgentHitText(base.Items, "设备掉电") || !slices.Equal(extractIDs(base.Items), extractIDs(got.Items)) || rep.CallsUsed != 0 || rep.StopReason != core.ScheduleStopBudgetExhausted {
			t.Fatalf("%s: 首轮命中的原因被相邻处理段替换：%+v", e.Mode, rep)
		}
	}
}

func TestScheduleSeparatesCasesInOneManual(t *testing.T) {
	const body = "# 运维手册\n\n## 甲机\n\n### 现象\n甲机运行中断。\n\n### 原因\n电源松脱。\n\n## 乙机\n\n### 现象\n设备报警。\n\n### 原因\n乙机运行期间风扇停转。\n"
	for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
		t.Run(e.Mode, func(t *testing.T) {
			req := core.Request{Q: "为什么甲机运行中断", Semantic: boolP(false), PerFile: 2}
			base := run(t, e, "+ask", req)
			if len(base.Items) != 2 || base.Items[0].LineStart != 5 || base.Items[1].LineStart != 16 {
				t.Fatal("关闭补查时，首轮应命中甲机现象和乙机原因")
			}
			req.Schedule = boolP(true)
			req.ScheduleBudget = &core.ScheduleBudget{MaxCalls: intP(0)}
			limited := run(t, e, "+ask", req)
			rep, _ := core.ExtractScheduleReport(limited.Strategy)
			if rep.CallsUsed != 0 || !slices.Equal(extractIDs(limited.Items), extractIDs(base.Items)) {
				t.Fatal("零调用预算应保留首轮结果")
			}
			req.ScheduleBudget = nil
			got := run(t, e, "+ask", req)
			rep, _ = core.ExtractScheduleReport(got.Strategy)
			if rep.StopReason != core.ScheduleStopCompleted || rep.CallsUsed != 1 || rep.AddedCandidates != 1 || rep.Readback == nil {
				t.Fatalf("乙机原因不应阻止补查甲机原因：stop=%s calls=%d", rep.StopReason, rep.CallsUsed)
			}
			if len(got.Items) != 2 || got.Items[0].Ref != base.Items[0].Ref || got.Items[1].LineStart != 8 || got.Items[1].Ref != rep.Readback.AddedChunkRef {
				t.Fatal("两个名额应留给甲机的现象和原因")
			}
			read := run(t, e, "files.read", core.Request{Ref: rep.Readback.AddedChunkRef}).Data.(core.ReadData)
			if read.Ref != got.Items[1].Ref || read.Edition != got.Items[0].Edition || read.FileHash != got.Items[0].FileHash || read.Text != "### 原因\n电源松脱。\n\n" {
				t.Fatal("补入的引用应读回同一版本的甲机原因")
			}
		})
	}
}

func TestScheduleSkipsNeighborFromAnotherCase(t *testing.T) {
	const body = "# 运维手册\n\n## 甲机\n\n### 现象\n甲机运行中断。\n\n## 乙机\n\n### 原因\n风扇停转。\n"
	for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
		t.Run(e.Mode, func(t *testing.T) {
			req := core.Request{Q: "为什么甲机运行中断", Semantic: boolP(false)}
			base := run(t, e, "+ask", req)
			req.Schedule = boolP(true)
			got := run(t, e, "+ask", req)
			rep, _ := core.ExtractScheduleReport(got.Strategy)
			if rep.StopReason != core.ScheduleStopNoNewEvidence || rep.Readback != nil || !slices.Equal(extractIDs(base.Items), extractIDs(got.Items)) {
				t.Fatalf("甲机缺少原因时不应补入窗口内的乙机原因：stop=%s", rep.StopReason)
			}
		})
	}
}

func TestScheduleQualifiedSiblingSections(t *testing.T) {
	const why = "为什么运行中断"
	const symptom = "# 运维手册\n## 甲机现象\n甲机运行中断。\n"
	const own = "## 甲机原因\n电源松脱。\n"
	const other = "## 乙机原因\n风扇停转。\n"
	for _, tc := range []struct {
		name, body, query, want string
	}{
		{"other_only", symptom + other, "为什么甲机运行中断", ""},
		{"same_case", symptom + own, why, own},
		{"wrong_neighbor_first", symptom + other + own, why, own},
		{"other_action", symptom + "## 乙机处理\n更换风扇。\n", "运行中断怎么办", ""},
		{"combined_action", symptom + "## 乙机处理措施\n更换风扇。\n", "运行中断怎么办", ""},
		{"cause_in_other_symptom", symptom + "## 乙机现象\n原因：风扇停转。\n", why, ""},
		{"cause_in_other_body", symptom + "## 乙机\n原因：风扇停转。\n", why, ""},
		{"other_number", "# 记录\n## 站点 10 现象\n运行中断。\n## 站点 1 原因\n风扇停转。\n", why, ""},
		{"other_code", "# 记录\n## P-001 故障现象\n运行中断。\n## P-002 原因\n风扇停转。\n", why, ""},
		{"numbered_code", "# 记录\n## 1. P-001 现象\n运行中断。\n## 2. P-002 原因\n风扇停转。\n", why, ""},
		{"other_pump", "# 记录\n## 主泵现象\n运行中断。\n## 备用泵原因\n风扇停转。\n", why, ""},
		{"other_unit", "# 记录\n## 机组一现象\n运行中断。\n## 机组二原因\n风扇停转。\n", why, ""},
		{"other_zone", "# 记录\n## 现象：北区\n运行中断。\n## 原因：南区\n风扇停转。\n", why, ""},
		{"longer_cue", "# 记录\n## 甲机故障现象\n运行中断。\n" + own, why, own},
		{"unqualified", symptom + "## 原因\n电源松脱。\n", why, "## 原因\n电源松脱。\n"},
		// 两侧限定语不同，不能凭“主”字判定“主要”指向“主机”。
		{"description", "# 记录\n## 主机现象\n运行中断。\n## 主要原因\n电源松脱。\n", why, ""},
		{"word_modifier", "# Manual\n## A symptom\nChannel halted.\n## Primary cause\nPower lost.\n", "Why channel halted?", ""},
	} {
		checkSiblingReadback(t, tc.name, tc.body, tc.query, tc.want)
	}
}

func TestScheduleSiblingSectionNumbers(t *testing.T) {
	// 仅凭标题无法区分不同对象和普通修饰语。两侧限定语不同时保守跳过，未限定的段落仍可补读。
	checkSiblingReadback(t, "Observed symptom", "# 运维手册\n## Observed symptom\n运行中断。\n## Possible cause\n电源松脱。\n", "为什么运行中断", "")
	for _, titles := range [][2]string{
		{"一、现象", "二、原因"},
		{"1. 现象", "2. 原因"},
		{"1 主泵现象", "2 主泵原因"},
		{"1. 号段现象", "2. 号段原因"},
		{"2.1 现象", "2.2 原因"},
		{"（一）现象", "（二）原因"},
		{"（十一）现象", "（十二）原因"},
		{"（１１）现象", "（１２）原因"},
		{"（一）7号泵故障现象", "（二）7 号泵原因"},
		{"一、7号泵故障现象", "二、7 号泵原因"},
		{"(1) 主机现象", "(2) 主机原因"},
		{"第一节 现象", "第二节 原因"},
		{"1. Symptom", "2. Cause"},
		{"Reported symptom", "Root cause"},
		{"1. 甲机现象", "2. 甲机原因"},
		{"一、机组一现象", "二、机组一原因"},
	} {
		want := "## " + titles[1] + "\n电源松脱。\n"
		body := "# 运维手册\n## " + titles[0] + "\n运行中断。\n" + want
		checkSiblingReadback(t, titles[0], body, "为什么运行中断", want)
	}
}

func checkSiblingReadback(t *testing.T, name, body, query, want string) {
	t.Helper()
	firstLine := 2
	if strings.HasPrefix(body, "## ") {
		firstLine = 1
	}
	checkSectionReadback(t, name, body, query, want, firstLine)
}

func checkSectionReadback(t *testing.T, name, body, query, want string, firstLine int) {
	t.Helper()
	for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
		t.Run(name+"/"+e.Mode, func(t *testing.T) {
			req := core.Request{Q: query, Semantic: boolP(false)}
			base := run(t, e, "+ask", req)
			if len(base.Items) != 1 || base.Items[0].LineStart != firstLine {
				t.Fatal("复现条件要求首轮只命中现象")
			}
			req.Schedule = boolP(true)
			got := run(t, e, "+ask", req)
			rep, _ := core.ExtractScheduleReport(got.Strategy)
			if want == "" {
				if rep.StopReason != core.ScheduleStopNoNewEvidence || rep.Readback != nil || rep.AddedCandidates != 0 || !slices.Equal(extractIDs(got.Items), extractIDs(base.Items)) {
					t.Fatalf("不应补入其他案例：stop=%s added=%d", rep.StopReason, rep.AddedCandidates)
				}
				return
			}
			if rep.StopReason != core.ScheduleStopCompleted || rep.CallsUsed != 1 || rep.AddedCandidates != 1 || rep.Readback == nil || len(got.Items) != 2 || rep.Readback.AddedChunkRef != got.Items[1].Ref {
				t.Fatalf("同案例应补读一次：stop=%s calls=%d", rep.StopReason, rep.CallsUsed)
			}
			read := run(t, e, "files.read", core.Request{Ref: rep.Readback.AddedChunkRef}).Data.(core.ReadData)
			if read.Text != want || read.Edition != base.Items[0].Edition || read.FileHash != base.Items[0].FileHash {
				t.Fatalf("固定引用读回 %q，预期同版的 %q", read.Text, want)
			}
		})
	}
}

func TestScheduleSiblingIdentityAfterNumbering(t *testing.T) {
	for _, tc := range []struct {
		top, candidate string
		add            bool
	}{
		{"1. 现象：P-001", "2. 原因：P-002", false},
		{"1. 现象：P-001", "2. 原因：Q-001", false},
		{"1. 现象：P-001", "2. 原因：P-001", true},
		{"现象：P-001", "原因：P-002", false},
		{"（一）现象：P-001", "（二）原因：P-002", false},
		{"2.1 现象：P-001", "2.2 P-002 原因", false},
		{"1. P-001 现象", "2. 原因：P-002", false},
		{"1. P-001 现象", "2. 原因：P-001", true},
		{"1. 现象", "2. 原因", true},
		{"现象", "原因", true},
		{"甲机现象", "乙泵原因", false},
		{"主机现象", "宕机原因", false},
		{"甲机现象", "本机原因", false},
		{"甲机现象", "甲机停机原因", false},
		{"甲机停机现象", "甲机停机原因", true},
		{"甲机现象", "甲机原因", true},
	} {
		section := "## " + tc.candidate + "\n电源松脱。\n"
		body := "## " + tc.top + "\n运行中断。\n" + section
		want := ""
		if tc.add {
			want = section
		}
		name := tc.top + "/" + tc.candidate
		checkSiblingReadback(t, "parented/"+name, "# 运维手册\n"+body, "为什么运行中断", want)
		checkSiblingReadback(t, "no_h1/"+name, body, "为什么运行中断", want)
	}
}

func TestScheduleProtectsEvidenceAcrossTargets(t *testing.T) {
	const cause = "## 主机原因\n电源松脱。\n"
	const action = "## 主机处理\n重新接线。\n"
	for _, tc := range []struct{ name, missing, alternative, present string }{
		{"keep_cause", action, cause, "## 宕机原因\n运行中接头松脱。\n"},
		{"keep_action", cause, action, "## 本机处理\n运行中立即拔除接头。\n"},
	} {
		for _, order := range []struct{ name, text string }{
			{"missing_first", tc.missing + tc.alternative},
			{"alternative_first", tc.alternative + tc.missing},
		} {
			body := "# 运维手册\n## 主机现象\n运行中断。\n" + order.text + tc.present
			for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
				t.Run(tc.name+"/"+order.name+"/"+e.Mode, func(t *testing.T) {
					req := core.Request{Q: "为什么运行中断，怎么办", Semantic: boolP(false), PerFile: 2}
					base := run(t, e, "+ask", req)
					if len(base.Items) != 2 || base.Items[0].LineStart != 2 || base.Items[1].Text != tc.present {
						t.Fatal("复现条件要求首轮只命中现象和末段已有依据")
					}
					req.Schedule = boolP(true)
					two := run(t, e, "+ask", req)
					rep, _ := core.ExtractScheduleReport(two.Strategy)
					if rep.StopReason != core.ScheduleStopBudgetExhausted || rep.CallsUsed != 0 || rep.Readback != nil || !slices.Equal(extractIDs(two.Items), extractIDs(base.Items)) {
						t.Errorf("两个名额应原样保留首轮：stop=%s calls=%d", rep.StopReason, rep.CallsUsed)
					}
					req.PerFile = 3
					three := run(t, e, "+ask", req)
					rep, _ = core.ExtractScheduleReport(three.Strategy)
					if len(three.Items) != 3 || three.Items[0].Ref != base.Items[0].Ref || three.Items[2].Ref != base.Items[1].Ref || rep.Readback == nil || three.Items[1].Ref != rep.Readback.AddedChunkRef {
						t.Fatalf("三个名额应保留首轮并补入缺失类别：stop=%s", rep.StopReason)
					}
					read := run(t, e, "files.read", core.Request{Ref: rep.Readback.AddedChunkRef}).Data.(core.ReadData)
					if read.Text != tc.missing || read.Edition != base.Items[0].Edition || read.FileHash != base.Items[0].FileHash {
						t.Fatalf("补入 %q，预期同版的 %q", read.Text, tc.missing)
					}
				})
			}
		}
	}
}

func TestScheduleRetainsSpecificBaseline(t *testing.T) {
	for _, tc := range []struct{ top, general, detail, query string }{
		{"主机现象", "主机原因\n供电异常。", "供电异常原因\n运行时主机电源接头松脱。", "为什么运行中断"},
		{"主机现象", "主机处理\n重新接线。", "电路异常处理\n运行时检查主机电源接头。", "运行中断怎么办"},
		{"主机现象", "主机原因\n供电异常。", "宕机原因\n运行时接头松脱。", "为什么运行中断"},
		{"甲机现象", "甲机原因\n供电异常。", "本机原因\n运行时接头松脱。", "为什么运行中断"},
		{"P-001 故障现象", "P-001 原因\n供电异常。", "P-001 故障原因\n运行时接头松脱。", "为什么运行中断"},
		{"P-001 现象", "P-001 原因\n待确认。", "E203 原因\n运行时 P-001 供电中断。", "为什么运行中断"},
		{"P-001 现象", "P-001 处理\n重新接线。", "E203 处理\n运行时应给 P-001 断电复位。", "运行中断怎么办"},
		{"P-001 故障现象", "P-001 故障原因\n供电异常。", "E203：P-001 故障原因\n运行时主机电源接头松脱。", "为什么运行中断"},
		{"P-001 现象", "P-001 处理\n重新接线。", "P-001 E203 处理\n运行时检查主机电源接头。", "运行中断怎么办"},
		{"P-001 现象", "P-001 原因\n供电异常。", "E203：P-002 原因\n运行期间接头松脱。", "为什么运行中断"},
		{"产线1 P-001 现象", "产线1 P-001 原因\n供电异常。", "产线2 P-001 原因\n运行期间接头松脱。", "为什么运行中断"},
		{"Beta symptom", "Beta cause\n供电异常。", "Delta cause\n运行期间电源接头松脱。", "为什么运行中断"},
		{"Beta pump 现象", "Beta pump 处理\n检查线路。", "Delta pump 处理\n运行时重新接线。", "运行中断怎么办"},
		{"北区主泵现象", "北区主泵原因\n供电异常。", "北区备泵原因\n运行期间接头松脱。", "为什么运行中断"},
		{"现象：主泵", "处理措施：主泵\n检查线路。", "处理措施：备用主泵\n运行时重新接线。", "运行中断怎么办"},
		{"北区主泵 E203 现象", "北区主泵 E203 原因\n供电异常。", "北区备泵 E203 原因\n运行期间接头松脱。", "为什么运行中断"},
		{"现象：Beta pump", "处理措施：Beta pump\n检查线路。", "错误码 E203 处理措施：Delta pump\n运行时重新接线。", "运行中断怎么办"},
	} {
		detail := "## " + tc.detail + "\n"
		body := "# 运维手册\n## " + tc.top + "\n运行中断。\n## " + tc.general + "\n" + detail
		for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
			title, _, _ := strings.Cut(tc.detail, "\n")
			t.Run(title+"/"+e.Mode, func(t *testing.T) {
				for _, n := range []int{2, 3} {
					req := core.Request{Q: tc.query, PerFile: n, Semantic: boolP(false)}
					base := run(t, e, "+ask", req)
					if len(base.Items) != 2 || base.Items[0].LineStart != 2 || base.Items[1].Text != detail {
						t.Fatal("首轮应命中现象和具体依据")
					}
					req.Schedule = boolP(true)
					got := run(t, e, "+ask", req)
					rep, _ := core.ExtractScheduleReport(got.Strategy)
					if !slices.Equal(extractIDs(base.Items), extractIDs(got.Items)) || rep.CallsUsed != 0 || rep.Readback != nil {
						t.Errorf("per_file=%d 不应替换首轮的具体依据或改变排序：stop=%s", n, rep.StopReason)
					}
				}
			})
		}
	}
}

func TestScheduleModifiedSectionID(t *testing.T) {
	for _, tc := range []struct {
		top, candidate, query string
		add                   bool
	}{
		{"P-001 故障现象", "P-002 故障原因", "为什么运行中断", false},
		{"P-001故障现象", "P-002故障原因", "为什么运行中断", false},
		{"P-001 故障现象", "P-002 故障根因", "为什么运行中断", false},
		{"P-001 故障现象", "Q-001 故障原因", "为什么运行中断", false},
		{"P-001 故障现象", "P-002 异常处理", "运行中断怎么办", false},
		{"设备A故障现象", "设备B故障原因", "为什么运行中断", false},
		{"Unit A fault symptom", "Unit B fault cause", "为什么运行中断", false},
		{"Unit A fault symptom", "Unit A fault cause", "为什么运行中断", true},
		{"站点 10 出错现象", "站点 1 直接原因", "为什么运行中断", false},
		{"1. P-001 故障现象", "2. 故障原因：P-002", "为什么运行中断", false},
		{"P-001 故障现象", "P-001 故障原因", "为什么运行中断", true},
		{"P-001故障现象", "P-001直接原因", "为什么运行中断", true},
		{"1. 现象：P-001", "2. P-001 异常处理", "运行中断怎么办", true},
		{"北区：1号泵 现象", "北区：1号阀 原因", "为什么运行中断", false},
		{"北区-1号泵 现象", "北区-1号阀 原因", "为什么运行中断", false},
		{"北区-1-号泵现象", "北区-1-号阀原因", "为什么运行中断", false},
		{"北区：1 号泵 P-001 现象", "北区：1 号阀 P-001 原因", "为什么运行中断", false},
		{"北区：1 号泵 P-001 现象", "北区：1 号泵 P-001 原因", "为什么运行中断", true},
		{"北区：1号泵 现象", "南区：1号泵 原因", "为什么运行中断", false},
		{"北区：1号泵 现象", "北区：2号泵 原因", "为什么运行中断", false},
		{"北区：1号泵 现象", "北区-1号泵 原因", "为什么运行中断", true},
		{"北区：1号泵 故障现象", "北区：1号泵 直接原因", "为什么运行中断", true},
		// 分隔形式相同，不能把数字后的不同名称一律当作段名修饰语。
		{"北区：1 号泵现象", "北区：1 号阀原因", "为什么运行中断", false},
		{"站点 10 出错现象", "站点-10 直接原因", "为什么运行中断", false},
		{"站点 10 故障现象", "站点-10 故障原因", "为什么运行中断", true},
		{"1号泵故障现象", "1号泵故障原因", "为什么运行中断", true},
		{"1号泵异常现象", "1号泵异常处理", "运行中断怎么办", true},
		{"1. 北区：1号泵现象", "2. 北区：1号阀处理", "运行中断怎么办", false},
		{"北区：1号泵 2号机现象", "北区：1号阀 2号机原因", "为什么运行中断", false},
		{"北区：1号泵 2号机现象", "北区：1号泵 2号机原因", "为什么运行中断", true},
		{"北区1 站点2现象", "北区1 站点3原因", "为什么运行中断", false},
		{"北区1 站点2现象", "北区1 站点2原因", "为什么运行中断", true},
	} {
		section := "## " + tc.candidate + "\n电源松脱。\n"
		body := "## " + tc.top + "\n运行中断。\n" + section
		want := ""
		if tc.add {
			want = section
		}
		checkSiblingReadback(t, "parented/"+tc.candidate, "# 运维手册\n"+body, tc.query, want)
		checkSiblingReadback(t, "no_h1/"+tc.candidate, body, tc.query, want)
	}
}

func TestScheduleCompleteSectionIDs(t *testing.T) {
	for _, tc := range []struct {
		top, candidate string
		add            bool
	}{
		{"产线1 P-001", "产线1 P-002", false},
		{"产线1 P-001", "产线2 P-001", false},
		{"产线1 P-001", "产线1 P-001", true},
		{"产线1 P-001", "产线1", false},
		{"P-001-A", "P-001-B", false},
		{"P-001-A", "P-001-A", true},
		{"P-001-A", "P-001A", false},
		{"P-1-01", "P-1-02", false},
		{"P-1-01", "P-1-01", true},
		{"P-1-02", "P-02-1", false},
		{"P-1-23", "P-12-3", false},
		{"M-10", "M10", false},
		{"P.001", "P_001", false},
		{"P-001 E203", "E203 P-001", false},
		{"E203 P-001", "E203 P-001", true},
		{"1. Ｐ－００１－Ａ", "2. p-001-a", true},
		{"1. P-001-A", "2. P-001-B", false},
	} {
		section := "## " + tc.candidate + " 原因\n电源松脱。\n"
		body := "## " + tc.top + " 现象\n运行中断。\n" + section
		want := ""
		if tc.add {
			want = section
		}
		name := tc.top + "/" + tc.candidate
		checkSiblingReadback(t, "parented/"+name, "# 运维手册\n"+body, "为什么运行中断", want)
		checkSiblingReadback(t, "no_h1/"+name, body, "为什么运行中断", want)
	}
	const parent = "# 手册\n## P-001-A 现象\n运行中断。\n"
	const child = "### P-001-A 原因\n电源松脱。\n"
	checkSiblingReadback(t, "child_conflict", parent+"### P-001-B 原因\n风扇停转。\n", "为什么运行中断", "")
	checkSiblingReadback(t, "child_match", parent+child, "为什么运行中断", child)
}

func TestScheduleStandaloneNumbers(t *testing.T) {
	for _, tc := range []struct {
		top, candidate string
		add            bool
	}{
		{"产线-1 P-001", "产线-2 P-001", false},
		{"产线：1 P-001", "产线：2 P-001", false},
		{"产线-1 P-001", "产线：1 P-001", true},
		{"站点-10", "站点-1", false},
		{"站点-10", "站点 10", true},
		{"1号机", "2号机", false},
		{"1号机", "1号机", true},
		{"1号泵", "2 号泵", false},
		{"１ 号机", "1号机", true},
		{"1　号泵", "1号泵", true},
		{"（十一）号泵", "十一号泵", true},
		{"1 号泵 E203", "2 号泵 E203", false},
		{"1号机 2号泵", "1号机 2号阀", false},
		{"1号机 2号泵", "1号机 2号泵", true},
		{"产线1 1号机", "产线1 2号机", false},
		{"产线1 1号机", "产线1 1号泵", false},
		{"产线1 1号机", "产线1 1号机", true},
		{"产线1 1号机", "产线2 1号机", false},
		{"1. 产线-1 1号机", "2. 产线：1 1号机", true},
		{"1. 产线-1 1号机", "2. 产线：1 2号机", false},
		{"1)", "2)", true},
		{"2.1", "2.2", true},
	} {
		section := "## " + tc.candidate + "原因\n电源松脱。\n"
		body := "## " + tc.top + "现象\n运行中断。\n" + section
		want := ""
		if tc.add {
			want = section
		}
		name := tc.top + "/" + tc.candidate
		checkSiblingReadback(t, "parented/"+name, "# 运维手册\n"+body, "为什么运行中断", want)
		checkSiblingReadback(t, "no_h1/"+name, body, "为什么运行中断", want)
	}
}

func TestScheduleStandaloneReplacement(t *testing.T) {
	for _, tc := range []struct {
		top, other, baseline string
		replace              bool
	}{
		{"产线1 1号机", "产线1 2号机", "产线2 1号机", false},
		{"产线-1 P-001", "产线-2 P-001", "产线-3 P-002", false},
		{"1号机", "2号机", "1号机故障", false},
		{"1号机", "2号机", "3号机", true},
		{"站点-10", "站点-1", "站点-2", true},
		{"北区：1号泵", "北区：1号阀", "北区：2号泵", true},
		{"北区-1号泵", "南区-1号泵", "北区-2号泵", true},
		{"北区：1号泵", "北区：1号阀", "北区：1号泵故障", false},
	} {
		detail := "## " + tc.baseline + "原因\n运行期间温度过高。\n"
		own := "## " + tc.top + "原因\n电源松脱。\n"
		doc := "## " + tc.top + "现象\n运行中断。\n## " + tc.other + "原因\n风扇停转。\n" + detail + own
		for _, header := range []string{"# 运维手册\n", ""} {
			for _, e := range retrievalEngines(t, map[string]string{"manual.md": header + doc}) {
				t.Run(tc.top+"/"+e.Mode, func(t *testing.T) {
					req := core.Request{Q: "为什么运行中断", Semantic: boolP(false), PerFile: 2}
					base := run(t, e, "+ask", req)
					if len(base.Items) != 2 || base.Items[1].Text != detail {
						t.Fatal("首轮应命中现象与温度过高的依据")
					}
					req.Schedule = boolP(true)
					for _, lines := range []int{4, 6} {
						req.ScheduleBudget = &core.ScheduleBudget{ContextLines: intP(lines)}
						got := run(t, e, "+ask", req)
						rep, _ := core.ExtractScheduleReport(got.Strategy)
						if !tc.replace || lines == 4 {
							if !slices.Equal(extractIDs(base.Items), extractIDs(got.Items)) || rep.Readback != nil {
								t.Errorf("窗口为 %d 行时不得用不确定的候选替换已有依据", lines)
							}
							continue
						}
						if len(got.Items) != 2 || got.Items[0].Ref != base.Items[0].Ref || rep.Readback == nil || got.Items[1].Ref != rep.Readback.AddedChunkRef {
							t.Fatalf("单一编号应补入同号依据：stop=%s", rep.StopReason)
						}
						read := run(t, e, "files.read", core.Request{Ref: got.Items[1].Ref}).Data.(core.ReadData)
						if read.Text != own || read.Edition != base.Items[0].Edition || read.FileHash != base.Items[0].FileHash {
							t.Fatal("未读取到同一版本、同一编号的原因")
						}
					}
				})
			}
		}
	}
}

func TestScheduleMatchesReplacement(t *testing.T) {
	for _, tc := range []struct{ top, neighbor, title string }{
		{"P-001", "## 原因", "P-001 原因"},
		{"P-001", "## 原因", "P-001 故障原因"},
		{"P-001-A", "## P-001-B 原因", "P-001-A 原因"},
		{"P-1-01", "## P-1-02 原因", "P-1-01 原因"},
		{"P-001-A", "### P-001-B 原因", "P-001-A 原因"},
		{"北区主泵 P-001", "## 北区备泵 P-001 原因", "北区主泵 P-001 原因"},
	} {
		own := "## " + tc.title + "\n电源松脱。\n"
		for _, header := range []struct{ name, text string }{{"parented", "# 运维手册\n"}, {"no_h1", ""}} {
			body := header.text + "## " + tc.top + " 现象\n运行中断。\n" + tc.neighbor + "\n供电异常。\n## P-002 原因\n运行期间风扇停转。\n" + own
			for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
				t.Run(header.name+"/"+tc.neighbor+"/"+tc.title+"/"+e.Mode, func(t *testing.T) {
					req := core.Request{Q: "为什么运行中断", Semantic: boolP(false), PerFile: 2}
					base := run(t, e, "+ask", req)
					if len(base.Items) != 2 || !strings.Contains(base.Items[1].Text, "P-002") {
						t.Fatal("首轮应命中现象和另一设备的原因")
					}
					req.Schedule = boolP(true)
					limited := run(t, e, "+ask", req)
					if !slices.Equal(extractIDs(limited.Items), extractIDs(base.Items)) {
						t.Fatal("同一设备的原因在窗口外时，不匹配的标题不能挤占首轮名额")
					}
					req.ScheduleBudget = &core.ScheduleBudget{ContextLines: intP(6)}
					got := run(t, e, "+ask", req)
					rep, _ := core.ExtractScheduleReport(got.Strategy)
					if rep.Readback == nil || len(got.Items) != 2 || got.Items[0].Ref != base.Items[0].Ref || got.Items[1].Text != own || got.Items[1].Ref != rep.Readback.AddedChunkRef {
						t.Fatalf("应补入同一设备的原因，不能选排在前面的不匹配段落：stop=%s", rep.StopReason)
					}
					read := run(t, e, "files.read", core.Request{Ref: got.Items[1].Ref}).Data.(core.ReadData)
					if read.Text != own || read.Edition != base.Items[0].Edition || read.FileHash != base.Items[0].FileHash {
						t.Fatal("替换依据必须可从同一版本回读")
					}
				})
			}
		}
	}
}

func TestScheduleTextQualifiers(t *testing.T) {
	const why = "为什么运行中断"
	const how = "运行中断怎么办"
	for _, tc := range []struct{ top, wrong, right, query string }{
		{"Beta symptom", "Delta cause", "Beta cause", why},
		{"Beta 现象", "Delta 原因", "Beta 原因", why},
		{"symptom: Beta", "cause: Delta", "cause: Beta", why},
		{"Beta pump symptom", "Delta pump cause", "Beta pump root cause", why},
		{"Beta pump symptom", "Beta valve cause", "Beta pump cause", why},
		{"Beta pump 现象", "Delta pump 原因", "原因：Beta pump", why},
		{"Beta symptom", "Delta resolution", "Beta resolution", how},
		{"现象：Beta pump", "处理：Delta pump", "处理：Beta pump", how},
		{"现象：北区主泵", "原因：北区备泵", "原因：北区主泵", why},
		{"北区主泵现象", "北区备泵原因", "北区主泵原因", why},
		{"北区主泵现象", "北区备泵处理", "北区主泵处理", how},
		{"1 号泵现象", "2 号泵原因", "1 号泵原因", why},
		{"（十一）号泵现象", "（十二）号泵原因", "（十一）号泵原因", why},
		{"（一）号机现象", "（二）号机处理", "（一）号机处理", how},
		{"（１１）号泵现象", "(12)号泵原因", "11号泵原因", why},
		{"(11) 号机现象", "（１２） 号机处理", "（１１）号机处理", how},
		{"1 号泵故障现象", "2号泵原因", "1 号泵原因", why},
		{"（东）7号泵故障现象", "（西）7 号泵原因", "（东）7 号泵原因", why},
		{"东、7号泵故障现象", "西、7 号泵处理", "东、7 号泵处理", how},
		{"（甲）泵房现象", "（乙）泵房原因", "（甲）泵房原因", why},
		{"前、E203 现象", "后、E203 原因", "前、E203 原因", why},
		{"１２ 号机现象", "13 号机处理", "12号机处理", how},
		{"现象：主泵", "原因：备用主泵", "原因：主泵", why},
		{"备用主泵现象", "主泵处理措施", "备用主泵处理措施", how},
		{"现象：Beta pump", "原因分析：Delta pump", "原因分析：Beta pump", why},
		{"现象：Beta pump", "处理措施：Delta pump", "处理措施：Beta pump", how},
		{"故障现象：北区主泵", "原因分析：北区备泵", "原因分析：北区主泵", why},
		{"主要现象：主泵", "主要原因：备用主泵", "主要原因：主泵", why},
		{"主泵现象：北区", "备泵原因：北区", "主泵原因：北区", why},
		{"第一节 甲机故障现象", "第二节 乙机原因", "第三节 甲机原因", why},
		{"第1章 现象：主泵", "第2章 处理措施：备用主泵", "第3章 处理措施：主泵", how},
		{"错误码 E203 现象：Beta pump", "错误码 E203 原因分析：Delta pump", "错误码 E203 原因分析：Beta pump", why},
		{"错误码 E203 现象：Beta pump", "错误码 E203 处理措施：Delta pump", "错误码 E203 处理措施：Beta pump", how},
		{"错误码 E203 现象 - 主泵", "错误码 E203 原因分析 - 备泵", "错误码 E203 原因分析 - 主泵", why},
		{"配电柜现象 / 东区", "配电柜原因 / 西区", "配电柜原因 / 东区", why},
		{"配电柜现象／东区", "配电柜处理／西区", "配电柜处理／东区", how},
		{"错误码 E203 现象（主泵）", "错误码 E203 处理措施（备泵）", "错误码 E203 处理措施（主泵）", how},
		{"Alarm E203 Symptom - Beta pump", "Alarm E203 Root cause - Delta pump", "Alarm E203 Root cause - Beta pump", why},
		{"北区现象（主泵）", "北区原因（备泵）", "北区原因（主泵）", why},
		{"北区主泵 E203 现象", "北区备泵 E203 原因", "北区主泵 E203 原因", why},
		{"E203 北区主泵现象", "E203 北区备泵处理", "北区主泵 E203 处理", how},
		{"Beta E203 symptom", "Delta E203 cause", "Beta E203 cause", why},
		{"北区主泵现象", "北区备泵 P-002 原因", "北区主泵 P-001 原因", why},
		{"北区主泵 P-001 现象", "北区备泵处理", "北区主泵处理", how},
		{"北区主泵 E203 P-001 现象", "北区主泵 P-001 E203 原因", "北区主泵 E203 P-001 原因", why},
		{"现象：Beta pump", "错误码 E203 原因分析：Delta pump", "错误码 E203 原因分析：Beta pump", why},
		{"错误码 E203 现象：Beta pump", "处理措施：Delta pump", "处理措施：Beta pump", how},
		{"北区主泵 1 现象", "北区备泵原因", "北区主泵原因", why},
		{"北区主泵现象", "北区备泵 1 处理", "北区主泵 1 处理", how},
		{"北区主泵 A 现象", "北区备泵原因", "北区主泵原因", why},
	} {
		top := "## " + tc.top + "\n运行中断。\n"
		wrong := "## " + tc.wrong + "\n风扇停转。\n"
		right := "## " + tc.right + "\n电源松脱。\n"
		if tc.query == how {
			wrong = "## " + tc.wrong + "\n更换风扇。\n"
			right = "## " + tc.right + "\n重新接线。\n"
		}
		for _, header := range []struct{ name, text string }{{"parented", "# 手册\n"}, {"no_h1", ""}} {
			name := header.name + "/" + tc.top + "/" + tc.wrong
			body := header.text + top + wrong
			checkSiblingReadback(t, name+"/other_only", body, tc.query, "")
			checkSiblingReadback(t, name+"/other_first", body+right, tc.query, right)
			checkSiblingReadback(t, name+"/own_only", header.text+top+right, tc.query, right)
			checkSiblingReadback(t, name+"/own_first", header.text+top+right+wrong, tc.query, right)
		}
	}
	const cause = "## cause\n电源松脱。\n"
	const same = "## beta pump root cause\n电源松脱。\n"
	checkSiblingReadback(t, "unqualified", "# Manual\n## symptom\n运行中断。\n"+cause, why, cause)
	checkSiblingReadback(t, "generic_target", "# Manual\n## Beta symptom\n运行中断。\n"+cause, why, cause)
	checkSiblingReadback(t, "same_words", "# Manual\n## BETA   Pump symptom\n运行中断。\n"+same, why, same)
	const plainCause = "## 原因分析\n电源松脱。\n"
	const plainAction = "## 处理措施\n重新接线。\n"
	checkSiblingReadback(t, "plain_cause", "# 手册\n## 故障现象\n运行中断。\n"+plainCause, why, plainCause)
	checkSiblingReadback(t, "plain_action", "# 手册\n## 现象\n运行中断。\n"+plainAction, how, plainAction)
}

func TestScheduleQualifiedBaselineEvidence(t *testing.T) {
	for _, titles := range [][3]string{
		{"甲机现象", "乙机原因", "甲机原因"},
		{"丙站现象", "丁站原因", "丙站原因"},
		{"P-001 故障现象", "P-002 故障原因", "P-001 故障原因"},
		{"1. P-001 现象", "2. P-002 原因", "3. P-001 原因"},
		{"站点 10 现象", "站点 1 原因", "站点10原因"},
	} {
		body := "# 运维手册\n## " + titles[0] + "\n运行中断。\n## " + titles[1] + "\n运行期间风扇停转。\n## " + titles[2] + "\n电源松脱。\n"
		for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
			t.Run(titles[0]+"/"+e.Mode, func(t *testing.T) {
				req := core.Request{Q: "为什么运行中断", PerFile: 2, Semantic: boolP(false)}
				base := run(t, e, "+ask", req)
				if len(base.Items) != 2 || base.Items[0].LineStart != 2 || base.Items[1].LineStart != 4 {
					t.Fatal("复现条件要求首轮命中现象和另一案例的原因")
				}
				req.Schedule = boolP(true)
				got := run(t, e, "+ask", req)
				rep, _ := core.ExtractScheduleReport(got.Strategy)
				if rep.CallsUsed != 1 || len(got.Items) != 2 || got.Items[0].Ref != base.Items[0].Ref || got.Items[1].LineStart != 6 || !hasAgentHitText(got.Items, "电源松脱") {
					t.Fatalf("其他案例的首轮命中不应阻止补读同案例原因：stop=%s", rep.StopReason)
				}
			})
		}
	}
}

func TestScheduleQualifiedPreservesOccupiedSlots(t *testing.T) {
	for _, title := range []string{"主机原因", "主要原因", "宕机原因", "本机原因"} {
		body := "# 手册\n## 主机现象\n运行中断。\n## " + title + "\n运行时电源松脱。\n## 主机处理\n重新接线。\n"
		for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
			req := core.Request{Q: "为什么运行中断，怎么办", PerFile: 2, Semantic: boolP(false)}
			base := run(t, e, "+ask", req)
			req.Schedule = boolP(true)
			got := run(t, e, "+ask", req)
			rep, _ := core.ExtractScheduleReport(got.Strategy)
			if !hasAgentHitText(base.Items, "电源松脱") || !slices.Equal(extractIDs(base.Items), extractIDs(got.Items)) || rep.CallsUsed != 0 || rep.StopReason != core.ScheduleStopBudgetExhausted {
				t.Errorf("%s/%s: 不应让处理段挤掉已有的原因：stop=%s", e.Mode, title, rep.StopReason)
			}
		}
	}
}

func TestScheduleNestedObjects(t *testing.T) {
	const why = "为什么运行中断"
	for _, tc := range []struct{ name, top, wrong, own, query string }{
		{"child", "## 主泵现象", "### 备泵原因", "### 主泵原因", why},
		{"child_body", "## 主泵现象", "### 备泵\n原因：", "### 主泵\n原因：", why},
		{"child_shared_code", "## E203 主泵现象", "### E203 备泵原因", "### E203 主泵原因", why},
		{"child_action", "## 主泵现象", "### 备泵处理", "### 主泵处理", "运行中断怎么办"},
		{"parent_name", "## 主泵\n### 现象", "## 备泵原因", "## 主泵原因", why},
		{"parent_id", "## P-001\n### 现象", "## P-002 原因", "## P-001 原因", why},
		{"parent_id_named_leaf", "## P-001\n### 主泵现象", "## P-002 主泵原因", "## P-001 主泵原因", why},
		{"parent_name_shared_code", "## 主泵\n### E203 现象", "## 备泵 E203 原因", "## 主泵 E203 原因", why},
		{"parent_sibling", "## 主泵\n### 现象", "### 备泵原因", "### 主泵原因", why},
		{"parent_sibling_body", "## 主泵\n### 现象", "### 备泵\n原因：", "### 主泵\n原因：", why},
		{"parent_sibling_action", "## 主泵\n### 现象", "### 旁路阀\n处理：", "### 主泵\n处理：", "运行中断怎么办"},
		{"parent_sibling_id", "## P-001\n### 现象", "### P-002 原因", "### 原因", why},
	} {
		top := "# 手册\n" + tc.top + "\n运行中断。\n"
		line := 2 + strings.Count(tc.top, "\n")
		wrong, own := tc.wrong+"\n风扇停转。\n", tc.own+"\n电源松脱。\n"
		if tc.query != why {
			wrong, own = tc.wrong+"\n更换风扇。\n", tc.own+"\n重新接线。\n"
		}
		checkSectionReadback(t, tc.name+"/other_only", top+wrong, tc.query, "", line)
		checkSectionReadback(t, tc.name+"/other_first", top+wrong+own, tc.query, own, line)
		checkSectionReadback(t, tc.name+"/own_first", top+own+wrong, tc.query, own, line)
		checkSectionReadback(t, tc.name+"/own_only", top+own, tc.query, own, line)
	}
}

func TestScheduleIntermediateGroup(t *testing.T) {
	const why = "为什么屏幕反复熄灭"
	const top = "# P-401 现象\n屏幕反复熄灭。\n"
	const cause = "### 原因\n接线松动。\n"
	checkSectionReadback(t, "other", top+"## P-402\n### 原因\n风扇磨损。\n", why, "", 1)
	checkSectionReadback(t, "same", top+"## P-401\n"+cause, why, cause, 1)
	checkSectionReadback(t, "other_parent_same_leaf", top+"## P-402\n### P-401 原因\n风扇磨损。\n", why, "", 1)
	checkSectionReadback(t, "same_parent_other_leaf", top+"## P-401\n### P-402 原因\n风扇磨损。\n", why, "", 1)
	const named = "# 主泵现象\n屏幕反复熄灭。\n"
	checkSectionReadback(t, "other_name", named+"## 备泵\n### 原因\n风扇磨损。\n", why, "", 1)
	checkSectionReadback(t, "same_name", named+"## 主泵\n"+cause, why, cause, 1)
	const title = "# 主泵\n## 现象\n屏幕反复熄灭。\n"
	const right = "## 主泵原因\n接线松动。\n"
	const wrong = "## 备泵原因\n风扇磨损。\n"
	checkSectionReadback(t, "title_other", title+wrong, why, "", 2)
	checkSectionReadback(t, "title_same", title+right, why, right, 2)
	checkSectionReadback(t, "title_other_first", title+wrong+right, why, right, 2)
	checkSectionReadback(t, "sibling_body_same", "# 手册\n## 甲机\n### 现象\n甲机屏幕反复熄灭。\n### 甲机\n原因：接线松动。\n", why, "### 甲机\n原因：接线松动。\n", 3)
}

func TestScheduleProtectsBaselineAcrossDepths(t *testing.T) {
	const symptom = "# 手册\n## 甲机现象\n运行中断。\n"
	const detail = "## 乙机原因\n运行期间乙机造成甲机停机。\n"
	const grouped = "# 手册\n## P-001\n### 现象\n运行中断。\n"
	const existing = "## P-003\n### 原因\n运行期间阀门堵塞。\n"
	const numbered = "# 手册\n## P-001 现象\n运行中断。\n"
	const same = "## 补充说明\n### P-001 原因\n运行期间接头松动。\n"
	const other = "## 补充说明\n### P-002 原因\n运行期间风扇停转。\n"
	for _, tc := range []struct{ name, top, neighbor, baseline, want string }{
		{"same_under_notes", numbered, "## P-001 原因\n供电异常。\n", same, ""},
		{"same_after_child", numbered, "### P-001 原因\n供电异常。\n", same, ""},
		{"same_inherited", grouped, "### 原因\n供电异常。\n", same, ""},
		{"code_in_group", grouped, "### 原因\n待确认。\n", "### E203 原因\n运行期间 P-001 供电中断。\n", ""},
		{"different_device_same_parent", grouped, "### 原因\n电源松脱。\n", "### P-002 原因\n运行期间风扇停转。\n", "电源松脱"},
		{"same_leaf_wrong_group", numbered, "## P-001 原因\n电源松脱。\n", "## P-002\n### P-001 原因\n运行期间风扇停转。\n", "电源松脱"},
		{"other_under_notes", numbered, "## P-001 原因\n电源松脱。\n", other, "电源松脱"},
		{"other_inherited", grouped, "### 原因\n电源松脱。\n", other, "电源松脱"},
		{"other_numbered_group", numbered, "## P-001 原因\n电源松脱。\n", existing, "电源松脱"},
		{"other_child", symptom, "### 丙机原因\n风扇停转。\n", detail, ""},
		{"unqualified_child", symptom, "### 原因\n风扇停转。\n", detail, ""},
		{"other_group", grouped, "## P-002 原因\n风扇停转。\n", existing, ""},
		{"unqualified_group", grouped, "## 原因\n风扇停转。\n", existing, ""},
		{"own_child", symptom, "### 甲机原因\n电源松脱。\n", "## 乙机原因\n运行期间阀门堵塞。\n", "电源松脱"},
		{"own_group", grouped, "## P-001 原因\n电源松脱。\n", existing, "电源松脱"},
	} {
		for _, e := range retrievalEngines(t, map[string]string{"manual.md": tc.top + tc.neighbor + tc.baseline}) {
			t.Run(tc.name+"/"+e.Mode, func(t *testing.T) {
				req := core.Request{Q: "为什么运行中断", Semantic: boolP(false), PerFile: 2}
				base := run(t, e, "+ask", req)
				if len(base.Items) != 2 || !strings.Contains(base.Items[0].Text, "运行中断") || !strings.Contains(base.Items[1].Text, "运行期间") {
					t.Fatal("首轮应只命中现象和末段具体依据")
				}
				req.Schedule = boolP(true)
				got := run(t, e, "+ask", req)
				rep, ok := core.ExtractScheduleReport(got.Strategy)
				if !ok || len(got.Items) != 2 || got.Items[0].Ref != base.Items[0].Ref {
					t.Fatal("调度改变了首项或突破了每文件名额")
				}
				if tc.want == "" {
					if rep.CallsUsed != 0 || rep.Readback != nil || rep.AddedCandidates != 0 || got.Items[1].Ref != base.Items[1].Ref {
						t.Fatalf("来源不明或属于其他对象的段落挤掉了已有依据：%q", got.Items[1].Text)
					}
				} else if rep.CallsUsed != 1 || rep.AddedCandidates != 1 || rep.Readback == nil ||
					got.Items[1].Ref != rep.Readback.AddedChunkRef || !strings.Contains(got.Items[1].Text, tc.want) {
					t.Fatalf("未补回本案依据：%q", got.Items[1].Text)
				}
				read := run(t, e, "files.read", core.Request{Ref: got.Items[1].Ref}).Data.(core.ReadData)
				if read.Text != got.Items[1].Text || read.Edition != base.Items[0].Edition || read.FileHash != base.Items[0].FileHash {
					t.Fatal("引用未读回同一文件版的实际依据")
				}
			})
		}
	}
}

func TestScheduleBaselineMentionsSubject(t *testing.T) {
	for _, tc := range []struct {
		name, top, neighbor, detail string
		keep                        bool
	}{
		{"group_name", "## 甲机\n### 现象", "### 原因", "### 乙机原因\n乙机过载造成甲机屏幕熄灭。", true},
		{"name", "## 甲机现象", "## 甲机原因", "## 乙机原因\n乙机过载造成甲机屏幕熄灭。", true},
		{"number", "## P-401 现象", "## P-401 原因", "## P-402 原因\nP-402 过载造成 P-401 屏幕熄灭。", true},
		{"numbered_pump", "## 1 号泵现象", "## 1 号泵原因", "## 2 号泵原因\n2 号泵过载造成1 号泵屏幕熄灭。", true},
		{"han_number", "## （十一）号泵现象", "## （十一）号泵原因", "## 现场记录\n原因：接触器断开造成（十一）号泵屏幕熄灭。", true},
		{"han_spaced", "## 十一号泵现象", "## （十一）号泵原因", "## 现场记录\n原因：接触器断开造成(十一)　号泵屏幕熄灭。", true},
		{"han_other", "## （十一）号泵现象", "## （十一）号泵原因", "## 现场记录\n原因：（十二）号泵的屏幕供电异常。", false},
		{"han_longer", "## （十一）号泵现象", "## （十一）号泵原因", "## 现场记录\n原因：二十一号泵的屏幕供电异常。", false},
		{"han_other_device", "## （十一）号泵现象", "## （十一）号泵原因", "## 现场记录\n原因：（十一）号阀的屏幕供电异常。", false},
		{"qualified_pump", "## （东）7号泵故障现象", "## （东）7 号泵原因", "## （东）8 号泵原因\n8 号泵过载造成7 号泵屏幕熄灭。", true},
		{"other_district", "## 东区7号泵现象", "## 东区7号泵原因", "## 现场记录\n原因：西区7号泵的屏幕供电异常。", false},
		{"same_district", "## 东区7号泵现象", "## 东区7号泵原因", "## 现场记录\n原因：东区7号泵的屏幕供电异常。", true},
		{"omitted_district", "## 东区7号泵现象", "## 东区7号泵原因", "## 现场记录\n原因：接触器断开造成7号泵屏幕熄灭。", true},
		{"other_district_brackets", "## （东）7号泵现象", "## （东）7号泵原因", "## 现场记录\n原因：（西）7号泵的屏幕供电异常。", false},
		{"district_list", "## 东区7号泵现象", "## 东区7号泵原因", "## 现场记录\n原因：东区6号泵、7号泵的屏幕供电异常。", true},
		{"bare_list", "## 东区7号泵现象", "## 东区7号泵原因", "## 现场记录\n原因：6号泵、7号泵的屏幕供电异常。", true},
		{"district_suffix_unmarked", "## 北区7号泵现象", "## 北区7号泵原因", "## 现场记录\n原因：东北区7号泵的屏幕供电异常。", true},
		{"district_suffix_marked", "## 北区7号泵现象", "## 北区7号泵原因", "## 现场记录\n原因：东北区：7号泵的屏幕供电异常。", false},
		{"district_suffix_slash", "## 北区7号泵现象", "## 北区7号泵原因", "## 现场记录\n原因：东北区／7号泵的屏幕供电异常。", false},
		{"district_suffix_list_mark", "## 北区7号泵现象", "## 北区7号泵原因", "## 现场记录\n原因：东北区、7号泵的屏幕供电异常。", false},
		{"narrative", "## 北区7号泵现象", "## 北区7号泵原因", "## 现场记录\n原因：接线破损导致北区7号泵的屏幕供电异常。", true},
		{"long_narrative", "## 检修区7号泵现象", "## 检修区7号泵原因", "## 现场记录\n原因：电压波动导致检修区7号泵的屏幕供电异常。", true},
		{"narrative_other", "## 北区7号泵现象", "## 北区7号泵原因", "## 现场记录\n原因：接线破损导致南区7号泵的屏幕供电异常。", false},
		{"bracket_suffix", "## （北区）7号泵现象", "## （北区）7号泵原因", "## 现场记录\n原因：（东北区）7号泵的屏幕供电异常。", false},
		{"district_after_verb", "## 北区7号泵现象", "## 北区7号泵原因", "## 现场记录\n原因：接线破损造成北区7号泵的屏幕供电异常。", true},
		{"both_districts", "## 东区7号泵现象", "## 东区7号泵原因", "## 现场记录\n原因：西区7号泵振动影响东区7号泵的屏幕供电。", true},
		{"qualified_other_number", "## （东）7号泵故障现象", "## （东）7 号泵原因", "## （东）8 号泵原因\n17 号泵的屏幕异常与供电有关。", false},
		{"other_pump", "## 1 号泵现象", "## 1 号泵原因", "## 2 号泵原因\n11 号泵的屏幕异常与供电有关。", false},
		{"longer_number", "## P-401 现象", "## P-401 原因", "## P-402 原因\nP-4010 的屏幕异常与电源故障有关。", false},
		{"body_name", "## 甲机现象", "## 甲机原因", "## 乙机\n原因：乙机过载造成甲机屏幕熄灭。", true},
		{"body_number", "## P-401 现象", "## P-401 原因", "## P-402\n原因：P-402 过载造成 P-401 屏幕熄灭。", true},
		{"body_longer_number", "## P-401 现象", "## P-401 原因", "## P-402\n原因：P-4010 的屏幕异常与电源故障有关。", false},
	} {
		nearby := tc.neighbor + "\n接线松动。\n"
		body := "# 手册\n" + tc.top + "\n屏幕反复熄灭。\n" + nearby + tc.detail + "\n"
		for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
			t.Run(tc.name+"/"+e.Mode, func(t *testing.T) {
				req := core.Request{Q: "为什么屏幕反复熄灭", Semantic: boolP(false), PerFile: 2}
				base := run(t, e, "+ask", req)
				if len(base.Items) != 2 || base.Items[1].Text != tc.detail+"\n" {
					t.Fatal("首轮应命中现象和末段具体依据")
				}
				req.Schedule = boolP(true)
				got := run(t, e, "+ask", req)
				rep, ok := core.ExtractScheduleReport(got.Strategy)
				if !ok || rep.CallsUsed > 1 || len(got.Items) != 2 || got.Items[0].Ref != base.Items[0].Ref {
					t.Fatal("补查超出预算或改变首项")
				}
				if tc.keep {
					if rep.Readback != nil || rep.AddedCandidates != 0 || got.Items[1].Ref != base.Items[1].Ref {
						t.Fatal("首轮依据正文引用了当前对象，不应被替换")
					}
				} else if rep.Readback == nil || got.Items[1].Ref != rep.Readback.AddedChunkRef || got.Items[1].Text != nearby {
					t.Fatal("不同编号或分区的记录不应挡住当前对象的依据")
				}
				read := run(t, e, "files.read", core.Request{Ref: got.Items[1].Ref}).Data.(core.ReadData)
				if read.Text != got.Items[1].Text || read.Edition != base.Items[0].Edition || read.FileHash != base.Items[0].FileHash {
					t.Fatal("应读回同一版本的最终依据")
				}
			})
		}
	}
}

func TestScheduleOverlappingDistrictNames(t *testing.T) {
	for _, tc := range []struct{ target, longer string }{{"北区", "东北区"}, {"检修区", "设备检修区"}} {
		near := "## " + tc.target + "7号泵原因\n接线松动。\n"
		manual := "# 手册\n## " + tc.target + "7号泵现象\n屏幕反复熄灭。\n" + near +
			"## 现场记录\n原因：" + tc.longer + "7号泵的屏幕供电异常。\n"
		for _, declaration := range []string{"other_file", "heading", "marked"} {
			sameFile := declaration != "other_file"
			docs := map[string]string{"manual.md": manual}
			heading := "## " + tc.longer + "7号泵现象\n水压偏低。\n"
			switch declaration {
			case "heading":
				docs["manual.md"] += heading
			case "marked":
				docs["manual.md"] += "## 设备清单\n（" + tc.longer + "）7号泵。\n"
			case "other_file":
				docs["other.md"] = heading
			}
			for _, e := range retrievalEngines(t, docs) {
				req := core.Request{Q: "为什么屏幕反复熄灭", Semantic: boolP(false), PerFile: 2}
				base := run(t, e, "+ask", req)
				if len(base.Items) != 2 || base.Items[1].LineStart != 6 {
					t.Fatal("首轮应命中现场记录")
				}
				req.Schedule = boolP(true)
				got := run(t, e, "+ask", req)
				rep, ok := core.ExtractScheduleReport(got.Strategy)
				if !ok || rep.CallsUsed > 1 || rep.ModelCallsUsed != 0 || len(got.Items) != 2 || got.Items[0].Ref != base.Items[0].Ref {
					t.Fatal("补查改变了首项或超出调用预算")
				}
				if sameFile {
					if rep.Readback == nil || rep.Readback.AddedChunkRef != got.Items[1].Ref || got.Items[1].Text != near {
						t.Errorf("%s %s %s：应根据本版独立名称排除其他分区", e.Mode, tc.longer, declaration)
					}
				} else if rep.Readback != nil || got.Items[1].Ref != base.Items[1].Ref {
					t.Errorf("%s %s：不能借其他文件中的名称替换首轮依据", e.Mode, tc.longer)
				}
			}
		}
	}
}

func TestScheduleDoesNotPromoteAmbiguousDistrict(t *testing.T) {
	const symptom = "# 手册\n## 北区7号泵现象\n屏幕反复熄灭。\n"
	for _, tc := range []struct {
		name, cause string
		add         bool
	}{
		{"clear", "## 原因\n北区7号泵接线松动。\n", true},
		{"no_other_object", "## 原因\n接线松动。\n", true},
		{"other", "## 原因\n南区7号泵接线松动。\n", false},
		{"other_number", "## 原因\n北区17号泵接线松动。\n", false},
		{"slash", "## 原因\n东北区／7号泵接线松动。\n", false},
		{"ascii_slash", "## 原因\n东北区/7号泵接线松动。\n", false},
		{"same_slash", "## 原因\n北区／7号泵接线松动。\n", true},
		{"other_device_in_other_district", "## 原因\n（西区）7号阀接线松动。\n", false},
		{"linked_device", "## 原因\n（西区）7号阀异常使（北区）7号泵停机。\n", true},
		{"linked_device_in_target_section", "## 北区7号泵原因\n（西区）7号阀接线松动。\n", true},
		{"same_number_elsewhere", "## 原因\n北区7号泵受（西区）7号阀泄漏影响。\n", true},
		{"ordinary_number", "## 原因\n（西区）7处接线松动，电压下降。\n", true},
		{"date", "## 原因\n（西区）7号，检查发现接线松动。\n", true},
		{"overlap", "## 原因\n东北区7号泵接线松动。\n", false},
		{"narrative", "## 原因\n接线松动导致北区7号泵停机。\n", false},
		{"conflicting_body", "## 北区7号泵原因\n（东北区）7号泵接线松动。\n", false},
	} {
		want := ""
		if tc.add {
			want = tc.cause
		}
		checkSiblingReadback(t, tc.name, symptom+tc.cause, "为什么屏幕反复熄灭", want)
	}
}

func TestScheduleRetainsNumberedBodyAtDefaultLimit(t *testing.T) {
	for _, tc := range []struct{ query, target, detail string }{
		{"为什么运行中断", "原因", "接触器断开造成（十一）号泵运行异常。"},
		{"运行中断怎么办", "措施", "切断（十一）号泵运行电源并更换接触器。"},
	} {
		body := "## （十一）号泵现象\n运行中断。\n## （十一）号泵" + tc.target + "\n待确认。\n" +
			"## 巡检\n运行中无告警。\n## 现场记录\n" + tc.target + "：" + tc.detail + "\n"
		for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
			t.Run(tc.target+"/"+e.Mode, func(t *testing.T) {
				req := core.Request{Q: tc.query, Semantic: boolP(false)}
				base := run(t, e, "+ask", req)
				if len(base.Items) != 3 || base.Items[2].LineStart != 7 {
					t.Fatal("首轮末项应为现场记录")
				}
				req.Schedule = boolP(true)
				got := run(t, e, "+ask", req)
				rep, ok := core.ExtractScheduleReport(got.Strategy)
				if !ok || rep.AddedCandidates != 0 || rep.Readback != nil || !slices.Equal(extractIDs(base.Items), extractIDs(got.Items)) {
					t.Fatal("待确认的小节不应挤掉现场记录")
				}
			})
		}
	}
}

func TestScheduleBodyOnlyEvidence(t *testing.T) {
	const why = "为什么屏幕反复熄灭"
	const both = "为什么屏幕反复熄灭，怎么办"
	const cause = "## P-401 原因\n待确认。\n"
	const action = "## P-401 处理\n检查接线。\n"
	const detail = "### P-401\n原因：P-401 的屏幕异常是电源断路导致的。\n"
	const resolution = "### P-401\n处理：P-401 的屏幕异常须断电复位。\n"
	for _, tc := range []struct {
		name, query, nearby, present, add string
		perFile                           int
	}{
		{"cause", why, cause, detail, "", 2},
		{"action", "屏幕反复熄灭怎么办", action, resolution, "", 2},
		{"subject_in_heading", why, cause, "### P-401\n原因：屏幕供电断路。\n", "", 2},
		{"different_target", why, cause, resolution, cause, 3},
		{"full", both, cause + action, detail, "", 2},
		{"missing_action", both, cause + action, detail, action, 3},
		{"missing_cause", both, action + cause, resolution, cause, 3},
	} {
		body := "# 维修手册\n## P-401 现象\n屏幕反复熄灭。\n" + tc.nearby + "## 补充说明\n" + tc.present
		for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
			t.Run(tc.name+"/"+e.Mode, func(t *testing.T) {
				req := core.Request{Q: tc.query, PerFile: tc.perFile, Semantic: boolP(false)}
				base := run(t, e, "+ask", req)
				if len(base.Items) != 2 || base.Items[0].LineStart != 2 || base.Items[1].Text != tc.present {
					t.Fatal("首轮应命中现象和补充说明中的具体依据")
				}
				req.Schedule = boolP(true)
				got := run(t, e, "+ask", req)
				rep, ok := core.ExtractScheduleReport(got.Strategy)
				if !ok || rep.CallsUsed > 1 || len(got.Items) < 2 || got.Items[0].Ref != base.Items[0].Ref || got.Items[len(got.Items)-1].Ref != base.Items[1].Ref {
					t.Fatalf("调度不应挤掉首轮证据：stop=%s calls=%d", rep.StopReason, rep.CallsUsed)
				}
				if tc.add == "" {
					if len(got.Items) != 2 || rep.Readback != nil || rep.AddedCandidates != 0 {
						t.Fatal("不应补入重复类别或超出名额")
					}
				} else if len(got.Items) != 3 || rep.Readback == nil || rep.Readback.AddedChunkRef != got.Items[1].Ref || got.Items[1].Text != tc.add {
					t.Fatal("有空位时只能补入缺失的类别")
				}
				for _, it := range got.Items[1:] {
					read := run(t, e, "files.read", core.Request{Ref: it.Ref}).Data.(core.ReadData)
					if read.Text != it.Text || read.Edition != base.Items[0].Edition || read.FileHash != base.Items[0].FileHash {
						t.Fatal("固定引用未读回同版原文")
					}
				}
			})
		}
	}
}

func TestScheduleMixedHeadingDepth(t *testing.T) {
	const symptom = "甲机运行中断。\n"
	const manual = "# 运维手册\n"
	const deep = manual + "## 甲机\n### 现象\n" + symptom
	for _, tc := range []struct {
		name, body, want string
	}{
		{"other_body", deep + "## 乙机\n原因：风扇停转。", ""},
		{"other_body_with_action_word", deep + "## 数据处理器\n原因：风扇停转。", ""},
		{"other_subsection", manual + "## 甲机现象\n" + symptom + "## 乙机\n### 原因\n风扇停转。", ""},
		{"other_number_prefix", manual + "## P-0010 现象\n" + symptom + "## P-001\n### 原因\n风扇停转。", ""},
		{"other_name_substring", manual + "## 备用主泵现象\n" + symptom + "## 主泵\n### 原因\n风扇停转。", ""},
		{"same_number", manual + "## P-001 现象\n" + symptom + "## P-001\n### 原因\n电源松脱。", "### 原因\n电源松脱。"},
		{"other_group_after_symptom", manual + "## 现象\n" + symptom + "## 乙机\n### 原因\n风扇停转。", ""},
		{"named_group_after_symptom", manual + "## 现象\n" + symptom + "## 甲机\n### 原因\n电源松脱。", "### 原因\n电源松脱。"},
		{"nested_before_other_hit", manual + "## 现象\n" + symptom + "### 原因\n电源松脱。\n## 乙机\n### 原因\n乙机运行期间风扇停转。", "### 原因\n电源松脱。\n"},
		{"parent_before_other_body", manual + "## 北区\n原因：电源松脱。\n### 现象\n" + symptom + "## 南区\n原因：风扇停转。", "## 北区\n原因：电源松脱。\n"},
		{"nested_cause", manual + "## 甲机现象\n" + symptom + "### 原因\n电源松脱。", "### 原因\n电源松脱。"},
		// 两个小节只有标题不同，正文均未标明对象。不能仅凭同一父节把描述性标题当作同一对象。
		{"sibling_body", deep + "### 记录\n原因：电源松脱。", ""},
		{"sibling_body_conflict", deep + "### 乙泵\n原因：电源松脱。", ""},
		{"root_cause", deep + "# 原因\n电源松脱。", "# 原因\n电源松脱。"},
		{"no_heading", "现象：" + symptom + "# 原因\n电源松脱。", "# 原因\n电源松脱。"},
	} {
		for _, e := range retrievalEngines(t, map[string]string{"manual.md": tc.body}) {
			t.Run(tc.name+"/"+e.Mode, func(t *testing.T) {
				req := core.Request{Q: "为什么甲机运行中断", Semantic: boolP(false)}
				base := run(t, e, "+ask", req)
				req.Schedule = boolP(true)
				got := run(t, e, "+ask", req)
				rep, _ := core.ExtractScheduleReport(got.Strategy)
				if tc.want == "" {
					if rep.StopReason != core.ScheduleStopNoNewEvidence || rep.Readback != nil || !slices.Equal(extractIDs(base.Items), extractIDs(got.Items)) {
						t.Fatalf("不应补入另一案例的原因：stop=%s added=%d", rep.StopReason, rep.AddedCandidates)
					}
					return
				}
				if rep.StopReason != core.ScheduleStopCompleted || rep.CallsUsed != 1 || rep.Readback == nil || len(got.Items) < 2 || got.Items[1].Ref != rep.Readback.AddedChunkRef {
					t.Fatalf("未补回同案例原因：stop=%s calls=%d", rep.StopReason, rep.CallsUsed)
				}
				read := run(t, e, "files.read", core.Request{Ref: rep.Readback.AddedChunkRef}).Data.(core.ReadData)
				if read.Text != tc.want || read.Edition != got.Items[0].Edition || read.FileHash != got.Items[0].FileHash {
					t.Fatalf("回读得到 %q，预期同版的 %q", read.Text, tc.want)
				}
			})
		}
	}
}

func TestScheduleKeepsNestedCauseWhenQueryOmitsGroup(t *testing.T) {
	const body = "# 运维手册\n## 现象\n甲机运行中断。\n### 处理\n重新通电。\n## 甲机\n### 原因\n运行期间发生掉电。\n"
	for _, e := range retrievalEngines(t, map[string]string{"manual.md": body}) {
		req := core.Request{Q: "为什么运行中断，怎么办", PerFile: 2, Semantic: boolP(false)}
		base := run(t, e, "+ask", req)
		req.Schedule = boolP(true)
		got := run(t, e, "+ask", req)
		rep, _ := core.ExtractScheduleReport(got.Strategy)
		if !hasAgentHitText(base.Items, "发生掉电") || !slices.Equal(extractIDs(base.Items), extractIDs(got.Items)) || rep.CallsUsed != 0 || rep.StopReason != core.ScheduleStopBudgetExhausted {
			t.Errorf("%s: 问题未写出组名时，不能用处理段挤掉已有原因：stop=%s", e.Mode, rep.StopReason)
		}
	}
}

func TestScheduleSkipsReadWhenWindowAlreadyCovered(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "gap.md", "## 现象\n运行中断。\n\n## 联系人\n运行维护部门。")
	counts := &scheduleCountingStore{Store: s}
	e.Repo = counts
	got := run(t, e, "+ask", core.Request{Q: "为什么运行中断", Schedule: boolP(true), Semantic: boolP(false)})
	rep, _ := core.ExtractScheduleReport(got.Strategy)
	if got.Returned != 2 || counts.reads != 0 || rep.CallsUsed != 0 || rep.StopReason != core.ScheduleStopNoNewEvidence {
		t.Fatalf("窗口内已无新块，仍回读 %d 次：%+v", counts.reads, rep)
	}
}
