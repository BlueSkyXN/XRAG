package adapters

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
)

func pgFixture() core.View {
	return core.View{Origin: "origin_test", Documents: []core.Document{{KB: "demo", Edition: "ed_1", Body: "private-body",
		Chunks: []core.Chunk{{KB: "demo", Edition: "ed_1", ID: "chunk-1", Generation: "gen-A", Vector: []float64{1, 0}, Text: "private-text"}}}}}
}

func TestPGVectorIdentityAndScope(t *testing.T) {
	for _, bad := range []string{"", "demo host=remote", "postgres://host", "--flag", "abc\nsql", "a/b", "a;", "."} {
		if ValidPGService(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, mutate := range []func(*core.View){
		func(v *core.View) { v.Origin = "not'local" },
		func(v *core.View) { v.Documents[0].KB = "other" },
		func(v *core.View) { v.Documents[0].Chunks[0].Edition = "old" },
		func(v *core.View) { v.Documents[0].Chunks[0].ID = "x\n\\." },
		func(v *core.View) { v.Documents[0].Chunks[0].Generation = "g'" },
	} {
		v := pgFixture()
		mutate(&v)
		if _, err := SyncPGVector(context.Background(), "reader", "demo", v, false); err == nil {
			t.Fatal("accepted invalid write scope")
		}
		if _, err := PGVectorTop(context.Background(), "reader", "demo", "gen-A", v, []float64{1, 0}); core.AsError(err).Code != "MODEL_MISMATCH" {
			t.Fatalf("read scope: %v", err)
		}
	}
	for _, vec := range [][]float64{nil, {0, 0}, {math.NaN()}, {math.Inf(1)}, {math.MaxFloat64}, {1e-99}} {
		if pgVectorOK(vec) {
			t.Fatalf("accepted invalid vector %v", vec)
		}
	}
}

func TestPGVectorRejectsIncorrectRanking(t *testing.T) {
	ids := map[string]string{"a": "ed1", "b": "ed2"}
	for _, data := range []string{`{}`, `{"matched":2,"hits":[]}`,
		`{"matched":2,"hits":[{"id":"a","score":1},{"id":"a","score":0.1}]}`,
		`{"matched":2,"hits":[{"id":"a","score":1},{"id":"b","score":null}]}`,
		`{"matched":1,"hits":[{"id":"other","score":0.2}]}`,
		`{"matched":2,"hits":[{"id":"a","score":1},{"id":"b","score":-2}]}`} {
		if _, err := decodePGRanks(ids, []byte(data)); err == nil || core.AsError(err).Code != "BACKEND_UNAVAILABLE" {
			t.Errorf("accepted %q: %v", data, err)
		}
	}
	if _, err := decodePGRanks(ids, []byte(`{"matched":1,"hits":[{"id":"a","score":0.7}]}`)); err == nil || core.AsError(err).Code != "PGVECTOR_STALE" {
		t.Fatal(err)
	}
	rs, err := decodePGRanks(ids, []byte(`{"matched":2,"hits":[{"id":"b","score":1},{"id":"a","score":1}]}`))
	if err != nil || len(rs) != 2 || rs[0].ID != "a" {
		t.Fatal(rs, err)
	}
}

func TestPGVectorSyncRejectsDuplicateOrMixedDimensions(t *testing.T) {
	for _, duplicate := range []bool{true, false} {
		v := pgFixture()
		doc := &v.Documents[0]
		extra := doc.Chunks[0]
		if !duplicate {
			extra.ID = "chunk-2"
			extra.Vector = []float64{1, 0, 1}
		}
		doc.Chunks = append(doc.Chunks, extra)
		if _, err := SyncPGVector(context.Background(), "writer", "demo", v, false); err == nil {
			t.Fatal("preview accepted an inconsistent projection")
		}
	}
}

func TestPGVectorSyncPreviewAndAtomicCopy(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "request.sql")
	t.Setenv("PG_CAPTURE", log)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "psql"), []byte(`#!/bin/sh
printf '%s\n' "$*" > "$PG_CAPTURE"
cat >> "$PG_CAPTURE"
echo 1
`), 0700); err != nil {
		t.Fatal(err)
	}
	v := pgFixture()
	for _, apply := range []bool{false, true} {
		n, err := SyncPGVector(context.Background(), "writer", "demo", v, apply)
		if err != nil || n != 1 {
			t.Fatal(n, err)
		}
		if _, statErr := os.Stat(log); !apply && !os.IsNotExist(statErr) {
			t.Fatal("preview invoked psql")
		}
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"-X -q -w", "ON_ERROR_STOP=1", "service=writer", "BEGIN;", "origin_id='origin_test' AND kb='demo'", "COPY xrag.vector_chunk", "origin_test\tdemo\ted_1\tchunk-1\tgen-A\t[1,0]\n\\.\n", "COMMIT;"} {
		if !strings.Contains(string(raw), part) {
			t.Fatalf("missing %s", part)
		}
	}
	if strings.Contains(string(raw), "private-") {
		t.Fatal("unexpected document transfer")
	}
}
