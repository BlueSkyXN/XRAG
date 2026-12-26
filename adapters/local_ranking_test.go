package adapters

import (
	"context"
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
)

func TestLocalHanSupportOnlyReranksEligibleCandidates(t *testing.T) {
	v := core.View{Documents: []core.Document{{Chunks: []core.Chunk{
		{ID: "a", Text: "切换 网络 蓝色"},
		{ID: "b", Text: "切换 海域 港湾"},
		{ID: "c", Text: "海 岸 港 口 切 换"},
	}}}}
	l := &Local{}
	r, err := l.RelaxedLexical(context.Background(), v, "海港切换")
	if err != nil || len(r) != 2 || r[0].ID != "b" || r[1].ID != "a" || r[0].Score <= r[1].Score {
		t.Fatalf("辅助单字应区分两个同分候选，不能让只命中单字的第三段入选: %+v %v", r, err)
	}
	strict, err := l.Lexical(context.Background(), v, "海港切换")
	if err != nil || len(strict) != 0 {
		t.Fatal(strict, err)
	}
	if extra := core.HanSupportTerms([]string{"海", "海港", "港口", "API_2", "A1", "海港"}); core.JSON(extra) != `["港","口"]` {
		t.Fatal(extra)
	}
}
