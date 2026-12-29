package store

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
)

func oldNote(t *testing.T, s *Store, kb, path, body string) core.Document {
	t.Helper()
	ctx := context.Background()
	d := publishDoc(t, s, kb, path, body, "", nil)
	q := queryDocument(d)
	q.Note = nil
	if err := s.DB.Do(ctx, func(c *db.Conn) error {
		return c.Exec("UPDATE query_document SET data=? WHERE id=?", core.JSON(q), d.Edition)
	}); err != nil {
		t.Fatal(err)
	}
	return q
}

func TestPopulateNotesOnlyReadsRequestedEditions(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if err := s.CreateKB(ctx, "other", "Other"); err != nil {
		t.Fatal(err)
	}
	a := oldNote(t, s, "demo", "a.md", "---\nTitle: Maritime\nAliases: ['Delta, Ocean', RO]\n---\n# Header\n#正文 [[链接]]")
	b := oldNote(t, s, "demo", "b.md", "# B\n[[B]]")
	other := oldNote(t, s, "other", "a.md", "# Other\n[[跨库]]")
	a.Title = "Header"
	a.Fields = map[string]any{"Aliases": []any{"Delta", "Ocean", "RO"}, "score": "10", "deep": []any{map[string]any{"x": "original"}}}
	current := queryDocument(publishDoc(t, s, "demo", "current.md", "# 新投影", "", nil))
	docs := []core.Document{b, a, current, {KB: "demo", Path: "plain.txt", Edition: "not-present"}}
	if err := s.DB.Do(ctx, func(c *db.Conn) error { return c.Exec("PRAGMA query_only=ON") }); err != nil {
		t.Fatal(err)
	}
	if err := s.PopulateNotes(ctx, docs); err != nil {
		t.Fatal(err)
	}
	if len(s.legacyNotes) != 2 || s.legacyNotes[other.Edition].projection.Note != nil || docs[2].Note != current.Note || docs[3].Note != nil {
		t.Fatal("读取了其他库、非笔记或新投影")
	}
	item := s.legacyNotes[a.Edition].projection
	if item.Body != "" || len(item.Chunks) != 0 || len(item.Supports) != 0 || docs[1].Body != "" ||
		docs[1].Title != "Maritime" || !slices.Equal(docs[1].Note.Aliases, []string{"Delta, Ocean", "RO"}) || docs[1].Fields["score"] != "10" {
		t.Fatal(core.JSON(item))
	}
	docs[1].Fields["aliases"].([]any)[0] = "changed"
	docs[1].Fields["deep"].([]any)[0].(map[string]any)["x"] = "changed"
	docs[1].Note.Aliases[0] = "changed"
	docs[1].Note.Links[0].Target = "changed"
	again := []core.Document{a, a}
	if err := s.PopulateNotes(ctx, again); err != nil {
		t.Fatal(err)
	}
	if len(s.legacyNotes) != 1 || s.legacyNotes[a.Edition].projection.Note != item.Note ||
		again[0].Fields["aliases"].([]any)[0] != "Delta, Ocean" || again[0].Fields["deep"].([]any)[0].(map[string]any)["x"] != "original" ||
		again[0].Note.Aliases[0] != "Delta, Ocean" || again[0].Note.Links[0].Target != "链接" || again[0].Note == again[1].Note ||
		again[0].Note == item.Note {
		t.Fatal("热查询未复用缓存或泄漏了可变字段")
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			batch := []core.Document{a}
			if err := s.PopulateNotes(ctx, batch); err != nil || batch[0].Note.Links[0].Target != "链接" {
				t.Errorf("并发读取失败：%v", err)
				return
			}
			batch[0].Note.Links[0].Target = "changed"
		}()
	}
	wg.Wait()
}

func TestPopulateNotesPinsHistoryAndRejectsInvalidRows(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	old := oldNote(t, s, "demo", "a.md", "# Before\n[[旧版]]")
	get := func(d core.Document, want string) {
		t.Helper()
		docs := []core.Document{d}
		if err := s.PopulateNotes(ctx, docs); err != nil || docs[0].Note.Links[0].Target != want {
			t.Fatalf("%v: %v", want, err)
		}
	}
	get(old, "旧版")
	newer := oldNote(t, s, "demo", "a.md", "# After\n[[新版]]")
	get(newer, "新版")
	get(old, "旧版")
	before := s.legacyNotes[old.Edition].projection.Note
	for _, change := range []func(*core.Document){
		func(d *core.Document) { d.KB = "other" }, func(d *core.Document) { d.Path = "other.md" },
		func(d *core.Document) { d.Edition = "not-found" }, func(d *core.Document) { d.FileHash = "mismatch" },
	} {
		invalid := old
		change(&invalid)
		docs := []core.Document{newer, invalid}
		if err := s.PopulateNotes(ctx, docs); err == nil || core.AsError(err).Code != "REF_GONE" || docs[0].Note != nil || docs[1].Note != nil || s.legacyNotes[old.Edition].projection.Note != before {
			t.Fatal("错误的文件版不应补读或发布部分缓存", err)
		}
	}
	if err := s.Withdraw(ctx, "demo", "a.md"); err != nil {
		t.Fatal(err)
	}
	if err := s.PopulateNotes(ctx, []core.Document{old}); err == nil {
		t.Fatal("撤回后仍命中缓存")
	}
}

func TestPopulateNotesSkipsModernDocuments(t *testing.T) {
	// 不提供数据库，确保已有笔记投影、非笔记和空选择不建立事务。
	s := &Store{}
	for _, docs := range [][]core.Document{nil, {{Path: "a.md", Note: &core.NoteMetadata{}}, {Path: "text.txt"}}} {
		if err := s.PopulateNotes(context.Background(), docs); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPopulateNotesRechecksMetadataAndVisibility(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	d := oldNote(t, s, "demo", "a.md", "# 历史笔记")
	for _, alias := range []string{"初始", "修正"} {
		d.Fields = map[string]any{"aliases": []any{alias}}
		got := []core.Document{d}
		if err := s.PopulateNotes(ctx, got); err != nil || !slices.Equal(got[0].Note.Aliases, []string{alias}) {
			t.Fatal("同版投影修正未生效", err)
		}
	}
	if err := s.DB.Do(ctx, func(c *db.Conn) error {
		return c.Exec("INSERT OR REPLACE INTO kb_options(kb,revision,data,deleted,updated) VALUES('demo',1,'{}',1,0)")
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PopulateNotes(ctx, []core.Document{d}); err == nil {
		t.Fatal("已删除的库仍能读取旧笔记")
	}
}
