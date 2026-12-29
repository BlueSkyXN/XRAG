package core

import (
	"context"
	"path"
	"sort"
	"strings"
	"unicode/utf8"
)

func IsNotePath(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".md", ".markdown", ".mdown":
		return true
	}
	return false
}

func fileItem(d Document, origin string) Item {
	return Item{Kind: "file", KB: d.KB, Path: d.Path, Edition: d.Edition, FileHash: d.FileHash, Title: d.Title, Fields: d.Fields, Ref: EncodeRef(documentRef(origin, d))}
}

func normalizeNoteQuery(q *Request) error {
	q.Q = strings.TrimSpace(q.Q)
	q.Tag = strings.TrimSpace(q.Tag)
	q.LinkedTo = strings.TrimSpace(q.LinkedTo)
	if q.Tag == "" && strings.HasPrefix(q.Q, "#") && validNoteTag(q.Q[1:]) {
		q.Tag, q.Q = q.Q[1:], ""
	}
	if q.Q == "" && q.Tag == "" && q.LinkedTo == "" {
		return Err("INVALID_ARGUMENT", "provide q, tag or linked_to to find notes", 400)
	}
	if q.Tag != "" {
		q.Tag = strings.TrimPrefix(q.Tag, "#")
		if !validNoteTag(q.Tag) {
			return Err("INVALID_ARGUMENT", "tag must be a name or a nested tag such as project/design", 400)
		}
	}
	if q.LinkedTo != "" {
		target, anchor, hasAnchor := strings.Cut(q.LinkedTo, "#")
		if _, err := CleanPath(target); err != nil || strings.ContainsAny(target, ":?\\|[]") || (hasAnchor && strings.TrimSpace(anchor) == "") {
			return Err("INVALID_ARGUMENT", "linked_to needs a note name or a relative vault path, optionally followed by #heading or #^block", 400)
		}
	}
	return nil
}

func noteStem(p string) string {
	if IsNotePath(p) || strings.EqualFold(path.Ext(p), ".txt") {
		return strings.TrimSuffix(p, path.Ext(p))
	}
	return p
}

type backlinkTarget struct {
	name, anchor string
	mounts       map[string]map[string]string // 知识库 → 来源 ID → 挂载路径
	published    map[string]bool              // 查询是否已写明该库的挂载前缀
}

type noteMatch uint8

const (
	noteMiss noteMatch = iota
	noteCandidate
	noteCertain
)

const ambiguousBacklinkNote = "A Wiki link can be read as a source-relative path or a mounted path. Inspect the candidates before counting. Use ./ or ../ for links within the source."

func (e *Engine) backlinkTarget(ctx context.Context, q Request) (backlinkTarget, error) {
	name, anchor, _ := strings.Cut(q.LinkedTo, "#")
	target := backlinkTarget{name: noteStem(strings.TrimSpace(name)), anchor: strings.TrimSpace(anchor)}
	reader, ok := e.Repo.(interface {
		SourceMounts(context.Context, []string) (map[string]map[string]string, error)
	})
	if !ok {
		return target, nil
	}
	mounts, err := reader.SourceMounts(ctx, q.Kbs)
	if err != nil {
		return target, err
	}
	target.mounts, target.published = mounts, map[string]bool{}
	for kb := range mounts {
		target.published[kb] = target.hasMount(kb, target.name)
	}
	return target, nil
}

func (t backlinkTarget) hasMount(kb, name string) bool {
	if !strings.Contains(name, "/") {
		return false
	}
	lower := strings.ToLower(name)
	for _, mount := range t.mounts[kb] {
		if strings.HasPrefix(lower, strings.ToLower(mount)+"/") {
			return true
		}
	}
	return false
}

// 相对链接先在来源内解析。查询写明挂载时，只按发布路径比较相对链接，
// 避免把其他来源中同名的子目录误当成这个挂载。
func (t backlinkTarget) location(d Document) (source, prefix string) {
	mount := t.mounts[d.KB][d.Source]
	rel, ok := strings.CutPrefix(d.Path, mount+"/")
	if mount == "" || !ok {
		return d.Path, ""
	}
	if t.published[d.KB] {
		return rel, mount + "/"
	}
	return rel, ""
}

// 只比较源笔记中实际写下的目标，不从显示名推测目标，也不读取链接指向的文件。
func (t backlinkTarget) matchDestination(kb, source, prefix string, link NoteLink) noteMatch {
	if t.anchor != "" && !strings.EqualFold(link.Anchor, t.anchor) {
		return noteMiss
	}
	dest := link.Target
	relative := link.Markdown || strings.HasPrefix(dest, "./") || strings.HasPrefix(dest, "../")
	if dest == "" {
		dest = source
	} else if relative {
		dest = path.Join(path.Dir(source), dest)
	}
	if _, err := CleanPath(dest); err != nil {
		return noteMiss
	}
	if !strings.Contains(t.name, "/") {
		// 裸名查询不区分目录，两种解释都指向同一文件名。
		dest = path.Base(dest)
	}
	dest = noteStem(dest)
	wikiPath := prefix != "" && !relative && link.Target != ""
	if !strings.EqualFold(prefix+dest, t.name) && !(wikiPath && strings.EqualFold(dest, t.name)) {
		return noteMiss
	}
	// Wiki 路径的开头既可能是挂载名，也可能是来源内的目录，包含本来源自己的挂载名。
	// 反链允许目标尚未创建，不能依据文件是否存在替作者选择。
	if wikiPath && t.hasMount(kb, dest) {
		return noteCandidate
	}
	return noteCertain
}

// 英文编号按完整标识符匹配，避免搜索 E203 时命中 E2030；中文仍可按子串定位标题。
func noteContains(value, query string) bool {
	value, query = strings.ToLower(value), strings.ToLower(query)
	word := func(r rune) bool {
		return 'a' <= r && r <= 'z' || '0' <= r && r <= '9' || r == '_'
	}
	first, _ := utf8.DecodeRuneInString(query)
	last, _ := utf8.DecodeLastRuneInString(query)
	for start := 0; start < len(value); {
		i := strings.Index(value[start:], query)
		if i < 0 {
			return false
		}
		i += start
		before, n := utf8.DecodeLastRuneInString(value[:i])
		tail := value[i+len(query):]
		after, m := utf8.DecodeRuneInString(tail)
		// 编号中间的点和连字符连接相邻片段。句末标点仍是边界。
		prefix, suffix := word(before), word(after)
		if before == '.' || before == '-' {
			prev, _ := utf8.DecodeLastRuneInString(value[:i-n])
			prefix = word(prev)
		}
		if after == '.' || after == '-' {
			next, _ := utf8.DecodeRuneInString(tail[m:])
			suffix = word(next)
		}
		if (!word(first) || !prefix) && (!word(last) || !suffix) {
			return true
		}
		start = i + 1
	}
	return false
}

type noteHit struct {
	reason string
	score  int
	pos    notePosition
}

type notePosition struct {
	line, start, end int
	chunk            string
}

// 块按原文顺序排列。跨块标记只有在覆盖它的所有区间连续且可见时才算命中。
func (fg *fileGroup) locate(chunks map[string]Chunk, line, start, end int) (notePosition, bool) {
	ids := fg.chunkIDs
	i := sort.Search(len(ids), func(i int) bool { return chunks[ids[i]].End > start })
	if i == len(ids) || chunks[ids[i]].Start > start {
		return notePosition{}, false
	}
	first := ids[i]
	right := chunks[first].End
	for i++; i < len(ids) && right < end; i++ {
		c := chunks[ids[i]]
		if c.Start != right {
			return notePosition{}, false
		}
		right = c.End
	}
	return notePosition{line: line, start: start, end: end, chunk: first}, right >= end
}

func (fg *fileGroup) note() *NoteMetadata {
	if fg.doc.Note == nil {
		note := ParseNote(fg.doc)
		fg.doc.Note = &note
	}
	return fg.doc.Note
}

func (fg *fileGroup) anchor(name string, chunks map[string]Chunk, whole bool) (notePosition, bool) {
	at := func(line, start, end int) (notePosition, bool) {
		if whole {
			return notePosition{line: line, start: start, end: end}, true
		}
		return fg.locate(chunks, line, start, end)
	}
	if id, block := strings.CutPrefix(name, "^"); block {
		for _, b := range fg.note().Blocks {
			if b.ID == id {
				if pos, ok := at(b.Line, b.Start, b.End); ok {
					return pos, true
				}
			}
		}
	} else {
		for _, h := range fg.note().Headings {
			if strings.EqualFold(h.Title, name) {
				if pos, ok := at(h.Line, h.Start, h.End); ok {
					return pos, true
				}
			}
		}
	}
	return notePosition{}, false
}

func (h *noteHit) consider(reason, value, query string, score int, pos notePosition) {
	value = strings.TrimSpace(value)
	if !strings.EqualFold(value, query) {
		score -= 50
		if score <= h.score || !noteContains(value, query) {
			return
		}
	}
	if score > h.score {
		*h = noteHit{reason, score, pos}
	}
}

// 对没有笔记投影的旧文件版批量补读。先筛选再读取，保留发布版的块 ID 和坐标。
func (e *Engine) prepareNotes(ctx context.Context, origin string, files map[string]*fileGroup, keys []string) error {
	var docs []Document
	for _, key := range keys {
		d := files[key].doc
		if d.Note == nil && IsNotePath(d.Path) {
			docs = append(docs, d)
		}
	}
	if len(docs) == 0 {
		return nil
	}
	if reader, ok := e.Repo.(interface {
		PopulateNotes(context.Context, []Document) error
	}); ok {
		if err := reader.PopulateNotes(ctx, docs); err != nil {
			return err
		}
	} else {
		for i, d := range docs {
			saved, _, _, err := e.Repo.Read(ctx, documentRef(origin, d))
			if err != nil {
				return err
			}
			docs[i].Body = saved.Body
			ProjectLegacyNote(&docs[i])
			docs[i].Body = ""
		}
	}
	for _, d := range docs {
		files[docIdentityKey(d)].doc = d
	}
	return nil
}

func matchNote(q Request, target backlinkTarget, origin string, fg *fileGroup, chunks map[string]Chunk, fileScope bool) (Item, noteMatch) {
	d := fg.doc
	if !IsNotePath(d.Path) {
		return Item{}, noteMiss
	}
	note := fg.note()
	whole := fileScope && len(fg.chunkIDs) == fg.totalChunks
	visible := func(line, start, end int) (notePosition, bool) {
		if whole {
			return notePosition{line: line, start: start, end: end}, true
		}
		return fg.locate(chunks, line, start, end)
	}
	var hit noteHit
	var routes []string
	if q.Q != "" {
		if link, wiki := queryWikiLink(q.Q); wiki {
			hit.reason, hit.score = documentMatch(d, link.Target), 100
			if hit.reason == "" {
				return Item{}, noteMiss
			}
			if link.Anchor != "" {
				pos, ok := fg.anchor(link.Anchor, chunks, whole)
				if !ok {
					return Item{}, noteMiss
				}
				routes = append(routes, hit.reason)
				hit.pos, hit.reason = pos, "heading"
				if strings.HasPrefix(link.Anchor, "^") {
					hit.reason = "block"
				}
			}
		} else if strings.HasPrefix(q.Q, "^") {
			if pos, ok := fg.anchor(q.Q, chunks, whole); ok {
				hit = noteHit{"block", 100, pos}
			}
		} else {
			hit.consider("title", d.Title, q.Q, 100, notePosition{})
			for _, alias := range note.Aliases {
				hit.consider("alias", alias, q.Q, 98, notePosition{})
			}
			for _, name := range []string{d.Path, noteStem(d.Path), path.Base(d.Path), noteStem(path.Base(d.Path))} {
				hit.consider("path", name, q.Q, 96, notePosition{})
			}
			for _, h := range note.Headings {
				if pos, ok := visible(h.Line, h.Start, h.End); ok {
					hit.consider("heading", h.Title, q.Q, 94, pos)
				}
			}
		}
		if hit.reason == "" {
			return Item{}, noteMiss
		}
		routes = append(routes, hit.reason)
	}
	if q.Tag != "" {
		found := false
		for _, tag := range NoteTags(d.Fields) {
			if NoteTagMatches(tag, q.Tag) {
				found = true
				break
			}
		}
		if !found {
			for _, tag := range note.InlineTags {
				if !NoteTagMatches(tag.Name, q.Tag) {
					continue
				}
				if pos, ok := visible(tag.Line, tag.Start, tag.End); ok {
					if hit.pos.line == 0 {
						hit.pos = pos
					}
					found = true
					break
				}
			}
		}
		if !found {
			return Item{}, noteMiss
		}
		routes = append(routes, "tag")
	}
	match := noteCertain
	if q.LinkedTo != "" {
		source, prefix := target.location(d)
		match = noteMiss
		for _, link := range note.Links {
			// 按文件计数。保留首个可见候选，继续寻找能独立确认入选的链接。
			strength := target.matchDestination(d.KB, source, prefix, link)
			if strength <= match {
				continue
			}
			if pos, ok := visible(link.Line, link.Start, link.End); ok {
				hit.pos, match = pos, strength
				if match == noteCertain {
					break
				}
			}
		}
		if match == noteMiss {
			return Item{}, noteMiss
		}
		routes = append(routes, "backlink")
	}
	pos := hit.pos
	var item Item
	if whole || (pos.chunk != "" && pos.end > chunks[pos.chunk].End) {
		item = fileItem(d, origin)
	} else {
		if pos.chunk == "" {
			pos.chunk = fg.chunkIDs[0]
		}
		item = ChunkItem(chunks[pos.chunk], origin)
	}
	if pos.end > pos.start {
		r := documentRef(origin, d)
		r.RangeStart, r.RangeEnd = &pos.start, &pos.end
		item.LineStart, item.LineEnd = pos.line, pos.line
		item.CharStart, item.CharEnd = pos.start, pos.end
		if whole || item.ChunkID != "" {
			// 保留文件或可见块的主引用，另给命中标记的精确区间。
			item.Refs = []string{EncodeRef(r)}
		} else {
			// 跨多个可见块时只签发连续命中的区间，不能打开整篇。
			item.Ref = EncodeRef(r)
		}
	}
	item.Routes, item.Score = routes, float64(hit.score)
	return item, match
}
