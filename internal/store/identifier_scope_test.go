package store

import (
	"context"
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
)

// 只有形似 Markdown 强调的词元需要查 chunk.data。让范围外的正文无法
// 解析，若 SQLite 在检查范围之前执行 json_extract，原查询就会报错。
func markChunkUnreadable(t *testing.T, s *Store, chunk core.Chunk) {
	t.Helper()
	var changed int
	err := s.DB.Do(context.Background(), func(c *db.Conn) error {
		err := c.Exec("UPDATE chunk SET data='{' WHERE id=?", chunk.ID)
		changed = c.Changes()
		return err
	})
	if err != nil || changed != 1 {
		t.Fatalf("failed to mark test chunk: changed=%d, err=%v", changed, err)
	}
}

func TestStrictIdentifierChecksSelectedEditionsOnly(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		old  bool
		dict []string
	}{
		{"directory", false, []string{"RT"}},
		{"superseded edition", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t)
			path := "skip/a.md"
			q := core.Request{Kbs: []string{"demo"}, Q: "RT58", CountBy: "files", PerFile: 1, RequireComplete: true}
			if tc.old {
				path = "keep/a.md"
			} else {
				q.Filters = []core.Filter{{Field: "path", Op: "prefix", Value: "keep/"}}
			}
			excluded := publishDoc(t, s, "demo", path, "RT58_", "", tc.dict)
			publishDoc(t, s, "demo", "keep/a.md", "## 一\n_RT58_\n## 二\nRT58.\n", "", tc.dict)
			publishDoc(t, s, "demo", "keep/b.md", "## 三\nRT58\n## 四\nRT58_\n", "", tc.dict)
			markChunkUnreadable(t, s, excluded.Chunks[0])

			for _, limit := range []int{0, 1, 10} {
				got, err := s.SelectIndex(ctx, "search.keyword", q, limit)
				if err != nil {
					t.Errorf("limit %d: %v", limit, err)
					continue
				}
				if got.Total != 3 || got.SelectedTotal != 2 || got.Metric == nil || got.Metric.Value == nil || *got.Metric.Value != 2 || len(got.Items) != min(limit, 2) {
					t.Errorf("limit %d: unexpected selection %+v", limit, got)
				}
			}
		})
	}
}

func TestStrictIdentifierWithinKeepsOnlySavedChunks(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	engine := core.Engine{Repo: s, Mode: "server"}
	doc := publishDoc(t, s, "demo", "a.md", "## 一\nmarker _RT58_\n## 二\nRT58_\n", "", nil)
	q := core.Request{Kbs: []string{"demo"}, Q: "marker", SaveScope: "required", RequireComplete: true}
	scope, err := engine.Run(ctx, "search.keyword", q, "owner")
	if err != nil || scope.Handle == "" {
		t.Fatalf("scope: %v, handle=%q", err, scope.Handle)
	}
	markChunkUnreadable(t, s, doc.Chunks[1])
	q.Q, q.Within = "RT58", scope.Handle
	got, err := engine.Run(ctx, "search.keyword", q, "owner")
	if err != nil || got.Returned != 1 || got.Items[0].ChunkID != doc.Chunks[0].ID {
		t.Fatalf("within: %v, items=%+v", err, got.Items)
	}
}
