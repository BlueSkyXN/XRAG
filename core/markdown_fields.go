package core

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// 轻量解析器只处理顶层属性和标量列表。嵌套 YAML 交给可选的 CommonMark 解析器。
func frontmatter(lines []string, fields map[string]any) (int, error) {
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return 0, nil
	}
	invalid := func(i int) error {
		return Err("INVALID_FRONTMATTER", "expected a unique property or a flat list at line "+strconv.Itoa(i+1)+"; use the CommonMark parser for nested YAML", 400)
	}
	rootIndent, listIndent := -1, -1
	list := ""
	for i := 1; i < len(lines); i++ {
		raw := strings.TrimRight(lines[i], "\r\n")
		line := strings.TrimSpace(raw)
		if line == "---" || line == "..." {
			return i + 1, nil
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		indent := len(raw) - len(strings.TrimLeft(raw, " "))
		if rootIndent < 0 {
			rootIndent = indent
		}
		if indent < rootIndent || raw[indent] == '\t' {
			return 0, invalid(i)
		}
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "-\t") {
			if list == "" || (listIndent >= 0 && indent != listIndent) {
				return 0, invalid(i)
			}
			listIndent = indent
			v, ok := frontValue(stripYAMLComment(strings.TrimSpace(line[1:])), false)
			if !ok {
				return 0, invalid(i)
			}
			values, _ := fields[list].([]any)
			fields[list] = append(values, v)
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		key = strings.TrimSpace(key)
		if !ok || key == "" || indent != rootIndent || key == "-" {
			return 0, invalid(i)
		}
		if key[0] == '"' || key[0] == '\'' {
			quoted, good := frontValue(key, false)
			if !good || quoted == "" {
				return 0, invalid(i)
			}
			key = quoted.(string)
		}
		if _, exists := fields[key]; exists {
			return 0, invalid(i)
		}
		list, listIndent = "", -1
		value = stripYAMLComment(strings.TrimSpace(value))
		if value == "" {
			list = key
			fields[key] = nil
			continue
		}
		fields[key], ok = frontValue(value, true)
		if !ok {
			return 0, invalid(i)
		}
	}
	return 0, Err("INVALID_FRONTMATTER", "unterminated frontmatter", 400)
}

// 在引号外寻找分隔符，保留别名中的逗号、井号和单引号。
func yamlSeparator(s string, sep byte) int {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if quote == '"' && c == '\\' {
				i++
			} else if c == quote {
				if c == '\'' && i+1 < len(s) && s[i+1] == c {
					i++
				} else {
					quote = 0
				}
			}
		} else if (c == '"' || c == '\'') && (i == 0 || strings.ContainsRune(" [,\t", rune(s[i-1]))) {
			quote = c
		} else if c == sep && (c != '#' || i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return i
		}
	}
	return len(s)
}

func stripYAMLComment(s string) string {
	return strings.TrimSpace(s[:yamlSeparator(s, '#')])
}

func frontValue(s string, top bool) (any, bool) {
	if s == "" {
		return nil, false
	}
	var v any
	if json.Unmarshal([]byte(s), &v) == nil {
		return v, top || (s[0] != '[' && s[0] != '{')
	}
	switch s[0] {
	case '[':
		if !top || !strings.HasSuffix(s, "]") {
			return nil, false
		}
		// 非 JSON 的单行列表沿用既有字符串元素类型。
		values := []any{}
		for tail := strings.TrimSpace(s[1 : len(s)-1]); tail != ""; {
			end := yamlSeparator(tail, ',')
			item := strings.TrimSpace(tail[:end])
			if item == "" || strings.ContainsAny(item[:1], "[{") {
				return nil, false
			}
			if item[0] == '"' || item[0] == '\'' {
				quoted, ok := frontValue(item, false)
				if !ok {
					return nil, false
				}
				item = quoted.(string)
			}
			values = append(values, item)
			tail = strings.TrimSpace(strings.TrimPrefix(tail[end:], ","))
		}
		return values, true
	case '\'':
		if len(s) < 2 || s[len(s)-1] != '\'' {
			return nil, false
		}
		inner := s[1 : len(s)-1]
		if strings.Contains(strings.ReplaceAll(inner, "''", ""), "'") {
			return nil, false
		}
		return strings.ReplaceAll(inner, "''", "'"), true
	case '"', '{', '|', '>', '&', '*':
		return nil, false
	}
	if !top && (strings.HasPrefix(s, "- ") || strings.Contains(s, ": ") || strings.HasSuffix(s, ":")) {
		return nil, false
	}
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		return n, !math.IsInf(n, 0) && !math.IsNaN(n)
	}
	return s, true
}
