package tests

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/server"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func TestPGVectorSemanticScopeAndStaleFallback(t *testing.T) {
	s, _ := setup(t)
	ts, calls := embed5(t)
	ep := adapters.Endpoint{URL: ts.URL, Model: "m1", Dimension: 2, Revision: "r1"}
	vectorDoc7(t, s, ep, "a.md", "# A\nOUTSIDE_NEEDLE", []float64{1, 0})
	vectorDoc7(t, s, ep, "b.md", "# B\nINSIDE_NEEDLE", []float64{0, 1})
	v, err := s.Snapshot(ctx, []string{"demo"})
	must(t, err)
	a, b := v.Documents[0].Chunks[0], v.Documents[1].Chunks[0]
	log := capturePGQueries(t)
	builder := &build.Builder{Store: s, Config: adapters.Config{Embedding: &ep}, PGVector: map[string]string{"demo": "local_reader"}}
	engine, err := builder.EngineFor(ctx, []string{"demo"})
	must(t, err)
	builder.PGVector["demo"] = "unexpected"
	engine.Repo = queryOnly7{s}
	h := run(t, engine, "search.keyword", core.Request{Q: "INSIDE_NEEDLE", SaveScope: "required"})
	q := core.Request{Q: "query-never-sent-to-db", Within: h.Handle, Trace: true}
	for index, reason := range []string{"pgvector_exact", "pgvector_stale_sqlite_exact"} {
		t.Setenv("PG_REPLY", `{"matched":1,"hits":[{"id":"`+b.ID+`","score":0}]}`)
		if index == 1 {
			// The saved handle still refers to the retired edition.
			vectorDoc7(t, s, ep, "b.md", "new edition", []float64{1, 0})
			t.Setenv("PG_REPLY", `{"matched":0,"hits":[]}`)
		}
		r := run(t, engine, "search.semantic", q)
		if !slices.ContainsFunc(r.Trace, func(s core.Step) bool {
			return s.Stage == "semantic" && s.Status == core.ExecStatusExecuted && s.Count == 1
		}) {
			t.Fatalf("semantic ranking missing from standalone trace: %+v", r.Trace)
		}
		if r.Returned != 1 || r.Items[0].Path != "b.md" || !strings.Contains(r.Items[0].Text, "INSIDE_NEEDLE") || semanticRoute(t, r, "demo", reason).Reason != reason {
			t.Fatal(r)
		}
		if index == 1 {
			semanticRoute(t, r.ForOutput(true), "demo", reason)
		}
		if calls.Load() != int32(index+1) {
			t.Fatal("unexpected embedding count", calls.Load())
		}
	}
	raw, err := os.ReadFile(log)
	must(t, err)
	sql := string(raw)
	for _, value := range []string{"service=local_reader", "BEGIN READ ONLY", s.Origin, b.ID, b.Edition, ep.SemanticID(), "OPERATOR(public.<=>)", "LIMIT 200"} {
		if !strings.Contains(sql, value) {
			t.Fatal("missing binding", value)
		}
	}
	for _, value := range []string{a.ID, a.Edition, q.Q, "INSIDE_NEEDLE", "OUTSIDE_NEEDLE", "unexpected"} {
		if strings.Contains(sql, value) {
			t.Fatal("out of scope", value)
		}
	}
	t.Setenv("PG_REPLY", `{"matched":1,"hits":[{"id":"`+a.ID+`","score":1}]}`)
	q.Kbs = []string{"demo"}
	failed, err := engine.Run(ctx, "search.semantic", q, "tester")
	code(t, err, "BACKEND_UNAVAILABLE")
	if route := semanticRoute(t, failed, "demo"); route.Status != core.ExecStatusFailed || route.Code != "BACKEND_UNAVAILABLE" {
		t.Fatal(route)
	}
	t.Setenv("PG_EXIT", "1")
	t.Setenv("PG_REPLY", `{"matched":0,"hits":[]}`)
	partial := run(t, engine, "+ask", q)
	if route := semanticRoute(t, partial, "demo"); route.Status != core.ExecStatusFailed || !partial.Coverage.ExecutionPartial {
		t.Fatal("psql failure hidden by fallback", route, partial.Coverage)
	}
}

func capturePGQueries(t *testing.T) string {
	t.Helper()
	t.Setenv("PG_EXIT", "0")
	t.Setenv("PG_MATCH", "")
	dir := t.TempDir()
	log := filepath.Join(dir, "query.sql")
	t.Setenv("PG_CAPTURE", log)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	must(t, os.WriteFile(filepath.Join(dir, "psql"), []byte(`#!/bin/sh
printf '%s\n' "$*" > "$PG_CAPTURE"
sql=$(cat)
echo "$sql" >> "$PG_CAPTURE"
if [ -n "$PG_MATCH" ]; then
  case "$sql" in
    *"$PG_MATCH"*) ;;
    *) PG_REPLY='{"matched":0,"hits":[]}' ;;
  esac
fi
printf '%s\n' "$PG_REPLY"
exit "$PG_EXIT"
`), 0700))
	return log
}

func semanticRoute(t *testing.T, r core.Response, kb string, want ...string) core.RouteExecution {
	t.Helper()
	exec, ok := core.ExtractKBExecution(r.Strategy, kb)
	if !ok {
		t.Fatalf("missing execution for %s: %v", kb, r.Strategy)
	}
	for _, route := range exec.Routes {
		if route.Route == "semantic" {
			if !slices.Equal(route.VectorBackends, want) {
				t.Fatalf("semantic backends for %s: got %v, want %v", kb, route, want)
			}
			return route
		}
	}
	t.Fatalf("missing semantic route: %v", exec)
	return core.RouteExecution{}
}

func TestPGVectorMixedGenerationsAndSavedTrace(t *testing.T) {
	s, _ := setup(t)
	ts, calls := embed5(t)
	ep := adapters.Endpoint{URL: ts.URL, Model: "m1", Dimension: 2}
	ep2 := ep
	ep2.Model = "m2"
	// Persist a Qdrant binding for the first generation. The read-only
	// override must not contact it or alter the saved publishing descriptor.
	cfg := adapters.Config{Embedding: &ep, Qdrant: &adapters.Endpoint{URL: ts.URL}}
	must(t, s.SaveGeneration(ctx, "demo", cfg))
	a := vectorDoc7(t, s, ep, "a.md", "first", []float64{1, 0})
	b := vectorDoc7(t, s, ep2, "b.md", "second", []float64{0, 1})
	must(t, s.CreateKB(ctx, "other", "Other"))
	d, err := core.Parse("other", "other.md", "separate", core.ID("ed_"), "manual")
	must(t, err)
	d.Chunks[0].Generation, d.Chunks[0].Vector, d.Chunks[0].VectorState = ep.SemanticID(), []float64{1, 0}, "ready"
	must(t, s.SaveGeneration(ctx, "other", adapters.Config{Embedding: &ep}))
	must(t, s.Stage(ctx, d))
	must(t, s.Publish(ctx, d, store.Job{}, "", ""))
	log := capturePGQueries(t)
	builder := &build.Builder{Store: s, Config: cfg, PGVector: map[string]string{"demo": "reader"}}
	app := server.New(s, builder, nil)
	reader := store.Principal{ID: "reader1", Role: "reader", KBs: []string{"other"}}
	req := []byte(`{"q":"example","kbs":["demo","other"],"trace":true}`)
	_, err = app.Execute(ctx, reader, "search.semantic", req)
	code(t, err, "PERMISSION_DENIED")
	if _, err := os.Stat(log); !os.IsNotExist(err) || calls.Load() != 0 {
		t.Fatal("out-of-scope query reached a provider")
	}
	reader.KBs = append(reader.KBs, "demo")
	for i, doc := range []core.Document{a, b} {
		t.Setenv("PG_MATCH", doc.Chunks[0].Generation)
		t.Setenv("PG_REPLY", `{"matched":1,"hits":[{"id":"`+doc.Chunks[0].ID+`","score":1}]}`)
		raw, err := app.Execute(ctx, reader, "search.semantic", req)
		must(t, err)
		result := raw.(core.Response)
		if result.Returned != 3 || calls.Load() != int32((i+1)*3) {
			t.Fatal(result, calls.Load())
		}
		records, err := s.Queries(ctx, reader, result.QueryID)
		must(t, err)
		for _, r := range []core.Response{result, records[0].Response} {
			route := semanticRoute(t, r, "demo", "pgvector_exact", "pgvector_stale_sqlite_exact")
			if route.Reason != "pgvector_stale_sqlite_exact" || route.Count == nil || *route.Count != 2 {
				t.Fatal(route)
			}
			if other := semanticRoute(t, r, "other", "sqlite_exact"); other.Reason != "" || other.Status != "executed" {
				t.Fatal(other)
			}
		}
	}
	saved, err := s.Generation(ctx, "demo", ep.SemanticID())
	must(t, err)
	if saved.Qdrant == nil || saved.Qdrant.URL != cfg.Qdrant.URL {
		t.Fatal("published binding changed")
	}
}

func TestPGVectorLegacyGenerationAndCorruptDescriptor(t *testing.T) {
	s, _ := setup(t)
	ts, calls := embed5(t)
	ep := adapters.Endpoint{URL: ts.URL, Model: "m1", Dimension: 2}
	vectorDoc7(t, s, ep, "a.md", "saved", []float64{1, 0})
	capturePGQueries(t)
	t.Setenv("PG_REPLY", `{"matched":0,"hits":[]}`)
	engine, err := (&build.Builder{Store: s, Config: adapters.Config{Embedding: &ep}, PGVector: map[string]string{"demo": "reader"}}).EngineFor(ctx, []string{"demo"})
	must(t, err)
	q := core.Request{Q: "example", Kbs: []string{"demo"}}
	must(t, s.DB.Do(ctx, func(c *db.Conn) error {
		return c.Exec("UPDATE generation_config SET data='bad JSON'")
	}))
	if _, err := engine.Run(ctx, "search.semantic", q, "tester"); err == nil || calls.Load() != 0 {
		t.Fatal("invalid descriptor silently replaced")
	}
	must(t, s.DB.Do(ctx, func(c *db.Conn) error {
		if err := c.Exec("DELETE FROM generation_config"); err != nil {
			return err
		}
		return c.Exec("DELETE FROM chunk_vector_f64")
	}))
	r := run(t, engine, "search.semantic", q)
	semanticRoute(t, r, "demo", "pgvector_stale_sqlite_exact")
	if r.Returned != 1 || calls.Load() != 1 {
		t.Fatal(r, calls.Load())
	}
}
