package core

import (
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// NoteMetadata 只记录源笔记写明的信息；跨文件消歧必须在调用方可读的范围内完成。
// Line 从 1 起，Start/End 与 Chunk 一样是整篇规范化正文中的 Unicode 码点区间 [Start, End)。
type NoteMetadata struct {
	Aliases    []string      `json:"aliases,omitempty"`
	Tags       []string      `json:"tags,omitempty"`
	InlineTags []NoteTag     `json:"inline_tags,omitempty"`
	Links      []NoteLink    `json:"links,omitempty"`
	Blocks     []NoteBlock   `json:"blocks,omitempty"`
	Headings   []NoteHeading `json:"headings,omitempty"`
}

type NoteLink struct {
	Target   string `json:"target,omitempty"`
	Anchor   string `json:"anchor,omitempty"`
	Label    string `json:"label,omitempty"`
	Embed    bool   `json:"embed,omitempty"`
	Markdown bool   `json:"markdown,omitempty"`
	Line     int    `json:"line,omitempty"`
	Start    int    `json:"start,omitempty"`
	End      int    `json:"end,omitempty"`
}

type NoteTag struct {
	Name  string `json:"name,omitempty"`
	Line  int    `json:"line,omitempty"`
	Start int    `json:"start,omitempty"`
	End   int    `json:"end,omitempty"`
}

type NoteBlock struct {
	ID    string `json:"id,omitempty"`
	Line  int    `json:"line,omitempty"`
	Start int    `json:"start,omitempty"`
	End   int    `json:"end,omitempty"`
}

type NoteHeading struct {
	Title string `json:"title,omitempty"`
	Line  int    `json:"line,omitempty"`
	Start int    `json:"start,omitempty"`
	End   int    `json:"end,omitempty"`
}

func noteFieldKeys(fields map[string]any, name string) []string {
	var keys []string
	for k := range fields {
		if strings.EqualFold(k, name) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func noteValues(fields map[string]any, key string) []string {
	var values []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if key == "tags" {
			s = strings.TrimPrefix(s, "#")
			if !validNoteTag(s) {
				return
			}
		}
		if s != "" {
			values = append(values, s)
		}
	}
	for _, k := range noteFieldKeys(fields, key) {
		switch x := fields[k].(type) {
		case string:
			add(x)
		case []any:
			for _, v := range x {
				if s, ok := v.(string); ok {
					add(s)
				}
			}
		case []string:
			for _, s := range x {
				add(s)
			}
		}
	}
	return values
}

func NoteAliases(fields map[string]any) []string {
	return Unique(noteValues(fields, "aliases"))
}

func NoteTags(fields map[string]any) []string {
	return uniqueNoteTags(noteValues(fields, "tags"))
}

func uniqueNoteTags(values []string) []string {
	seen := make(map[string]bool)
	out := values[:0]
	for _, name := range values {
		k := strings.ToLower(name)
		if !seen[k] {
			seen[k] = true
			out = append(out, name)
		}
	}
	return out
}

func NoteTagMatches(tag, query string) bool {
	tag = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(tag), "#"))
	query = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "#"))
	return query != "" && (tag == query || strings.HasPrefix(tag, query+"/"))
}

var (
	noteTagRE     = regexp.MustCompile(`^[\pL\pM\pN\p{So}_\x{200D}-]+(?:/[\pL\pM\pN\p{So}_\x{200D}-]+)*$`)
	noteBlockRE   = regexp.MustCompile(`(?:^|[ \t])(\^[a-zA-Z0-9-]+)[ \t]*$`)
	noteHeadingRE = regexp.MustCompile(`^ {0,3}(#{1,6})[ \t]+(.+)$`)
	noteClosingRE = regexp.MustCompile(`[ \t]+#+[ \t]*$`)
	// 整段消费链接和 URL，阻止其中的片段标识、图片说明或显示文字被识别为标签。
	noteTokenRE = regexp.MustCompile(`(?i:[a-z][a-z0-9+.-]*://[^\s<>]+)|!?\[\[[^\[\]\n\x00]+\]\]|!?\[[^\]\n\x00]*\]\((?:[^()\n\x00]|\([^()\n\x00]*\))*\)|#[\pL\pM\pN\p{So}_/\x{200D}-]+`)
	noteTitleRE = regexp.MustCompile(`[ \t]+(?:"[^"]*"|'[^']*'|\([^()]*\))$`)
)

func validNoteTag(s string) bool {
	if !noteTagRE.MatchString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsNumber(r) && r != '/' {
			return true
		}
	}
	return false
}

// 无扩展名的 Wiki 标题也可能包含点号，例如版本号。排除附件，保留这类笔记名称。
func noteAttachment(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".svg", ".webp", ".gif", ".bmp", ".avif", ".heic", ".tif", ".tiff",
		".pdf", ".mp3", ".mp4", ".m4a", ".wav", ".ogg", ".webm", ".mov", ".mkv", ".flac",
		".doc", ".docx", ".xlsx", ".pptx", ".zip", ".canvas", ".base":
		return true
	}
	return false
}

func noteLink(token string) (NoteLink, bool) {
	link := NoteLink{Embed: strings.HasPrefix(token, "!")}
	token = strings.TrimPrefix(token, "!")
	var dest string
	if strings.HasPrefix(token, "[[") {
		dest, link.Label, _ = strings.Cut(token[2:len(token)-2], "|")
	} else if strings.HasPrefix(token, "[") && !link.Embed {
		link.Markdown = true
		link.Label, dest, _ = strings.Cut(token[1:len(token)-1], "](")
		dest = strings.TrimSpace(dest)
		if strings.HasPrefix(dest, "<") {
			var ok bool
			dest, _, ok = strings.Cut(dest[1:], ">")
			if !ok {
				return NoteLink{}, false
			}
		} else {
			dest = noteTitleRE.ReplaceAllString(dest, "")
		}
	} else {
		return NoteLink{}, false
	}
	link.Target, link.Anchor, _ = strings.Cut(dest, "#")
	if link.Markdown {
		var err error
		if link.Target, err = url.PathUnescape(link.Target); err != nil {
			return NoteLink{}, false
		}
		if link.Anchor, err = url.PathUnescape(link.Anchor); err != nil {
			return NoteLink{}, false
		}
	}
	link.Target = strings.TrimSpace(link.Target)
	link.Anchor = strings.TrimSpace(link.Anchor)
	link.Label = strings.TrimSpace(link.Label)
	if (link.Target == "" && (link.Anchor == "" || strings.HasPrefix(link.Anchor, "#"))) ||
		strings.ContainsAny(link.Target, ":?\\|^\x00\r\n") || strings.HasPrefix(link.Target, "/") ||
		strings.HasSuffix(link.Target, "/") || strings.ContainsAny(link.Anchor, "\x00\r\n") {
		return NoteLink{}, false
	}
	if !link.Markdown {
		return link, !noteAttachment(link.Target)
	}
	switch strings.ToLower(path.Ext(link.Target)) {
	case "", ".md", ".markdown", ".txt":
		return link, true
	default:
		return NoteLink{}, false
	}
}

// ParseNote 从完整文件版提取一次，供文档级查询投影复用。保留每次出现的位置，
// 便于在局部范围内先筛选有效片段，再合并同名标签或相同目标。
func ParseNote(d Document) NoteMetadata {
	m := NoteMetadata{Aliases: NoteAliases(d.Fields), Tags: NoteTags(d.Fields)}
	if !strings.ContainsAny(d.Body, "#[^") {
		return m
	}
	start := 0
	prose, raw := markdownProse(d.Body, true), d.Body
	for lineNo := 1; len(prose) > 0; lineNo++ {
		var line, original string
		line, prose, _ = strings.Cut(prose, "\n")
		original, raw, _ = strings.Cut(raw, "\n")
		if !strings.ContainsAny(line, "#[^") {
			start += utf8.RuneCountInString(line) + 1
			continue
		}
		if h := noteHeadingRE.FindStringSubmatchIndex(line); h != nil {
			// 标题中的行内代码仍是标题文本，但其中的标签和链接不参与正文检索。
			title := strings.TrimSpace(noteClosingRE.ReplaceAllString(original[h[4]:], ""))
			if title != "" {
				m.Headings = append(m.Headings, NoteHeading{Title: title, Line: lineNo, Start: start + h[2], End: start + utf8.RuneCountInString(line)})
			}
		}
		if b := noteBlockRE.FindStringSubmatchIndex(line); b != nil {
			pos := start + utf8.RuneCountInString(line[:b[2]])
			m.Blocks = append(m.Blocks, NoteBlock{ID: strings.Clone(line[b[2]+1 : b[3]]), Line: lineNo, Start: pos, End: pos + b[3] - b[2]})
		}
		prev, offset := 0, start
		for _, span := range noteTokenRE.FindAllStringIndex(line, -1) {
			a, b := span[0], span[1]
			token := line[a:b]
			pos := offset + utf8.RuneCountInString(line[prev:a])
			prev, offset = b, pos+utf8.RuneCountInString(token)
			if token[0] == '#' {
				before, _ := utf8.DecodeLastRuneInString(line[:a])
				if a > 0 && !unicode.IsSpace(before) && !strings.ContainsRune("([{（【「『“'\"，。！？：；、,;:>", before) {
					continue
				}
				if name := token[1:]; validNoteTag(name) {
					name = strings.Clone(name)
					m.InlineTags = append(m.InlineTags, NoteTag{Name: name, Line: lineNo, Start: pos, End: offset})
					m.Tags = append(m.Tags, name)
				}
			} else if link, ok := noteLink(token); ok {
				link.Line, link.Start, link.End = lineNo, pos, offset
				link.Target, link.Label, link.Anchor = strings.Clone(link.Target), strings.Clone(link.Label), strings.Clone(link.Anchor)
				m.Links = append(m.Links, link)
			}
		}
		start += utf8.RuneCountInString(line) + 1
	}
	m.Tags = uniqueNoteTags(m.Tags)
	return m
}
