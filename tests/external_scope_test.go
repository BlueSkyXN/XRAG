package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

type scopePeer struct {
	calls    int
	onSearch func() error
}

func (p *scopePeer) SearchExternal(_ context.Context, _ core.Request) ([]core.Item, error) {
	p.calls++
	if p.onSearch != nil {
		if err := p.onSearch(); err != nil {
			return nil, err
		}
	}
	return []core.Item{
		{Kind: "external", Text: "first", External: &core.ExternalReference{Provider: "peer", UpstreamRef: "a"}},
		{Kind: "external", Text: "second", External: &core.ExternalReference{Provider: "peer", UpstreamRef: "b"}},
	}, nil
}

func (p *scopePeer) ReadExternal(_ context.Context, ref core.ExternalReference) (any, error) {
	return map[string]any{"text": ref.UpstreamRef}, nil
}

func TestExternalScopeWithoutLocalChunks(t *testing.T) {
	s, engine := setup(t)
	peer := &scopePeer{}
	engine.External = peer
	kbs := []string{"demo"}
	q := core.Request{Kbs: kbs, Q: "needle", Limit: 1, Trace: true}
	pub(t, s, "withdrawn.md", "needle")
	must(t, s.Withdraw(ctx, "demo", "withdrawn.md"))
	must(t, s.CreateKB(ctx, "other", "Other"))
	pubInKB(t, s, "other", "00.md", "needle", nil, nil)
	var expected []core.Ref
	var chunks int
	var page, read core.Request
	for i, size := range []int{0, 4, 32, 32} {
		for len(expected) < size {
			path := fmt.Sprintf("%02d.md", len(expected))
			d := pub(t, s, path, "# First\nneedle\n## Second\nneedle")
			chunks += len(d.Chunks)
			expected = append(expected, core.Ref{Origin: s.Origin, KB: d.KB, Path: path, Edition: d.Edition, FileHash: d.FileHash})
		}
		var stats store.QueryStats
		r, err := engine.Run(store.WithQueryStats(ctx, &stats), "search.external", q, "tester")
		must(t, err)
		t.Logf("local=%d query_docs=%d chunks=%d catalog=%d fts=%d", size, stats.QueryDocsLoaded, stats.ChunksMaterialized, stats.CatalogRowsScanned, stats.FTSQueriesRun)
		if stats.QueryDocsLoaded != 0 || stats.ChunksMaterialized != 0 || stats.FTSQueriesRun != 0 {
			t.Errorf("unexpected local retrieval: %+v", stats)
		}
		if r.Returned != 1 || r.Items[0].Text != "first" || r.NextCursor == "" || r.Total.Accuracy != "unknown" || r.Total.Unit != "external_results" || r.Coverage.Consistency != "upstream_live" || r.Handle != "" {
			t.Fatalf("unexpected external result: %+v", r)
		}
		if len(r.Trace) < 2 || r.Trace[0].Count != chunks || r.Trace[1].Count != chunks {
			t.Fatalf("lost published counts: %+v", r.Trace)
		}
		cache, err := s.GetCache(ctx, r.ResultID)
		must(t, err)
		var saved struct{ Dependencies []core.Ref }
		must(t, json.Unmarshal(cache.Data, &saved))
		if core.JSON(saved.Dependencies) != core.JSON(expected) {
			t.Fatal("changed local edition dependencies")
		}
		page = core.Request{Kbs: kbs, Cursor: r.NextCursor}
		_, err = engine.Run(ctx, "results.page", page, "other")
		code(t, err, "PERMISSION_DENIED")
		next := run(t, engine, "results.page", page)
		if next.Returned != 1 || next.Items[0].Text != "second" || peer.calls != i+1 {
			t.Fatal("external page was not frozen")
		}
		read = core.Request{Kbs: kbs, Ref: next.Items[0].Ref}
		_, err = engine.Run(ctx, "files.read", core.Request{Ref: read.Ref, Kbs: []string{"other"}}, "tester")
		code(t, err, "PERMISSION_DENIED")
		got := run(t, engine, "files.read", read).Data.(map[string]any)
		if got["text"] != "b" || got["ref"] != read.Ref {
			t.Fatal("external read lost its original reference")
		}
	}
	must(t, s.Withdraw(ctx, "demo", "00.md"))
	_, err := engine.Run(ctx, "results.page", page, "tester")
	code(t, err, "VIEW_INVALIDATED")
	_, err = engine.Run(ctx, "files.read", read, "tester")
	code(t, err, "VIEW_INVALIDATED")
}

func TestExternalScopeGuards(t *testing.T) {
	s, engine := setup(t)
	pub(t, s, "local.md", "needle")
	peer := &scopePeer{}
	engine.External = peer
	q := core.Request{Kbs: []string{"demo"}, Q: "needle"}
	filtered := q
	filtered.Filters = []core.Filter{{Field: "fields.unknown", Op: "eq", Value: "x"}}
	_, err := engine.Run(ctx, "search.external", filtered, "tester")
	code(t, err, "FILTER_UNSUPPORTED")
	within := q
	within.Within = run(t, engine, "search.keyword", q).Handle
	_, err = engine.Run(ctx, "search.external", within, "tester")
	code(t, err, "FILTER_UNSUPPORTED")
	_, err = engine.Run(ctx, "search.external", within, "other")
	code(t, err, "PERMISSION_DENIED")
	if peer.calls != 0 {
		t.Fatal("invalid requests reached the peer")
	}
	mixed := q
	mixed.External = boolP(true)
	var stats store.QueryStats
	r, err := engine.Run(store.WithQueryStats(ctx, &stats), "+ask", mixed, "tester")
	must(t, err)
	if stats.QueryDocsLoaded != 1 || r.Returned != 3 || peer.calls != 1 {
		t.Fatalf("mixed retrieval changed: %+v, returned=%d calls=%d", stats, r.Returned, peer.calls)
	}
	peer.onSearch = func() error { return s.Withdraw(ctx, "demo", "local.md") }
	_, err = engine.Run(ctx, "search.external", q, "tester")
	code(t, err, "VIEW_INVALIDATED")
}
