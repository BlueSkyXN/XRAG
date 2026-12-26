package core

import (
	"context"
	"regexp"
	"strings"
	"unicode/utf8"
)

// 部分范围只合并相邻的原文区间。即使选中了所有块，文件头等未分块内容
// 也必须由文件范围显式覆盖。内置和插件解析器都按原文顺序输出不重叠的块。
func allowedSpans(d Document, selected map[string]Chunk, length int) [][2]int {
	var spans [][2]int
	for _, c := range d.Chunks {
		if _, ok := selected[c.ID]; !ok || c.Start < 0 || c.Start >= c.End || c.End > length {
			continue
		}
		if n := len(spans); n > 0 && spans[n-1][1] == c.Start {
			spans[n-1][1] = c.End
		} else {
			spans = append(spans, [2]int{c.Start, c.End})
		}
	}
	return spans
}

// 零宽命中不占结果名额。即使一行一个空匹配，也只保留有限的一批偏移。
func grepMatchIndices(ctx context.Context, re *regexp.Regexp, text string, limit int) ([][]int, error) {
	n := min(limit, len(text)) + 1
	batch := re.FindAllStringIndex(text, n)
	hits := batch[:0]
	base := 0
	var continuation *regexp.Regexp
	for {
		end, empty := 0, false
		for _, hit := range batch {
			end, empty = base+hit[1], hit[0] == hit[1]
			if empty {
				continue
			}
			if len(hits) >= limit {
				return nil, Err("RESULT_TOO_LARGE", "grep match count exceeds result capacity; narrow scope", 422)
			}
			hit[0], hit[1] = base+hit[0], end
			hits = append(hits, hit)
		}
		if len(batch) < n || end >= len(text) {
			return hits, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// RE2 在空匹配后前进一个字符。续扫时保留前一个字符，让首个分支
		// 消耗它，原表达式中的 ^、\A 和 \b 仍看到正确的行首和单词边界。
		if empty {
			_, width := utf8.DecodeRuneInString(text[end:])
			end += width
		}
		_, width := utf8.DecodeLastRuneInString(text[:end])
		base = end - width
		if continuation == nil {
			var err error
			continuation, err = regexp.Compile(`(?s:\A.)|` + re.String())
			if err != nil {
				return nil, Err("INVALID_ARGUMENT", "expression too complex for a bounded grep", 400)
			}
		}
		n = 1024
		batch = continuation.FindAllStringIndex(text[base:], n+1)[1:]
	}
}

func grepDocument(ctx context.Context, re *regexp.Regexp, d Document, origin string, selected map[string]Chunk, whole bool, limit int) ([]Item, error) {
	var hits []Item
	// RE2 返回字节偏移，引用使用 Unicode 字符偏移。只扫描上次命中之后的文本，
	// 避免每个命中都从文件头重新计算行号和字符数。
	scan := func(text string, start, line int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		prev := 0
		indices, err := grepMatchIndices(ctx, re, text, limit-len(hits))
		if err != nil {
			return err
		}
		for _, hit := range indices {
			gap, value := text[prev:hit[0]], text[hit[0]:hit[1]]
			lo := start + utf8.RuneCountInString(gap)
			hi := lo + utf8.RuneCountInString(value)
			line += strings.Count(gap, "\n")
			ref := Ref{Origin: origin, KB: d.KB, Path: d.Path, Edition: d.Edition, FileHash: d.FileHash, RangeStart: &lo, RangeEnd: &hi}
			hits = append(hits, Item{
				Kind: "match", KB: d.KB, Path: d.Path, Edition: d.Edition, FileHash: d.FileHash, Title: d.Title,
				Text: value, LineStart: line, LineEnd: line + strings.Count(strings.TrimSuffix(value, "\n"), "\n"),
				CharStart: lo, CharEnd: hi, Ref: EncodeRef(ref),
			})
			prev, start = hit[1], hi
			line += strings.Count(value, "\n")
		}
		return ctx.Err()
	}
	if whole {
		err := scan(d.Body, 0, 1)
		return hits, err
	}
	runes := []rune(d.Body)
	prev, line := 0, 1
	for _, span := range allowedSpans(d, selected, len(runes)) {
		for _, r := range runes[prev:span[0]] {
			if r == '\n' {
				line++
			}
		}
		if err := scan(string(runes[span[0]:span[1]]), span[0], line); err != nil {
			return nil, err
		}
		prev = span[0]
	}
	return hits, nil
}

// 命中范围可能跨块，也可能落在没有对应块的文件头。无法覆盖全部命中时，
// 不能把剩余的块作为完整续查范围交给调用者。
func grepChunks(chunks []Chunk, hits []Item, selected map[string]Chunk) ([]string, bool) {
	var ids []string
	first := 0
	for _, hit := range hits {
		for first < len(chunks) && chunks[first].End <= hit.CharStart {
			first++
		}
		pos := hit.CharStart
		for i := first; i < len(chunks) && pos < hit.CharEnd; i++ {
			c := &chunks[i]
			if _, ok := selected[c.ID]; !ok || c.Start > pos {
				return nil, false
			}
			if len(ids) == 0 || ids[len(ids)-1] != c.ID {
				ids = append(ids, c.ID)
			}
			pos = c.End
		}
		if pos < hit.CharEnd {
			return nil, false
		}
	}
	return ids, true
}
