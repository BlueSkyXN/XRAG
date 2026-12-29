package core

import (
	"strings"
	"unicode"
)

// 空字符只用于临时遮盖，不改变原文、换行或 Unicode 码点位置。
// 整篇扫描，避免切块后丢掉前一块中的围栏起点。
func markdownProse(body string, fields bool) string {
	if !strings.ContainsAny(body, "\x60~\\\t<%") && !strings.Contains(body, "    ") &&
		(!fields || !strings.HasPrefix(strings.TrimSpace(body), "---")) {
		return body
	}
	runes := []rune(body)
	var fence rune
	var width, ticks int
	var comment string
	header := false
	for start := 0; start < len(runes); {
		end := start
		for end < len(runes) && runes[end] != '\n' {
			end++
		}
		line := runes[start:end]
		first := start == 0
		start = end + 1
		if fields && (first || header) {
			text := strings.TrimSpace(string(line))
			if first && text == "---" {
				header = true
			} else if header && (text == "---" || text == "...") {
				header = false
				clear(line)
				continue
			}
			if header {
				clear(line)
				continue
			}
		}
		// 引用块中的围栏也能跨多行，关闭时必须使用相同符号且长度足够。
		left := 0
		for left < len(line) && (unicode.IsSpace(line[left]) || line[left] == '>') {
			left++
		}
		if left == len(line) {
			ticks = 0
			continue
		}
		mark := line[left]
		if comment == "" && (mark == '`' || mark == '~') {
			n := markerRun(line[left:])
			if n >= 3 && fence == 0 {
				fence, width, ticks = mark, n, 0
				clear(line)
				continue
			}
			if mark == fence && n >= width && strings.TrimSpace(string(line[left+n:])) == "" {
				fence, width = 0, 0
				clear(line)
				continue
			}
		}
		if fence != 0 || (line[0] == '\t' || (len(line) >= 4 && string(line[:4]) == "    ")) && comment == "" {
			clear(line)
			continue
		}
		for j := 0; j < len(line); {
			ch := line[j]
			switch {
			case comment != "":
				if len(line)-j >= len(comment) && string(line[j:j+len(comment)]) == comment {
					clear(line[j : j+len(comment)])
					j += len(comment)
					comment = ""
				} else {
					line[j] = 0
					j++
				}
			case ch == '`':
				n := markerRun(line[j:])
				if ticks == 0 {
					ticks = n
				} else if ticks == n {
					ticks = 0
				}
				clear(line[j : j+n])
				j += n
			case ticks != 0:
				line[j] = 0
				j++
			case ch == '\\' && j+1 < len(line) && strings.ContainsRune("\\`[!#^", line[j+1]):
				clear(line[j : j+2])
				j += 2
			case ch == '<' && j+4 <= len(line) && string(line[j:j+4]) == "<!--":
				comment = "-->"
				clear(line[j : j+4])
				j += 4
			case ch == '%' && j+1 < len(line) && line[j+1] == '%':
				comment = "%%"
				clear(line[j : j+2])
				j += 2
			default:
				j++
			}
		}
	}
	return string(runes)
}

func markerRun(line []rune) int {
	n := 1
	for n < len(line) && line[n] == line[0] {
		n++
	}
	return n
}

func proseChunks(d Document) []rune {
	if !strings.Contains(d.Body, "[[") {
		return nil
	}
	return []rune(markdownProse(d.Body, true))
}

func chunkProse(c Chunk, prose []rune) string {
	if c.Start >= 0 && c.Start < c.End && c.End <= len(prose) {
		return string(prose[c.Start:c.End])
	}
	return markdownProse(c.Text, false)
}

// 图实体可含版本号和命名空间；不把它们限制为笔记文件名。
func mentionName(raw string) string {
	name, _, _ := strings.Cut(raw, "|")
	if target, anchor, ok := strings.Cut(name, "#"); ok && anchor != "" {
		name = target
	}
	name = strings.TrimSpace(name)
	if strings.Contains(name, "://") || strings.HasPrefix(name, "//") || noteAttachment(name) {
		return ""
	}
	return name
}

// 普通 Markdown 链接独立保留在 NoteMetadata 中，不产生图实体或关系。
func wikiMentions(prose string) []string {
	var names []string
	for _, span := range noteTokenRE.FindAllStringIndex(prose, -1) {
		token := prose[span[0]:span[1]]
		if wiki := strings.TrimPrefix(token, "!"); strings.HasPrefix(wiki, "[[") {
			if name := mentionName(wiki[2 : len(wiki)-2]); name != "" {
				names = append(names, name)
			}
		}
	}
	return Unique(names)
}
