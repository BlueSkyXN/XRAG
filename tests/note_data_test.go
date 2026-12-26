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
		dir := t.TempDir()
		for p, body := range docs {
			name := filepath.Join(dir, p)
			must(t, os.MkdirAll(filepath.Dir(name), 0700))
			must(t, os.WriteFile(name, []byte(body), 0600))
		}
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

func TestAskRecoversAnExactSectionOutsideThe500CandidateWindow(t *testing.T) {
	log := "# 维修记录\n" + strings.Repeat("## 摘录\nZX-713 ZX-713 ZX-713\n", 520)
	guide := "# 手册\n## ZX-713\n" + strings.Repeat("先确认开关状态。", 80)
	noteEngines(t, map[string]string{"log.md": log, "guide.md": guide}, func(t *testing.T, e *core.Engine) {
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
			if d.Path == "guide.md" {
				for _, c := range d.Chunks {
					if slices.ContainsFunc(ranked, func(r core.Ranked) bool { return r.ID == c.ID }) {
						t.Fatal("target already within lexical window")
					}
				}
			}
		}
		r := run(t, e, "+ask", core.Request{Q: "ZX-713", Limit: 1})
		if r.Returned != 1 || r.Items[0].Path != "guide.md" || !strings.HasPrefix(r.Items[0].Text, "## ZX-713") || !slices.Contains(r.Items[0].Routes, "heading") {
			t.Fatal(r)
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
