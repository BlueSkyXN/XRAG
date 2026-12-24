package tests

import (
	"math"
	"reflect"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func TestVectorProjectionMixedEditions(t *testing.T) {
	s, _ := setup(t)
	ep := adapters.Endpoint{Model: "test", Dimension: 3, Revision: "r1"}
	old := vectorDoc7(t, s, ep, "a.md", "old", []float64{1, 0.123456789123, -0.25})
	// 在没有向量副本的旧库上打开新版，之后同一次查询会同时读取两种格式。
	must(t, s.DB.Do(ctx, func(c *db.Conn) error {
		if err := c.Exec("DROP TRIGGER chunk_vector_invalidate"); err != nil {
			return err
		}
		return c.Exec("DROP TABLE chunk_vector_f64")
	}))
	dir := s.Dir
	must(t, s.Close())
	s, err := store.Open(dir)
	must(t, err)
	defer s.Close()
	b := vectorDoc7(t, s, ep, "b.md", "same", old.Chunks[0].Vector)
	c := vectorDoc7(t, s, ep, "c.md", "close", []float64{1, 0.123456789124, -0.25})
	q := []float64{0, 1, 0}
	view, err := s.QueryView(ctx, []string{"demo"}, nil, false)
	must(t, err)
	var want core.RankWindow
	want.Limit = 3
	for _, d := range []core.Document{old, b, c} {
		ch := d.Chunks[0]
		score, err := core.Cosine(q, ch.Vector)
		must(t, err)
		want.Add(core.Ranked{ID: ch.ID, Score: score})
	}
	check := func() {
		t.Helper()
		got, err := s.VectorTop(ctx, view, q, 3)
		must(t, err)
		if !reflect.DeepEqual(got, want.Sorted()) || got[0].ID != c.Chunks[0].ID {
			t.Fatalf("ranking: %v, want %v", got, want.Sorted())
		}
	}
	check()
	vectorDoc7(t, s, ep, "b.md", "new", []float64{0, -1, 0})
	check() // 固定范围仍要读已经退休的 b 旧版。
	must(t, s.DB.Do(ctx, func(conn *db.Conn) error {
		rows, err := conn.Query("SELECT id,typeof(data) kind,length(data) bytes FROM chunk_vector_f64")
		if err != nil {
			return err
		}
		if len(rows) != 3 {
			t.Fatalf("projection rows: %d", len(rows))
		}
		for _, row := range rows {
			if db.String(row, "id") == old.Chunks[0].ID || db.String(row, "kind") != "blob" || db.Int(row, "bytes") != 24 {
				t.Fatal(row)
			}
		}
		return conn.Exec("DELETE FROM chunk_vector_f64")
	}))
	check()
	must(t, s.Withdraw(ctx, "demo", "b.md"))
	_, err = s.VectorTop(ctx, view, q, 3)
	code(t, err, "VIEW_INVALIDATED")
}

func TestVectorProjectionInvalidation(t *testing.T) {
	s, _ := setup(t)
	ep := adapters.Endpoint{Model: "test", Dimension: 2}
	d := vectorDoc7(t, s, ep, "a.md", "original", []float64{1, math.SmallestNonzeroFloat64})
	v, err := s.QueryView(ctx, []string{"demo"}, nil, false)
	must(t, err)
	id := d.Chunks[0].ID
	exec := func(sql string) {
		t.Helper()
		must(t, s.DB.Do(ctx, func(c *db.Conn) error { return c.Exec(sql, id) }))
	}
	q := []float64{1, 0}
	_, err = s.VectorTop(ctx, v, []float64{1}, 5)
	code(t, err, "MODEL_MISMATCH")
	exec("UPDATE chunk_vector_f64 SET data=x'01' WHERE id=?")
	_, err = s.VectorTop(ctx, v, q, 5)
	code(t, err, "MODEL_MISMATCH")
	exec("UPDATE chunk SET data=json_set(data,'$.vector',json('[0,1]')) WHERE id=?")
	got, err := s.VectorTop(ctx, v, q, 5)
	must(t, err)
	if len(got) != 1 || got[0].Score != 0 {
		t.Fatal(got)
	}
	exec("UPDATE chunk SET data=json_set(data,'$.generation','other') WHERE id=?")
	_, err = s.VectorTop(ctx, v, q, 5)
	code(t, err, "MODEL_MISMATCH")
}

func TestVectorProjectionFollowsChunkLifetime(t *testing.T) {
	s, _ := setup(t)
	ep := adapters.Endpoint{Model: "test", Dimension: 2}
	d := vectorDoc7(t, s, ep, "a.md", "test", []float64{1, 0})
	v, err := s.QueryView(ctx, []string{"demo"}, nil, false)
	must(t, err)
	must(t, s.DB.Do(ctx, func(c *db.Conn) error {
		if err := c.Exec("DELETE FROM chunk WHERE id=?", d.Chunks[0].ID); err != nil {
			return err
		}
		rows, err := c.Query("SELECT id FROM chunk_vector_f64")
		if len(rows) != 0 {
			t.Fatal("deleted vector still present")
		}
		return err
	}))
	_, err = s.VectorTop(ctx, v, []float64{1, 0}, 1)
	code(t, err, "REF_GONE")
}

func TestVectorProjectionSkipsExternalCollections(t *testing.T) {
	s, _ := setup(t)
	ep := adapters.Endpoint{Model: "external", Dimension: 2}
	must(t, s.SaveGeneration(ctx, "demo", adapters.Config{Embedding: &ep, Qdrant: &adapters.Endpoint{URL: "http://example.invalid"}}))
	d := parsed(t, "a.md", "external")
	d.Chunks[0].Vector = []float64{1, 0}
	d.Chunks[0].Generation = ep.SemanticID()
	must(t, s.Stage(ctx, d))
	must(t, s.DB.Do(ctx, func(c *db.Conn) error {
		rows, err := c.Query("SELECT id FROM chunk_vector_f64")
		if len(rows) != 0 {
			t.Fatal("external collection duplicated in local vector projection")
		}
		return err
	}))
}
