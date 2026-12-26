package tests

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
)

func TestLocalHandleKeepsOnlyMemberFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(path, text string) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(dir, path), []byte(text), 0600))
	}
	write("one.md", "## First\nFOCUS\n## Second\nexcluded\n")
	write("other.md", "outside file contents")
	repo := &adapters.Local{Root: dir, KB: "demo", Origin: "local-scope", CacheDir: t.TempDir()}
	e := &core.Engine{Mode: "local", Repo: repo}
	kbs := []string{"demo"}
	v, err := repo.Snapshot(ctx, kbs)
	must(t, err)
	// 旧版句柄包含扫描过的全部文件，只有 ids 是实际入选的块。
	legacy := map[string]any{"view": v, "ids": []string{v.Documents[0].Chunks[0].ID}, "basis": "corpus"}
	must(t, repo.PutCache(ctx, "h_old", core.Cache{Owner: "tester", Kind: "handle", Kbs: kbs, Expires: time.Now().Add(time.Hour).Unix(), Data: json.RawMessage(core.JSON(legacy))}))
	handles := []string{"h_old"}
	for _, action := range []string{"search.keyword", "+ask", "files.grep"} {
		r := run(t, e, action, core.Request{Q: "FOCUS", SaveScope: "required"})
		h, err := repo.GetCache(ctx, r.Handle)
		must(t, err)
		if bytes.Contains(h.Data, []byte("outside file contents")) {
			t.Errorf("%s cached an unrelated document", action)
		}
		handles = append(handles, r.Handle)
	}
	write("other.md", "changed independently")
	for _, handle := range handles {
		tree := run(t, e, "files.tree", core.Request{Within: handle, SaveScope: "required"})
		if tree.Returned != 1 || tree.Items[0].Path != "one.md" || tree.SavedScope.Unit != "chunks" {
			t.Fatal(tree)
		}
		if got := run(t, e, "files.grep", core.Request{Pattern: "excluded", Within: tree.Handle}); got.Returned != 0 {
			t.Fatal("follow-up included another chunk from the same file")
		}
	}
	write("one.md", "modified member")
	for _, handle := range handles {
		_, err = e.Run(ctx, "files.tree", core.Request{Kbs: kbs, Within: handle}, "tester")
		code(t, err, "SCOPE_CHANGED")
	}
}

func TestLocalReadsIgnoreBrokenNonMembers(t *testing.T) {
	root := t.TempDir()
	member := filepath.Join(root, "member.md")
	other := filepath.Join(root, "other.md")
	must(t, os.WriteFile(member, []byte("FOCUS 正文"), 0600))
	must(t, os.WriteFile(other, []byte("OTHER 另一份"), 0600))
	repo := &adapters.Local{Root: root, KB: "demo", Origin: "local-refs", CacheDir: t.TempDir()}
	e := &core.Engine{Mode: "local", Repo: repo}
	hit := run(t, e, "search.keyword", core.Request{Q: "FOCUS", SaveScope: "required"})
	ref := hit.Items[0].Ref
	broken := run(t, e, "search.keyword", core.Request{Q: "OTHER"}).Items[0].Ref
	must(t, os.WriteFile(other, []byte{0xff}, 0600))
	kbs := []string{"demo"}
	_, err := e.Run(ctx, "files.tree", core.Request{Kbs: kbs}, "tester")
	code(t, err, "INVALID_ENCODING")
	tree := run(t, e, "files.tree", core.Request{Within: hit.Handle})
	one := run(t, e, "files.read", core.Request{Ref: ref}).Data.(core.ReadData)
	batch := run(t, e, "files.read", core.Request{Refs: []string{ref, broken, ref}}).Data.(core.ReadBatch)
	if tree.Returned != 1 || tree.Items[0].Path != "member.md" || one.Text != "FOCUS 正文" {
		t.Fatal(tree, one)
	}
	if batch.Reads[0].Status != "ok" || batch.Reads[1].Error == nil || batch.Reads[1].Error.Code != "INVALID_ENCODING" || batch.Reads[2].Status != "ok" {
		t.Fatalf("应只报告损坏文件对应的错误：%+v", batch.Reads)
	}
	must(t, os.Remove(member))
	_, err = e.Run(ctx, "files.tree", core.Request{Kbs: kbs, Within: hit.Handle}, "tester")
	code(t, err, "SCOPE_CHANGED")
	_, err = e.Run(ctx, "files.read", core.Request{Kbs: kbs, Ref: ref}, "tester")
	code(t, err, "REF_GONE")
}

func TestGrepHonorsFileAndChunkScopes(t *testing.T) {
	for _, e := range retrievalEngines(t, map[string]string{
		"body.md":   "---\nid: FrontOnly\n---\n# Intro\nBodyOnly\n",
		"meta.md":   "---\nid: FrontOnly\n---\n",
		"empty.txt": "",
	}) {
		t.Run(e.Mode, func(t *testing.T) {
			tree := run(t, e, "files.tree", core.Request{SaveScope: "required"})
			want := core.SavedScope{Members: 3, Unit: "files", Basis: "corpus"}
			checkSavedScope(t, e, tree, want)
			again := run(t, e, "files.tree", core.Request{Within: tree.Handle, SaveScope: "required"})
			checkSavedScope(t, e, again, want)
			for _, within := range []string{"", again.Handle} {
				r := run(t, e, "files.grep", core.Request{Pattern: "FrontOnly", Within: within, RequireComplete: true})
				if r.Returned != 2 || *r.Total.Value != 2 || r.Handle != "" || r.SavedScope != nil || len(r.Notes) == 0 {
					t.Fatalf("file metadata lost: %+v", r)
				}
				// 一部分命中没有块可对应，不能只保存其余的块。
				mixed := core.Request{Kbs: []string{"demo"}, Pattern: "FrontOnly|BodyOnly", Within: within}
				auto := run(t, e, "files.grep", mixed)
				if auto.Returned != 3 || auto.Handle != "" || auto.SavedScope != nil || len(auto.Notes) == 0 {
					t.Fatalf("incomplete scope: %+v", auto)
				}
				mixed.SaveScope = "required"
				_, err := e.Run(ctx, "files.grep", mixed, "tester")
				code(t, err, "CAPABILITY_UNAVAILABLE")
				mixed.SaveScope = "none"
				none := run(t, e, "files.grep", mixed)
				if none.Returned != 3 || none.Handle != "" || strings.Contains(strings.Join(none.Notes, " "), "partial handle") {
					t.Fatal(none)
				}
				f := []core.Filter{{Field: "path", Op: "eq", Value: "meta.md"}}
				one := run(t, e, "files.grep", core.Request{Pattern: "FrontOnly", Within: within, Filters: f})
				if one.Returned != 1 || one.Items[0].Path != "meta.md" {
					t.Fatal(one)
				}
			}
			block := run(t, e, "search.keyword", core.Request{Q: "BodyOnly", SaveScope: "required"})
			for _, within := range []string{block.Handle, run(t, e, "files.tree", core.Request{Within: block.Handle}).Handle} {
				r := run(t, e, "files.grep", core.Request{Pattern: "FrontOnly", Within: within, RequireComplete: true})
				if within == "" || *r.Total.Value != 0 || r.Returned != 0 {
					t.Fatal("chunk handle exposed front matter")
				}
				hit := run(t, e, "files.grep", core.Request{Pattern: "BodyOnly\n", Within: within})
				if hit.Returned != 1 || hit.Items[0].LineStart != 5 || hit.Items[0].LineEnd != 5 {
					t.Fatal(hit)
				}
			}
		})
	}
}

func TestServerGrepHandlePinsOnlySelectedChunks(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "lookup.md", "FOCUS 初版\n## More\n不在范围")
	pub(t, s, "other.md", "unrelated")
	hit := run(t, e, "files.grep", core.Request{Pattern: "FOCUS", SaveScope: "required"})
	cache, err := s.GetCache(ctx, hit.Handle)
	must(t, err)
	if bytes.Contains(cache.Data, []byte("unrelated")) || bytes.Contains(cache.Data, []byte("初版")) {
		t.Fatal("grep handle contains document bodies")
	}
	pub(t, s, "lookup.md", "新版")
	r := run(t, e, "files.grep", core.Request{Within: hit.Handle, Pattern: "初版|新版|不在范围"})
	if r.Returned != 1 || r.Items[0].Text != "初版" || r.Items[0].Edition != hit.Items[0].Edition {
		t.Fatal("follow-up did not retain the original range and edition")
	}
	must(t, s.Withdraw(ctx, "demo", "lookup.md"))
	_, err = e.Run(ctx, "files.grep", core.Request{Kbs: []string{"demo"}, Within: hit.Handle, Pattern: "初版"}, "tester")
	code(t, err, "VIEW_INVALIDATED")
	_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: hit.Items[0].Ref}, "tester")
	code(t, err, "REF_WITHDRAWN")
}

func TestGrepCapacityIgnoresEmptyMatches(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "lines.md", "🙂\n备用\n证据")
	e.MaxItems = 1
	req := core.Request{Kbs: []string{"demo"}, Pattern: "(?m)^|据", Limit: 1}
	r := run(t, e, "files.grep", req)
	if r.Returned != 1 || r.Items[0].Text != "据" || r.Items[0].LineStart != 3 || r.Items[0].CharStart != 6 {
		t.Fatal(r)
	}
	req.Pattern = "(?m)^|用|据"
	_, err := e.Run(ctx, "files.grep", req, "tester")
	code(t, err, "RESULT_TOO_LARGE")
}

func TestGrepUnicodeOffsetsAcrossDisjointSpans(t *testing.T) {
	s, e := setup(t)
	body := "## 一\n选中🙂值值\n## 二\n丢弃值\n## 三\n选中🙂值\n"
	pub(t, s, "ranges.md", body)
	scope := run(t, e, "search.keyword", core.Request{Q: "选中"})
	r := run(t, e, "files.grep", core.Request{Within: scope.Handle, Pattern: "值", SaveScope: "required"})
	checkSavedScope(t, e, r, core.SavedScope{Members: 2, Unit: "chunks", Basis: "corpus"})
	if r.Returned != 3 {
		t.Fatal(r)
	}
	for i, hit := range r.Items {
		start := hit.CharStart
		if hit.LineStart != []int{2, 2, 6}[i] || hit.LineEnd != hit.LineStart || hit.CharEnd != start+1 || string([]rune(body)[start:hit.CharEnd]) != "值" {
			t.Fatalf("incorrect location: %+v", hit)
		}
		data := run(t, e, "files.read", core.Request{Ref: hit.Ref, ContextLines: 1}).Data.(core.ReadData)
		if data.Text != "值" || data.Window == nil || data.Window.CiteStart != hit.LineStart || !strings.Contains(data.Window.Text, "选中") {
			t.Fatal(data)
		}
	}
}

func TestGraphNeighborsRetainsBackEdgesAndSelfLoops(t *testing.T) {
	s, _ := setup(t)
	pub(t, s, "out.md", "[[A]] --feeds--> [[B]]")
	pub(t, s, "back.md", "[[B]] --ack--> [[A]]")
	pub(t, s, "self.md", "[[A]] --mirrors--> [[A]]")
	e, err := (&build.Builder{Store: s}).EngineFor(ctx, []string{"demo"})
	must(t, err)
	for _, direction := range []string{"out", "in", "both"} {
		for _, depth := range []int{1, 2} {
			r := run(t, e, "graph.neighbors", core.Request{Name: "A", Direction: direction, Depth: depth, IncludeEvidence: true, RequireComplete: true})
			count := 3
			if direction != "both" && depth == 1 {
				count = 2
			}
			if *r.Total.Value != count || r.Total.Unit != "relations" || len(graphBatch(t, r).Reads) != count {
				t.Fatalf("%s depth %d: %+v", direction, depth, r)
			}
		}
	}
	partial := run(t, e, "graph.neighbors", core.Request{Name: "A", Direction: "out", Depth: 2, MaxExpansions: 1})
	if !partial.Coverage.ExecutionPartial || partial.Total.CalculationComplete {
		t.Fatal("exhausted traversal cannot report a complete total")
	}
	path := run(t, e, "graph.path", core.Request{FromID: "A", ToID: "A", Direction: "out", MaxHops: 3})
	if path.Returned != 0 {
		t.Fatal("shortest paths must remain cycle-free")
	}
}
