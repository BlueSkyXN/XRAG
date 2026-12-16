package tests

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
	"github.com/BlueSkyXN/XRAG/internal/store"
	"github.com/BlueSkyXN/XRAG/research"
)

// A2c / T04: Trace a single query_id & summary_ref across indexed/general execution,
// temporary read, archival in knowledge & feedback, and Research RenderFindings / registration.
func TestA2cEvidenceSummaryRefAndResearchFindings(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "six.md", sixChunkDoc("EVIDTOKEN"))
	pub(t, s, "clean.md", "# Clean\nNo match here.\n")

	// Candidate-trimmed count via file-scope path (general Engine.Run):
	// per_file=1 yields 1-chunk candidate handle; follow-up count is 1 chunk in candidate scope.
	tree := run(t, e, "files.tree", core.Request{Filters: []core.Filter{{Field: "path", Op: "eq", Value: "six.md"}}, SaveScope: "required"})
	trimmed := run(t, e, "search.keyword", core.Request{Q: "EVIDTOKEN", Within: tree.Handle, PerFile: 1, SaveScope: "required"})
	candCount := run(t, e, "search.keyword", core.Request{Q: "EVIDTOKEN", Within: trimmed.Handle})
	if candCount.QueryID == "" || candCount.SummaryRef == "" {
		t.Fatalf("missing query_id/summary_ref: %+v", candCount)
	}
	if candCount.Total.Value == nil || *candCount.Total.Value != 1 || candCount.Total.Scope != "candidate" || candCount.Coverage.ScopeBasis != "candidate" {
		t.Fatalf("expected 1 chunk in candidate scope: total=%+v cov=%+v", candCount.Total, candCount.Coverage)
	}

	// Temporary read before archival preserves query_id, candidate scope, and read coverage.
	t.Run("temporary_and_archived_summary_ref", func(t *testing.T) {
		tmpRead := run(t, e, "files.read", core.Request{Ref: candCount.SummaryRef})
		tmpMap := tmpRead.Data.(map[string]any)
		if tmpMap["query_id"] != candCount.QueryID || tmpRead.Coverage.Consistency == "" || tmpRead.Coverage.ScopeBasis == "" {
			t.Fatalf("temporary summary_ref read missing query_id or coverage: data=%v cov=%+v", tmpMap, tmpRead.Coverage)
		}
		if tmpMap["metric"].(core.Metric).Scope != "candidate" || tmpMap["coverage"].(core.Coverage).ScopeBasis != "candidate" {
			t.Fatalf("temporary read lost candidate scope: %v", tmpMap)
		}
	})

	// Archive via SaveKnowledge AND Feedback, expire temporary cache, and read back from archive.
	actor := store.WithActor(ctx, "tester")
	k, err := s.SaveKnowledge(actor, store.Knowledge{
		KB:    "demo",
		Title: "Candidate Count Summary",
		Body:  "Observed 1 chunk within candidate scope.",
		Refs:  []string{candCount.SummaryRef},
	})
	must(t, err)
	must(t, s.Feedback(ctx, "demo", candCount.SummaryRef, "useful", "verified candidate count", "tester"))

	// Expire temporary cache to prove archived readback is durable.
	must(t, s.DB.Do(ctx, func(c *db.Conn) error {
		return c.Exec("UPDATE cache SET expires=0 WHERE id=?", candCount.ResultID)
	}))
	t.Run("archived_readback_after_cache_expiry", func(t *testing.T) {
		archRead := run(t, e, "files.read", core.Request{Ref: candCount.SummaryRef})
		archMap := archRead.Data.(map[string]any)
		if archMap["query_id"] != candCount.QueryID || archRead.Coverage.Consistency == "" || archRead.Coverage.ScopeBasis == "" {
			t.Fatalf("archived readback lost query_id or coverage: data=%v cov=%+v", archMap, archRead.Coverage)
		}
		archMetric := archMap["metric"].(map[string]any)
		archCov := archMap["coverage"].(map[string]any)
		if archMetric["scope"] != "candidate" || archCov["scope_basis"] != "candidate" || int(archMetric["value"].(float64)) != 1 || archMetric["unit"] != "chunks" {
			t.Fatalf("archived readback lost candidate restriction: metric=%v cov=%v", archMetric, archCov)
		}
		if len(archMap["source_refs"].([]any)) == 0 {
			t.Fatalf("archived summary_ref must preserve source_refs dependencies: %v", archMap)
		}
	})

	// Zero-match exact count archival must still preserve inspected file dependencies.
	t.Run("zero_match_dependency_invalidation", func(t *testing.T) {
		zeroRes := run(t, e, "search.keyword", core.Request{
			Q:       "ABSENT_ZERO_TOKEN",
			Filters: []core.Filter{{Field: "path", Op: "eq", Value: "clean.md"}},
		})
		if zeroRes.Total.Value == nil || *zeroRes.Total.Value != 0 || !zeroRes.Total.CalculationComplete {
			t.Fatalf("expected exact 0: %+v", zeroRes.Total)
		}
		kZero, err := s.SaveKnowledge(actor, store.Knowledge{
			KB:    "demo",
			Title: "Zero Match Proof",
			Body:  "Zero occurrences in clean.md.",
			Refs:  []string{zeroRes.SummaryRef},
		})
		must(t, err)
		// Publish both knowledge items; withdrawing clean.md must block kZero (zero-match dependency).
		b := build.Builder{Store: s}
		for _, item := range []store.Knowledge{k, kZero} {
			j := claim(t, s, "publish", map[string]any{"id": item.ID, "revision": item.Draft})
			res, err := b.RunPublish(ctx, j)
			must(t, err)
			must(t, s.Finish(ctx, j, res, nil))
		}
		must(t, s.Withdraw(ctx, "demo", "clean.md"))
		gotZero, err := s.Knowledge(ctx, kZero.ID, "")
		must(t, err)
		if gotZero.State != "blocked" {
			t.Fatalf("withdrawing inspected zero-match dependency must block derived knowledge: %+v", gotZero)
		}
		_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: zeroRes.SummaryRef}, "tester")
		code(t, err, "REF_WITHDRAWN")
	})

	// Reject non-exact / approximate / mismatched-scope cached summary_ref on archive.
	t.Run("archive_rejects_inaccurate_approximate_or_mismatched_scope", func(t *testing.T) {
		s2, _ := setup(t)
		pub(t, s2, "a.md", "# A\nE203")
		ep2, err := s2.Epoch(ctx)
		must(t, err)
		badCases := []struct {
			name string
			resp core.Response
		}{
			{
				name: "approximate",
				resp: core.Response{
					QueryID:  "q_approx",
					Total:    core.Count(1, "chunks", "corpus"),
					Coverage: core.Coverage{Approximate: true, ScopeBasis: "corpus"},
				},
			},
			{
				name: "empty_unit",
				resp: core.Response{
					QueryID:  "q_nounit",
					Total:    core.Count(1, "", "corpus"),
					Coverage: core.Coverage{ScopeBasis: "corpus"},
				},
			},
			{
				name: "scope_mismatch",
				resp: core.Response{
					QueryID:  "q_mismatch",
					Total:    core.Count(1, "chunks", "corpus"),
					Coverage: core.Coverage{ScopeBasis: "candidate"},
				},
			},
		}
		for _, bc := range badCases {
			rsID := core.ID("rs_")
			frozen := map[string]any{"response": bc.resp, "items": []core.Item{}, "dependencies": []core.Ref{}, "request": core.Request{}}
			must(t, s2.PutCache(ctx, rsID, core.Cache{
				Kind: "result", Owner: "tester", Expires: time.Now().Add(time.Hour).Unix(), Epoch: ep2, Kbs: []string{"demo"},
				Data: json.RawMessage(core.JSON(frozen)),
			}))
			ref := core.EncodeRef(core.Ref{Origin: s2.Origin, ResultID: rsID, Index: -1})
			_, err := s2.SaveKnowledge(store.WithActor(ctx, "tester"), store.Knowledge{
				KB: "demo", Title: bc.name, Body: "bad aggregate", Refs: []string{ref},
			})
			code(t, err, "INCOMPLETE_RESULT")
		}
	})

	// Research RenderFindings: candidate scope must remain explicit; inaccurate/partial/approximate/mismatched rejected.
	t.Run("research_render_findings_scope_and_validation", func(t *testing.T) {
		candMetric := core.Count(1, "chunks", "candidate")
		rendered, err := research.RenderFindings(
			[]research.Finding{{
				Claim:       "Matched {n}.",
				EvidenceIDs: []string{"e1"},
				Quantities:  []research.Quantity{{Slot: "n", EvidenceID: "e1", Metric: "total"}},
			}},
			[]research.Evidence{{
				ID: "e1", Ref: "r1", Kind: "aggregate", Metric: &candMetric,
				Coverage: core.Coverage{ScopeBasis: "candidate"},
			}},
		)
		must(t, err)
		if !strings.Contains(rendered[0].Claim, "1 chunks (candidate scope)") {
			t.Fatalf("candidate finding must keep candidate scope qualification: %q", rendered[0].Claim)
		}

		// Mismatched scope (metric says corpus while coverage says candidate) must fail.
		mismatchMetric := core.Count(1, "chunks", "corpus")
		_, err = research.RenderFindings(
			[]research.Finding{{
				Claim:       "Matched {n}.",
				EvidenceIDs: []string{"e1"},
				Quantities:  []research.Quantity{{Slot: "n", EvidenceID: "e1", Metric: "total"}},
			}},
			[]research.Evidence{{
				ID: "e1", Ref: "r1", Kind: "aggregate", Metric: &mismatchMetric,
				Coverage: core.Coverage{ScopeBasis: "candidate"},
			}},
		)
		code(t, err, "QUANTITY_UNSUPPORTED")

		// Approximate or partial or empty-unit or estimate metrics must fail RenderFindings.
		est := core.Count(5, "chunks", "corpus")
		est.Accuracy = "estimate"
		noUnit := core.Count(5, "", "corpus")
		noScope := core.Count(5, "chunks", "")
		exact := core.Count(5, "chunks", "corpus")
		badEvidence := []research.Evidence{
			{ID: "e1", Ref: "r1", Kind: "aggregate", Metric: &est, Coverage: core.Coverage{ScopeBasis: "corpus"}},
			{ID: "e1", Ref: "r1", Kind: "aggregate", Metric: &noUnit, Coverage: core.Coverage{ScopeBasis: "corpus"}},
			{ID: "e1", Ref: "r1", Kind: "aggregate", Metric: &noScope, Coverage: core.Coverage{ScopeBasis: "corpus"}},
			{ID: "e1", Ref: "r1", Kind: "aggregate", Metric: &exact, Coverage: core.Coverage{ScopeBasis: "corpus", ExecutionPartial: true}},
			{ID: "e1", Ref: "r1", Kind: "aggregate", Metric: &exact, Coverage: core.Coverage{ScopeBasis: "corpus", Approximate: true}},
		}
		for i, ev := range badEvidence {
			_, err := research.RenderFindings(
				[]research.Finding{{
					Claim:       "Matched {n}.",
					EvidenceIDs: []string{"e1"},
					Quantities:  []research.Quantity{{Slot: "n", EvidenceID: "e1", Metric: "total"}},
				}},
				[]research.Evidence{ev},
			)
			if err == nil || core.AsError(err).Code != "QUANTITY_UNSUPPORTED" {
				t.Fatalf("badEvidence[%d] expected QUANTITY_UNSUPPORTED, got %v", i, err)
			}
		}

		// Valid research exact count succeeds, and per_file=1 inside research still reports exact raw count.
		s3, e3 := setup(t)
		pub(t, s3, "a.md", sixChunkDoc("RESEARCH_OK"))
		planner := research.PlannerFunc(func(_ context.Context, st research.State) (research.Decision, error) {
			if len(st.Observations) == 0 {
				return research.Decision{Action: "search.keyword", Arguments: core.Request{Q: "RESEARCH_OK", PerFile: 1}}, nil
			}
			return research.Decision{Finish: true, Findings: []research.Finding{{
				Claim:       "Found {n}.",
				EvidenceIDs: []string{"e1"},
				Quantities:  []research.Quantity{{Slot: "n", EvidenceID: "e1", Metric: "total"}},
			}}}, nil
		})
		res, err := (research.Runner{Engine: e3, Planner: planner, Owner: "tester"}).Run(ctx, research.Task{KB: "demo", Goal: "count"})
		must(t, err)
		if res.State != "succeeded" || len(res.Evidence) != 1 || !strings.Contains(res.Findings[0].Claim, "6 chunks") || len(res.Observations[0].Result.Items) != 1 {
			t.Fatalf("valid research count with per_file=1 failed: %+v", res)
		}

		// +ask inside research never registers aggregate evidence (unknown total).
		askPlanner := research.PlannerFunc(func(_ context.Context, st research.State) (research.Decision, error) {
			if len(st.Observations) == 0 {
				return research.Decision{Action: "+ask", Arguments: core.Request{Q: "RESEARCH_OK"}}, nil
			}
			if len(st.Evidence) != 0 {
				t.Fatalf("+ask must not register aggregate evidence: %+v", st.Evidence)
			}
			return research.Decision{Finish: true, Unresolved: []string{"candidate only"}}, nil
		})
		askRes, err := (research.Runner{Engine: e3, Planner: askPlanner, Owner: "tester"}).Run(ctx, research.Task{KB: "demo", Goal: "ask"})
		must(t, err)
		if len(askRes.Evidence) != 0 {
			t.Fatalf("+ask should not register aggregate evidence: %+v", askRes.Evidence)
		}
	})
}

// A2c / T04: Full lifecycle on isolated test KB:
// publish vA (save refs, cursor, handle, count evidence) -> update to vB -> withdraw corpus.
func TestA2cFullLifecyclePublishUpdateWithdraw(t *testing.T) {
	s, e := setup(t)
	must(t, s.CreateKB(ctx, "iso", "Isolated Lifecycle KB"))

	pubISO := func(path, body string) core.Document {
		d, err := core.Parse("iso", path, body, core.ID("ed_"), "manual")
		must(t, err)
		d.Supports = core.ExplicitSupports(d)
		must(t, s.Stage(ctx, d))
		must(t, s.Publish(ctx, d, store.Job{}, "", ""))
		return d
	}

	// 1. Publish vA.
	docA := pubISO("manual.md", "---\ntitle: Manual\n---\n## Sec 1\nLIFECYCLE_TOKEN vA chunk one\n## Sec 2\nLIFECYCLE_TOKEN vA chunk two\n")
	kA, err := e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"iso"}, Q: "LIFECYCLE_TOKEN", Limit: 1, SaveScope: "required"}, "callerA")
	must(t, err)
	if kA.Total.Value == nil || *kA.Total.Value != 2 || kA.NextCursor == "" || kA.Handle == "" || kA.SummaryRef == "" {
		t.Fatalf("vA query missing artifacts: %+v", kA)
	}
	chunkRefA := kA.Items[0].Ref
	cursorA := kA.NextCursor
	resultIDA := kA.ResultID
	handleA := kA.Handle
	summaryRefA := kA.SummaryRef

	// Save & publish derived knowledge citing BOTH chunkRefA and summaryRefA (archiving summaryRefA).
	draft, err := s.SaveKnowledge(store.WithActor(ctx, "callerA"), store.Knowledge{
		KB:    "iso",
		Title: "Lifecycle Derived Note",
		Body:  "DERIVED_LIFECYCLE_MARKER based on vA count of 2 chunks.",
		Refs:  []string{chunkRefA, summaryRefA},
	})
	must(t, err)
	b := build.Builder{Store: s}
	_, err = s.Enqueue(ctx, "iso", "publish", "callerA", core.ID("pub_"), map[string]any{"id": draft.ID, "revision": draft.Draft})
	must(t, err)
	job, ok, err := s.Claim(ctx)
	must(t, err)
	if !ok {
		t.Fatal("expected publish job")
	}
	pubRes, err := b.RunPublish(ctx, job)
	must(t, err)
	must(t, s.Finish(ctx, job, pubRes, nil))

	// Also save an unarchived temporary summary_ref for comparison.
	tmpCount, err := e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"iso"}, Q: "LIFECYCLE_TOKEN"}, "callerA")
	must(t, err)
	unarchivedSummaryRef := tmpCount.SummaryRef

	// 2. Update manual.md to vB.
	docB := pubISO("manual.md", "---\ntitle: Manual\n---\n## Sec 1\nLIFECYCLE_TOKEN vB updated body\n")
	if docB.Edition == docA.Edition {
		t.Fatal("expected new edition for vB")
	}

	// Path read sees vB (current).
	pathRead, err := e.Run(ctx, "files.read", core.Request{Kbs: []string{"iso"}, Path: "manual.md"}, "callerA")
	must(t, err)
	pathData := pathRead.Data.(core.ReadData)
	if pathData.Freshness != "current" || pathData.Edition != docB.Edition || !strings.Contains(pathData.Text, "vB updated body") {
		t.Fatalf("path read must see vB: %+v", pathData)
	}

	// Old chunk ref still reads vA (historical).
	oldRefRead, err := e.Run(ctx, "files.read", core.Request{Kbs: []string{"iso"}, Ref: chunkRefA}, "callerA")
	must(t, err)
	oldData := oldRefRead.Data.(core.ReadData)
	if oldData.Freshness != "historical" || oldData.Edition != docA.Edition || !strings.Contains(oldData.Text, "vA chunk") {
		t.Fatalf("old ref must read vA historical: %+v", oldData)
	}

	// Old cursor continues paging vA (not vB).
	page2, err := e.Run(ctx, "results.page", core.Request{Kbs: []string{"iso"}, ResultID: resultIDA, Cursor: cursorA, Limit: 1}, "callerA")
	must(t, err)
	if page2.Returned != 1 || !strings.Contains(page2.Items[0].Text, "vA chunk") || strings.Contains(page2.Items[0].Text, "vB") {
		t.Fatalf("old cursor must keep vA: %+v", page2)
	}

	// Old handle still queries vA (2 chunks, not vB's 1 chunk).
	withinA, err := e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"iso"}, Q: "LIFECYCLE_TOKEN", Within: handleA}, "callerA")
	must(t, err)
	if withinA.Total.Value == nil || *withinA.Total.Value != 2 {
		t.Fatalf("old handle must stay pinned to vA (2 chunks): %+v", withinA.Total)
	}

	// Archived summary_ref still readable and points to vA edition.
	archAfterB, err := e.Run(ctx, "files.read", core.Request{Kbs: []string{"iso"}, Ref: summaryRefA}, "callerA")
	must(t, err)
	srcRefs := archAfterB.Data.(map[string]any)["source_refs"].([]any)
	if srcRefs[0].(map[string]any)["e"] != docA.Edition {
		t.Fatalf("archived summary_ref must retain vA edition: %v", srcRefs)
	}

	// Derived knowledge item moves to needs_review after dependency content changed.
	kAfterB, err := s.Knowledge(ctx, draft.ID, "")
	must(t, err)
	if kAfterB.State != "needs_review" {
		t.Fatalf("expected derived knowledge state needs_review after vB update, got %s", kAfterB.State)
	}

	// 3. Withdraw manual.md -> all old pages, scopes, refs, archives, and derived knowledge invalidate.
	must(t, s.Withdraw(ctx, "iso", "manual.md"))

	_, err = e.Run(ctx, "results.page", core.Request{Kbs: []string{"iso"}, ResultID: resultIDA, Cursor: cursorA}, "callerA")
	code(t, err, "VIEW_INVALIDATED")

	_, err = e.Run(ctx, "handles.describe", core.Request{Kbs: []string{"iso"}, ID: handleA}, "callerA")
	code(t, err, "VIEW_INVALIDATED")

	_, err = e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"iso"}, Q: "LIFECYCLE_TOKEN", Within: handleA}, "callerA")
	code(t, err, "VIEW_INVALIDATED")

	_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"iso"}, Ref: chunkRefA}, "callerA")
	code(t, err, "REF_WITHDRAWN")

	_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"iso"}, Ref: summaryRefA}, "callerA")
	code(t, err, "REF_WITHDRAWN")

	_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"iso"}, Ref: unarchivedSummaryRef}, "callerA")
	code(t, err, "VIEW_INVALIDATED")

	code(t, s.CheckEvidence(ctx, summaryRefA, "iso"), "REF_WITHDRAWN")

	kAfterW, err := s.Knowledge(ctx, draft.ID, "")
	must(t, err)
	if kAfterW.State != "blocked" {
		t.Fatalf("withdrawing corpus must block derived knowledge: %+v", kAfterW)
	}
	derivedSearch, err := e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"iso"}, Q: "DERIVED_LIFECYCLE_MARKER"}, "callerA")
	must(t, err)
	if derivedSearch.Returned != 0 || *derivedSearch.Total.Value != 0 {
		t.Fatalf("derived knowledge must vanish from search after withdrawal: %+v", derivedSearch)
	}
}

// A2c / T04: Cross-caller isolation, narrowed KB permissions, Local file change/delete, and Direct missing data.
func TestA2cIsolationPermissionsLocalAndDirectInvalidation(t *testing.T) {
	t.Run("cross_caller_isolation", func(t *testing.T) {
		s, e := setup(t)
		pub(t, s, "a.md", "## One\nISOLATION_TOKEN\n## Two\nISOLATION_TOKEN\n")
		r, err := e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "ISOLATION_TOKEN", Limit: 1, SaveScope: "required"}, "callerA")
		must(t, err)

		// Another caller cannot page, describe, reuse handle, read temporary summary_ref, or archive it.
		_, err = e.Run(ctx, "results.page", core.Request{Kbs: []string{"demo"}, ResultID: r.ResultID, Cursor: r.NextCursor}, "callerB")
		code(t, err, "PERMISSION_DENIED")
		_, err = e.Run(ctx, "handles.describe", core.Request{Kbs: []string{"demo"}, ID: r.Handle}, "callerB")
		code(t, err, "PERMISSION_DENIED")
		_, err = e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "ISOLATION_TOKEN", Within: r.Handle}, "callerB")
		code(t, err, "PERMISSION_DENIED")
		_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: r.SummaryRef}, "callerB")
		code(t, err, "PERMISSION_DENIED")
		_, err = s.SaveKnowledge(store.WithActor(ctx, "callerB"), store.Knowledge{KB: "demo", Title: "steal", Body: "x", Refs: []string{r.SummaryRef}})
		code(t, err, "PERMISSION_DENIED")

		// Once callerA archives summary_ref into KB demo, an authorized demo reader can read it,
		// while a caller without demo access gets PERMISSION_DENIED.
		_, err = s.SaveKnowledge(store.WithActor(ctx, "callerA"), store.Knowledge{KB: "demo", Title: "archived", Body: "count 2", Refs: []string{r.SummaryRef}})
		must(t, err)
		archOK, err := e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: r.SummaryRef}, "callerB")
		must(t, err)
		if archOK.Data.(map[string]any)["kind"] != "aggregate" {
			t.Fatalf("authorized KB reader should read archived evidence: %+v", archOK)
		}
		must(t, s.CreateKB(ctx, "other", "Other"))
		_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"other"}, Ref: r.SummaryRef}, "callerB")
		code(t, err, "PERMISSION_DENIED")
	})

	t.Run("narrowed_kb_permissions", func(t *testing.T) {
		s, e := setup(t)
		must(t, s.CreateKB(ctx, "other", "Other"))
		pub(t, s, "a.md", "# A\nMULTI_KB_TOKEN")
		d, err := core.Parse("other", "b.md", "# B\nMULTI_KB_TOKEN", core.ID("ed_"), "manual")
		must(t, err)
		must(t, s.Stage(ctx, d))
		must(t, s.Publish(ctx, d, store.Job{}, "", ""))

		both := []string{"demo", "other"}
		r, err := e.Run(ctx, "search.keyword", core.Request{Kbs: both, Q: "MULTI_KB_TOKEN", Limit: 1, SaveScope: "required"}, "tester")
		must(t, err)

		// Narrowing kbs to ["demo"] blocks page, handle describe, within, and temporary summary_ref read.
		_, err = e.Run(ctx, "results.page", core.Request{Kbs: []string{"demo"}, ResultID: r.ResultID, Cursor: r.NextCursor}, "tester")
		code(t, err, "PERMISSION_DENIED")
		_, err = e.Run(ctx, "handles.describe", core.Request{Kbs: []string{"demo"}, ID: r.Handle}, "tester")
		code(t, err, "PERMISSION_DENIED")
		_, err = e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "MULTI_KB_TOKEN", Within: r.Handle}, "tester")
		code(t, err, "PERMISSION_DENIED")
		_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: r.SummaryRef}, "tester")
		code(t, err, "PERMISSION_DENIED")
		// Cross-KB summary_ref cannot be archived into a single KB.
		_, err = s.SaveKnowledge(store.WithActor(ctx, "tester"), store.Knowledge{KB: "demo", Title: "cross", Body: "x", Refs: []string{r.SummaryRef}})
		code(t, err, "PERMISSION_DENIED")
	})

	t.Run("local_file_change_and_delete", func(t *testing.T) {
		root := t.TempDir()
		file := filepath.Join(root, "doc.md")
		must(t, os.WriteFile(file, []byte("# Doc\nLOCAL_TOKEN v1\n"), 0600))
		e := &core.Engine{Repo: &adapters.Local{Root: root, Origin: "local-a2c", KB: "demo", CacheDir: t.TempDir()}, Mode: "local"}

		r := run(t, e, "search.keyword", core.Request{Q: "LOCAL_TOKEN", SaveScope: "required"})
		ref := r.Items[0].Ref
		handle := r.Handle

		// Modify file -> ref and handle fail with SCOPE_CHANGED.
		must(t, os.WriteFile(file, []byte("# Doc\nLOCAL_TOKEN v2 modified\n"), 0600))
		_, err := e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: ref}, "tester")
		code(t, err, "SCOPE_CHANGED")
		_, err = e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "LOCAL_TOKEN", Within: handle}, "tester")
		code(t, err, "SCOPE_CHANGED")

		// Delete file -> ref fails with REF_GONE, handle fails with SCOPE_CHANGED.
		must(t, os.Remove(file))
		_, err = e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: ref}, "tester")
		code(t, err, "REF_GONE")
		_, err = e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "LOCAL_TOKEN", Within: handle}, "tester")
		code(t, err, "SCOPE_CHANGED")
	})

	t.Run("direct_missing_data", func(t *testing.T) {
		e, _, f := direct8(t, 4)
		r := run(t, e, "search.semantic", core.Request{Q: "needle", Limit: 1, SaveScope: "required"})
		ref := r.Items[0].Ref
		cursor := r.NextCursor
		handle := r.Handle

		// Remove all points from Direct backend.
		f.mu.Lock()
		f.points = map[string]map[string]any{}
		f.mu.Unlock()

		_, err := e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: ref}, "tester")
		code(t, err, "REF_GONE")
		_, err = e.Run(ctx, "results.page", core.Request{Kbs: []string{"demo"}, Cursor: cursor}, "tester")
		code(t, err, "REF_GONE")
		_, err = e.Run(ctx, "search.semantic", core.Request{Kbs: []string{"demo"}, Q: "needle", Within: handle}, "tester")
		code(t, err, "HANDLE_STALE")
	})
}
