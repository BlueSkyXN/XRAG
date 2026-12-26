package tests

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/cli"
)

func headingHits(r core.Response) []string {
	var hits []string
	for _, it := range r.Items {
		line, _, _ := strings.Cut(it.Text, "\n")
		hits = append(hits, it.Path+" "+line)
	}
	return hits
}

// 语义路线刻意偏向提及编号的说明文，检验融合后的排序和分页。
func TestAskCodeHeadingHybrid(t *testing.T) {
	s, _ := setup(t)
	ts, calls := embed5(t)
	ep := adapters.Endpoint{URL: ts.URL, Model: "m1", Dimension: 2}
	for _, path := range []string{"01-overview.md", "02-errors.md"} {
		body, err := os.ReadFile("../examples/docs/" + path)
		must(t, err)
		if path == "01-overview.md" {
			vectorDoc7(t, s, ep, path, string(body), []float64{1, 0})
		} else {
			// 定义段只有词法命中，说明文同时被两路召回，普通 RRF 将说明文排在前面。
			pub(t, s, path, string(body))
		}
	}
	b := &build.Builder{Store: s, Config: adapters.Config{Embedding: &ep}}
	e, err := b.EngineFor(ctx, []string{"demo"})
	must(t, err)
	e.Repo = queryOnly7{s}
	q := core.Request{Q: "E203 是什么错误", Limit: 1, PerFile: 1, Trace: true}
	got := run(t, e, "+ask", q)
	if got.Returned != 1 || !strings.Contains(got.Items[0].Text, "E203 表示日志写入队列已满") ||
		!slices.Equal(got.Items[0].Routes, []string{"keyword"}) || got.Strategy["semantic"] != true {
		t.Fatalf("混合检索首条应为定义段，实际 %v", headingHits(got))
	}
	next := run(t, e, "results.page", core.Request{ResultID: got.ResultID, Cursor: got.NextCursor, Limit: 1})
	if calls.Load() != 1 || next.Returned != 1 || next.Items[0].Path != "01-overview.md" || next.NextCursor != "" ||
		!slices.Equal(next.Items[0].Routes, []string{"keyword", "semantic"}) {
		t.Fatalf("翻页后模型调用 %d 次，第二页 %+v", calls.Load(), next.Items)
	}
	for stage, want := range map[string]string{"fusion": next.Items[0].ChunkID, "exact_code_heading": got.Items[0].ChunkID} {
		i := slices.IndexFunc(got.Trace, func(step core.Step) bool { return step.Stage == stage })
		if i < 0 || len(got.Trace[i].IDs) == 0 || got.Trace[i].IDs[0] != want {
			t.Fatalf("%s 首条与预期不符：%+v", stage, got.Trace)
		}
	}
	strict := run(t, e, "search.keyword", core.Request{Q: "E203", CountBy: "files", RequireComplete: true})
	if strict.Total.Value == nil || *strict.Total.Value != 2 || strict.MatchedChunks == nil || *strict.MatchedChunks != 3 {
		t.Fatalf("严格关键词统计发生变化：%+v", strict)
	}
	local, err := cli.LocalEngine(cli.Profile{Type: "local", Root: "../examples/docs", KBs: []string{"demo"}, Origin: "local-demo"}, t.TempDir())
	must(t, err)
	got = run(t, local, "+ask", q)
	if got.Returned != 1 || !strings.Contains(got.Items[0].Text, "E203 表示日志写入队列已满") || got.Strategy["semantic"] != false {
		t.Fatalf("本地词法检索应命中定义段，实际 %v", headingHits(got))
	}
}

type headingReranker struct{ first string }

func (r *headingReranker) Rank(_ context.Context, _ string, items []core.Item) ([]core.Item, error) {
	r.first = items[0].Path
	return items, nil
}

func TestAskCodeHeadingBeforePerFile(t *testing.T) {
	for _, e := range retrievalEngines(t, map[string]string{
		"guide.md": "# 手册\n## ZX-570\nZX-57 ZX-57 ZX-57。\n## ZX-57\n" + strings.Repeat("这是正文。", 60),
		"notes.md": "# ZX-57 与 ZX-570 的区别\nZX-57 ZX-57 ZX-57 ZX-57 ZX-57。",
	}) {
		t.Run(e.Mode, func(t *testing.T) {
			for _, query := range []string{"ZX-57", "What is zx-57?", "错误码 ZX-57 的含义"} {
				got := run(t, e, "+ask", core.Request{Q: query, Limit: 1, PerFile: 1})
				if got.Returned != 1 || !strings.HasPrefix(got.Items[0].Text, "## ZX-57\n") {
					t.Errorf("%s 首条未命中定义段：%v", query, headingHits(got))
				}
			}
			for _, query := range []string{"ZX-57 与 ZX-570 的区别", "ZX-57 和 AB-42", "ZX-57 的复发记录"} {
				got := run(t, e, "+ask", core.Request{Q: query})
				if got.Returned < 2 || got.Items[0].Path != "notes.md" {
					t.Errorf("%s 改变了原排序：%v", query, headingHits(got))
				}
			}
			filter := []core.Filter{{Field: "path", Op: "eq", Value: "notes.md"}}
			tree := run(t, e, "files.tree", core.Request{Filters: filter, SaveScope: "required"})
			for _, req := range []core.Request{{Q: "ZX-57", Filters: filter}, {Q: "ZX-57", Within: tree.Handle}} {
				got := run(t, e, "+ask", req)
				if got.Returned != 1 || got.Items[0].Path != "notes.md" {
					t.Fatalf("范围外的标题参与了排序：%+v", got.Items)
				}
			}
			rank := &headingReranker{}
			e.Rerank = rank
			got := run(t, e, "+ask", core.Request{Q: "ZX-57", Rerank: boolP(true)})
			if rank.first != "notes.md" || got.Items[0].Path != "notes.md" {
				t.Fatalf("改变了显式重排的输入或输出：%s, %+v", rank.first, got.Items)
			}
		})
	}
}
