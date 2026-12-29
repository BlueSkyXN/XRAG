package core

import (
	"maps"
	"strings"
)

// ProjectLegacyNote 只校准本次笔记查询的副本。历史版的筛选属性、原文和分块仍由发布时的数据决定。
func ProjectLegacyNote(d *Document) {
	if d.Note != nil {
		return
	}
	d.Fields = maps.Clone(d.Fields)
	first, _, _ := strings.Cut(d.Body, "\n")
	if strings.TrimSpace(first) == "---" {
		// 仅切分文件头，避免一个短别名在缓存中持有整份原文。
		var lines []string
		for rest := d.Body; rest != ""; {
			var line string
			line, rest, _ = strings.Cut(rest, "\n")
			lines = append(lines, strings.Clone(line))
			if mark := strings.TrimSpace(line); len(lines) > 1 && (mark == "---" || mark == "...") {
				break
			}
		}
		header := map[string]any{}
		if _, err := frontmatter(lines, header); err == nil {
			title, ok := header["title"]
			if !ok {
				if keys := noteFieldKeys(header, "title"); len(keys) != 0 {
					title = header[keys[0]]
				}
			}
			if s, ok := title.(string); ok && strings.TrimSpace(s) != "" {
				d.Title = s
			}
			if d.Fields == nil {
				d.Fields = map[string]any{}
			}
			for _, name := range []string{"aliases", "tags"} {
				keys := noteFieldKeys(header, name)
				if len(keys) == 0 {
					continue
				}
				for _, k := range noteFieldKeys(d.Fields, name) {
					delete(d.Fields, k)
				}
				if len(keys) == 1 {
					d.Fields[name] = header[keys[0]]
				} else {
					values := []any{}
					for _, s := range noteValues(header, name) {
						values = append(values, s)
					}
					d.Fields[name] = values
				}
			}
		}
	}
	note := ParseNote(*d)
	d.Note = &note
}
