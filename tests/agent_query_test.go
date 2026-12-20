package tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func checkSavedScope(t *testing.T, e *core.Engine, r core.Response, want core.SavedScope) {
	t.Helper()
	if r.Handle == "" || r.SavedScope == nil || *r.SavedScope != want {
		t.Fatalf("saved scope = %+v, want %+v", r.SavedScope, want)
	}
	desc := run(t, e, "handles.describe", core.Request{ID: r.Handle, Kbs: r.Kbs})
	if desc.Total.Unit != want.Unit || desc.Total.Scope != want.Basis || desc.Total.Value == nil || *desc.Total.Value != want.Members {
		t.Fatalf("handle description disagrees with saved_scope: %+v", desc.Total)
	}
}

func TestAgentFileCountAndSavedScope(t *testing.T) {
	s, server := setup(t)
	root := t.TempDir()
	for p, body := range map[string]string{"a.md": sixChunkSplitDoc(), "b.md": "KEEP2 other file", "c.md": "untouched"} {
		pub(t, s, p, body)
		must(t, os.WriteFile(filepath.Join(root, p), []byte(body), 0600))
	}
	local := &core.Engine{Mode: "local", Repo: &adapters.Local{KB: "demo", Origin: "local-agent", Root: root, CacheDir: t.TempDir()}}
	for _, e := range []*core.Engine{server, local} {
		t.Run(e.Mode, func(t *testing.T) {
			full := run(t, e, "files.tree", core.Request{})
			checkSavedScope(t, e, full, core.SavedScope{Members: 3, Unit: "files", Basis: "corpus"})
			for _, within := range []string{"", full.Handle} {
				req := core.Request{Q: "KEEP2", CountBy: "files", Within: within, RequireComplete: true, Limit: 1}
				r := run(t, e, "search.keyword", req)
				if r.Total.Value == nil || *r.Total.Value != 2 || r.Total.Unit != "files" || r.MatchedChunks == nil || *r.MatchedChunks != 3 || r.Returned != 1 || r.NextCursor == "" {
					t.Fatalf("file count: %+v chunks=%v", r.Total, r.MatchedChunks)
				}
				checkSavedScope(t, e, r, core.SavedScope{Members: 3, Unit: "chunks", Basis: "corpus"})
				next := run(t, e, "results.page", core.Request{ResultID: r.ResultID, Cursor: r.NextCursor})
				if next.Returned != 2 || *next.Total.Value != 2 || *next.MatchedChunks != 3 || *next.SavedScope != *r.SavedScope {
					t.Fatal("page lost count or scope")
				}
				listed := run(t, e, "files.tree", core.Request{Within: r.Handle})
				checkSavedScope(t, e, listed, *r.SavedScope)
				if *run(t, e, "search.keyword", core.Request{Q: "DROP4", Within: listed.Handle, CountBy: "files"}).Total.Value != 0 {
					t.Fatal("file count widened a partial scope")
				}
				req.PerFile = 1
				p := run(t, e, "search.keyword", req)
				checkSavedScope(t, e, p, core.SavedScope{Members: 2, Unit: "chunks", Basis: "candidate", Reason: "per_file"})
				if *p.Total.Value != 2 || *p.MatchedChunks != 3 || p.Total.Scope != "corpus" {
					t.Fatal(p.Total)
				}
				req.Within = p.Handle
				req.SaveScope = "none"
				sub := run(t, e, "search.keyword", req)
				if sub.Total.Scope != "candidate" || *sub.MatchedChunks != 2 || sub.SavedScope != nil || sub.Handle != "" {
					t.Fatal(sub.Total)
				}
			}
			zero := run(t, e, "search.keyword", core.Request{Q: "ZZZNOHIT", CountBy: "files", RequireComplete: true})
			if *zero.Total.Value != 0 || *zero.MatchedChunks != 0 || zero.Total.Unit != "files" || zero.SavedScope != nil || zero.Handle != "" {
				t.Fatal(zero)
			}
		})
	}
}

func TestAgentFileCountBoundedIndexAndEvidence(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "a.md", sixChunkDoc("MATCHED"))
	pub(t, s, "b.md", "MATCHED more")
	must(t, s.CreateKB(ctx, "other", "Other"))
	doc, err := core.Parse("other", "a.md", "MATCHED", core.ID("ed_"), "manual")
	must(t, err)
	must(t, s.Stage(ctx, doc))
	must(t, s.Publish(ctx, doc, store.Job{}, "", ""))
	e.MaxItems = 1
	for _, per := range []int{0, 1} {
		req := core.Request{Kbs: []string{"demo", "other"}, Q: "MATCHED", CountBy: "files", PerFile: per, RequireComplete: true}
		r := run(t, e, "search.keyword", req)
		if *r.Total.Value != 3 || *r.MatchedChunks != 8 || r.CacheComplete || r.SavedScope != nil || r.Handle != "" {
			t.Fatal(r)
		}
		req.SaveScope = "required"
		_, err := e.Run(ctx, "search.keyword", req, "tester")
		code(t, err, "HANDLE_TOO_LARGE")
	}
	r := run(t, e, "search.keyword", core.Request{Q: "MATCHED", CountBy: "files", RequireComplete: true})
	_, err = s.SaveKnowledge(store.WithActor(ctx, "tester"), store.Knowledge{KB: "demo", Title: "count", Body: "2 files", Refs: []string{r.SummaryRef}})
	must(t, err)
	read := run(t, e, "files.read", core.Request{Ref: r.SummaryRef})
	m := read.Data.(map[string]any)["metric"].(map[string]any)
	if m["unit"] != "files" || m["value"] != float64(2) {
		t.Fatal(m)
	}
	direct, _, _ := direct8(t, 3)
	_, err = direct.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "x", CountBy: "files"}, "tester")
	code(t, err, "CAPABILITY_UNAVAILABLE")
}

func TestAgentScheduleRequiresBothCauseAndAction(t *testing.T) {
	const body = "# 中断\n\n## 现象\n设备连续运行约两周后，后台再也看不到新的运行记录，但设备本身工作正常。\n\n## 原因\n写入队列被长期占满，后续条目全部被丢弃。\n\n## 处理\n清理存储空间并调低采样频率后，运行记录恢复。"
	s, server := setup(t)
	pub(t, s, "gap.md", body)
	root := t.TempDir()
	must(t, os.WriteFile(filepath.Join(root, "gap.md"), []byte(body), 0600))
	local := &core.Engine{Mode: "local", Repo: &adapters.Local{Root: root, KB: "demo", Origin: "local-missing-section", CacheDir: t.TempDir()}}
	for _, e := range []*core.Engine{local, server} {
		t.Run(e.Mode, func(t *testing.T) {
			req := core.Request{Q: "为什么设备本身工作正常，但后台看不到新的运行记录？如何处理？", Limit: 5, Semantic: boolP(false)}
			baseline := run(t, e, "+ask", req)
			if !hasAgentHitText(baseline.Items, "清理存储空间") || hasAgentHitText(baseline.Items, "写入队列被长期占满") {
				t.Fatal("expected action only in initial hits")
			}
			req.Schedule = boolP(true)
			got := run(t, e, "+ask", req)
			rep, ok := core.ExtractScheduleReport(got.Strategy)
			if !ok || rep.CallsUsed != 1 || rep.ModelCallsUsed != 0 || rep.StepsExecuted != 1 || !hasAgentHitText(got.Items, "写入队列被长期占满") || !hasAgentHitText(got.Items, "清理存储空间") {
				t.Fatalf("missing cause or action: %+v", rep)
			}
			req.Within = baseline.Handle
			restricted := run(t, e, "+ask", req)
			rep, _ = core.ExtractScheduleReport(restricted.Strategy)
			if rep.CallsUsed != 0 || hasAgentHitText(restricted.Items, "写入队列被长期占满") {
				t.Fatal("partial handle widened")
			}
		})
	}
}

func hasAgentHitText(items []core.Item, text string) bool {
	for _, item := range items {
		if strings.Contains(item.Text, text) {
			return true
		}
	}
	return false
}

func TestAgentScheduleWholeChunkBudget(t *testing.T) {
	body := "# 提示\n\n## 现象\n后台看不到新的运行记录。\n\n## 原因\n先检查队列。\n结果异常。\n请看下一行。\n" + strings.Repeat("重复说明", 180) + "\n"
	s, server := setup(t)
	pub(t, s, "long.md", body)
	root := t.TempDir()
	must(t, os.WriteFile(filepath.Join(root, "long.md"), []byte(body), 0600))
	local := &core.Engine{Mode: "local", Repo: &adapters.Local{Root: root, KB: "demo", Origin: "local-budget", CacheDir: t.TempDir()}}
	for _, e := range []*core.Engine{local, server} {
		t.Run(e.Mode, func(t *testing.T) {
			req := core.Request{Q: "为什么后台看不到新的运行记录", Schedule: boolP(true), Semantic: boolP(false)}
			allowed := run(t, e, "+ask", req)
			if len(allowed.Items) < 2 || !hasAgentHitText(allowed.Items, "重复说明") {
				t.Fatal("test requires a long neighboring chunk")
			}
			n := len([]rune(allowed.Items[1].Text))
			for _, limit := range []int{100, n - 1, n} {
				req.ScheduleBudget = &core.ScheduleBudget{MaxChars: core.IntPtr(limit)}
				got := run(t, e, "+ask", req)
				rep, _ := core.ExtractScheduleReport(got.Strategy)
				if rep.ExtraCharsUsed > limit || rep.CallsUsed != 1 {
					t.Fatal(rep)
				}
				if limit < n {
					if rep.StopReason != core.ScheduleStopBudgetExhausted || !rep.FallbackToBaseline || rep.Readback != nil || rep.AddedCandidates != 0 || hasAgentHitText(got.Items, "重复说明") || got.SavedScope.Members != 1 {
						t.Fatalf("over budget: %+v", rep)
					}
				} else if rep.StopReason != core.ScheduleStopCompleted || rep.ExtraCharsUsed != n || !hasAgentHitText(got.Items, "重复说明") {
					t.Fatalf("allowed at exact bound: %+v", rep)
				}
			}
		})
	}
}
