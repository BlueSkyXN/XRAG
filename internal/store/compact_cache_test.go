package store

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
)

func cachedView(t *testing.T, s *Store, kbs []string, reused int) core.View {
	t.Helper()
	var st QueryStats
	v, err := s.QueryView(WithQueryStats(context.Background(), &st), kbs, nil, false)
	if err != nil || st.QueryDocsReused != reused || st.QueryDocsLoaded != len(v.Documents) || (len(v.Documents) > 0 && st.QueryBytesRead == 0) {
		t.Fatalf("读取 %v：%v，统计 %+v，预期复用 %d", kbs, err, st, reused)
	}
	return v
}

func TestCompactCacheIsolation(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	d, err := core.Parse("demo", "wiki.md", "# 条目\n[[A]] --指向--> [[B]] #tag ^id", "ed_copy", "manual")
	if err != nil {
		t.Fatal(err)
	}
	d.Dictionary = []string{"word"}
	d.Kind = "wiki"
	d.Fields["aliases"] = []any{"name"}
	d.Fields["tags"] = []any{"front"}
	d.Fields["deep"] = []any{map[string]any{"field": "original"}}
	d.Supports = core.ExplicitSupports(d)
	d.Supports[0].EvidenceIndex = core.IntPtr(7)
	d.Chunks[0].Vector = []float64{1, 2}
	if err := s.Stage(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(ctx, d, Job{}, "", ""); err != nil {
		t.Fatal(err)
	}
	kbs := []string{"demo"}
	before := cachedView(t, s, kbs, 0)
	want := core.JSON(before.Documents)
	if before.Documents[0].Body != "" || len(before.Documents[0].Chunks[0].Vector) != 0 {
		t.Fatal("投影包含正文或向量")
	}
	change := func(d *core.Document) {
		d.Title = "changed"
		d.Dictionary[0] = "changed"
		d.Fields["deep"].([]any)[0].(map[string]any)["field"] = "changed"
		d.Chunks[0].Fields["deep"].([]any)[0].(map[string]any)["field"] = "changed"
		d.Chunks[0].Heading[0] = "changed"
		d.Chunks[0].MentionNames[0] = "changed"
		d.Supports[0].From = "changed"
		*d.Supports[0].EvidenceIndex = 99
		d.Note.Tags[0], d.Note.Aliases[0] = "changed", "changed"
		d.Note.InlineTags[0].Name, d.Note.Links[0].Target = "changed", "changed"
		d.Note.Blocks[0].ID, d.Note.Headings[0].Title = "changed", "changed"
	}
	change(&before.Documents[0])
	kbs[0] = "changed"
	kbs = []string{"demo"}
	got := cachedView(t, s, kbs, 1)
	if core.JSON(got.Documents) != want {
		t.Fatal("首次查询污染共享缓存")
	}
	change(&got.Documents[0])
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := s.QueryView(ctx, kbs, nil, false)
			if err != nil || core.JSON(got.Documents) != want {
				t.Errorf("缓存中的可变字段未隔离：%v", err)
				return
			}
			change(&got.Documents[0])
		}()
	}
	wg.Wait()
	var st QueryStats
	wiki, err := s.QueryView(WithQueryStats(ctx, &st), kbs, nil, true)
	if err != nil || wiki.Documents[0].Body != d.Body || st.QueryDocsReused != 0 {
		t.Fatal("Wiki 正文不应使用缓存", err, st)
	}
	if got := cachedView(t, s, kbs, 1); core.JSON(got.Documents) != want {
		t.Fatal("Wiki 或并发读取污染缓存")
	}
}

func TestCompactCacheChecksPublicationAndScope(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if err := s.CreateKB(ctx, "other", "Other"); err != nil {
		t.Fatal(err)
	}
	d := publishDoc(t, s, "demo", "b.md", "# Before\nold", "", nil)
	publishDoc(t, s, "demo", "a.md", "# First", "", nil)
	publishDoc(t, s, "other", "a.md", "# Hidden", "", nil)
	kbs := []string{"demo"}
	cachedView(t, s, kbs, 0)
	first := cachedView(t, s, kbs, 2)
	if first.Documents[0].Path != "a.md" || first.Documents[1].Edition != d.Edition {
		t.Fatal(docIDs(first))
	}
	if all := cachedView(t, s, []string{"other", "demo"}, 0); len(all.Documents) != 3 {
		t.Fatal(docIDs(all))
	}
	if other := cachedView(t, s, []string{"other"}, 0); len(other.Documents) != 1 || other.Documents[0].KB != "other" {
		t.Fatal(docIDs(other))
	}
	cachedView(t, s, kbs, 0)
	changed := publishDoc(t, s, "demo", "b.md", "# After\nnew", "", nil)
	fresh := cachedView(t, s, kbs, 1)
	if fresh.Documents[1].Edition != changed.Edition || fresh.Epoch != first.Epoch {
		t.Fatal(docIDs(fresh))
	}
	ref := core.Ref{Origin: s.Origin, KB: d.KB, Path: d.Path, Edition: d.Edition, FileHash: d.FileHash}
	var st QueryStats
	pinned, err := s.QueryView(WithQueryStats(ctx, &st), kbs, []core.Ref{ref}, false)
	if err != nil || len(pinned.Documents) != 1 || pinned.Documents[0].Edition != d.Edition || st.QueryDocsReused != 0 {
		t.Fatal(docIDs(pinned), err, st)
	}
	filtered, err := s.QueryViewFiltered(WithQueryStats(ctx, &st), kbs, nil, []core.Filter{{Field: "path", Op: "eq", Value: "a.md"}}, false)
	if err != nil || len(filtered.Documents) != 1 || filtered.Documents[0].Path != "a.md" || st.QueryDocsReused != 0 {
		t.Fatal(docIDs(filtered), err, st)
	}
	cachedView(t, s, kbs, 2)
	// 模拟同一版的元数据重建。即使文件版、大小和撤回计数未变，也要重新解析。
	if err := s.DB.Do(ctx, func(c *db.Conn) error {
		return c.Exec("UPDATE query_document SET data=json_set(data,'$.title','Newer') WHERE id=?", changed.Edition)
	}); err != nil {
		t.Fatal(err)
	}
	if got := cachedView(t, s, kbs, 1); got.Documents[1].Title != "Newer" {
		t.Fatal("缓存遮蔽了同版投影变化")
	}
	if err := s.Withdraw(ctx, "demo", "b.md"); err != nil {
		t.Fatal(err)
	}
	if got := cachedView(t, s, kbs, 0); len(got.Documents) != 1 || got.Epoch == first.Epoch || got.Documents[0].Path != "a.md" {
		t.Fatal(docIDs(got))
	}
	if err := s.DB.Do(ctx, func(c *db.Conn) error {
		return c.Exec("INSERT OR REPLACE INTO kb_options(kb,revision,data,deleted,updated) VALUES('demo',1,'{}',1,0)")
	}); err != nil {
		t.Fatal(err)
	}
	if got := cachedView(t, s, kbs, 0); len(got.Documents) != 0 {
		t.Fatal("已删除的库仍在缓存中")
	}
}

func TestCompactCacheOversizeAndReadOnly(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	publishDoc(t, s, "demo", "a.md", "# alpha", "", nil)
	if err := s.DB.Do(ctx, func(c *db.Conn) error { return c.Exec("PRAGMA query_only=ON") }); err != nil {
		t.Fatal(err)
	}
	kbs := []string{"demo"}
	cachedView(t, s, kbs, 0)
	cachedView(t, s, kbs, 1)
	raw := core.JSON(core.Document{Path: "test.md", KB: "demo", Chunks: []core.Chunk{{ID: "a"}}})
	for _, r := range []compactRead{
		{next: map[string]core.Document{}, bytes: maxCompactBytes},
		{next: map[string]core.Document{}, chunks: maxCompactChunks},
		{next: make(map[string]core.Document, maxCompactDocs)},
	} {
		if r.bytes == 0 && r.chunks == 0 {
			for i := range maxCompactDocs {
				r.next[fmt.Sprint(i)] = core.Document{}
			}
		}
		r.prev = map[string]core.Document{raw: {Path: "test.md", KB: "demo", Chunks: []core.Chunk{{ID: "a"}}}}
		if len(r.next) == 0 {
			r.next["earlier"] = core.Document{Path: "prior.md"}
		}
		kept := len(r.next)
		d, err := r.decode(raw, nil)
		if _, cached := r.next[raw]; err != nil || cached || len(r.next) != kept || d.Path != "test.md" || d.KB != "demo" {
			t.Fatal("超预算应完整返回，保留此前的投影且不再扩张", err)
		}
		d.Chunks[0].ID = "mutated"
		if r.prev[raw].Chunks[0].ID != "a" {
			t.Fatal("超预算时向调用方返回了共享内存")
		}
	}
}

func TestCompactCacheFailedProjectionDoesNotPublish(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	kbs := []string{"demo"}
	publishDoc(t, s, "demo", "a.md", "# First", "", nil)
	doc := publishDoc(t, s, "demo", "z.md", "# Last", "", nil)
	cachedView(t, s, kbs, 0)
	before := s.compactCache
	update := func(raw string) {
		t.Helper()
		if err := s.DB.Do(ctx, func(c *db.Conn) error {
			return c.Exec("UPDATE query_document SET data=? WHERE id=?", raw, doc.Edition)
		}); err != nil {
			t.Fatal(err)
		}
	}
	update("invalid")
	if _, err := s.QueryView(ctx, kbs, nil, false); err == nil || s.compactCache != before {
		t.Fatal("损坏的投影不能命中旧缓存或发布不完整的数据")
	}
	update(core.JSON(queryDocument(doc)))
	cachedView(t, s, kbs, 2)
}
