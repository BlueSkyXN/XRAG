package adapters

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/BlueSkyXN/XRAG/core"
)

func scanLocal(t *testing.T, l *Local) core.View {
	t.Helper()
	v, err := l.Snapshot(context.Background(), []string{l.KB})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func writeLocal(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLocalIncrementalScan(t *testing.T) {
	ctx := context.Background()
	l := &Local{Root: t.TempDir(), Origin: "test", KB: "demo"}
	a := filepath.Join(l.Root, "a.md")
	b := filepath.Join(l.Root, "b.txt")
	writeLocal(t, a, "alpha")
	writeLocal(t, b, "keep keep")
	before := scanLocal(t, l)
	first := l.index.Load()
	keep := before.Documents[1].Chunks[0]
	words := first.frequencies(keep)
	if words.counts["keep"] != 2 {
		t.Fatal(words)
	}
	// 模拟文件稳定后的再次扫描，不依赖测试机的时间戳精度或额外等待。
	first.started = time.Now().Add(2 * time.Second)
	again := scanLocal(t, l)
	if !reflect.DeepEqual(before.Documents, again.Documents) {
		t.Fatal("unchanged scan changed the view")
	}
	if canReuseLocalFile(first.files["b.txt"].info, first.files["b.txt"].info, first.started) &&
		l.index.Load().files["b.txt"] != first.files["b.txt"] {
		t.Fatal("unchanged file was reloaded")
	}
	l.index.Load().started = again.At
	// 同样大小、同样修改时间，但文件内容改变。
	mod := first.files["a.md"].info.ModTime()
	writeLocal(t, a, "bravo")
	if err := os.Chtimes(a, mod, mod); err != nil {
		t.Fatal(err)
	}
	writeLocal(t, filepath.Join(l.Root, "c.markdown"), "charlie")
	changed := scanLocal(t, l)
	if len(changed.Documents) != 3 || changed.Documents[0].Body != "bravo" || changed.Documents[2].Path != "c.markdown" {
		t.Fatal(changed.Documents)
	}
	if l.index.Load().frequencies(keep) != words || l.index.Load().words[before.Documents[0].Chunks[0].ID] != nil {
		t.Fatal("retained a changed chunk or discarded unchanged terms")
	}
	for _, view := range []core.View{before, changed} {
		r, err := l.RelaxedLexical(ctx, view, "alpha")
		want := 0
		if view.Documents[0].Body == "alpha" {
			want = 1
		}
		if err != nil || len(r) != want {
			t.Fatalf("snapshot ranking: %v %v", r, err)
		}
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(b, filepath.Join(l.Root, "z.txt")); err != nil {
		t.Fatal(err)
	}
	renamed := scanLocal(t, l)
	if len(renamed.Documents) != 2 || renamed.Documents[1].Path != "z.txt" || renamed.Documents[1].Edition == keep.Edition {
		t.Fatal(renamed.Documents)
	}
	if l.index.Load().files["a.md"] != nil || l.index.Load().words[keep.ID] != nil {
		t.Fatal("stale paths retained")
	}
}

func TestLocalScanFailureAndIsolation(t *testing.T) {
	ctx := context.Background()
	l := &Local{Root: t.TempDir(), Origin: "test", KB: "demo"}
	path := filepath.Join(l.Root, "a.md")
	body := "---\nvalues: [{\"x\":1}]\n---\n# Intro\noriginal"
	writeLocal(t, path, body)
	v := scanLocal(t, l)
	first := l.index.Load()
	v.Documents[0].Fields["values"].([]any)[0].(map[string]any)["x"] = 2
	v.Documents[0].Chunks[0].Heading[0] = "changed"
	v.Documents[0].Chunks[0].Text = "altered"
	if got, err := l.Lexical(ctx, v, "altered"); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	writeLocal(t, path, "\xff")
	if _, err := l.Snapshot(ctx, []string{l.KB}); err == nil || core.AsError(err).Code != "INVALID_ENCODING" {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := l.Snapshot(cancelled, []string{l.KB}); !errors.Is(err, context.Canceled) || l.index.Load() != first {
		t.Fatal("failed scan replaced the cache", err)
	}
	writeLocal(t, path, body)
	fresh := scanLocal(t, l)
	d := fresh.Documents[0]
	if d.Fields["values"].([]any)[0].(map[string]any)["x"] != float64(1) || d.Chunks[0].Heading[0] != "Intro" {
		t.Fatal("mutating a view changed the stored document")
	}
	if got, err := l.Lexical(ctx, fresh, "original"); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	l.Origin, l.KB = "other", "different"
	other := scanLocal(t, l).Documents[0]
	if other.KB != l.KB || other.Edition == d.Edition {
		t.Fatal("reused a document across origins")
	}
}

func TestLocalReferenceBatchIsolation(t *testing.T) {
	ctx := context.Background()
	l := &Local{Root: t.TempDir(), Origin: "test", KB: "demo"}
	path := filepath.Join(l.Root, "one.md")
	writeLocal(t, path, "---\nstate: ok\n---\n# First\noriginal")
	d := scanLocal(t, l).Documents[0]
	idx := l.index.Load()
	idx.started = time.Now().Add(2 * time.Second) // 命中可复用的元数据路径
	ref := core.Ref{Origin: l.Origin, KB: d.KB, Path: d.Path, Edition: d.Edition, FileHash: d.FileHash, ChunkID: d.Chunks[0].ID}
	read := l.BatchReader()
	got, c, _, err := read(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	c.Heading[0] = "changed"
	got.Fields["state"] = "changed"
	writeLocal(t, path, "new edition")
	again, same, _, err := read(ctx, ref)
	if err != nil || again.Fields["state"] != "ok" || same.Heading[0] != "First" {
		t.Fatal("同批回读未保留原文，或调用方改写了缓存", err)
	}
	if _, _, _, err := l.Read(ctx, ref); err == nil || core.AsError(err).Code != "SCOPE_CHANGED" {
		t.Fatal("新批次应拒绝已变化的版本", err)
	}
	if l.index.Load() != idx || idx.files[d.Path].doc.Fields["state"] != "ok" {
		t.Fatal("局部回读污染了全库索引")
	}
}

func TestLocalConcurrentSearch(t *testing.T) {
	l := &Local{Root: t.TempDir(), Origin: "test", KB: "demo"}
	for _, path := range []string{"d.md", "a.md", "e.md", "b.md", "c.md"} {
		writeLocal(t, filepath.Join(l.Root, path), "shared")
	}
	want := scanLocal(t, l)
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				v, err := l.Snapshot(ctx, []string{l.KB})
				if err != nil || !reflect.DeepEqual(v.Documents, want.Documents) {
					t.Errorf("inconsistent documents: %v", err)
					return
				}
				got, err := l.RelaxedLexical(ctx, v, "shared")
				if err != nil || len(got) != 5 {
					t.Errorf("bad matches: %v %v", got, err)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestLocalSnapshotFilteredPaths(t *testing.T) {
	ctx := context.Background()
	l := &Local{Root: t.TempDir(), Origin: "local", KB: "demo"}
	for _, sub := range []string{"docs", "docs-old", "docs/.private", "docs/node_modules"} {
		if err := os.MkdirAll(filepath.Join(l.Root, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"docs/a.md", "docs/b.txt", "docs-old/c.md", "readme.md"} {
		writeLocal(t, filepath.Join(l.Root, path), "# Guide\n"+path)
	}
	for _, path := range []string{"docs/.private/a.md", "docs/node_modules/a.md", "docs/b.png"} {
		writeLocal(t, filepath.Join(l.Root, path), "\xff")
	}
	if err := os.Symlink(filepath.Join(l.Root, "docs-old/c.md"), filepath.Join(l.Root, "docs/link.md")); err != nil {
		t.Log("symlink unavailable:", err)
	}
	paths := []core.Filter{{Field: "path", Op: "prefix", Value: "docs/"}}
	v, err := l.SnapshotFiltered(ctx, []string{"demo"}, paths)
	if err != nil || len(v.Documents) != 2 || l.index.Load() != nil {
		t.Fatalf("局部扫描不应填充全库缓存：%v, %v", v.Documents, err)
	}
	full := scanLocal(t, l)
	stable := l.index.Load()
	stable.started = time.Now().Add(2 * time.Second)
	for _, filters := range [][]core.Filter{
		paths,
		{{Field: "path", Op: "eq", Value: "docs/a.md"}},
		{{Field: "path", Op: "prefix", Value: "docs/a.md"}},
		{{Field: "path", Op: "in", Value: []any{"docs/a.md", "readme.md", "docs/a.md"}}},
		{paths[0], {Field: "path", Op: "in", Value: []any{"docs/b.txt", "readme.md"}}},
		{paths[0], {Field: "path", Op: "eq", Value: "docs-old/c.md"}},
	} {
		want := []core.Document{}
		for _, d := range full.Documents {
			ok, e := core.MatchesFilters(core.Chunk{Path: d.Path}, filters)
			if e != nil {
				t.Fatal(e)
			}
			if ok {
				want = append(want, d)
			}
		}
		got, err := l.SnapshotFiltered(ctx, []string{"demo"}, filters)
		if err != nil || !reflect.DeepEqual(got.Documents, want) || l.index.Load() != stable {
			t.Fatalf("路径条件 %v 未保留原快照顺序、内容或索引：%v, %v", filters, got.Documents, err)
		}
	}
	writeLocal(t, filepath.Join(l.Root, "docs-old/c.md"), "\xff")
	writeLocal(t, filepath.Join(l.Root, "docs/a.md"), "updated")
	got, err := l.SnapshotFiltered(ctx, []string{"demo"}, paths)
	if err != nil || len(got.Documents) != 2 || got.Documents[0].Body != "updated" || l.index.Load() != stable {
		t.Fatalf("选择的文件应显示新内容，未选择文件无需加载正文：%v, %v", got, err)
	}
	if _, err := l.SnapshotFiltered(ctx, []string{"other"}, paths); err == nil || core.AsError(err).Code != "PERMISSION_DENIED" {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := l.SnapshotFiltered(cancelled, []string{"demo"}, paths); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, more := range []core.Filter{
		{Field: "fields.version", Op: "eq", Value: "v1"},
		{Field: "path", Op: "contains", Value: "docs"},
		{Field: "path", Op: "in", Value: []any{"docs/a.md", 1}},
		{Field: "path", Op: "prefix", Value: "../"},
		{Field: "path", Op: "eq", Value: []any{"docs/a.md"}},
	} {
		if _, err := l.SnapshotFiltered(ctx, []string{"demo"}, []core.Filter{paths[0], more}); err == nil || core.AsError(err).Code != "INVALID_ENCODING" {
			t.Errorf("不支持下推的条件 %v 应沿用完整扫描：%v", more, err)
		}
	}
	writeLocal(t, filepath.Join(l.Root, "docs/b.txt"), "\xff")
	if _, err := l.SnapshotFiltered(ctx, []string{"demo"}, paths); err == nil || core.AsError(err).Code != "INVALID_ENCODING" || l.index.Load() != stable {
		t.Fatal("所选文件的编码错误必须保留，失败扫描不能替换全库缓存", err)
	}
}

func TestLocalFilteredLimitsAcrossExcludedFiles(t *testing.T) {
	l := &Local{Root: t.TempDir(), Origin: "local", KB: "demo"}
	writeLocal(t, filepath.Join(l.Root, "a.md"), "ok")
	check := func() {
		t.Helper()
		_, err := l.SnapshotFiltered(context.Background(), []string{"demo"}, []core.Filter{{Field: "path", Op: "eq", Value: "a.md"}})
		if err == nil || core.AsError(err).Code != "SOURCE_LIMIT" {
			t.Fatal("路径条件不能绕过全库容量上限", err)
		}
	}
	for i, name := range []string{"b", "c", "d", "e", "f", "g", "h", "i", "j", "k"} {
		path := filepath.Join(l.Root, name+".txt")
		writeLocal(t, path, "")
		if i == 0 {
			if err := os.Truncate(path, (5<<20)+1); err != nil {
				t.Fatal(err)
			}
			check()
		}
		if err := os.Truncate(path, 5<<20); err != nil {
			t.Fatal(err)
		}
	}
	check()
}

func TestLocalFilteredEngineScopeAndFields(t *testing.T) {
	ctx := context.Background()
	l := &Local{Root: t.TempDir(), Origin: "local", KB: "demo", CacheDir: t.TempDir()}
	engine := &core.Engine{Repo: l, Mode: "local"}
	writeLocal(t, filepath.Join(l.Root, "guide.md"), "# ZX-57\n日志写入。")
	other := filepath.Join(l.Root, "other.md")
	writeLocal(t, other, "\xff")
	q := core.Request{Kbs: []string{"demo"}, Q: "ZX-57", Filters: []core.Filter{{Field: "path", Op: "eq", Value: "guide.md"}}}
	for _, action := range []string{"+ask", "files.tree", "search.keyword"} {
		got, err := engine.Run(ctx, action, q, "test")
		if err != nil || got.Returned != 1 || got.Items[0].Path != "guide.md" || got.Handle == "" || l.index.Load() != nil {
			t.Fatalf("%s 未只读取选择的文件：%+v, %v", action, got.Items, err)
		}
		scoped := core.Request{Kbs: q.Kbs, Q: q.Q, Within: got.Handle}
		again, err := engine.Run(ctx, "+ask", scoped, "test")
		if err != nil || again.Returned != 1 || again.Items[0].Path != "guide.md" {
			t.Fatalf("未能在 %s 签发的范围中继续检索：%+v, %v", action, again.Items, err)
		}
	}
	writeLocal(t, other, "---\nrelease: R1\n---\nZX-57")
	q.Filters = append(q.Filters, core.Filter{Field: "fields.release", Op: "eq", Value: "R1"})
	if got, err := engine.Run(ctx, "+ask", q, "test"); err != nil || got.Returned != 0 {
		t.Fatal("仅在范围外文件登记的字段仍是有效条件", err)
	}
	q.Filters[1].Field = "fields.unknown"
	if _, err := engine.Run(ctx, "+ask", q, "test"); err == nil || core.AsError(err).Code != "FILTER_UNSUPPORTED" {
		t.Fatal("未知字段必须报错", err)
	}
}

func TestLocalCopyIsolatesNoteMetadata(t *testing.T) {
	d := core.Document{Fields: map[string]any{"tags": []string{"original"}}, Chunks: []core.Chunk{{MentionNames: []string{"original"}}},
		Note: &core.NoteMetadata{Aliases: []string{"alias"}, Tags: []string{"tag"}, InlineTags: []core.NoteTag{{Name: "name"}},
			Links: []core.NoteLink{{Target: "target"}}, Blocks: []core.NoteBlock{{ID: "block"}}, Headings: []core.NoteHeading{{Title: "title"}}}}
	before := core.JSON(d)
	clone := localDocumentCopy(d)
	clone.Fields["tags"].([]string)[0] = "changed"
	clone.Chunks[0].MentionNames[0] = "changed"
	clone.Note.Aliases[0], clone.Note.Tags[0], clone.Note.InlineTags[0].Name = "a", "b", "c"
	clone.Note.Links[0].Target, clone.Note.Blocks[0].ID, clone.Note.Headings[0].Title = "d", "e", "f"
	if core.JSON(d) != before {
		t.Fatal("复制的笔记元数据影响了缓存")
	}
}

func TestLocalFilteredReuseBeforeFullScan(t *testing.T) {
	l := &Local{Root: t.TempDir(), Origin: "local", KB: "demo"}
	writeLocal(t, filepath.Join(l.Root, "a.md"), "alpha")
	writeLocal(t, filepath.Join(l.Root, "b.md"), "beta")
	scan := func(name string) core.Document {
		t.Helper()
		v, err := l.SnapshotFiltered(context.Background(), []string{l.KB}, []core.Filter{{Field: "path", Op: "eq", Value: name}})
		if err != nil || len(v.Documents) != 1 || v.Documents[0].Path != name {
			t.Fatalf("局部快照未匹配路径 %q：%v", name, err)
		}
		return v.Documents[0]
	}
	a := scan("a.md")
	first := l.filtered.Load()
	if first == nil || len(first.files) != 1 || l.index.Load() != nil {
		t.Fatal("局部扫描只应缓存入选的文件")
	}
	first.started = time.Now().Add(2 * time.Second)
	word := first.frequencies(a.Chunks[0])
	scan("a.md")
	if l.cachedIndex().frequencies(a.Chunks[0]) != word {
		t.Fatal("重复的局部查询未复用原词频")
	}
	scan("b.md")
	if len(l.filtered.Load().files) != 1 || l.filtered.Load().files["a.md"] != nil {
		t.Fatal("局部扫描缓存应只保留最近一次选择")
	}
	full := scanLocal(t, l)
	if len(full.Documents) != 2 || l.filtered.Load() != nil || l.index.Load() == nil {
		t.Fatal("全库扫描必须覆盖全部文件并释放局部缓存")
	}
	scan("b.md")
	if l.filtered.Load() != nil {
		t.Fatal("已有全库缓存时不应另外保留局部缓存")
	}
}

func TestLocalConcurrentFilteredAndFullScan(t *testing.T) {
	l := &Local{Root: t.TempDir(), Origin: "local", KB: "demo"}
	writeLocal(t, filepath.Join(l.Root, "a.md"), "alpha")
	writeLocal(t, filepath.Join(l.Root, "b.md"), "bravo")
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var filters []core.Filter
			want := 2
			if i%3 != 0 {
				filters = []core.Filter{{Field: "path", Op: "eq", Value: "a.md"}}
				want = 1
			}
			got, err := l.SnapshotFiltered(context.Background(), []string{l.KB}, filters)
			if err != nil || len(got.Documents) != want || got.Documents[0].Path != "a.md" {
				t.Errorf("并发查询范围不符：%v, %v", got.Documents, err)
			}
		}()
	}
	wg.Wait()
	if l.filtered.Load() != nil || l.index.Load() == nil || len(l.index.Load().files) != 2 {
		t.Fatal("局部快照替换了全库缓存，或完整快照后仍保留了额外缓存")
	}
}
