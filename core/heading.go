package core

import (
	"regexp"
	"sort"
	"strings"
)

// 仅接受裸编号和查义用语。其他限定词（时间、场景、操作等）交给原有的相关性排序。
var (
	// 单个数字也常见于产品代际和版本名，不据此改变排序。
	codeNumber        = regexp.MustCompile(`[0-9]{2}`)
	definitionContext = regexp.MustCompile(`(?i)^(?:[\s\p{P}]|请问|什么|是|的|错误码?|故障码?|编号|代码|含义|意思|定义|代表|表示|(?:what|is|does|the|error|code|mean(?:ing)?|definition|of)\b)*$`)
)

func definitionCode(query string) string {
	codes := ExtractCodeIdentifiers(query, 3)
	if len(codes) != 1 || !codeNumber.MatchString(NormalizeCodeText(codes[0])) {
		return ""
	}
	code := codes[0]
	before, after, _ := strings.Cut(query, code)
	if !definitionContext.MatchString(before) || !definitionContext.MatchString(after) {
		return ""
	}
	return code
}

// 只用已有候选的元数据。末级标题优先于文档标题，避免同一文档的其他章节也被提升。
// 保留原 RRF 分数和每组内的顺序，之后仍按每文件上限裁剪。
func preferCodeHeadings(query string, items []Item, chunks map[string]Chunk) int {
	if len(items) < 2 {
		return 0
	}
	code := definitionCode(query)
	if code == "" {
		return 0
	}
	const ranking = "rrf_exact_heading"
	n := 0
	for i, it := range items {
		c := chunks[it.ChunkID]
		title := c.Title
		if len(c.Heading) > 0 {
			title = c.Heading[len(c.Heading)-1]
		}
		if strings.EqualFold(strings.TrimSpace(title), code) {
			items[i].Ranking = ranking
			n++
		}
	}
	if n > 0 {
		sort.SliceStable(items, func(i, j int) bool {
			return items[i].Ranking == ranking && items[j].Ranking != ranking
		})
	}
	return n
}
