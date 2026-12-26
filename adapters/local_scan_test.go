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
