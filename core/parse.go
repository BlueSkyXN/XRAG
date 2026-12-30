package core

import (
	"bytes"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const ParserRevision = "demo-lines-2" // deliberately not a full CommonMark/YAML implementation
var slugRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func ValidKB(s string) bool { return slugRE.MatchString(s) }
func CleanPath(s string) (string, error) {
	s = strings.ReplaceAll(s, "\\", "/")
	if s == "" || strings.HasPrefix(s, "/") || strings.Contains(s, "\x00") {
		return "", Err("INVALID_ARGUMENT", "invalid relative path", 400)
	}
	for _, p := range strings.Split(s, "/") {
		if p == "" || p == ".." || p == "." {
			return "", Err("INVALID_ARGUMENT", "path contains invalid component", 400)
		}
	}
	if path.Clean(s) != s {
		return "", Err("INVALID_ARGUMENT", "path is not canonical", 400)
	}
	return s, nil
}
func Normalize(b []byte) (string, error) {
	if !utf8.Valid(b) {
		return "", Err("INVALID_ENCODING", "UTF-8 is required", 400)
	}
	s := strings.TrimPrefix(string(b), "\ufeff")
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n"), nil
}
func Parse(kb, p, body, edition, source string) (Document, error) {
	return ParseWithLimit(kb, p, body, edition, source, 1200)
}
func ParseWithLimit(kb, p, body, edition, source string, maxChars int) (Document, error) {
	if maxChars == 0 {
		maxChars = 1200
	}
	if maxChars < 100 || maxChars > 20000 {
		return Document{}, Err("INVALID_ARGUMENT", "chunk size outside bounds", 400)
	}
	d := Document{KB: kb, Path: p, Body: body, Edition: edition, Source: source, FileHash: TextHash(body), Title: path.Base(p), Fields: map[string]any{}, Chunks: []Chunk{}, Supports: []Support{}, Kind: "doc"}
	if !ValidKB(kb) {
		return d, Err("INVALID_ARGUMENT", "invalid knowledge base id", 400)
	}
	if _, e := CleanPath(p); e != nil {
		return d, e
	}
	lines := strings.SplitAfter(body, "\n")
	startLine, err := frontmatter(lines, d.Fields)
	if err != nil {
		return d, err
	}
	title, hasTitle := d.Fields["title"]
	if !hasTitle {
		for _, key := range noteFieldKeys(d.Fields, "title") {
			title, hasTitle = d.Fields[key], true
			break
		}
	}
	if t, ok := title.(string); ok && strings.TrimSpace(t) != "" {
		d.Title = t
	} else {
		hasTitle = false
	}
	heading := []string{}
	starts := make([]int, len(lines)+1)
	for i, l := range lines {
		starts[i+1] = starts[i] + utf8.RuneCountInString(l)
	}
	runes := []rune(body)
	dup := map[string]int{}
	blockStart := startLine
	fence := false
	add := func(a, b int) {
		if a >= b {
			return
		}
		lo, hi := starts[a], starts[b]
		for lo < hi {
			end := lo + maxChars
			if end > hi {
				end = hi
			}
			text := string(runes[lo:end])
			if strings.TrimSpace(text) != "" {
				keybase := Hash([]any{2, kb, p, heading, text})
				idx := dup[keybase]
				dup[keybase]++
				key := "k" + Hash([]any{2, kb, p, heading, text, idx})[:32]
				// starts 已记录每一行的字符偏移。长文档切块时避免反复转换和扫描之前的正文。
				ls := sort.Search(len(starts), func(i int) bool { return starts[i] > lo })
				le := ls + strings.Count(strings.TrimSuffix(text, "\n"), "\n")
				d.Chunks = append(d.Chunks, Chunk{ID: UUID([]any{edition, key}), Key: key, KB: kb, Path: p, Edition: edition, FileHash: d.FileHash, Title: d.Title, Heading: append([]string{}, heading...), Text: text, Start: lo, End: end, LineStart: ls, LineEnd: le, Fields: d.Fields})
			}
			lo = end
		}
	}
	for i := startLine; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fence = !fence
		}
		if fence {
			continue
		}
		level := 0
		for level < len(t) && t[level] == '#' {
			level++
		}
		if level >= 1 && level <= 3 && len(t) > level && t[level] == ' ' {
			if i > blockStart {
				add(blockStart, i)
			}
			if len(heading) >= level {
				heading = heading[:level-1]
			}
			heading = append(heading, strings.TrimSpace(t[level:]))
			if level == 1 {
				if !hasTitle {
					d.Title = heading[len(heading)-1]
				}
			}
			blockStart = i
		}
	}
	add(blockStart, len(lines))
	var prose []rune
	if len(d.Chunks) > 1 && strings.Contains(body, "[[") &&
		(strings.ContainsAny(body, "`~<%\\\t") || strings.Contains(body, "    ")) {
		prose = proseChunks(d)
	}
	for i := range d.Chunks {
		c := &d.Chunks[i]
		c.Title = d.Title
		if prose != nil && strings.Contains(c.Text, "[[") {
			if names := wikiMentions(chunkProse(*c, prose)); !slices.Equal(names, Mentions(*c)) {
				c.MentionNames = names
			}
		}
	}
	return d, nil
}

// end 已越过非汉字词元的首个字母或数字。建库与查询复用同一套词元边界。
func wordEnd(s string, end int) int {
	for end < len(s) {
		r, n := utf8.DecodeRuneInString(s[end:])
		if !(unicode.IsLetter(r) && !unicode.Is(unicode.Han, r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.') {
			break
		}
		end += n
	}
	return end
}

// Terms uses an explicitly documented bigram fallback, not gse or model semantics.
func Terms(s string, query bool) []string {
	// 以 UTF-8 字节区间切词，避免为每个单字和双字重复分配字符串。
	// 持久化的稀疏投影和 FTS 共享既有顺序：每段中文先单字，再双字。
	s = strings.ToLower(s)
	out := make([]string, 0, min(len(s)/2, 256))
	for start := 0; start < len(s); {
		r, width := utf8.DecodeRuneInString(s[start:])
		end := start + width
		switch {
		case unicode.Is(unicode.Han, r):
			if !query {
				out = append(out, s[start:end])
			}
			for end < len(s) {
				next, n := utf8.DecodeRuneInString(s[end:])
				if !unicode.Is(unicode.Han, next) {
					break
				}
				if !query {
					out = append(out, s[end:end+n])
				}
				end += n
			}
			if query && start+width == end {
				out = append(out, s[start:end])
			}
			for a, b := start, start+width; b < end; {
				_, n := utf8.DecodeRuneInString(s[b:])
				out = append(out, s[a:b+n])
				a, b = b, b+n
			}
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			end = wordEnd(s, end)
			out = append(out, s[start:end])
		}
		start = end
	}
	return out
}

// HanSupportTerms 只拆已有的中文双字词。原查询已有的单字不重复加权。
// 这些单字仅用于候选内排序，不能单独召回文档或影响严格匹配。
func HanSupportTerms(terms []string) []string {
	seen := make(map[string]bool, len(terms))
	for _, term := range terms {
		seen[term] = true
	}
	var out []string
	for _, term := range terms {
		a, size := utf8.DecodeRuneInString(term)
		if !unicode.Is(unicode.Han, a) {
			continue
		}
		b, n := utf8.DecodeRuneInString(term[size:])
		if size+n != len(term) || !unicode.Is(unicode.Han, b) {
			continue
		}
		for _, ch := range []string{term[:size], term[size:]} {
			if !seen[ch] {
				seen[ch] = true
				out = append(out, ch)
			}
		}
	}
	return out
}

func FTSQuery(q string) (string, error) {
	terms := Unique(Terms(q, true))
	if len(terms) == 0 || len(terms) > 48 {
		return "", Err("INVALID_ARGUMENT", "query needs 1..48 terms", 400)
	}
	quoted := []string{}
	for _, s := range terms {
		quoted = append(quoted, "\""+strings.ReplaceAll(s, "\"", "\"\"")+"\"")
	}
	return strings.Join(quoted, " AND "), nil
}

var relationRE = regexp.MustCompile(`\[\[([^\]\n]+)\]\]\s*--([^\n>]+)-->\s*\[\[([^\]\n]+)\]\]`)

func ExplicitSupports(d Document) []Support {
	out := []Support{}
	seen := map[string]bool{}
	var prose []rune
	for _, c := range d.Chunks {
		if !strings.Contains(c.Text, "-->") {
			continue
		}
		if prose == nil {
			prose = proseChunks(d)
		}
		for _, m := range relationRE.FindAllStringSubmatch(chunkProse(c, prose), -1) {
			if strings.ContainsRune(m[0], 0) {
				continue
			}
			a, rel, b := mentionName(m[1]), strings.TrimSpace(m[2]), mentionName(m[3])
			if a == "" || rel == "" || b == "" {
				continue
			}
			id := "sp_" + Hash([]any{c.ID, "explicit-v1", a, rel, b})[:32]
			if seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, Support{ID: id, KB: c.KB, Path: c.Path, Edition: c.Edition, ChunkID: c.ID, From: a, To: b, Relation: rel, Evidence: m[0], Origin: "explicit"})
		}
	}
	return out
}
func Mentions(c Chunk) []string {
	if c.MentionNames != nil {
		// 旧版紧凑投影可能含原始的“目标#章节|显示文字”，无需为此重读正文。
		for _, value := range c.MentionNames {
			if mentionName(value) != value {
				var names []string
				for _, raw := range c.MentionNames {
					if name := mentionName(raw); name != "" {
						names = append(names, name)
					}
				}
				return Unique(names)
			}
		}
		return c.MentionNames
	}
	if !strings.Contains(c.Text, "[[") {
		return nil
	}
	return wikiMentions(markdownProse(c.Text, false))
}
func EntityID(kb, name string) string {
	return "en_" + Hash([]string{kb, strings.ToLower(strings.TrimSpace(name))})[:24]
}
func PathMatch(s, prefix string) bool {
	return prefix == "" || s == strings.TrimSuffix(prefix, "/") || strings.HasPrefix(s, strings.TrimSuffix(prefix, "/")+"/")
}
func MatchFilter(c Chunk, f Filter) (bool, error) {
	var actual any
	switch f.Field {
	case "path":
		actual = c.Path
	case "kb":
		actual = c.KB
	case "title":
		actual = c.Title
	default:
		if !strings.HasPrefix(f.Field, "fields.") {
			return false, Err("FILTER_UNSUPPORTED", "field must be path/kb/title or fields.<name>", 422)
		}
		actual = c.Fields[strings.TrimPrefix(f.Field, "fields.")]
	}
	switch f.Op {
	case "gt", "gte", "lt", "lte":
		return rangeFilter(actual, f)
	case "eq", "in":
		vals, ok := actual.([]any)
		if !ok {
			vals = []any{actual}
		}
		want, ok := f.Value.([]any)
		if !ok {
			want = []any{f.Value}
		}
		for _, a := range vals {
			for _, b := range want {
				if a != nil && JSON(a) == JSON(b) {
					return true, nil
				}
			}
		}
		return false, nil
	case "prefix":
		if f.Field != "path" {
			return false, Err("FILTER_UNSUPPORTED", "prefix is only available for path", 422)
		}
		return PathMatch(c.Path, fmt.Sprint(f.Value)), nil
	default:
		return false, Err("FILTER_UNSUPPORTED", "supported filter ops: eq, in, prefix", 422)
	}
}

func orderedDictionary(dictionary []string) []string {
	words := Unique(dictionary)
	sort.Slice(words, func(i, j int) bool { return len([]rune(words[i])) > len([]rune(words[j])) })
	return words
}

// Dictionary terms are exact domain tokens, not a model or an approximate semantic matcher.
func DictionaryTerms(text string, dictionary []string, query bool) []string {
	if query {
		return dictionaryQueryTerms(text, dictionary, false)
	}
	out := Terms(text, false)
	if len(dictionary) == 0 {
		return out
	}
	lower := strings.ToLower(text)
	for _, w := range orderedDictionary(dictionary) {
		if strings.Contains(lower, strings.ToLower(w)) {
			out = append(out, "domain"+Hash(strings.ToLower(w))[:24])
		}
	}
	return out
}

func dictionaryQueryTerms(text string, dictionary []string, relaxedDefinition bool) []string {
	if len(dictionary) == 0 {
		return Terms(text, true)
	}
	lower := strings.ToLower(text)
	// 索引中有 RX77 和词典词 RX，却未必有单独的 77。严格查询不能
	// 切开原词。汉字仍按最长词优先匹配，句末点号、连接符不算词内。
	inside := make([]bool, len(lower)+1)
	for start := 0; !relaxedDefinition && start < len(lower); {
		r, n := utf8.DecodeRuneInString(lower[start:])
		end := start + n
		if !unicode.Is(unicode.Han, r) && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			end = wordEnd(lower, end)
			word := strings.TrimRight(lower[start:end], ".-")
			for i := start + 1; i < start+len(word); i++ {
				inside[i] = true
			}
		}
		start = end
	}
	remaining := []byte(lower)
	matched := []string{}
	for _, w := range orderedDictionary(dictionary) {
		w = strings.ToLower(w)
		found := false
		for pos := 0; w != "" && pos < len(remaining); {
			i := bytes.Index(remaining[pos:], []byte(w))
			if i < 0 {
				break
			}
			start := pos + i
			end := start + len(w)
			if inside[start] || inside[end] {
				pos = start + 1
				continue
			}
			// 保持字节下标不变，后续短词不能再取走同一段。
			clear(remaining[start:end])
			found = true
			pos = end
		}
		if found {
			matched = append(matched, "domain"+Hash(w)[:24])
		}
	}
	return append(matched, Terms(string(remaining), true)...)
}
func DictionaryQuery(q string, words []string) (string, error) {
	ts := Unique(DictionaryTerms(q, words, true))
	if len(ts) == 0 || len(ts) > 48 {
		return "", Err("INVALID_ARGUMENT", "query needs 1..48 terms", 400)
	}
	quoted := []string{}
	for _, t := range ts {
		quoted = append(quoted, "\""+strings.ReplaceAll(t, "\"", "\"\"")+"\"")
	}
	return strings.Join(quoted, " AND "), nil
}

var questionWords = strings.NewReplacer(
	"怎么样", " ", "为什么", " ", "有没有", " ", "是不是", " ",
	"怎么", " ", "怎样", " ", "如何", " ", "什么", " ", "哪些", " ",
	"哪个", " ", "哪里", " ", "为何", " ", "是否", " ", "能否", " ",
	"可以", " ", "请问", " ", "的", " ", "了", " ", "吗", " ", "呢", " ", "吧", " ", "是", " ",
)

// 英文停用词只匹配完整词元，保留 A-203、in-cluster 和 is.valid 等标识符。
var queryWords = regexp.MustCompile(`[\pL\pN_][\pL\pN_.-]*`)
var englishQuestionWords = regexp.MustCompile(`(?i)^(what|how|why|which|where|who|is|are|does|do|the|a|an|of|to|in|for)$`)

// StripQuestion 剥离中英文问句词，供 Server 和 local 的问句召回共用。
func StripQuestion(q string) string {
	return queryWords.ReplaceAllStringFunc(questionWords.Replace(q), func(word string) string {
		// v1 稀疏索引保留句末点号，不能在共享的问句处理里重写其余词元。
		if englishQuestionWords.MatchString(strings.TrimRight(word, ".")) {
			return " "
		}
		return word
	})
}

// RelaxedDictionaryQuery 用于问句召回；保留词典分词，按原顺序取前 48 个不同词元。
func RelaxedDictionaryQuery(q string, words []string) (string, error) {
	terms := DictionaryTerms(StripQuestion(q), words, true)
	if len(terms) == 0 {
		terms = DictionaryTerms(q, words, true)
	}
	// 单编号查义时，完整编号和词典拆词一起参与同一次 BM25 召回。
	// 只留拆词会淹没同前缀编号，只留原词又会丢掉分开书写的资料。
	if len(words) > 0 {
		if code := definitionCode(q); code != "" {
			terms = append(terms, dictionaryQueryTerms(code, words, true)...)
		}
	}
	for i := range terms {
		terms[i] = strings.TrimRight(terms[i], ".")
	}
	terms = Unique(terms)
	if len(terms) == 0 {
		return "", Err("INVALID_ARGUMENT", "query needs 1..48 terms", 400)
	}
	// Terms 已将连续中文转成双字词元；孤立的“泵、阀、锁”仍是有效查询词。
	// 保留它们，与 local/direct 的问句召回一致。
	if len(terms) > 48 {
		terms = terms[:48]
	}
	quoted := make([]string, 0, len(terms))
	for _, term := range terms {
		quoted = append(quoted, "\""+strings.ReplaceAll(term, "\"", "\"\"")+"\"")
	}
	return strings.Join(quoted, " OR "), nil
}
