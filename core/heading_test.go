package core

import (
	"slices"
	"testing"
)

func TestDefinitionCode(t *testing.T) {
	for q, want := range map[string]string{
		"错误码E203的含义": "E203", "What does xy-75 mean?": "xy-75", "Ｍ－１０": "Ｍ－１０",
		"E203 和 E2030 的区别": "", "E203 E404": "", "ZX-57 A7": "", "M10 / M-10": "",
		"E203.1": "", "PRE_E203": "", "2025": "", "Python3": "", "型号 X120": "",
		"网关G20": "", "如何升级 ZX-57": "", "Where is E203?": "", "五月 E203 复发记录": "",
	} {
		if got := definitionCode(q); got != want {
			t.Errorf("%q: got %q, want %q", q, got, want)
		}
	}
}

func TestPreferCodeHeadingsPreservesRRFWithinGroups(t *testing.T) {
	chunks := map[string]Chunk{
		"subsection": {Title: "M-10", Heading: []string{"M-10", "安装记录"}},
		"longer":     {Heading: []string{"M-100"}},
		"section":    {Heading: []string{"手册", "M-10"}},
		"other":      {Title: "M10"},
		"document":   {Title: "m-10"},
	}
	var items []Item
	for i, id := range []string{"subsection", "longer", "section", "other", "document"} {
		items = append(items, Item{ChunkID: id, Score: 1 / float64(61+i), Ranking: "rrf"})
	}
	before := slices.Clone(items)
	if n := preferCodeHeadings("M-10", items, chunks); n != 2 {
		t.Fatalf("got %d exact headings, want 2", n)
	}
	for i, old := range []int{2, 4, 0, 1, 3} {
		if items[i].ChunkID != before[old].ChunkID || items[i].Score != before[old].Score {
			t.Fatalf("unexpected rank or score at %d: %+v", i, items[i])
		}
	}
}
