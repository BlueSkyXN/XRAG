package build

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func Healthy(d core.Document) bool {
	for _, c := range d.Chunks {
		if c.VectorState == "failed" || c.GraphState == "failed" {
			return false
		}
	}
	return true
}
func (b *Builder) ApplyFields(d *core.Document) error {
	d.Dictionary = append([]string{}, b.Options.Dictionary...)
	for key, typ := range b.Options.Fields {
		v, ok := d.Fields[key]
		if !ok {
			continue
		}
		values := []any{v}
		array := false
		if a, ok := v.([]any); ok {
			values = a
			array = true
		}
		converted := []any{}
		for _, x := range values {
			switch typ {
			case "string":
				x = fmt.Sprint(x)
			case "number":
				n, e := strconv.ParseFloat(fmt.Sprint(x), 64)
				if e != nil || math.IsNaN(n) || math.IsInf(n, 0) {
					return core.Err("INVALID_FIELD", key+" must be a finite number", 422)
				}
				x = n
			case "boolean":
				n, e := strconv.ParseBool(fmt.Sprint(x))
				if e != nil {
					return core.Err("INVALID_FIELD", key+" must be boolean", 422)
				}
				x = n
			case "date":
				if _, e := time.Parse("2006-01-02", fmt.Sprint(x)); e != nil {
					return core.Err("INVALID_FIELD", key+" must use YYYY-MM-DD", 422)
				}
				x = fmt.Sprint(x)
			}
			converted = append(converted, x)
		}
		if array {
			d.Fields[key] = converted
		} else {
			d.Fields[key] = converted[0]
		}
	}
	for i := range d.Chunks {
		d.Chunks[i].Fields = d.Fields
	}
	return nil
}
func (b *Builder) WikiLinks(ctx context.Context, d core.Document) []core.Support {
	out := []core.Support{}
	if len(d.Chunks) == 0 {
		return out
	}
	// 旧调用方可能只传分块。重建临时坐标，整篇扫描以保留跨块围栏状态。
	if d.Body == "" {
		d.Chunks = append([]core.Chunk(nil), d.Chunks...)
		var body strings.Builder
		start := 0
		for i := range d.Chunks {
			c := &d.Chunks[i]
			c.Start, c.End = start, start+utf8.RuneCountInString(c.Text)
			body.WriteString(c.Text)
			body.WriteByte('\n')
			start = c.End + 1
		}
		d.Body = body.String()
	}
	links := core.ParseNote(d).Links
	if len(links) == 0 {
		return out
	}
	ks, e := b.Store.KnowledgeList(ctx, []string{d.KB})
	if e != nil {
		return out
	}
	titles := map[string]string{}
	for _, k := range ks {
		if k.Published == "" || (k.State != "published" && k.State != "needs_review") || k.Kind != "wiki" {
			continue
		}
		// 保存改名草稿会更新列表标题。解析旧发布版时，按已发布修订号核对标题。
		if k.Draft != k.Published {
			published, err := b.Store.Knowledge(ctx, k.ID, k.Published)
			if err != nil || published.Published != k.Published || published.State != k.State {
				return out
			}
			k.Title = published.Title
		}
		if _, duplicate := titles[k.Title]; duplicate || d.Path == "_knowledge/"+k.ID+".md" {
			titles[k.Title] = ""
		} else {
			titles[k.Title] = k.ID
		}
	}
	body := []rune(d.Body)
	seen := map[string]bool{}
	i := 0
	for _, link := range links {
		name := link.Target
		if link.Markdown || name == "" || name == d.Title || titles[name] == "" {
			continue
		}
		// 只有标记完整落在同一个原文块时，该块才能单独作为依据。
		for i < len(d.Chunks) && d.Chunks[i].End <= link.Start {
			i++
		}
		if i == len(d.Chunks) {
			break
		}
		c := d.Chunks[i]
		if link.Start < c.Start || link.End > c.End {
			continue
		}
		from, to := "Wiki:"+d.Title, "Wiki:"+name
		id := "sp_" + core.Hash([]any{c.ID, from, "links_to", to})[:32]
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, core.Support{ID: id, KB: d.KB, Path: d.Path, Edition: d.Edition, ChunkID: c.ID,
			From: from, To: to, Relation: "links_to", Evidence: string(body[link.Start:link.End]), Origin: "wiki"})
	}
	return out
}

// Projection rebuild does not re-read source directories or erase unpublished drafts.
// All selected files stage first. Metadata switches in one transaction so model migration
// never sends a query embedding to a partially migrated KB.
func (b *Builder) RunProjectionBuild(ctx context.Context, j store.Job, mode string) (any, error) {
	if mode == "vectors_only" && b.Config.Embedding == nil {
		return nil, core.Err("CAPABILITY_UNAVAILABLE", "vectors_only requires embedding configuration", 422)
	}
	v, e := b.Store.Snapshot(ctx, []string{j.KB})
	if e != nil {
		return nil, e
	}
	docs := []core.Document{}
	expected := map[string]string{}
	success := false
	defer func() {
		if !success {
			for _, d := range docs {
				_ = b.Store.Abort(context.Background(), d.Edition)
			}
		}
	}()
	for _, old := range v.Documents {
		if e = b.Store.CheckJob(ctx, j); e != nil {
			return nil, e
		}
		d := Rematerialize(old)
		expected[d.Path] = old.Edition
		docs = append(docs, d)
		if e = b.Prepare(ctx, &d, j); e != nil {
			return nil, e
		}
		docs[len(docs)-1] = d
		if e = b.Store.Stage(ctx, d); e != nil {
			return nil, e
		}
		if e = b.WriteProjections(ctx, d); e != nil {
			return nil, e
		}
	}
	if e = b.Store.PublishProjectionBatch(ctx, j, docs, expected, v.Epoch); e != nil {
		return nil, e
	}
	success = true
	for _, d := range docs {
		_ = b.Store.BuildDetail(ctx, j, d.Source, d.Path, mode, expected[d.Path], d.Edition, "published-input", nil)
	}
	notes := []string{}
	if mode == "vectors_only" && b.Config.Qdrant != nil {
		if e = b.PublishVectorAlias(ctx, j.KB); e != nil {
			notes = append(notes, "metadata published; compatibility alias update failed: "+core.AsError(e).Code)
		}
	}
	return map[string]any{"mode": mode, "changed": len(docs), "failed": 0, "reused_source_bytes": true, "notes": notes}, nil
}
