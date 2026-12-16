package tests

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
)

func sixChunkSplitDoc() string {
	return strings.Join([]string{
		"---",
		"title: Six Split",
		"---",
		"## Part 1",
		"ALL6 KEEP2 part one",
		"",
		"## Part 2",
		"ALL6 KEEP2 part two",
		"",
		"## Part 3",
		"ALL6 DROP4 part three",
		"",
		"## Part 4",
		"ALL6 DROP4 part four",
		"",
		"## Part 5",
		"ALL6 DROP4 part five",
		"",
		"## Part 6",
		"ALL6 DROP4 part six",
		"",
	}, "\n")
}

// A2b / T03: "1 file 6 chunks" (whole-file) vs "only 2 of 6 chunks allowed" (partial projection)
// across both Server and Local modes.
func TestA2bWholeFileVsPartialChunkProjection(t *testing.T) {
	body := sixChunkSplitDoc()
	otherBody := "# Other File\nALL6 OTHER_FILE_ONLY\n"

	verifyMode := func(t *testing.T, label string, e *core.Engine) {
		t.Helper()

		// 1. Whole file (1 file, 6 chunks): files.tree -> files.tree(within) preserves file unit.
		t1 := run(t, e, "files.tree", core.Request{
			Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "six.md"}},
			SaveScope: "required",
		})
		if t1.Total.Value == nil || *t1.Total.Value != 1 || t1.Total.Unit != "files" {
			t.Fatalf("%s t1 total: %+v", label, t1.Total)
		}
		d1 := run(t, e, "handles.describe", core.Request{ID: t1.Handle})
		if d1.Total.Value == nil || *d1.Total.Value != 1 || d1.Total.Unit != "files" || d1.Data.(map[string]any)["members"] != 1 {
			t.Fatalf("%s t1 handle must describe 1 file: total=%+v data=%v", label, d1.Total, d1.Data)
		}
		t2 := run(t, e, "files.tree", core.Request{Within: t1.Handle, SaveScope: "required"})
		if t2.Total.Value == nil || *t2.Total.Value != 1 || t2.Total.Unit != "files" {
			t.Fatalf("%s t2 total: %+v", label, t2.Total)
		}
		d2 := run(t, e, "handles.describe", core.Request{ID: t2.Handle})
		if d2.Total.Value == nil || *d2.Total.Value != 1 || d2.Total.Unit != "files" || d2.Data.(map[string]any)["members"] != 1 {
			t.Fatalf("%s t2 handle must preserve 1 file (not 6 chunks): total=%+v data=%v", label, d2.Total, d2.Data)
		}
		kWhole := run(t, e, "search.keyword", core.Request{Q: "ALL6", Within: t2.Handle})
		if kWhole.Total.Value == nil || *kWhole.Total.Value != 6 || kWhole.Total.Unit != "chunks" {
			t.Fatalf("%s whole-file follow-up must see all 6 chunks of six.md only: %+v", label, kWhole.Total)
		}
		kOther := run(t, e, "search.keyword", core.Request{Q: "OTHER_FILE_ONLY", Within: t2.Handle})
		if kOther.Total.Value == nil || *kOther.Total.Value != 0 || kOther.Returned != 0 {
			t.Fatalf("%s whole-file scope must exclude other.md: %+v", label, kOther)
		}

		// 2. Partial chunk projection (only 2 of 6 chunks allowed):
		// files.tree lists 1 file, saves only the 2 allowed chunks, and follow-up on remaining 4 chunks is empty.
		k2 := run(t, e, "search.keyword", core.Request{Q: "KEEP2", SaveScope: "required"})
		if k2.Total.Value == nil || *k2.Total.Value != 2 || k2.Total.Unit != "chunks" {
			t.Fatalf("%s k2 total: %+v", label, k2.Total)
		}
		tPartial := run(t, e, "files.tree", core.Request{Within: k2.Handle, SaveScope: "required"})
		if tPartial.Total.Value == nil || *tPartial.Total.Value != 1 || tPartial.Total.Unit != "files" || tPartial.Returned != 1 {
			t.Fatalf("%s partial files.tree must list 1 file: total=%+v returned=%d", label, tPartial.Total, tPartial.Returned)
		}
		dPartial := run(t, e, "handles.describe", core.Request{ID: tPartial.Handle})
		if dPartial.Total.Value == nil || *dPartial.Total.Value != 2 || dPartial.Total.Unit != "chunks" {
			t.Fatalf("%s partial files.tree handle must keep 2 chunks (not widen to 1 file): total=%+v data=%v", label, dPartial.Total, dPartial.Data)
		}
		kDrop := run(t, e, "search.keyword", core.Request{Q: "DROP4", Within: tPartial.Handle})
		if kDrop.Total.Value == nil || *kDrop.Total.Value != 0 || kDrop.Returned != 0 || kDrop.Handle != "" {
			t.Fatalf("%s follow-up on remaining 4 chunks must be empty: %+v", label, kDrop)
		}
		kAllInPartial := run(t, e, "search.keyword", core.Request{Q: "ALL6", Within: tPartial.Handle})
		if kAllInPartial.Total.Value == nil || *kAllInPartial.Total.Value != 2 {
			t.Fatalf("%s follow-up ALL6 in partial handle must see only 2 chunks: %+v", label, kAllInPartial.Total)
		}
		gDrop := run(t, e, "files.grep", core.Request{Pattern: "DROP4", Within: tPartial.Handle})
		if gDrop.Total.Value == nil || *gDrop.Total.Value != 0 || gDrop.Returned != 0 {
			t.Fatalf("%s grep on excluded 4 chunks must be empty: %+v", label, gDrop)
		}
		gKeep := run(t, e, "files.grep", core.Request{Pattern: "KEEP2", Within: tPartial.Handle})
		if gKeep.Total.Value == nil || *gKeep.Total.Value != 2 || gKeep.Total.Unit != "matches" {
			t.Fatalf("%s grep on allowed 2 chunks must find 2 matches: %+v", label, gKeep.Total)
		}
	}

	t.Run("server", func(t *testing.T) {
		s, e := setup(t)
		pub(t, s, "six.md", body)
		pub(t, s, "other.md", otherBody)
		verifyMode(t, "server", e)
	})

	t.Run("local", func(t *testing.T) {
		root := t.TempDir()
		must(t, os.WriteFile(filepath.Join(root, "six.md"), []byte(body), 0600))
		must(t, os.WriteFile(filepath.Join(root, "other.md"), []byte(otherBody), 0600))
		e := &core.Engine{Repo: &adapters.Local{Root: root, Origin: "local-a2b", KB: "demo", CacheDir: t.TempDir()}, Mode: "local"}
		verifyMode(t, "local", e)
	})
}

// A2b / T03 + SPEC §5.2: 5 matching chunks across 3 files with limit=1, require_complete=true.
func TestA2bSpec52FiveChunksAcrossThreeFiles(t *testing.T) {
	docs := map[string]string{
		"r1.md": "# R1\n## A\nCTR-77 first\n## B\nCTR-77 second\n## C\nEXCLUDED_CHUNK_R1\n",
		"r2.md": "# R2\n## A\nCTR-77 third\n## B\nCTR-77 fourth\n",
		"r3.md": "# R3\n## A\nCTR-77 fifth\n## B\nEXCLUDED_CHUNK_R3\n",
		"r4.md": "# R4\n## A\nUNRELATED_DOC\n",
	}

	checkSpec52 := func(t *testing.T, label string, e *core.Engine) {
		t.Helper()
		// Step 4: search.keyword with limit=1, require_complete=true, save_scope=required -> 5 chunks.
		s4 := run(t, e, "search.keyword", core.Request{
			Q:               "CTR-77",
			Limit:           1,
			RequireComplete: true,
			SaveScope:       "required",
		})
		if s4.Total.Value == nil || *s4.Total.Value != 5 || s4.Total.Unit != "chunks" || !s4.Total.CalculationComplete {
			t.Fatalf("%s step4 total: %+v", label, s4.Total)
		}
		if s4.Returned != 1 || s4.NextCursor == "" || s4.Handle == "" {
			t.Fatalf("%s step4 page/handle: returned=%d cursor=%q handle=%q", label, s4.Returned, s4.NextCursor, s4.Handle)
		}

		// Step 5: files.tree within Step 4's handle with limit=1, require_complete=true -> 3 files.
		s5 := run(t, e, "files.tree", core.Request{
			Within:          s4.Handle,
			Limit:           1,
			RequireComplete: true,
		})
		if s5.Total.Value == nil || *s5.Total.Value != 3 || s5.Total.Unit != "files" || !s5.Total.CalculationComplete {
			t.Fatalf("%s step5 total: %+v", label, s5.Total)
		}
		if s5.Returned != 1 || s5.NextCursor == "" {
			t.Fatalf("%s step5 paging: returned=%d cursor=%q", label, s5.Returned, s5.NextCursor)
		}
		// Page through all 3 files.
		paths := []string{s5.Items[0].Path}
		cur := s5.NextCursor
		for cur != "" {
			p := run(t, e, "results.page", core.Request{ResultID: s5.ResultID, Cursor: cur, Limit: 1})
			paths = append(paths, p.Items[0].Path)
			cur = p.NextCursor
		}
		if strings.Join(paths, ",") != "r1.md,r2.md,r3.md" {
			t.Fatalf("%s step5 paged files: %v", label, paths)
		}
		// Handle from step 5 preserves the 5-chunk restriction (does not widen to excluded chunks).
		d5 := run(t, e, "handles.describe", core.Request{ID: s5.Handle})
		if d5.Total.Value == nil || *d5.Total.Value != 5 || d5.Total.Unit != "chunks" {
			t.Fatalf("%s step5 handle must keep 5 chunks: %+v", label, d5.Total)
		}
		excl := run(t, e, "search.keyword", core.Request{Q: "EXCLUDED_CHUNK_R1", Within: s5.Handle})
		if excl.Total.Value == nil || *excl.Total.Value != 0 {
			t.Fatalf("%s step5 handle leaked excluded chunk: %+v", label, excl.Total)
		}
	}

	t.Run("server", func(t *testing.T) {
		s, e := setup(t)
		for p, b := range docs {
			pub(t, s, p, b)
		}
		checkSpec52(t, "server", e)
	})

	t.Run("local", func(t *testing.T) {
		root := t.TempDir()
		for p, b := range docs {
			must(t, os.WriteFile(filepath.Join(root, p), []byte(b), 0600))
		}
		e := &core.Engine{Repo: &adapters.Local{Root: root, Origin: "local-spec52", KB: "demo", CacheDir: t.TempDir()}, Mode: "local"}
		checkSpec52(t, "local", e)
	})
}

// A2b / T03: zero matches, capacity cap (MaxItems=4 with 9 hits), save_scope=auto/required/none.
func TestA2bZeroMatchesCapacityCapAndSaveScopeModes(t *testing.T) {
	s, _ := setup(t)
	for i := 1; i <= 9; i++ {
		pub(t, s, fmt.Sprintf("f%d.md", i), fmt.Sprintf("# F%d\nCAP9TOKEN item %d\n", i, i))
	}
	e := &core.Engine{Repo: s, Mode: "server", MaxItems: 4}

	// Zero matches never create a handle for auto/required/none.
	for _, mode := range []string{"auto", "required", "none"} {
		z := run(t, e, "search.keyword", core.Request{Q: "NO_SUCH_TOKEN", SaveScope: mode})
		if z.Total.Value == nil || *z.Total.Value != 0 || z.Handle != "" {
			t.Fatalf("zero match keyword save_scope=%s: total=%+v handle=%q", mode, z.Total, z.Handle)
		}
		zt := run(t, e, "files.tree", core.Request{Filters: []core.Filter{{Field: "path", Op: "eq", Value: "missing.md"}}, SaveScope: mode})
		if zt.Total.Value == nil || *zt.Total.Value != 0 || zt.Handle != "" {
			t.Fatalf("zero match tree save_scope=%s: total=%+v handle=%q", mode, zt.Total, zt.Handle)
		}
	}

	// save_scope=none returns no handle even when within capacity.
	one := run(t, e, "files.tree", core.Request{Filters: []core.Filter{{Field: "path", Op: "eq", Value: "f1.md"}}, SaveScope: "none"})
	if one.Total.Value == nil || *one.Total.Value != 1 || one.Handle != "" {
		t.Fatalf("save_scope=none created handle: %+v", one)
	}

	// Capacity cap = 4 with 9 hits on indexed search.keyword:
	// auto -> exact total 9, cache_complete=false, no handle, display_truncated=true.
	autoR := run(t, e, "search.keyword", core.Request{Q: "CAP9TOKEN", Limit: 2, SaveScope: "auto", RequireComplete: true})
	if autoR.Total.Value == nil || *autoR.Total.Value != 9 || !autoR.Total.CalculationComplete || autoR.CacheComplete || autoR.Handle != "" || !autoR.Coverage.DisplayTruncated {
		t.Fatalf("indexed auto cap: total=%+v cache=%v handle=%q cov=%+v", autoR.Total, autoR.CacheComplete, autoR.Handle, autoR.Coverage)
	}
	// required -> HANDLE_TOO_LARGE.
	_, err := e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "CAP9TOKEN", SaveScope: "required"}, "tester")
	code(t, err, "HANDLE_TOO_LARGE")
	// none -> exact total 9, cache_complete=false, no handle, no error.
	noneR := run(t, e, "search.keyword", core.Request{Q: "CAP9TOKEN", SaveScope: "none"})
	if noneR.Total.Value == nil || *noneR.Total.Value != 9 || noneR.CacheComplete || noneR.Handle != "" {
		t.Fatalf("indexed none cap: %+v", noneR)
	}

	// Capacity cap = 4 with 9 files on indexed files.tree:
	autoT := run(t, e, "files.tree", core.Request{Limit: 2, SaveScope: "auto", RequireComplete: true})
	if autoT.Total.Value == nil || *autoT.Total.Value != 9 || autoT.CacheComplete || autoT.Handle != "" {
		t.Fatalf("indexed tree auto cap: %+v", autoT)
	}
	_, err = e.Run(ctx, "files.tree", core.Request{Kbs: []string{"demo"}, SaveScope: "required"}, "tester")
	code(t, err, "HANDLE_TOO_LARGE")

	// Whole-file handle on files.tree(within) counts files against capacity, not raw chunk count:
	// 3 files x 2 chunks = 6 chunks > MaxItems(4), but 3 files <= MaxItems(4).
	s2, _ := setup(t)
	for i := 1; i <= 3; i++ {
		pub(t, s2, fmt.Sprintf("w%d.md", i), fmt.Sprintf("# W%d\n## A\nMATCH5\n## B\nMATCH5\n", i))
	}
	e2 := &core.Engine{Repo: s2, Mode: "server", MaxItems: 4}
	whole := run(t, e2, "files.tree", core.Request{SaveScope: "required"})
	whole2 := run(t, e2, "files.tree", core.Request{Within: whole.Handle, SaveScope: "required"})
	dWhole2 := run(t, e2, "handles.describe", core.Request{ID: whole2.Handle})
	if dWhole2.Total.Value == nil || *dWhole2.Total.Value != 3 || dWhole2.Total.Unit != "files" {
		t.Fatalf("3 whole files (6 chunks) must fit MaxItems=4 as 3 file members: %+v", dWhole2.Total)
	}
	// General path search.keyword returning 6 chunks > MaxItems(4) returns RESULT_TOO_LARGE.
	_, err = e2.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "MATCH5", Within: whole.Handle}, "tester")
	code(t, err, "RESULT_TOO_LARGE")

	// Partial chunk handle (5 chunks across 3 files) into files.tree with MaxItems=4:
	// 3 file items fit result cache, but 5-chunk handle exceeds MaxItems=4 -> auto omits handle, required errors.
	s3, eFull := setup(t)
	pub(t, s3, "r1.md", "## A\nCAP5\n## B\nCAP5\n## C\nEXTRA\n")
	pub(t, s3, "r2.md", "## A\nCAP5\n## B\nCAP5\n")
	pub(t, s3, "r3.md", "## A\nCAP5\n## B\nEXTRA\n")
	k5 := run(t, eFull, "search.keyword", core.Request{Q: "CAP5", SaveScope: "required"})
	eCap4 := &core.Engine{Repo: s3, Mode: "server", MaxItems: 4}
	tAuto := run(t, eCap4, "files.tree", core.Request{Within: k5.Handle, SaveScope: "auto"})
	if tAuto.Total.Value == nil || *tAuto.Total.Value != 3 || tAuto.Total.Unit != "files" || tAuto.Handle != "" || !tAuto.CacheComplete {
		t.Fatalf("partial 5-chunk tree with MaxItems=4 auto: total=%+v handle=%q cache=%v", tAuto.Total, tAuto.Handle, tAuto.CacheComplete)
	}
	_, err = eCap4.Run(ctx, "files.tree", core.Request{Kbs: []string{"demo"}, Within: k5.Handle, SaveScope: "required"}, "tester")
	code(t, err, "HANDLE_TOO_LARGE")
}

// A2b / T03: Legacy handles without complete-scope proof must preserve restriction
// and never widen via file path.
func TestA2bLegacyHandlesWithoutCompleteProofNeverWiden(t *testing.T) {
	body := sixChunkSplitDoc()

	t.Run("server_legacy_chunk_refs_without_files_flag", func(t *testing.T) {
		s, e := setup(t)
		doc := pub(t, s, "six.md", body)
		if len(doc.Chunks) != 6 {
			t.Fatalf("expected 6 chunks, got %d", len(doc.Chunks))
		}
		ep, err := s.Epoch(ctx)
		must(t, err)
		c0, c1 := doc.Chunks[0], doc.Chunks[1]
		// Legacy handle JSON: no "files" field, chunk refs + 2 IDs.
		legacy := map[string]any{
			"refs": []core.Ref{
				{Origin: s.Origin, KB: "demo", Path: "six.md", Edition: doc.Edition, FileHash: doc.FileHash, ChunkID: c0.ID},
				{Origin: s.Origin, KB: "demo", Path: "six.md", Edition: doc.Edition, FileHash: doc.FileHash, ChunkID: c1.ID},
			},
			"ids":   []string{c0.ID, c1.ID},
			"basis": "corpus",
		}
		must(t, s.PutCache(ctx, "h_legacy_chunks", core.Cache{
			Kind: "handle", Owner: "tester", Expires: time.Now().Add(time.Hour).Unix(), Epoch: ep, Kbs: []string{"demo"},
			Data: json.RawMessage(core.JSON(legacy)),
		}))
		// files.tree within legacy handle lists 1 file, but saved handle must stay 2 chunks.
		tree := run(t, e, "files.tree", core.Request{Within: "h_legacy_chunks", SaveScope: "required"})
		if tree.Total.Value == nil || *tree.Total.Value != 1 || tree.Total.Unit != "files" {
			t.Fatalf("tree total: %+v", tree.Total)
		}
		desc := run(t, e, "handles.describe", core.Request{ID: tree.Handle})
		if desc.Total.Value == nil || *desc.Total.Value != 2 || desc.Total.Unit != "chunks" {
			t.Fatalf("legacy handle must not widen to whole file: %+v", desc.Total)
		}
		drop := run(t, e, "search.keyword", core.Request{Q: "DROP4", Within: tree.Handle})
		if drop.Total.Value == nil || *drop.Total.Value != 0 {
			t.Fatalf("legacy handle widened to excluded chunks: %+v", drop.Total)
		}
	})

	t.Run("server_legacy_file_ref_without_files_flag_does_not_widen", func(t *testing.T) {
		s, e := setup(t)
		doc := pub(t, s, "six.md", body)
		ep, err := s.Epoch(ctx)
		must(t, err)
		// Missing complete-scope proof: files=false, file ref, empty IDs.
		legacy := map[string]any{
			"refs":  []core.Ref{{Origin: s.Origin, KB: "demo", Path: "six.md", Edition: doc.Edition, FileHash: doc.FileHash}},
			"ids":   []string{},
			"basis": "corpus",
		}
		must(t, s.PutCache(ctx, "h_legacy_unproven", core.Cache{
			Kind: "handle", Owner: "tester", Expires: time.Now().Add(time.Hour).Unix(), Epoch: ep, Kbs: []string{"demo"},
			Data: json.RawMessage(core.JSON(legacy)),
		}))
		k := run(t, e, "search.keyword", core.Request{Q: "ALL6", Within: "h_legacy_unproven"})
		if k.Total.Value == nil || *k.Total.Value != 0 {
			t.Fatalf("unproven handle widened via file path: %+v", k.Total)
		}
	})

	t.Run("server_chunk_refs_with_files_true_still_stays_restricted", func(t *testing.T) {
		s, e := setup(t)
		doc := pub(t, s, "six.md", body)
		ep, err := s.Epoch(ctx)
		must(t, err)
		c0, c1 := doc.Chunks[0], doc.Chunks[1]
		// Malformed/legacy handle claiming files=true while refs carry ChunkIDs.
		malformed := map[string]any{
			"files": true,
			"refs": []core.Ref{
				{Origin: s.Origin, KB: "demo", Path: "six.md", Edition: doc.Edition, FileHash: doc.FileHash, ChunkID: c0.ID},
				{Origin: s.Origin, KB: "demo", Path: "six.md", Edition: doc.Edition, FileHash: doc.FileHash, ChunkID: c1.ID},
			},
			"ids":   []string{c0.ID, c1.ID},
			"basis": "corpus",
		}
		must(t, s.PutCache(ctx, "h_chunk_refs_files_true", core.Cache{
			Kind: "handle", Owner: "tester", Expires: time.Now().Add(time.Hour).Unix(), Epoch: ep, Kbs: []string{"demo"},
			Data: json.RawMessage(core.JSON(malformed)),
		}))
		desc := run(t, e, "handles.describe", core.Request{ID: "h_chunk_refs_files_true"})
		if desc.Total.Unit != "chunks" || *desc.Total.Value != 2 {
			t.Fatalf("chunk refs with files=true must describe as 2 chunks: %+v", desc.Total)
		}
		drop := run(t, e, "search.keyword", core.Request{Q: "DROP4", Within: "h_chunk_refs_files_true"})
		if drop.Total.Value == nil || *drop.Total.Value != 0 {
			t.Fatalf("chunk refs with files=true must not widen to excluded chunks: %+v", drop.Total)
		}
	})

	t.Run("local_legacy_view_without_files_flag_and_partial_ids", func(t *testing.T) {
		root := t.TempDir()
		must(t, os.WriteFile(filepath.Join(root, "six.md"), []byte(body), 0600))
		loc := &adapters.Local{Root: root, Origin: "local-legacy", KB: "demo", CacheDir: t.TempDir()}
		e := &core.Engine{Repo: loc, Mode: "local"}
		v, err := loc.Snapshot(ctx, []string{"demo"})
		must(t, err)
		c0, c1 := v.Documents[0].Chunks[0], v.Documents[0].Chunks[1]

		// Legacy local handle: full view, only 2 IDs, files=false.
		legacy := map[string]any{
			"view":  v,
			"ids":   []string{c0.ID, c1.ID},
			"basis": "corpus",
		}
		must(t, loc.PutCache(ctx, "h_local_legacy", core.Cache{
			Kind: "handle", Owner: "tester", Expires: time.Now().Add(time.Hour).Unix(), Epoch: 0, Kbs: []string{"demo"},
			Data: json.RawMessage(core.JSON(legacy)),
		}))
		desc := run(t, e, "handles.describe", core.Request{ID: "h_local_legacy"})
		if desc.Total.Value == nil || *desc.Total.Value != 2 || desc.Total.Unit != "chunks" {
			t.Fatalf("local legacy handle describe: %+v", desc.Total)
		}
		tree := run(t, e, "files.tree", core.Request{Within: "h_local_legacy", SaveScope: "required"})
		dTree := run(t, e, "handles.describe", core.Request{ID: tree.Handle})
		if dTree.Total.Value == nil || *dTree.Total.Value != 2 || dTree.Total.Unit != "chunks" {
			t.Fatalf("local legacy files.tree must not widen to whole file: %+v", dTree.Total)
		}
		drop := run(t, e, "search.keyword", core.Request{Q: "DROP4", Within: tree.Handle})
		if drop.Total.Value == nil || *drop.Total.Value != 0 {
			t.Fatalf("local legacy handle widened: %+v", drop.Total)
		}

		// Local handle claiming files=true while IDs cover only 2 of 6 chunks must NOT widen or describe as whole file.
		inconsistent := map[string]any{
			"files": true,
			"view":  v,
			"ids":   []string{c0.ID, c1.ID},
			"basis": "corpus",
		}
		must(t, loc.PutCache(ctx, "h_local_partial_files_true", core.Cache{
			Kind: "handle", Owner: "tester", Expires: time.Now().Add(time.Hour).Unix(), Epoch: 0, Kbs: []string{"demo"},
			Data: json.RawMessage(core.JSON(inconsistent)),
		}))
		descInc := run(t, e, "handles.describe", core.Request{ID: "h_local_partial_files_true"})
		if descInc.Total.Unit != "chunks" || *descInc.Total.Value != 2 {
			t.Fatalf("local partial handle claiming files=true must fall back to 2 chunks: %+v", descInc.Total)
		}
		dropInc := run(t, e, "search.keyword", core.Request{Q: "DROP4", Within: "h_local_partial_files_true"})
		if dropInc.Total.Value == nil || *dropInc.Total.Value != 0 {
			t.Fatalf("local partial handle claiming files=true widened: %+v", dropInc.Total)
		}
	})
}
