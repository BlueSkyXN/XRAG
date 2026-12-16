package tests

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func sixChunkDoc(token string) string {
	var b strings.Builder
	b.WriteString("# Six Sections\n")
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&b, "\n## Section %d\n%s entry %d SEC%d_ONLY\n", i, token, i, i)
	}
	return b.String()
}

// A2a / T02: 6 matching chunks in 1 file matrix across direct indexed path,
// file-scope path (files.tree -> within), and Local mode.
func TestA2aSixChunksTrimmingMatrix(t *testing.T) {
	body := sixChunkDoc("TRIMTOKEN")

	runMatrix := func(t *testing.T, label string, e *core.Engine, s *store.Store, within string) {
		t.Helper()

		// 1. No trim: 6/6, preserves corpus basis, follow-up sees all 6.
		rNoTrim := run(t, e, "search.keyword", core.Request{Q: "TRIMTOKEN", Within: within, SaveScope: "required"})
		if rNoTrim.Total.Value == nil || *rNoTrim.Total.Value != 6 || rNoTrim.Total.Unit != "chunks" || rNoTrim.Total.Scope != "corpus" {
			t.Fatalf("%s no-trim total: %+v", label, rNoTrim.Total)
		}
		dNoTrim := run(t, e, "handles.describe", core.Request{ID: rNoTrim.Handle})
		if dNoTrim.Total.Value == nil || *dNoTrim.Total.Value != 6 || dNoTrim.Total.Unit != "chunks" || dNoTrim.Total.Scope != "corpus" {
			t.Fatalf("%s no-trim handle: %+v data=%v", label, dNoTrim.Total, dNoTrim.Data)
		}
		fNoTrim := run(t, e, "search.keyword", core.Request{Q: "TRIMTOKEN", Within: rNoTrim.Handle})
		if fNoTrim.Total.Value == nil || *fNoTrim.Total.Value != 6 || fNoTrim.Total.Scope != "corpus" {
			t.Fatalf("%s no-trim follow-up: %+v", label, fNoTrim.Total)
		}

		// 2. limit=1: 6/6, next page works, handle still holds all 6 chunks with corpus basis.
		rLim := run(t, e, "search.keyword", core.Request{Q: "TRIMTOKEN", Within: within, Limit: 1, SaveScope: "required"})
		if rLim.Returned != 1 || rLim.NextCursor == "" || !rLim.Coverage.DisplayTruncated {
			t.Fatalf("%s limit=1 page1: returned=%d cursor=%q truncated=%v", label, rLim.Returned, rLim.NextCursor, rLim.Coverage.DisplayTruncated)
		}
		if rLim.Total.Value == nil || *rLim.Total.Value != 6 || rLim.Total.Scope != "corpus" {
			t.Fatalf("%s limit=1 total: %+v", label, rLim.Total)
		}
		p2 := run(t, e, "results.page", core.Request{ResultID: rLim.ResultID, Cursor: rLim.NextCursor, Limit: 1})
		if p2.Returned != 1 || p2.Items[0].ChunkID == rLim.Items[0].ChunkID || p2.Total.Value == nil || *p2.Total.Value != 6 {
			t.Fatalf("%s limit=1 page2: %+v", label, p2)
		}
		dLim := run(t, e, "handles.describe", core.Request{ID: rLim.Handle})
		if dLim.Total.Value == nil || *dLim.Total.Value != 6 || dLim.Total.Scope != "corpus" {
			t.Fatalf("%s limit=1 handle downgraded: %+v", label, dLim.Total)
		}
		fLim := run(t, e, "search.keyword", core.Request{Q: "TRIMTOKEN", Within: rLim.Handle})
		if fLim.Total.Value == nil || *fLim.Total.Value != 6 || fLim.Total.Scope != "corpus" {
			t.Fatalf("%s limit=1 follow-up: %+v", label, fLim.Total)
		}

		// 3. per_file=1: raw total=6 (corpus), handle=1 candidate chunk, follow-up count=1 in candidate.
		rPer1 := run(t, e, "search.keyword", core.Request{Q: "TRIMTOKEN", Within: within, PerFile: 1, SaveScope: "required"})
		if rPer1.Total.Value == nil || *rPer1.Total.Value != 6 || rPer1.Total.Scope != "corpus" || rPer1.Returned != 1 {
			t.Fatalf("%s per_file=1 result: returned=%d total=%+v", label, rPer1.Returned, rPer1.Total)
		}
		dPer1 := run(t, e, "handles.describe", core.Request{ID: rPer1.Handle})
		if dPer1.Total.Value == nil || *dPer1.Total.Value != 1 || dPer1.Total.Unit != "chunks" || dPer1.Total.Scope != "candidate" || dPer1.Coverage.ScopeBasis != "candidate" {
			t.Fatalf("%s per_file=1 handle must be 1 candidate chunk: total=%+v cov=%+v data=%v", label, dPer1.Total, dPer1.Coverage, dPer1.Data)
		}
		fPer1 := run(t, e, "search.keyword", core.Request{Q: "TRIMTOKEN", Within: rPer1.Handle})
		if fPer1.Total.Value == nil || *fPer1.Total.Value != 1 || fPer1.Total.Unit != "chunks" || fPer1.Total.Scope != "candidate" || fPer1.Coverage.ScopeBasis != "candidate" {
			t.Fatalf("%s per_file=1 follow-up must be 1 chunk in candidate: total=%+v cov=%+v", label, fPer1.Total, fPer1.Coverage)
		}
		if s != nil {
			// Archive follow-up summary_ref and verify readback keeps candidate scope.
			_, err := s.SaveKnowledge(store.WithActor(ctx, "tester"), store.Knowledge{
				KB:    "demo",
				Title: "candidate count " + label,
				Body:  "Count within per_file=1 candidate scope.",
				Refs:  []string{fPer1.SummaryRef},
			})
			must(t, err)
			archived := run(t, e, "files.read", core.Request{Ref: fPer1.SummaryRef})
			m := archived.Data.(map[string]any)["metric"].(map[string]any)
			cov := archived.Data.(map[string]any)["coverage"].(map[string]any)
			if m["scope"] != "candidate" || cov["scope_basis"] != "candidate" || int(m["value"].(float64)) != 1 {
				t.Fatalf("%s archived summary_ref lost candidate scope: metric=%v cov=%v", label, m, cov)
			}
		}

		// 4. per_file=10: did not drop any members -> 6/6, preserves original scope attributes, no trim note.
		rPer10 := run(t, e, "search.keyword", core.Request{Q: "TRIMTOKEN", Within: within, PerFile: 10, SaveScope: "required"})
		if rPer10.Total.Value == nil || *rPer10.Total.Value != 6 || rPer10.Total.Scope != "corpus" || rPer10.Returned != 6 {
			t.Fatalf("%s per_file=10 result: returned=%d total=%+v", label, rPer10.Returned, rPer10.Total)
		}
		for _, note := range rPer10.Notes {
			if strings.Contains(note, "per_file") {
				t.Fatalf("%s per_file=10 should not emit trim note: %v", label, rPer10.Notes)
			}
		}
		dPer10 := run(t, e, "handles.describe", core.Request{ID: rPer10.Handle})
		if dPer10.Total.Value == nil || *dPer10.Total.Value != 6 || dPer10.Total.Scope != "corpus" {
			t.Fatalf("%s per_file=10 handle should stay corpus: %+v", label, dPer10.Total)
		}
	}

	t.Run("server_direct", func(t *testing.T) {
		s, e := setup(t)
		pub(t, s, "six.md", body)
		runMatrix(t, "server_direct", e, s, "")
	})

	t.Run("server_via_file_scope", func(t *testing.T) {
		s, e := setup(t)
		pub(t, s, "six.md", body)
		tree := run(t, e, "files.tree", core.Request{Filters: []core.Filter{{Field: "path", Op: "eq", Value: "six.md"}}, SaveScope: "required"})
		runMatrix(t, "server_via_file_scope", e, s, tree.Handle)
	})

	t.Run("local_direct", func(t *testing.T) {
		root := t.TempDir()
		must(t, os.WriteFile(filepath.Join(root, "six.md"), []byte(body), 0600))
		e := &core.Engine{Repo: &adapters.Local{Root: root, Origin: "local-a2a", KB: "demo", CacheDir: t.TempDir()}, Mode: "local"}
		runMatrix(t, "local_direct", e, nil, "")
	})
}

// A2a: upstream basis preservation & priority of candidate over expanded when trimmed or non-exhaustive.
func TestA2aUpstreamBasisPreservedAndCandidateWinsOnTrim(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "seed.md", "# Seed\n[[Alpha]] mention.\n")
	var b strings.Builder
	b.WriteString("# Target\n")
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&b, "\n## S%d\n[[Alpha]] TRIMEXP %d\n", i, i)
	}
	pub(t, s, "target.md", b.String())

	seed := run(t, e, "files.tree", core.Request{Filters: []core.Filter{{Field: "path", Op: "eq", Value: "seed.md"}}, SaveScope: "required"})
	exp := run(t, e, "scope.expand", core.Request{Within: seed.Handle, SaveScope: "required"})
	if exp.Coverage.ScopeBasis != "expanded" || exp.Handle == "" {
		t.Fatalf("expected expanded scope: %+v", exp)
	}

	// per_file=10 drops nothing -> keeps expanded basis.
	noDrop := run(t, e, "search.keyword", core.Request{Q: "TRIMEXP", Within: exp.Handle, PerFile: 10, SaveScope: "required"})
	if noDrop.Total.Scope != "expanded" {
		t.Fatalf("expected expanded metric scope: %+v", noDrop.Total)
	}
	dNoDrop := run(t, e, "handles.describe", core.Request{ID: noDrop.Handle})
	if dNoDrop.Total.Scope != "expanded" {
		t.Fatalf("no-drop per_file=10 must preserve expanded handle basis: %+v", dNoDrop.Total)
	}

	// per_file=1 drops 5 of 6 -> current metric stays expanded (6), saved handle becomes candidate (1).
	trimmed := run(t, e, "search.keyword", core.Request{Q: "TRIMEXP", Within: exp.Handle, PerFile: 1, SaveScope: "required"})
	if trimmed.Total.Value == nil || *trimmed.Total.Value != 6 || trimmed.Total.Scope != "expanded" {
		t.Fatalf("trimmed metric must be 6 in expanded: %+v", trimmed.Total)
	}
	dTrimmed := run(t, e, "handles.describe", core.Request{ID: trimmed.Handle})
	if dTrimmed.Total.Value == nil || *dTrimmed.Total.Value != 1 || dTrimmed.Total.Scope != "candidate" {
		t.Fatalf("trimmed handle must become candidate (1): %+v", dTrimmed.Total)
	}

	// +ask within expanded -> saved handle must become candidate, not stay expanded.
	ask := run(t, e, "+ask", core.Request{Q: "TRIMEXP", Within: exp.Handle, SaveScope: "required"})
	dAsk := run(t, e, "handles.describe", core.Request{ID: ask.Handle})
	if dAsk.Total.Scope != "candidate" {
		t.Fatalf("+ask handle within expanded must become candidate: %+v", dAsk.Total)
	}

	// Negative per_file rejected on both indexed and within paths.
	_, err := e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "TRIMEXP", PerFile: -1}, "tester")
	code(t, err, "INVALID_ARGUMENT")
	_, err = e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "TRIMEXP", Within: exp.Handle, PerFile: -1}, "tester")
	code(t, err, "INVALID_ARGUMENT")
}
