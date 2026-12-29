package core

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestGrepMatchesAcrossEmptyMatchBatches(t *testing.T) {
	// 同原始 RE2 一次扫描对照。空命中超过两批，覆盖字节偏移和跨批锚点。
	body := "ab🙂\n" + strings.Repeat("a b\n", 2400) + "终点x xx\n尾"
	for _, pattern := range []string{`(?m)^|终点`, `\A|\bxx|尾`, `\b|终点`, `\B|xx`, `(?m)$|\Ax|尾`, `(?:x|终点)?`, `(?i)x*|a`, `\b|\B`, `(?m)^|b|尾`, `^|\Q终点`} {
		re := regexp.MustCompile(pattern)
		matcher := grepMatcher{re: re}
		var want [][2]int
		for _, hit := range re.FindAllStringIndex(body, -1) {
			if hit[0] != hit[1] {
				want = append(want, [2]int{hit[0], hit[1]})
			}
		}
		for _, limit := range []int{0, 1, 3, len(want), len(want) + 1} {
			hits, err := matcher.matchIndices(context.Background(), body, limit, false)
			if len(want) > limit {
				if err == nil || AsError(err).Code != "RESULT_TOO_LARGE" {
					t.Fatalf("%s limit=%d: missing capacity error: %v", pattern, limit, err)
				}
				continue
			}
			if err != nil || !slices.EqualFunc(hits, want, func(a []int, b [2]int) bool { return a[0] == b[0] && a[1] == b[1] }) {
				t.Fatalf("%s limit=%d: got %d matches, want %d, err=%v", pattern, limit, len(hits), len(want), err)
			}
		}
	}
}

func TestGrepLinesKeepDisjointEvidenceWithinCapacity(t *testing.T) {
	left := Chunk{ID: "left", Start: 2, End: 4}
	right := Chunk{ID: "right", Start: 7, End: 9}
	d := Document{Body: "🙂\n甲x不公开乙x", Chunks: []Chunk{left, {ID: "gap", Start: 4, End: 7}, right}}
	selected := map[string]Chunk{left.ID: left, right.ID: right}
	m := grepMatcher{re: regexp.MustCompile(`^|x`)}
	hits, err := m.document(context.Background(), d, "test", selected, false, "lines", 1)
	if err != nil || len(hits) != 2 || hits[0].LineStart != 2 || hits[1].LineStart != 2 || hits[0].Text != "甲x" || hits[1].Text != "乙x" {
		t.Fatal(hits, err)
	}
	ids, covered := grepChunks(d.Chunks, hits, selected)
	if !covered || !slices.Equal(ids, []string{"left", "right"}) {
		t.Fatal(ids, covered)
	}
	m = grepMatcher{re: regexp.MustCompile(`x乙|不公开|\b`)}
	hits, err = m.document(context.Background(), d, "test", selected, false, "lines", 0)
	if err != nil || len(hits) != 0 {
		t.Fatal(hits, err)
	}
}
