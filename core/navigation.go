package core

import (
	"context"
	"path"
	"sort"
	"strings"
)

func queryWikiLink(query string) (NoteLink, bool) {
	if len(query) < 5 || !strings.HasPrefix(query, "[[") || !strings.HasSuffix(query, "]]") || strings.ContainsAny(query[2:len(query)-2], "[]") {
		return NoteLink{}, false
	}
	link, ok := noteLink(query)
	return link, ok && link.Target != ""
}

// 只去掉完整的查义句式，保留时间、场景、操作等限定词。
func navigationName(query string) string {
	raw := strings.TrimSpace(query)
	name := strings.TrimSpace(strings.TrimRight(raw, "?？。"))
	for _, suffix := range []string{"是什么意思", "是什么", "的含义"} {
		if n, ok := strings.CutSuffix(name, suffix); ok {
			return strings.TrimSpace(strings.TrimPrefix(n, "请问"))
		}
	}
	if len(name) > 8 && strings.EqualFold(name[:8], "what is ") {
		return strings.TrimSpace(name[8:])
	}
	return raw
}

func documentMatch(d Document, name string) string {
	if strings.EqualFold(strings.TrimSpace(d.Title), name) {
		return "title"
	}
	base := path.Base(d.Path)
	if strings.EqualFold(d.Path, name) || strings.EqualFold(base, name) ||
		strings.EqualFold(noteStem(d.Path), name) || strings.EqualFold(noteStem(base), name) {
		return "path"
	}
	for _, a := range NoteAliases(d.Fields) {
		if strings.EqualFold(a, name) {
			return "alias"
		}
	}
	return ""
}

// 词法和向量各自有候选上限。直接在已授权、已过滤的块中查找完整名称，
// 每份文件只补一个入口，避免长文件和同名 README 占满候选；不更改严格关键词计数。
func (e *Engine) navigate(ctx context.Context, query string, v View, items []Item, files map[string]*fileGroup, chunks map[string]Chunk) ([]Item, int, error) {
	name := navigationName(query)
	link, wiki := queryWikiLink(name)
	if wiki {
		name = link.Target
	}
	heading := definitionCode(query)
	if heading == "" {
		heading = name
	}
	if name == "" {
		return items, 0, nil
	}
	type target struct {
		key, id, reason string
	}
	var exact []target
	if link.Anchor != "" && v.Compact {
		var legacy []string
		for k, fg := range files {
			if len(fg.chunkIDs) > 0 && fg.doc.Note == nil && documentMatch(fg.doc, name) != "" {
				legacy = append(legacy, k)
			}
		}
		if err := e.prepareNotes(ctx, v.Origin, files, legacy); err != nil {
			return nil, 0, err
		}
	}
	for key, fg := range files {
		if len(fg.chunkIDs) == 0 {
			continue
		}
		reason := documentMatch(fg.doc, name)
		if record, ok := fg.doc.Fields["record_id"].(string); ok && !wiki && record == name {
			reason = "record_id"
		}
		if reason != "" {
			id := fg.chunkIDs[0]
			if link.Anchor != "" {
				loc, ok := fg.anchor(link.Anchor, chunks, false)
				if !ok || loc.chunk == "" {
					continue
				}
				id = loc.chunk
			}
			exact = append(exact, target{key, id, reason})
			continue
		}
		if wiki {
			continue
		}
		for _, id := range fg.chunkIDs {
			c := chunks[id]
			if len(c.Heading) > 0 && strings.EqualFold(strings.TrimSpace(c.Heading[len(c.Heading)-1]), heading) {
				exact = append(exact, target{key, id, "heading"})
				break
			}
		}
	}
	if len(exact) == 0 {
		return items, 0, nil
	}
	// 标题节已在候选中时，交给原有融合和编号释义排序；这里只补回丢失的节。
	positions := make(map[string]int, len(items))
	for i, it := range items {
		if it.ChunkID != "" && it.External == nil {
			positions[it.ChunkID] = i
		}
	}
	sort.Slice(exact, func(i, j int) bool {
		a, b := exact[i], exact[j]
		if (a.reason == "heading") != (b.reason == "heading") {
			return a.reason != "heading"
		}
		ai, aok := positions[a.id]
		bi, bok := positions[b.id]
		if aok != bok {
			return aok
		}
		if aok {
			return ai < bi
		}
		return a.key < b.key
	})
	var top []Item
	moved := map[int]bool{}
	for _, match := range exact {
		var it Item
		if i, ok := positions[match.id]; ok {
			if match.reason == "heading" {
				continue
			}
			it = items[i]
			moved[i] = true
		} else {
			it = ChunkItem(chunks[match.id], v.Origin)
		}
		it.Routes = mergeRoutes(it.Routes, []string{match.reason})
		it.Ranking = "exact_" + match.reason
		top = append(top, it)
		if len(top) == MaxLimit {
			break
		}
	}
	n := len(top)
	if n == 0 {
		return items, 0, nil
	}
	for i, it := range items {
		if !moved[i] {
			top = append(top, it)
		}
	}
	return top, n, nil
}
