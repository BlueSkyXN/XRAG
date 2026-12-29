package core

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestMarkdownNoteProperties(t *testing.T) {
	body := `---
Title: "整理 #1"
Aliases:
  - 第一篇
  - 'O''Brien, Q'
  - "A: B" # 备注
tags:
- Project/知识
- "#TODO"
- todo
active: true
score: 2.5
numbers: [1, 2, false, null]
names: [A, 'B, C', "#D", 1]
legacy: {"a":true}
other:
  - 2
  - false
  - "2"
---
# 其他标题
正文 #project/知识 #TODO/next
`
	d, err := Parse("demo", "doc.md", body, "ed", "obsidian")
	if err != nil {
		t.Fatal(err)
	}
	if d.Title != "整理 #1" || d.Body != body || d.FileHash != TextHash(body) || len(d.Chunks) != 1 {
		t.Fatal(d)
	}
	c := d.Chunks[0]
	if c.Title != d.Title || c.LineStart != 21 || c.LineEnd != 22 || string([]rune(body)[c.Start:c.End]) != c.Text {
		t.Fatal(c)
	}
	want := map[string]any{
		"Title": "整理 #1", "Aliases": []any{"第一篇", "O'Brien, Q", "A: B"},
		"tags": []any{"Project/知识", "#TODO", "todo"}, "active": true, "score": 2.5,
		"numbers": []any{1.0, 2.0, false, nil}, "names": []any{"A", "B, C", "#D", "1"},
		"legacy": map[string]any{"a": true}, "other": []any{2.0, false, "2"},
	}
	if !reflect.DeepEqual(d.Fields, want) || !reflect.DeepEqual(c.Fields, want) {
		t.Fatalf("fields: %s", JSON(d.Fields))
	}
	if ok, err := MatchFilter(c, Filter{Field: "fields.Aliases", Op: "eq", Value: "O'Brien, Q"}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	m := ParseNote(d)
	if !slices.Equal(m.Aliases, []string{"第一篇", "O'Brien, Q", "A: B"}) ||
		!slices.Equal(m.Tags, []string{"Project/知识", "TODO", "TODO/next"}) || len(m.InlineTags) != 2 {
		t.Fatal(JSON(m))
	}
	if !NoteTagMatches("Project/知识", "#PROJECT") || NoteTagMatches("ProjectX/知识", "project") || NoteTagMatches("Project", "#project/知识") {
		t.Fatal("tag hierarchy")
	}
}

func TestMarkdownNotePropertyErrors(t *testing.T) {
	for _, header := range []string{
		"tags:\n  inner: value", "aliases:\n  - name: value", "aliases:\n  - a\n    - b",
		"a: 1\na: 2", "tags: [a, 'b]", "foo: |\n  text", "name: \"unfinished", "a: [1\nother: b",
		"key: a\n  nested: x", "- invalid", "tags:\n  - a\n  - # YAML comment",
	} {
		t.Run(header, func(t *testing.T) {
			_, err := Parse("demo", "bad.md", "---\n"+header+"\n---\n正文", "ed", "local")
			if err == nil || AsError(err).Code != "INVALID_FRONTMATTER" {
				t.Fatalf("invalid property accepted: %q", header)
			}
		})
	}
}

func TestMarkdownNoteLinksAndPositions(t *testing.T) {
	body := "---\naliases: [FAQ, '问答']\ntags: [资料]\n---\n# 概览\n" +
		"🙂 [[笔记]] [[路径/笔记#标题|显示文字]] [[笔记#^id]] ![[嵌入]] [[#本节]]\n" +
		"[手册](../资料/Guide%20A.md#Chapter%201) [补充](Note%20B) [[A#甲#乙|次级]]\n" +
		"#### 深层标题 ##\n##### 条件\n###### 例外\n正文 #知识/检索 #项目-A #AI_2 #1984 #🎯 ^p-27\n"
	d, err := Parse("demo", "vault/entry.md", body, "ed", "local")
	if err != nil {
		t.Fatal(err)
	}
	m := ParseNote(d)
	if len(d.Chunks) != 1 || !slices.Equal(d.Chunks[0].Heading, []string{"概览"}) || len(m.Headings) != 4 || m.Headings[1].Title != "深层标题" {
		t.Fatalf("legacy chunk or heading: %#v %#v", d.Chunks, m.Headings)
	}
	want := []struct {
		mark, target, anchor, label string
		embed, md                   bool
	}{
		{"[[笔记]]", "笔记", "", "", false, false}, {"[[路径/笔记#标题|显示文字]]", "路径/笔记", "标题", "显示文字", false, false},
		{"[[笔记#^id]]", "笔记", "^id", "", false, false}, {"![[嵌入]]", "嵌入", "", "", true, false}, {"[[#本节]]", "", "本节", "", false, false},
		{"[手册](../资料/Guide%20A.md#Chapter%201)", "../资料/Guide A.md", "Chapter 1", "手册", false, true},
		{"[补充](Note%20B)", "Note B", "", "补充", false, true}, {"[[A#甲#乙|次级]]", "A", "甲#乙", "次级", false, false},
	}
	if len(m.Links) != len(want) {
		t.Fatal(JSON(m))
	}
	runes := []rune(body)
	check := func(a, b, line int, mark string) {
		t.Helper()
		if a < 0 || b > len(runes) || a >= b || string(runes[a:b]) != mark || strings.Count(string(runes[:a]), "\n")+1 != line {
			t.Fatalf("wrong source for %q at [%d,%d) line %d", mark, a, b, line)
		}
	}
	for i, w := range want {
		x := m.Links[i]
		if x.Target != w.target || x.Anchor != w.anchor || x.Label != w.label || x.Embed != w.embed || x.Markdown != w.md {
			t.Fatalf("%+v", x)
		}
		check(x.Start, x.End, x.Line, w.mark)
	}
	if !slices.Equal(m.Tags, []string{"资料", "知识/检索", "项目-A", "AI_2", "🎯"}) || len(m.Blocks) != 1 {
		t.Fatal(JSON(m))
	}
	for _, x := range m.InlineTags {
		check(x.Start, x.End, x.Line, "#"+x.Name)
	}
	for _, x := range m.Blocks {
		check(x.Start, x.End, x.Line, "^"+x.ID)
	}
	for _, x := range m.Headings {
		check(x.Start, x.End, x.Line, strings.Split(body, "\n")[x.Line-1])
	}
	if !slices.Equal(Mentions(d.Chunks[0]), []string{"笔记", "路径/笔记", "嵌入", "A"}) || len(ExplicitSupports(d)) != 0 {
		t.Fatal("note links must not create relations or mentions for labels/anchors", Mentions(d.Chunks[0]))
	}
}

func TestMarkdownNoteProseBoundaries(t *testing.T) {
	body := "~~~~go\n# 错误标题\n" + strings.Repeat("甲", 110) + "\n[[假]] --uses--> [[代码]] #ignore ^hidden\n```\n[[也不应出现]]\n~~~~\n" +
		"    [[缩进代码]] #bad\n> ```\n> [[引用中代码]] #example\n> ```\n" +
		"`[[行内]] #ignored` ``含 ` [[示例]]`` <!-- [[隐藏]] --> %% #隐藏 %%\n" +
		"\\[[转义]] \\#escaped https://example.org/#frag [[https://example.com]] [网页](https://example.com#tag)\n" +
		"![[图片.png|300]] ![图片](说明.md) [手册](figure.svg) [邮件](mailto:a@example.com) [附件](a.pdf)\n" +
		"[[真实]] --uses--> [[目标]] #OK\n"
	d, err := ParseWithLimit("demo", "a.md", body, "ed", "local", 100)
	if err != nil {
		t.Fatal(err)
	}
	m := ParseNote(d)
	if len(m.Headings) != 0 || len(m.Links) != 2 || len(m.Blocks) != 0 || !slices.Equal(m.Tags, []string{"OK"}) {
		t.Fatal(JSON(m))
	}
	var mentions []string
	for _, c := range d.Chunks {
		mentions = append(mentions, Mentions(c)...)
	}
	if !slices.Equal(mentions, []string{"真实", "目标"}) {
		t.Fatalf("unexpected mentions: %q", mentions)
	}
	s := ExplicitSupports(d)
	if len(s) != 1 || s[0].From != "真实" || s[0].To != "目标" || s[0].Evidence != "[[真实]] --uses--> [[目标]]" {
		t.Fatal(s)
	}
}

func TestMarkdownNoteLegacyAndExplicitMentions(t *testing.T) {
	cached := Chunk{MentionNames: []string{"组件B#部署|别名", "组件B", "v1.2", "图.PNG", "https://example.com"}}
	if got := Mentions(cached); !slices.Equal(got, []string{"组件B", "v1.2"}) || cached.MentionNames[0] != "组件B#部署|别名" {
		t.Fatal(got)
	}
	body := "### 调用 `#skip` 说明\n[[甲#前言|显示]] --使用--> [[v1.2#^ready]]\n[[乙]] [文档](<附件/说明 1.md> \"标题\") #相关\n"
	d, err := Parse("demo", "note.md", body, "ed", "manual")
	if err != nil {
		t.Fatal(err)
	}
	m := ParseNote(d)
	if len(m.Headings) != 1 || m.Headings[0].Title != "调用 `#skip` 说明" || len(m.Links) != 4 || m.Links[3].Target != "附件/说明 1.md" ||
		!slices.Equal(m.Tags, []string{"相关"}) || !slices.Equal(Mentions(d.Chunks[0]), []string{"甲", "v1.2", "乙"}) {
		t.Fatal(JSON(m))
	}
	edges := ExplicitSupports(d)
	if len(edges) != 1 || edges[0].From != "甲" || edges[0].To != "v1.2" || edges[0].Origin != "explicit" || edges[0].Evidence != "[[甲#前言|显示]] --使用--> [[v1.2#^ready]]" {
		t.Fatal(edges)
	}
}
