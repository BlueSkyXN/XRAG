package core

import (
	"context"
	"path"
	"slices"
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
	codeLookup := heading != ""
	if !codeLookup {
		heading = name
	}
	if name == "" {
		return items, 0, nil
	}
	// 调用处已经核对了末级标题。根标题也等于编号时，当前块属于同名子节。
	sameCodeSection := func(headings []string) bool {
		return codeLookup && len(headings) > 1 && strings.EqualFold(strings.TrimSpace(headings[0]), heading)
	}
	type target struct {
		key, id, reason string
		fallback        string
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
		match := target{key: key, id: fg.chunkIDs[0], reason: reason}
		if wiki {
			if reason == "" {
				continue
			}
			if link.Anchor != "" {
				loc, ok := fg.anchor(link.Anchor, chunks, false)
				if !ok || loc.chunk == "" {
					continue
				}
				match.id = loc.chunk
			}
			exact = append(exact, match)
			continue
		}
		// 文件名、别名或业务编号也可能是小节名。先找可见定义，找不到才打开文件入口。
		var titleID string
		for _, id := range fg.chunkIDs {
			c := chunks[id]
			if len(c.Heading) == 0 || !strings.EqualFold(strings.TrimSpace(c.Heading[len(c.Heading)-1]), heading) {
				continue
			}
			// 查义问句不一定命中文件名，导语也可能独立成块。按可见标题层级识别同名小节。
			if titleID != "" {
				if len(c.Heading) == 1 {
					continue
				}
				if !sameCodeSection(c.Heading) {
					break
				}
				match.fallback = titleID
			} else if !codeLookup && reason != "" && len(c.Heading) == 1 && slices.Equal(c.Heading, chunks[fg.chunkIDs[0]].Heading) {
				continue
			}
			if match.reason == "" {
				match.reason = "heading"
			}
			match.id = id
			if codeLookup && len(c.Heading) == 1 {
				titleID = id
				continue
			}
			break
		}
		if match.reason != "" {
			exact = append(exact, match)
		}
	}
	if len(exact) == 0 {
		return items, 0, nil
	}
	// 普通标题已在候选中时沿用原有融合排序。同名父子标题须在每文件裁剪前选定入口。
	positions := make(map[string]int, len(items))
	for i, it := range items {
		if it.ChunkID != "" && it.External == nil {
			positions[it.ChunkID] = i
		}
	}
	exact = slices.DeleteFunc(exact, func(m target) bool {
		_, found := positions[m.id]
		// 块范围可能只包含导语和定义，父标题不可见时也不能让导语挤掉定义。
		return found && m.reason == "heading" && !sameCodeSection(chunks[m.id].Heading)
	})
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
	exact = exact[:min(len(exact), MaxLimit)]
	// 只核对存在歧义的可见小节。Server 的候选只有元数据，按固定文件版一次取回这些块。
	var sections []Item
	for _, m := range exact {
		if m.fallback != "" {
			sections = append(sections, ChunkItem(chunks[m.id], v.Origin))
		}
	}
	if v.Compact && len(sections) > 0 {
		var err error
		sections, err = e.Repo.(IndexedReader).HydrateItems(ctx, sections)
		if err != nil {
			return nil, 0, err
		}
	}
	hasBody := make(map[string]bool, len(sections))
	for _, section := range sections {
		text := strings.TrimSpace(section.Text)
		headingOnly := strings.HasPrefix(text, "#") && strings.EqualFold(strings.TrimSpace(strings.TrimLeft(text, "#")), heading)
		hasBody[section.ChunkID] = text != "" && !headingOnly
	}
	var top []Item
	moved := map[int]bool{}
	for _, match := range exact {
		if match.fallback != "" && !hasBody[match.id] {
			match.id = match.fallback
		}
		var it Item
		if i, ok := positions[match.id]; ok {
			it = items[i]
			moved[i] = true
		} else {
			it = ChunkItem(chunks[match.id], v.Origin)
		}
		it.Routes = mergeRoutes(it.Routes, []string{match.reason})
		if !wiki && match.reason != "heading" && match.id != files[match.key].chunkIDs[0] {
			it.Routes = mergeRoutes(it.Routes, []string{"heading"})
		}
		it.Ranking = "exact_" + match.reason
		top = append(top, it)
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
