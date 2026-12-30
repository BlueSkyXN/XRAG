package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestTermsKeepsLexicalProjectionOrder(t *testing.T) {
	for _, tc := range []struct {
		input      string
		doc, query []string
	}{
		{"锁：设备A-203.1，𠀀汉語", []string{"锁", "设", "备", "设备", "a-203.1", "𠀀", "汉", "語", "𠀀汉", "汉語"}, []string{"锁", "设备", "a-203.1", "𠀀汉", "汉語"}},
		{"XY_Z.2甲βΔ 中文中", []string{"xy_z.2", "甲", "βδ", "中", "文", "中", "中文", "文中"}, []string{"xy_z.2", "甲", "βδ", "中文", "文中"}},
		{"温\xff度📍Δ中文5", []string{"温", "度", "δ", "中", "文", "中文", "5"}, []string{"温", "度", "δ", "中文", "5"}},
		{"   \n_💡! ", []string{}, []string{}},
	} {
		if got := Terms(tc.input, false); !slices.Equal(got, tc.doc) {
			t.Fatalf("document %q: %q", tc.input, got)
		}
		if got := Terms(tc.input, true); !slices.Equal(got, tc.query) {
			t.Fatalf("query %q: %q", tc.input, got)
		}
	}
}

func BenchmarkTermsMixed(b *testing.B) {
	text := strings.Repeat("查询日志记录将发生故障的设备序号 ZX-239 写入表中，检查字段与 API_KEY 连接。", 26)
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	for range b.N {
		Terms(text, false)
	}
}

func TestRelaxedDictionaryQuery(t *testing.T) {
	cases := []struct {
		name, query, want string
		words             []string
	}{
		{"question", "日志丢失怎么排查", `"日志" OR "志丢" OR "丢失" OR "排查"`, nil},
		{"chinese stop words", "怎么样 怎么 怎样 如何 什么 哪些 哪个 哪里 为什么 为何 是否 能否 可以 请问 有没有 是不是 的 了 吗 呢 吧 是 E203", `"e203"`, nil},
		{"english stop words", "WHAT how Why which where who is are does do the a an of to in for E203", `"e203"`, nil},
		{"whole words", "WHAT theory format within E203 设备A", `"theory" OR "format" OR "within" OR "e203" OR "设备" OR "a"`, nil},
		{"connected words", "What is A-203 in in-cluster for is.valid.", `"a-203" OR "in-cluster" OR "is.valid"`, nil},
		{"terminal punctuation", "A-203... 是什么？ What.", `"a-203"`, nil},
		{"deduplicate", "E203 E203 怎么 E203", `"e203"`, nil},
		{"chinese fallback", "怎么", `"怎么"`, nil},
		{"english fallback", "what is", `"what" OR "is"`, nil},
		{"punctuation fallback", "怎么？", `"怎么"`, nil},
		{"dictionary", "如何排查日志丢失", `"domain` + Hash("日志丢失")[:24] + `" OR "排查"`, []string{"日志丢失"}},
		{"dictionary prefix for definition", "RX77 是什么", `"rx77" OR "domain` + Hash("rx")[:24] + `" OR "77"`, []string{"RX"}},
		{"whole dictionary code", "RX77 是什么", `"domain` + Hash("rx77")[:24] + `"`, []string{"RX", "RX77"}},
		{"unrelated dictionary", "RX77 是什么", `"rx77"`, []string{"TX"}},
		{"dictionary prefix with context", "RX77 维护", `"rx77" OR "维护"`, []string{"RX"}},
		{"dictionary prefix with two codes", "RX77 RX78", `"rx77" OR "rx78"`, []string{"RX"}},
		{"unknown identifier question", "ZXQ884422VOID 是什么", `"zxq884422void"`, nil},
		{"single Han question", "锁是什么", `"锁"`, nil},
		{"only single Han terms", "锁 门是什么", `"锁" OR "门"`, nil},
		{"Han bigram preserves single Han", "锁 日志", `"锁" OR "日志"`, nil},
		{"identifier preserves single Han", "锁 E203", `"锁" OR "e203"`, nil},
		{"number preserves single Han", "锁 203", `"锁" OR "203"`, nil},
		{"keep single Han Latin and digit", "锁 X 7 日志", `"锁" OR "x" OR "7" OR "日志"`, nil},
		{"dictionary preserves single Han", "锁 泵", `"domain` + Hash("锁")[:24] + `" OR "泵"`, []string{"锁"}},
		{"copula fallback", "是", `"是"`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RelaxedDictionaryQuery(tc.query, tc.words)
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestDictionaryQueryPreservesIdentifierBoundaries(t *testing.T) {
	domain := func(word string) string { return "domain" + Hash(word)[:24] }
	for _, tc := range []struct {
		query      string
		dict, want []string
	}{
		{"RX77 RX", []string{"RX"}, []string{domain("rx"), "rx77"}},
		{"USB3.0 RX77-32 API_KEY", []string{"USB", "RX", "PI_"}, []string{"usb3.0", "rx77-32", "api_key"}},
		{"设备RX77异常", []string{"设备RX", "设备", "77异常"}, []string{domain("设备"), "rx77", "异常"}},
		{"设备RX77异常", []string{"设备RX77", "设备", "RX"}, []string{domain("设备rx77"), "异常"}},
		{"深海阀Δ42", []string{"海阀", "Δ"}, []string{domain("海阀"), "深", "δ42"}},
		{"RX77. RX77.1", []string{"RX77"}, []string{domain("rx77"), "rx77.1"}},
	} {
		if got := DictionaryTerms(tc.query, tc.dict, true); !slices.Equal(got, tc.want) {
			t.Errorf("query=%q got=%v want=%v", tc.query, got, tc.want)
		}
	}
	// 存量正文同时保留原词和词典词，无需重建索引。
	if got := DictionaryTerms("RX77", []string{"RX"}, false); !slices.Equal(got, []string{"rx77", domain("rx")}) {
		t.Errorf("document projection changed: %v", got)
	}
}

func TestRelaxedDictionaryQueryTermLimit(t *testing.T) {
	terms := make([]string, 60)
	for i := range terms {
		terms[i] = fmt.Sprintf("token%02d", i)
	}
	got, err := RelaxedDictionaryQuery(strings.Join(terms, " "), nil)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(got, " OR ")
	if len(parts) != 48 || parts[0] != `"token00"` || parts[47] != `"token47"` {
		t.Fatal(got)
	}
	if _, err := DictionaryQuery(strings.Join(terms, " "), nil); err == nil {
		t.Fatal("strict query must retain its term limit")
	}
	if _, err := RelaxedDictionaryQuery(" ?! ", nil); err == nil {
		t.Fatal("empty lexical query must still fail")
	}
}

func TestParseChunkLineOffsets(t *testing.T) {
	for _, body := range []string{
		"---\nkey: 3\n---\n\n# 甲\n" + strings.Repeat("多行🙂内容\n", 400) + "## 乙\n结束",
		strings.Repeat("x", 99) + "\n" + strings.Repeat("行", 100) + "\n下一行\n",
		"# Header\n" + strings.Repeat("y", 4000) + "\n## End\n\n",
	} {
		d, err := ParseWithLimit("demo", "a.md", body, "version", "local", 100)
		if err != nil || len(d.Chunks) < 2 {
			t.Fatalf("parse: %v, chunks=%d", err, len(d.Chunks))
		}
		runes := []rune(body)
		for _, c := range d.Chunks {
			start := strings.Count(string(runes[:c.Start]), "\n") + 1
			end := start + strings.Count(strings.TrimSuffix(c.Text, "\n"), "\n")
			if c.LineStart != start || c.LineEnd != end || c.Text != string(runes[c.Start:c.End]) {
				t.Fatalf("offset %d: got lines %d–%d, want %d–%d", c.Start, c.LineStart, c.LineEnd, start, end)
			}
		}
	}
}
