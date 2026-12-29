package tests

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/contracts"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/server"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
	"github.com/BlueSkyXN/XRAG/internal/store"
	"github.com/BlueSkyXN/XRAG/protocols/mcp"
)

func noteEngines(t *testing.T, docs map[string]string, check func(*testing.T, *core.Engine)) {
	t.Helper()
	t.Run("server", func(t *testing.T) {
		s, _ := setup(t)
		for p, body := range docs {
			pub(t, s, p, body)
		}
		check(t, compactEngine7(s))
	})
	t.Run("local", func(t *testing.T) {
		dir := noteDirectory(t, docs)
		check(t, &core.Engine{Repo: &adapters.Local{KB: "demo", Root: dir, Origin: "notes", CacheDir: t.TempDir()}, Mode: "local"})
	})
}

func TestNoteMetadataAndBacklinks(t *testing.T) {
	docs := map[string]string{}
	for _, p := range []string{"gateway.md", "duty.md", "archive/duty-copy.md"} {
		b, err := os.ReadFile(filepath.Join("..", "examples", "notes", p))
		must(t, err)
		docs[p] = string(b)
	}
	docs["near.md"] = "# GW-070\nTidalFox 的其他讨论\n`[[gateway]]`"
	docs["variant.md"] = "# GW-07.3\n## GW-07-2026\n都是不同的编号"
	docs["other/readme.md"] = "# 手册\n[[other/gateway#切换步骤]]\n[[../outside.md#标题]]"
	docs["escape.md"] = "[不在库内](../outside.md#标题)"
	noteEngines(t, docs, func(t *testing.T, e *core.Engine) {
		for _, tc := range []struct {
			q           core.Request
			path, route string
			total       int
		}{
			{core.Request{Q: "潮汐入口"}, "gateway.md", "alias", 1},
			{core.Request{Q: "tidalfox", Tag: "#网络"}, "gateway.md", "alias", 1},
			{core.Request{Q: "海风网关"}, "gateway.md", "title", 1},
			{core.Request{Q: "ARCHIVE/duty-copy"}, "archive/duty-copy.md", "path", 1},
			{core.Request{Q: "回退条件"}, "gateway.md", "heading", 1},
			{core.Request{Q: "^restore"}, "gateway.md", "block", 1},
			{core.Request{Q: "[[gateway#^restore|恢复]]"}, "gateway.md", "block", 1},
			{core.Request{Q: "[[gateway#切换步骤]]"}, "gateway.md", "heading", 1},
			{core.Request{Q: "[[gateway#不存在]]"}, "", "", 0},
			{core.Request{Q: "#交接"}, "duty.md", "tag", 1},
			{core.Request{Tag: "交接", LinkedTo: "gateway#切换步骤"}, "duty.md", "backlink", 1},
			{core.Request{LinkedTo: "gateway.md#^restore"}, "duty.md", "backlink", 1},
			{core.Request{LinkedTo: "other/gateway#切换步骤"}, "other/readme.md", "backlink", 1},
			{core.Request{LinkedTo: "gateway#切换步骤"}, "archive/duty-copy.md", "backlink", 3},
			{core.Request{Q: "GW-07"}, "", "", 0},
			{core.Request{LinkedTo: "模板"}, "", "", 0},
			{core.Request{Tag: "占位"}, "", "", 0},
			{core.Request{LinkedTo: "切换说明"}, "", "", 0},
			{core.Request{Q: "潮汐入口", Tag: "交接"}, "", "", 0},
		} {
			r := run(t, e, "search.notes", tc.q)
			if r.Total.Value == nil || *r.Total.Value != tc.total || r.Total.Unit != "files" || r.Returned != tc.total {
				t.Fatalf("wrong note count for %+v: %+v", tc.q, r)
			}
			if tc.total == 0 {
				continue
			}
			it := r.Items[0]
			if it.Kind != "file" || it.Path != tc.path || !slices.Contains(it.Routes, tc.route) || r.SavedScope == nil || r.SavedScope.Unit != "files" || r.SavedScope.Members != tc.total {
				t.Fatalf("bad file or scope: %+v", r)
			}
			if tc.route == "backlink" || tc.route == "block" || tc.route == "heading" {
				if it.LineStart < 1 || it.LineEnd != it.LineStart || it.LineStart > len(strings.Split(docs[it.Path], "\n")) {
					t.Fatalf("no source location: %+v", it)
				}
			}
			run(t, e, "files.read", core.Request{Ref: it.Ref})
		}
		for query, route := range map[string]string{"潮汐入口": "alias", "TidalFox": "alias", "请问潮汐入口是什么？": "alias", "What is TidalFox?": "alias", "gateway": "path", "[[gateway]]": "path", "海风网关": "title"} {
			r := run(t, e, "+ask", core.Request{Q: query, Trace: true})
			if r.Returned < 1 || r.Items[0].Path != "gateway.md" || !slices.Contains(r.Items[0].Routes, route) {
				t.Fatalf("navigation %q: %+v", query, r)
			}
		}
		for _, query := range []string{"[[gateway#切换步骤|说明]]", "[[gateway#^restore]]"} {
			r := run(t, e, "+ask", core.Request{Q: query})
			if r.Returned == 0 || r.Items[0].Path != "gateway.md" || !strings.Contains(r.Items[0].Text, "恢复原线路") {
				t.Fatalf("did not open the link target: %+v", r)
			}
		}
		// 别名不应改变全文精确计数。
		if r := run(t, e, "search.keyword", core.Request{Q: "TidalFox", RequireComplete: true}); r.Returned != 1 || r.Items[0].Path != "near.md" {
			t.Fatal(r)
		}
	})
}

func noteDirectory(t *testing.T, docs map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, body := range docs {
		name := filepath.Join(root, p)
		must(t, os.MkdirAll(filepath.Dir(name), 0700))
		must(t, os.WriteFile(name, []byte(body), 0600))
	}
	return root
}

func mountNotes(t *testing.T, s *store.Store, root, id, mount string) {
	t.Helper()
	must(t, s.AddSource(ctx, store.Source{KB: "demo", ID: id, Kind: "path", Root: root, Mount: mount}))
	j := claim(t, s, "build", map[string]any{"mode": "incremental"})
	(&build.Builder{Store: s}).Execute(ctx, j)
	job, err := s.Job(ctx, j.ID)
	must(t, err)
	if job.State != "succeeded" {
		t.Fatal(job.Error)
	}
}

func TestNoteBacklinksResolveWithinSourceMount(t *testing.T) {
	wiki, markdown := "[[ops/gate#Reset]]", "[入口](../ops/gate.md#Reset)"
	root := noteDirectory(t, map[string]string{
		"ops/gate.md":     "# 新手册\n## Reset\n步骤一",
		"ops-old/gate.md": "# 旧手册\n## Reset\n步骤二",
		"log/a.md":        "---\nrecord_id: A1\n---\n见 " + wiki,
		"log/b.md":        "---\nrecord_id: A2\n---\n见 " + markdown,
		"log/c.md":        "---\nrecord_id: A3\n---\n见 [[ops-old/gate#Reset]]",
		"log/out.md":      "[越出来源](../../outside.md#Reset)\n[[manual/ops/gate#Explicit]]",
	})
	s, _ := setup(t)
	server := compactEngine7(s)
	local := &core.Engine{Repo: &adapters.Local{KB: "demo", Root: root, Origin: "notes", CacheDir: t.TempDir()}, Mode: "local"}
	check := func(e *core.Engine, target, prefix string) {
		t.Run(e.Mode+"/"+target, func(t *testing.T) {
			r := run(t, e, "search.notes", core.Request{LinkedTo: target, RequireComplete: true, SaveScope: "required"})
			if r.Returned != 2 || r.Total.Value == nil || *r.Total.Value != 2 || r.SavedScope == nil || r.SavedScope.Members != 2 || r.SavedScope.Unit != "files" || r.Handle == "" {
				t.Fatalf("期望两份反链笔记，命中 %d 份，范围 %+v", r.Returned, r.SavedScope)
			}
			for i, want := range []struct{ path, mark string }{{"log/a.md", wiki}, {"log/b.md", markdown}} {
				it := r.Items[i]
				if it.Path != prefix+want.path || it.LineStart != 4 || it.LineEnd != 4 || len(it.Refs) != 1 {
					t.Fatalf("期望 %s 第 4 行，实际 %s 第 %d 行", prefix+want.path, it.Path, it.LineStart)
				}
				read := run(t, e, "files.read", core.Request{Ref: it.Refs[0]}).Data.(core.ReadData)
				if read.Path != it.Path || read.Text != want.mark {
					t.Fatalf("回读得到 %s %q", read.Path, read.Text)
				}
			}
			count := run(t, e, "data.aggregate", core.Request{Within: r.Handle, DistinctBy: "fields.record_id", RequireComplete: true}).Data.(map[string]any)
			if count["matched_files"] != 2 || count["distinct_count"] != 2 {
				t.Fatalf("反链范围统计有误：%+v", count)
			}
			again := run(t, e, "search.notes", core.Request{Within: r.Handle, LinkedTo: "ops/gate#Reset", RequireComplete: true})
			if again.Returned != 2 {
				t.Fatalf("范围内按来源相对路径只找回 %d 份", again.Returned)
			}
		})
	}
	check(local, "ops/gate#Reset", "")
	mountNotes(t, s, root, "primary", "manual")
	check(server, "ops/gate#Reset", "manual/")
	for target, want := range map[string]int{
		"gate#Reset": 3, "ops-old/gate#Reset": 1, "outside#Reset": 0,
		"manual/gate#Reset": 0, "ops/gate#Other": 0,
	} {
		if got := run(t, server, "search.notes", core.Request{LinkedTo: target, RequireComplete: true}).Returned; got != want {
			t.Errorf("%s 命中 %d 份，期望 %d 份", target, got, want)
		}
	}
	// 保留写明自身挂载的旧链接和原文引用。它也可能指向来源内的同名目录，
	// 所以两种完整路径都能查到候选，不能分别给出精确总数。
	var marker string
	for _, target := range []string{"manual/ops/gate#Explicit", "manual/manual/ops/gate#Explicit"} {
		r := run(t, server, "search.notes", core.Request{LinkedTo: target, SaveScope: "required"})
		if r.Returned != 1 || len(r.Items[0].Refs) != 1 || r.Total.Value != nil || len(r.Notes) == 0 || r.SavedScope == nil || r.SavedScope.Basis != "candidate" {
			t.Errorf("%s 未保留同来源的歧义候选", target)
			continue
		}
		ref := r.Items[0].Refs[0]
		if marker != "" && marker != ref || run(t, server, "files.read", core.Request{Ref: ref}).Data.(core.ReadData).Text != "[[manual/ops/gate#Explicit]]" {
			t.Fatal("同一标记应回读同一段原文")
		}
		marker = ref
		_, err := server.Run(ctx, "search.notes", core.Request{Kbs: []string{"demo"}, LinkedTo: target, RequireComplete: true}, "tester")
		code(t, err, "INCOMPLETE_RESULT")
	}
	// 相对链接中恰好也有名为 manual 的子目录。它不能被当成另一来源的挂载。
	must(t, os.WriteFile(filepath.Join(root, "log/nested.md"), []byte("[其他手册](../manual/ops/gate.md#Reset)"), 0600))
	mountNotes(t, s, root, "secondary", "manual-old/team")
	check(server, "manual/ops/gate#Reset", "manual/")
	check(server, "manual-old/team/ops/gate.md#Reset", "manual-old/team/")
	nested := run(t, server, "search.notes", core.Request{LinkedTo: "manual-old/team/manual/ops/gate#Reset"})
	if nested.Returned != 1 || nested.Items[0].Path != "manual-old/team/log/nested.md" {
		t.Fatal("嵌套目录的完整路径未准确命中")
	}
}

func TestAmbiguousWikiBacklinksRetainEvidenceAndRejectStrictCounts(t *testing.T) {
	s, _ := setup(t)
	e := compactEngine7(s)
	root := noteDirectory(t, map[string]string{
		"log/a.md": "---\nrecord_id: M1\n---\n[同源](../manual/p.md#H)",
		"log/z.md": "---\nrecord_id: W1\n---\n[[Manual/p.md#H|入口]]",
	})
	mountNotes(t, s, root, "notes", "archive")
	// 旧索引没有笔记投影。链接指向的文件在两个来源都尚未创建。
	must(t, s.DB.Do(ctx, func(c *db.Conn) error {
		return c.Exec("UPDATE query_document SET data=json_remove(data,'$.query_note') WHERE path='archive/log/z.md'")
	}))
	const short, full = "manual/p#H", "archive/manual/p#H"
	before := run(t, e, "search.notes", core.Request{LinkedTo: short, RequireComplete: true, SaveScope: "required"})
	if before.Returned != 2 || before.SavedScope == nil || before.SavedScope.Basis != "corpus" || len(before.Items[1].Refs) != 1 {
		t.Fatal("登记前两条链接都指向归档内路径")
	}
	// 只登记一个空目录，不构建。现有句柄的成员保持原样，重新检索要识别新增的歧义。
	must(t, s.AddSource(ctx, store.Source{KB: "demo", ID: "primary", Kind: "path", Root: t.TempDir(), Mount: "manual"}))
	old := run(t, e, "data.aggregate", core.Request{Within: before.Handle, DistinctBy: "fields.record_id", RequireComplete: true})
	if old.Data.(map[string]any)["distinct_count"] != 2 {
		t.Fatal("旧句柄的成员发生了变化")
	}
	for _, target := range []string{short, full} {
		t.Run(target, func(t *testing.T) {
			q := core.Request{Kbs: []string{"demo"}, LinkedTo: target, Limit: 1, SaveScope: "required"}
			r := run(t, e, "search.notes", q)
			check := func(page core.Response, members int) {
				t.Helper()
				if page.Returned != 1 || page.Total.Value != nil || page.Total.Accuracy != "unknown" || page.Total.CalculationComplete ||
					page.SavedScope == nil || page.SavedScope.Basis != "candidate" || page.SavedScope.Members != members ||
					len(page.Notes) != 1 || !strings.Contains(page.Notes[0], "Wiki") || !strings.Contains(page.Notes[0], "../") {
					t.Fatalf("缺少歧义提示或错误签发了精确范围：%+v %+v %v", page.Total, page.SavedScope, page.Notes)
				}
			}
			page := r
			if target == full {
				check(r, 2) // 首屏只有明确的 Markdown，歧义标记在第二页。
				if r.Items[0].Path != "archive/log/a.md" || r.NextCursor == "" {
					t.Fatal("分页条件不成立")
				}
				page = run(t, e, "results.page", core.Request{ResultID: r.ResultID, Cursor: r.NextCursor})
				check(page, 2)
			} else {
				check(r, 1)
			}
			it := page.Items[0]
			if it.Path != "archive/log/z.md" || len(it.Refs) != 1 || it.Refs[0] != before.Items[1].Refs[0] ||
				run(t, e, "files.read", core.Request{Ref: it.Refs[0]}).Data.(core.ReadData).Text != "[[Manual/p.md#H|入口]]" {
				t.Fatal("未保留原标记引用")
			}
			_, err := s.SaveKnowledge(store.WithActor(ctx, "tester"), store.Knowledge{KB: "demo", Title: "t", Body: "b", Refs: []string{r.SummaryRef}})
			code(t, err, "INCOMPLETE_RESULT")
			q.RequireComplete = true
			for _, within := range []string{"", before.Handle} {
				q.Within = within
				_, err = e.Run(ctx, "search.notes", q, "tester")
				code(t, err, "INCOMPLETE_RESULT")
			}
			tree := run(t, e, "files.tree", core.Request{Within: r.Handle, SaveScope: "required"})
			for _, h := range []string{r.Handle, tree.Handle} {
				count := core.Request{Kbs: q.Kbs, Within: h, DistinctBy: "fields.record_id", RequireComplete: true}
				for _, filters := range [][]core.Filter{nil, {{Field: "path", Op: "eq", Value: "archive/log/a.md"}}} {
					count.Filters = filters
					_, err = e.Run(ctx, "data.aggregate", count, "tester")
					code(t, err, "INCOMPLETE_RESULT")
				}
			}
		})
	}
	filtered := run(t, e, "search.notes", core.Request{LinkedTo: full, RequireComplete: true, Filters: []core.Filter{{Field: "path", Op: "eq", Value: "archive/log/a.md"}}})
	if filtered.Returned != 1 || len(filtered.Notes) != 0 || filtered.SavedScope == nil || filtered.SavedScope.Basis != "corpus" {
		t.Fatal("范围外的歧义干扰了明确命中")
	}
}

func TestWikiBacklinksPreferCertainVisibleEvidence(t *testing.T) {
	s, _ := setup(t)
	e := compactEngine7(s)
	root := noteDirectory(t, map[string]string{
		"log/md.md":   "# 日志\n## 未确认\nselectedword\n[[manual/p#H]]\n## 确认\nproofword\n[入口](../manual/p.md#H)",
		"log/wiki.md": "# 日志\n[[manual/p#H]]\n[[../manual/p#H]]",
		"log/near.md": "# 邻近目录\n[[manual-old/p#H]]\n[[archive/p#Self]]\n[[../p#Self]]",
	})
	mountNotes(t, s, root, "notes", "archive")
	must(t, s.AddSource(ctx, store.Source{KB: "demo", ID: "src", Kind: "path", Root: t.TempDir(), Mount: "manual"}))
	q := core.Request{LinkedTo: "archive/manual/p#H", RequireComplete: true}
	r := run(t, e, "search.notes", q)
	if r.Returned != 2 || !r.Total.CalculationComplete || len(r.Notes) != 0 || r.SavedScope == nil || r.SavedScope.Basis != "corpus" {
		t.Fatal("同篇有独立的明确证据，应精确计入")
	}
	for i, link := range []string{"[入口](../manual/p.md#H)", "[[../manual/p#H]]"} {
		if len(r.Items[i].Refs) != 1 {
			t.Fatal("缺少确定链接的区间引用")
		}
		read := run(t, e, "files.read", core.Request{Ref: r.Items[i].Refs[0]}).Data.(core.ReadData)
		if read.Text != link {
			t.Fatalf("回读了 %q，期望 %q", read.Text, link)
		}
	}
	for name, n := range map[string]int{"p#H": 3, "manual-old/p#H": 1, "archive/p#Self": 1, "manual/p#Missing": 0} {
		got := run(t, e, "search.notes", core.Request{LinkedTo: name, RequireComplete: true})
		if got.Returned != n || len(got.Notes) != 0 {
			t.Errorf("明确查询 %s 的结果不符", name)
		} else if name == "archive/p#Self" && got.Items[0].LineStart != 4 {
			t.Error("同来源也应优先采用明确的相对链接")
		}
	}
	q.Within = run(t, e, "search.keyword", core.Request{Q: "selectedword", SaveScope: "required"}).Handle
	q.RequireComplete = false
	maybe := run(t, e, "search.notes", q)
	if maybe.Returned != 1 || maybe.Items[0].LineStart != 4 || maybe.SavedScope == nil || maybe.SavedScope.Unit != "chunks" || maybe.SavedScope.Basis != "candidate" {
		t.Fatal("范围外的确定链接不能替当前块消歧")
	}
	q.RequireComplete = true
	q.Within = run(t, e, "search.keyword", core.Request{Q: "proofword", SaveScope: "required"}).Handle
	if clear := run(t, e, "search.notes", q); clear.Returned != 1 || clear.Items[0].LineStart != 7 || len(clear.Notes) != 0 {
		t.Fatal("明确块应能独立核对")
	}
}

func TestAskRecoversAnExactSectionOutsideThe500CandidateWindow(t *testing.T) {
	log := "# 维修记录\n" + strings.Repeat("## 摘录\nZX-713 ZX-713 ZX-713\n", 520)
	guide := "# 手册\ncoveronly\n## ZX-713\n" + strings.Repeat("先确认开关状态。", 80)
	for _, name := range []string{"guide.md", "ZX-713.md"} {
		t.Run(name, func(t *testing.T) {
			checkSectionOutsideWindow(t, name, map[string]string{"log.md": log, name: guide})
		})
	}
}

func checkSectionOutsideWindow(t *testing.T, name string, docs map[string]string) {
	noteEngines(t, docs, func(t *testing.T, e *core.Engine) {
		var v core.View
		var err error
		if e.Mode == "server" {
			v, err = e.Repo.(core.CompactReader).QueryView(ctx, []string{"demo"}, nil, false)
		} else {
			v, err = e.Repo.Snapshot(ctx, []string{"demo"})
		}
		must(t, err)
		ranked, err := e.Repo.(core.RelaxedLexical).RelaxedLexical(ctx, v, "ZX-713")
		must(t, err)
		if len(ranked) != 500 {
			t.Fatalf("fixture needs a full lexical window, got %d", len(ranked))
		}
		for _, d := range v.Documents {
			if d.Path == name {
				for _, c := range d.Chunks {
					if slices.ContainsFunc(ranked, func(r core.Ranked) bool { return r.ID == c.ID }) {
						t.Fatal("target already within lexical window")
					}
				}
			}
		}
		r := run(t, e, "+ask", core.Request{Q: "ZX-713", Limit: 1, PerFile: 1})
		if r.Returned != 1 || r.Items[0].Path != name || !strings.HasPrefix(r.Items[0].Text, "## ZX-713") || !slices.Contains(r.Items[0].Routes, "heading") {
			t.Fatalf("未补回定义段，首条为 %v", headingHits(r))
		}
		if name == "ZX-713.md" {
			if !slices.Contains(r.Items[0].Routes, "path") {
				t.Fatal("丢失文件名匹配依据")
			}
			cover := run(t, e, "search.keyword", core.Request{Q: "coveronly", SaveScope: "required"})
			if cover.Returned != 1 {
				t.Fatal("封面范围必须只有一个块")
			}
			for _, q := range []core.Request{{Q: "ZX-713", Within: cover.Handle}, {Q: "[[ZX-713]]"}} {
				got := run(t, e, "+ask", q)
				if got.Returned == 0 || got.Items[0].ChunkID != cover.Items[0].ChunkID {
					t.Fatalf("%q 应打开可见的文件入口，实际 %v", q.Q, headingHits(got))
				}
			}
		}
		scoped := run(t, e, "+ask", core.Request{Q: "ZX-713", Filters: []core.Filter{{Field: "path", Op: "eq", Value: "log.md"}}})
		if scoped.Returned == 0 {
			t.Fatal("missing scoped candidates")
		}
		for _, item := range scoped.Items {
			if item.Path != "log.md" {
				t.Fatal("supplement crossed path filter", item)
			}
		}
	})
}

func TestAskDefinitionKeepsDocumentMatchAndSection(t *testing.T) {
	section := "## ZX-713\n先确认开关状态。"
	docs := map[string]string{
		"alias.md":  "---\naliases: [ZX-713]\n---\n# 手册\n" + section,
		"record.md": "---\nrecord_id: ZX-713\n---\n# 记录\n" + section,
		"title.md":  "---\ntitle: ZX-713\n---\n# 设备\n" + section,
		"cover.md":  "# ZX-713\n\n" + section,
	}
	reasons := map[string]string{"alias.md": "alias", "record.md": "record_id", "title.md": "title", "cover.md": "title"}
	noteEngines(t, docs, func(t *testing.T, e *core.Engine) {
		r := run(t, e, "+ask", core.Request{Q: "ZX-713", PerFile: 1})
		if r.Returned != len(docs) {
			t.Fatalf("应保留每篇文档的定义段，实际命中 %v", headingHits(r))
		}
		for _, it := range r.Items {
			if it.Text != section || !slices.Contains(it.Routes, reasons[it.Path]) || !slices.Contains(it.Routes, "heading") {
				t.Errorf("%s 的定义或匹配依据丢失：%q %v", it.Path, it.Text, it.Routes)
			}
		}
	})
}

func TestAskCodeSectionUnderSameTitle(t *testing.T) {
	const title = "# ZX-713\n\n"
	const definition = "## ZX-713\n\n先确认开关状态。"
	docs := map[string]string{
		"plain/ZX-713.md": title + definition,
		"intro/ZX-713.md": "导语\n" + title + definition,
		"only/ZX-713.md":  "导语\n" + title,
		"bare/ZX-713.md":  title + "## ZX-713\n",
		"empty/ZX-713.md": title + "先确认开关状态。\n\n## ZX-713\n \n",
		"scope/ZX-713.md": "pickword\n" + title + "coveronly\n" + definition + " pickword",
	}
	for i := 0; i < 520; i++ {
		docs[fmt.Sprintf("noise-%03d.md", i)] = strings.Repeat("ZX-713 ", 16)
	}
	noteEngines(t, docs, func(t *testing.T, e *core.Engine) {
		scope := run(t, e, "search.keyword", core.Request{Q: "coveronly", SaveScope: "required"})
		subset := run(t, e, "search.keyword", core.Request{Q: "pickword", SaveScope: "required"})
		if scope.Returned != 1 || subset.Returned != 2 {
			t.Fatal("应分别选中封面，以及不含封面的导语和子节")
		}
		for _, query := range []string{"ZX-713", "ZX-713 是什么错误"} {
			for _, perFile := range []int{0, 1} {
				r := run(t, e, "+ask", core.Request{Q: query, PerFile: perFile, Trace: true})
				if !slices.ContainsFunc(r.Trace, func(s core.Step) bool { return s.Stage == "keyword" && s.Count == 500 }) {
					t.Fatal("未填满词法窗口")
				}
				for name, line := range map[string]int{"plain": 3, "intro": 4, "only": 2, "bare": 1, "empty": 1, "scope": 5} {
					path := name + "/ZX-713.md"
					i := slices.IndexFunc(r.Items, func(it core.Item) bool { return it.Path == path })
					needsBody := strings.Contains(docs[path], "先确认开关状态")
					if i < 0 || r.Items[i].LineStart != line || strings.Contains(r.Items[i].Text, "先确认开关状态") != needsBody {
						t.Errorf("%q per_file=%d，期望 %s:%d，实际 %v", query, perFile, path, line, headingHits(r))
					}
				}
			}
			// 仅查目标文件时，标题和小节已在词法候选内，也要在每文件裁剪之前选对原文。
			q := core.Request{Q: query, PerFile: 1, Filters: []core.Filter{{Field: "path", Op: "eq", Value: "intro/ZX-713.md"}}}
			if r := run(t, e, "+ask", q); r.Returned != 1 || r.Items[0].Text != definition {
				t.Errorf("限定文件查询 %q 返回 %v", query, headingHits(r))
			}
			if r := run(t, e, "+ask", core.Request{Q: query, Within: scope.Handle}); r.Returned != 1 || r.Items[0].ChunkID != scope.Items[0].ChunkID {
				t.Errorf("编号查义越过块范围：%v", headingHits(r))
			}
			q = core.Request{Q: query, Within: subset.Handle, PerFile: 1}
			if r := run(t, e, "+ask", q); r.Returned != 1 || !strings.HasPrefix(r.Items[0].Text, definition) {
				t.Errorf("导语不应挤掉范围内的定义：%q %v", query, headingHits(r))
			}
		}
	})
}

func TestNoteAndAggregateKeepOnlyScopedChunks(t *testing.T) {
	noteEngines(t, map[string]string{
		"notes.md": "---\nteam: A\naliases: [Vela]\n---\n# Shared\n## Visible\nselectedword #交班 [[known]]\n## Secret\nomittedword #未选 [[unknown]] ^hidden",
		"more.md":  "---\nteam: B\naliases: [Vela]\n---\n# Out\n[[known]]",
	}, func(t *testing.T, e *core.Engine) {
		r := run(t, e, "search.keyword", core.Request{Q: "selectedword", SaveScope: "required"})
		if r.Returned != 1 {
			t.Fatal(r)
		}
		for _, q := range []core.Request{{Tag: "未选"}, {LinkedTo: "unknown"}, {Q: "^hidden"}, {Q: "Secret"}} {
			q.Within = r.Handle
			if nr := run(t, e, "search.notes", q); nr.Returned != 0 || nr.Handle != "" {
				t.Fatal("widened scope", nr)
			}
		}
		n := run(t, e, "search.notes", core.Request{Tag: "交班", LinkedTo: "known", Within: r.Handle, SaveScope: "required"})
		if n.Returned != 1 || n.SavedScope.Unit != "chunks" || n.Items[0].ChunkID != r.Items[0].ChunkID {
			t.Fatal(n)
		}
		tree := run(t, e, "files.tree", core.Request{Within: n.Handle})
		source := run(t, e, "files.read", core.Request{Ref: tree.Items[0].Ref}).Data.(core.ReadData)
		if source.Kind != "chunk" || strings.Contains(source.Text, "omittedword") {
			t.Fatalf("tree widened a chunk handle: %+v", source)
		}
		nav := run(t, e, "+ask", core.Request{Q: "Vela", Within: n.Handle, SaveScope: "required"})
		if nav.Returned != 1 || nav.Items[0].ChunkID != r.Items[0].ChunkID {
			t.Fatal(nav)
		}
		count := run(t, e, "data.aggregate", core.Request{GroupBy: []string{"fields.team"}, Within: nav.Handle})
		if count.Returned != 1 || count.Total.Scope != "candidate" || count.Handle != "" || len(count.Items[0].Refs) != 1 {
			t.Fatal(count)
		}
		ref, err := core.DecodeRef(count.Items[0].Refs[0])
		must(t, err)
		if ref.ChunkID != r.Items[0].ChunkID {
			t.Fatal("unscoped support", ref)
		}
		_, err = e.Run(ctx, "data.aggregate", core.Request{Kbs: []string{"demo"}, Within: nav.Handle, RequireComplete: true}, "tester")
		code(t, err, "INCOMPLETE_RESULT")
	})
}

func TestScopedNoteKeepsExactPositionAndChunk(t *testing.T) {
	body := "# 手册\n## 核对\nselectedword\n步骤一\n步骤二 #交接\n见 [[gateway#切换|说明]]\n## 未选\n[[hidden]]"
	noteEngines(t, map[string]string{"note.md": body}, func(t *testing.T, e *core.Engine) {
		scope := run(t, e, "search.keyword", core.Request{Q: "selectedword", SaveScope: "required"})
		for _, tc := range []struct {
			q    core.Request
			line int
			text string
		}{
			{core.Request{LinkedTo: "gateway#切换"}, 6, "[[gateway#切换|说明]]"},
			{core.Request{Tag: "交接"}, 5, "#交接"},
		} {
			tc.q.Within = scope.Handle
			r := run(t, e, "search.notes", tc.q)
			if r.Returned != 1 || r.SavedScope == nil || r.SavedScope.Unit != "chunks" || r.SavedScope.Members != 1 {
				t.Fatal("命中未保留单块范围", r)
			}
			it := r.Items[0]
			if it.LineStart != tc.line || it.LineEnd != tc.line || len(it.Refs) != 1 ||
				it.CharEnd <= it.CharStart || string([]rune(body)[it.CharStart:it.CharEnd]) != tc.text {
				t.Errorf("期望第 %d 行的 %s，得到 %d–%d 行，区间引用 %d 个", tc.line, tc.text, it.LineStart, it.LineEnd, len(it.Refs))
				continue
			}
			if it.ChunkID != scope.Items[0].ChunkID || it.Ref != scope.Items[0].Ref || strings.Contains(it.Text, "hidden") {
				t.Fatal("命中脱离了原块")
			}
			data := run(t, e, "files.read", core.Request{Ref: it.Refs[0], ContextLines: 1}).Data.(core.ReadData)
			if data.Text != tc.text || data.Window == nil || data.Window.CiteStart != tc.line {
				t.Fatalf("引用与命中不一致：%+v", data)
			}
			if out := run(t, e, "search.notes", core.Request{Within: r.Handle, LinkedTo: "hidden"}); out.Returned != 0 {
				t.Fatal("后续查询扩大了块范围")
			}
		}
	})
}

func TestLocalFilteredResultReadsDoNotParseUnrelatedFiles(t *testing.T) {
	root, cache := t.TempDir(), t.TempDir()
	for _, dir := range []string{"ok", "bad"} {
		must(t, os.Mkdir(filepath.Join(root, dir), 0700))
	}
	for _, team := range []string{"A", "B"} {
		body := fmt.Sprintf("---\nteam: %s\nrecord_id: T-%s\n---\n# 工单\n#交接", team, team)
		must(t, os.WriteFile(filepath.Join(root, "ok", team+".md"), []byte(body), 0600))
	}
	must(t, os.WriteFile(filepath.Join(root, "bad", "broken.md"), []byte("---\ninvalid"), 0600))
	engine := func(origin string) *core.Engine {
		return &core.Engine{Mode: "local", Repo: &adapters.Local{Root: root, CacheDir: cache, Origin: origin, KB: "demo"}}
	}
	e := engine("notes")
	filters := []core.Filter{{Field: "path", Op: "prefix", Value: "ok/"}}
	count := run(t, e, "data.aggregate", core.Request{Filters: filters, GroupBy: []string{"fields.team"}, DistinctBy: "fields.record_id"})
	notes := run(t, e, "search.notes", core.Request{Filters: filters, Tag: "交接"})
	if count.Returned != 2 || notes.Returned != 2 {
		t.Fatal("范围内的两份工单未全部计入")
	}
	for name, ref := range map[string]string{
		"summary": count.SummaryRef, "group": count.Items[0].Ref, "support": count.Items[0].Refs[0], "notes": notes.SummaryRef,
	} {
		t.Run(name, func(t *testing.T) {
			r := run(t, engine("notes"), "files.read", core.Request{Ref: ref})
			if r.Data == nil || name == "summary" && !strings.Contains(core.JSON(r.Data), `"distinct_count":2`) {
				t.Fatalf("无法回读限定范围的结果：%+v", r.Data)
			}
		})
	}
	q := core.Request{Ref: count.SummaryRef, Kbs: []string{"demo"}}
	_, err := engine("other").Run(ctx, "files.read", q, "tester")
	code(t, err, "REF_ORIGIN_MISMATCH")
	_, err = e.Run(ctx, "files.read", q, "other")
	code(t, err, "PERMISSION_DENIED")
	q.Kbs = []string{"demo", "other"}
	_, err = e.Run(ctx, "files.read", q, "tester")
	code(t, err, "PERMISSION_DENIED")
	_, err = e.Run(ctx, "data.aggregate", core.Request{Kbs: []string{"demo"}}, "tester")
	code(t, err, "INVALID_FRONTMATTER")
}

func TestAggregateUnitsRangesPagingAndEvidence(t *testing.T) {
	docs := map[string]string{}
	for i, x := range []struct{ team, id, day, minutes string }{
		{"A", "P1", "2026-02-01", "0"}, {"A", "P1", "2026-02-02", "45"}, {"A", "P2", "2026-02-03", "50"},
		{"A", "P3", "2026-02-04", "90"}, {"B", "P1", "2026-02-05", "60"}, {"B", "P4", "2026-02-06", "\"90\""},
	} {
		docs[fmt.Sprintf("%d.md", i)] = fmt.Sprintf("---\nteam: %s\nrecord_id: %s\nopened: %s\nminutes: %s\n---\n# 相同标题\n计数词\n## 第二段\n计数词", x.team, x.id, x.day, x.minutes)
	}
	noteEngines(t, docs, func(t *testing.T, e *core.Engine) {
		q := core.Request{GroupBy: []string{"fields.team"}, DistinctBy: "fields.record_id", Limit: 1, RequireComplete: true}
		r := run(t, e, "data.aggregate", q)
		assertData := func(resp core.Response, files, unique int) {
			data := resp.Data.(map[string]any)
			if fmt.Sprint(data["matched_files"]) != fmt.Sprint(files) || fmt.Sprint(data["distinct_count"]) != fmt.Sprint(unique) {
				t.Fatalf("counts %+v", resp)
			}
		}
		assertData(r, 6, 4)
		if r.Total.Unit != "groups" || *r.Total.Value != 2 || r.Returned != 1 || r.NextCursor == "" || r.Handle != "" || r.Items[0].Fields["count"] != 3 || r.Items[0].Fields["files"] != 4 || len(r.Items[0].Refs) != 3 {
			t.Fatal(r)
		}
		next := run(t, e, "results.page", core.Request{ResultID: r.ResultID, Cursor: r.NextCursor})
		assertData(next, 6, 4)
		if next.Returned != 1 || fmt.Sprint(next.Items[0].Fields["count"]) != "2" || next.NextCursor != "" {
			t.Fatal(next)
		}
		metric := run(t, e, "files.read", core.Request{Ref: r.SummaryRef})
		if !strings.Contains(core.JSON(metric.Data), "\"distinct_count\":4") {
			t.Fatal(metric)
		}
		for _, ref := range r.Items[0].Refs {
			run(t, e, "files.read", core.Request{Ref: ref})
		}
		q.Filters = []core.Filter{{Field: "fields.minutes", Op: "gte", Value: 45}, {Field: "fields.opened", Op: "lt", Value: "2026-02-05"}}
		assertData(run(t, e, "data.aggregate", q), 3, 3)
		q.Filters = q.Filters[:1]
		assertData(run(t, e, "data.aggregate", q), 4, 3)
		for _, a := range []string{"search.keyword", "files.tree", "search.notes"} {
			rq := core.Request{Filters: q.Filters, RequireComplete: true}
			if a == "search.keyword" {
				rq.Q = "计数词"
				rq.CountBy = "files"
			}
			if a == "search.notes" {
				rq.Q = "相同标题"
			}
			if out := run(t, e, a, rq); out.Total.Value == nil || *out.Total.Value != 4 || out.Total.Unit != "files" {
				t.Fatal(out)
			}
		}
		q.Filters = []core.Filter{{Field: "fields.minutes", Op: "gt", Value: 900}}
		assertData(run(t, e, "data.aggregate", q), 0, 0)
		for _, bad := range []core.Request{
			{DistinctBy: "fields.unknown"}, {Filters: []core.Filter{{Field: "fields.opened", Op: "gt", Value: "2026-02-29"}}},
			{Filters: []core.Filter{{Field: "fields.minutes", Op: "lt", Value: "60"}}},
			{Filters: []core.Filter{{Field: "title", Op: "gte", Value: 3}}},
		} {
			bad.Kbs = []string{"demo"}
			_, err := e.Run(ctx, "data.aggregate", bad, "tester")
			code(t, err, "FILTER_UNSUPPORTED")
		}
	})
}

func TestLegacyNoteEditionAndCatalogOnlyAggregate(t *testing.T) {
	s, _ := setup(t)
	d := pub(t, s, "a.md", "---\nteam: A\n---\n# Old\n#归档 [[gateway]]")
	must(t, s.DB.Do(ctx, func(c *db.Conn) error {
		return c.Exec("UPDATE query_document SET data=json_remove(data,'$.query_note') WHERE id=?", d.Edition)
	}))
	e := compactEngine7(s)
	notes := run(t, e, "search.notes", core.Request{LinkedTo: "gateway", SaveScope: "required"})
	if notes.Returned != 1 {
		t.Fatal(notes)
	}
	pub(t, s, "a.md", "---\nteam: B\n---\n# New\n#新建 [[other]]")
	if x := run(t, e, "search.notes", core.Request{Tag: "归档", Within: notes.Handle}); x.Returned != 1 || x.Items[0].Edition != d.Edition {
		t.Fatal(x)
	}
	old := run(t, e, "data.aggregate", core.Request{GroupBy: []string{"fields.team"}, Within: notes.Handle})
	if !strings.Contains(core.JSON(old.Items[0].Fields), "\"A\"") {
		t.Fatal(old)
	}
	stats := &store.QueryStats{}
	actual, err := e.Run(store.WithQueryStats(ctx, stats), "data.aggregate", core.Request{Kbs: []string{"demo"}, GroupBy: []string{"fields.team"}}, "tester")
	must(t, err)
	if stats.CatalogRowsScanned != 1 || stats.ChunksMaterialized != 0 || stats.QueryDocsLoaded != 0 || !strings.Contains(core.JSON(actual.Items[0].Fields), "\"B\"") {
		t.Fatalf("aggregate used chunks or stale data: %+v %+v", actual, stats)
	}
	must(t, s.Withdraw(ctx, "demo", "a.md"))
	_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: actual.SummaryRef}, "tester")
	code(t, err, "VIEW_INVALIDATED")
}

func TestNoteRangeOpensNearEndOfLongSource(t *testing.T) {
	body := "# 原文\n" + strings.Repeat("早期记录。\n", 4200) + "复查 [[gateway#切换步骤|说明]] 之后切换。\n"
	noteEngines(t, map[string]string{"log.md": body}, func(t *testing.T, e *core.Engine) {
		r := run(t, e, "search.notes", core.Request{LinkedTo: "gateway"})
		if r.Returned != 1 || len(r.Items[0].Refs) != 1 || r.Items[0].LineStart != 4202 || r.Items[0].CharStart < 20000 || r.SavedScope.Unit != "files" {
			t.Fatal(r)
		}
		data := run(t, e, "files.read", core.Request{Ref: r.Items[0].Refs[0], ContextLines: 2}).Data.(core.ReadData)
		if data.Kind != "document_range" || data.Text != "[[gateway#切换步骤|说明]]" || data.Window == nil || data.Window.CiteStart != 4202 || !strings.Contains(data.Window.Text, "之后切换") {
			t.Fatal(data)
		}
	})
}

func TestNoteAdjacentVisibleChunks(t *testing.T) {
	body := "selected " + strings.Repeat("中", 1189) + "[[target]] selected"
	noteEngines(t, map[string]string{"a.md": body}, func(t *testing.T, e *core.Engine) {
		scope := run(t, e, "search.keyword", core.Request{Q: "selected", SaveScope: "required"})
		same := run(t, e, "search.notes", core.Request{Within: scope.Handle, LinkedTo: "target", RequireComplete: true})
		if scope.Returned != 2 || same.Returned != 1 || same.SavedScope.Unit != "chunks" || same.SavedScope.Members != 2 {
			t.Fatal(same)
		}
		read := run(t, e, "files.read", core.Request{Ref: same.Items[0].Ref}).Data.(core.ReadData)
		if read.Kind != "document_range" || read.Text != "[[target]]" {
			t.Fatal(read)
		}
		first := run(t, e, "search.keyword", core.Request{Q: "selected", PerFile: 1, SaveScope: "required"})
		if r := run(t, e, "search.notes", core.Request{Within: first.Handle, LinkedTo: "target"}); r.Returned != 0 {
			t.Fatal("read past selected span", r)
		}
	})
}

func TestAggregateArchiveKeepsChunkIdentity(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "a.md", "---\naliases: [Vela]\nrecord_id: x\n---\n## Visible\nselected\n## Extra\nexcluded")
	r := run(t, e, "+ask", core.Request{Q: "Vela", SaveScope: "required"})
	a := run(t, e, "data.aggregate", core.Request{Within: r.Handle, DistinctBy: "fields.record_id"})
	actor := store.WithActor(ctx, "tester")
	for i, ref := range []string{a.SummaryRef, a.Items[0].Ref} {
		_, err := s.SaveKnowledge(actor, store.Knowledge{KB: "demo", Title: fmt.Sprint("归档", i), Kind: "fact", Body: "计数依据", Refs: []string{ref}})
		must(t, err)
		item, found, err := s.ReadEvidence(actor, ref, "tester", []string{"demo"})
		must(t, err)
		if !found {
			t.Fatal("missing evidence")
		}
		deps := item.(map[string]any)["source_refs"].([]any)
		if len(deps) != 1 || deps[0].(map[string]any)["c"] != r.Items[0].ChunkID {
			t.Fatal("wrong scope", deps)
		}
	}
}

func TestNoteAndDataTransportParity(t *testing.T) {
	s, _ := setup(t)
	pub(t, s, "note.md", "---\nteam: 研发\nrecord_id: OM11\nminutes: 30\n---\n# 试验\n#测试/单元 [[主体]]")
	key, err := s.CreateKey(ctx, "notes", "reader", []string{"demo"})
	must(t, err)
	ts := httptest.NewServer(server.New(s, &build.Builder{Store: s}, nil))
	defer ts.Close()
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	must(t, os.WriteFile(keyFile, []byte(key), 0600))
	base := []string{"--config", filepath.Join(dir, "profile.json"), "--kb", "demo", "--server", ts.URL, "--key-file", keyFile}
	for _, tc := range []struct {
		tool, kind string
		args       map[string]any
		cmd        []string
	}{
		{"search_notes", "file", map[string]any{"tag": "测试", "linked_to": "主体"}, []string{"search", "notes", "--tag", "测试", "--linked-to", "主体"}},
		{"data_aggregate", "group", map[string]any{"group_by": []string{"fields.team"}, "distinct_by": "fields.record_id"}, []string{"data", "aggregate", "--group-by", "fields.team", "--distinct-by", "fields.record_id"}},
	} {
		tc.args["kbs"] = []string{"demo"}
		for _, out := range []map[string]any{
			checkedMCP(t, runHTTPMCPCall(t, ts.URL, key, tc.tool, tc.args)),
			checkedMCP(t, runStdioMCPCall(t, base, tc.tool, tc.args)),
			object(t, cliQuery(t, base, tc.cmd...)),
		} {
			if out["returned"] != float64(1) || out["items"].([]any)[0].(map[string]any)["kind"] != tc.kind {
				t.Fatal(out)
			}
		}
		table := string(cliQuery(t, base, append(tc.cmd, "--format", "table")...))
		if tc.kind == "group" && (!strings.Contains(table, "distinct fields.record_id: 1") || !strings.Contains(table, "研发")) || tc.kind == "file" && !strings.Contains(table, "backlink") {
			t.Fatal(table)
		}
	}
}

func TestNoteDataContractsAndDirectDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"search.notes", `{}`, false}, {"search.notes", `{"tag":"夜班","linked_to":"gateway"}`, true},
		{"data.aggregate", `{"group_by":["fields.team"],"distinct_by":"fields.id"}`, true},
		{"data.aggregate", `{"group_by":["a","b","c","d"]}`, false},
		{"data.aggregate", `{"sql":"SELECT 1"}`, false}, {"data.aggregate", `{"path":"outside.sqlite"}`, false},
	} {
		spec, ok := contracts.Find(tc.name)
		if !ok {
			t.Fatal(tc.name)
		}
		_, err := contracts.Decode(spec, []byte(tc.body))
		if (err == nil) != tc.valid {
			t.Fatalf("%s %s: %v", tc.name, tc.body, err)
		}
	}
	for _, s := range []mcp.Server{{}, {ChunksOnly: true}, {LegacyQueries: true}} {
		names := map[string]bool{}
		for _, tool := range s.Tools() {
			names[tool["name"].(string)] = true
			if tool["name"] == "search_keyword" {
				rangeOff := s.ChunksOnly || s.LegacyQueries
				if strings.Contains(core.JSON(tool["inputSchema"]), "\"gte\"") == rangeOff {
					t.Fatal("incorrect range capabilities")
				}
			}
		}
		hidden := s.ChunksOnly || s.LegacyQueries
		if names["data_aggregate"] == hidden || names["search_notes"] == hidden || names["data_query"] || names["data_export"] {
			t.Fatal(names)
		}
	}
}
