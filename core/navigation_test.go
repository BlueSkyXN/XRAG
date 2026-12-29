package core

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

func TestNavigateRecoversCandidatesOutsideLexicalWindow(t *testing.T) {
	chunks := map[string]Chunk{}
	files := map[string]*fileGroup{}
	var items []Item
	for i := 0; i < 500; i++ {
		id := fmt.Sprintf("noise-%03d", i)
		c := Chunk{ID: id, Path: id + ".md", Title: "维修日志", Text: "同一行多次提到 ZX-713"}
		chunks[id] = c
		files[id] = &fileGroup{doc: Document{Title: c.Title, Path: c.Path}, chunkIDs: []string{id}, totalChunks: 1}
		items = append(items, ChunkItem(c, "demo"))
	}
	const key = "handbook"
	chunks[key] = Chunk{ID: key, KB: "demo", Path: "guide.md", Heading: []string{"故障手册", "ZX-713"}}
	files[key] = &fileGroup{doc: Document{Path: "guide.md", Title: "故障手册", Fields: map[string]any{"record_id": "ERR-123", "aliases": []any{"代号海星"}}}, totalChunks: 1, chunkIDs: []string{key}}
	files["filtered"] = &fileGroup{doc: Document{Title: "故障手册"}, totalChunks: 1}
	e := &Engine{}
	v := View{Origin: "demo"}
	for q, route := range map[string]string{"故障手册": "title", "guide": "path", "代号海星": "alias", "ERR-123": "record_id", "ZX-713 是什么错误": "heading"} {
		out, n, err := e.navigate(context.Background(), q, v, items, files, chunks)
		if err != nil || n != 1 || len(out) != 501 || out[0].ChunkID != key || !slices.Contains(out[0].Routes, route) || out[1].ChunkID != items[0].ChunkID || out[500].ChunkID != items[499].ChunkID {
			t.Fatalf("%s: got %d/%d %v", q, n, len(out), err)
		}
	}
	for _, q := range []string{"怎么升级 ZX-713", "ZX-7130", "ERR-123 去年维修记录"} {
		out, n, err := e.navigate(context.Background(), q, v, items, files, chunks)
		if err != nil || n != 0 || len(out) != 500 {
			t.Fatal("不应移除场景限定", q, n, len(out), err)
		}
	}
}
