package store

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
	db "github.com/BlueSkyXN/XRAG/internal/sqlite"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.CreateKB(context.Background(), "demo", "Demo"); err != nil {
		t.Fatal(err)
	}
	return s
}

func publishDoc(t *testing.T, s *Store, kb, path, body string, kind string, dict []string) core.Document {
	t.Helper()
	d, err := core.Parse(kb, path, body, core.ID("ed_"), "manual")
	if err != nil {
		t.Fatal(err)
	}
	if kind != "" {
		d.Kind = kind
	}
	if len(dict) > 0 {
		d.Dictionary = append([]string(nil), dict...)
	}
	d.Supports = core.ExplicitSupports(d)
	if err := s.Stage(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(context.Background(), d, Job{}, "", ""); err != nil {
		t.Fatal(err)
	}
	return d
}

// referenceFilterView runs the unoptimized in-memory filter + unknown-field check on
// the unfiltered QueryView so we can prove 100% semantic equivalence.
func referenceFilterView(base core.View, filters []core.Filter) (core.View, error) {
	// Validate syntax first (matching MatchFilter rules).
	for _, f := range filters {
		switch f.Field {
		case "path", "kb", "title":
		default:
			if !strings.HasPrefix(f.Field, "fields.") {
				return core.View{}, core.Err("FILTER_UNSUPPORTED", "field must be path/kb/title or fields.<name>", 422)
			}
		}
		switch f.Op {
		case "eq", "in":
		case "prefix":
			if f.Field != "path" {
				return core.View{}, core.Err("FILTER_UNSUPPORTED", "prefix is only available for path", 422)
			}
		default:
			return core.View{}, core.Err("FILTER_UNSUPPORTED", "supported filter ops: eq, in, prefix", 422)
		}
	}
	out := base
	out.Documents = []core.Document{}
	known := map[string]bool{}
	for _, d := range base.Documents {
		for k := range d.Fields {
			known[k] = true
		}
		ok, err := core.MatchesFilters(core.Chunk{KB: d.KB, Path: d.Path, Title: d.Title, Fields: d.Fields}, filters)
		if err != nil {
			return core.View{}, err
		}
		if ok {
			out.Documents = append(out.Documents, d)
		}
	}
	for _, f := range filters {
		if strings.HasPrefix(f.Field, "fields.") {
			if !known[strings.TrimPrefix(f.Field, "fields.")] {
				return core.View{}, core.Err("FILTER_UNSUPPORTED", "unknown field: "+f.Field, 422)
			}
		}
	}
	return out, nil
}

func docIDs(v core.View) []string {
	out := make([]string, 0, len(v.Documents))
	for _, d := range v.Documents {
		out = append(out, d.KB+":"+d.Path+":"+d.Edition+":"+fmt.Sprint(len(d.Chunks))+":"+d.Body)
	}
	return out
}

func TestB3PushdownEquivalenceWithUnfilteredScan(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if err := s.CreateKB(ctx, "other", "Other"); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateKB(ctx, "deleted_kb", "Deleted"); err != nil {
		t.Fatal(err)
	}

	publishDoc(t, s, "demo", "goal.md", "---\ntitle: Goal Doc\nyear: 2025\nratio: 3.5\nactive: true\nproducts: [VSU, CORE]\nhtml: \"<tag>&x\"\nnullable: null\n---\n# Goal\nCOMMON_WORD TARGET_ONE\n", "", nil)
	publishDoc(t, s, "demo", "manual", "---\ntitle: Manual Root\nyear: 2024\nactive: false\nproducts: [VSU]\n---\n# Root\nCOMMON_WORD MANUAL_ROOT\n", "", nil)
	publishDoc(t, s, "demo", "manual/a.md", "---\ntitle: Manual A\nyear: 2025\nproducts: [VSU]\n---\n# A\nCOMMON_WORD MANUAL_A\n", "", []string{"VSU"})
	publishDoc(t, s, "demo", "manual/sub/b.md", "---\ntitle: Manual B\nyear: 2024\nproducts: [AUX]\n---\n# B\nCOMMON_WORD MANUAL_B\n", "wiki", nil)
	publishDoc(t, s, "demo", "manual-old/a.md", "---\ntitle: Manual Old\nyear: 2023\nproducts: [VSU]\n---\n# Old\nCOMMON_WORD MANUAL_OLD\n", "", nil)
	publishDoc(t, s, "demo", "manual_2/a.md", "---\ntitle: Manual Two\nyear: 2023\n---\n# Two\nCOMMON_WORD MANUAL_TWO\n", "", nil)
	publishDoc(t, s, "demo", "manual0/a.md", "---\ntitle: Manual Zero\nyear: 2023\n---\n# Zero\nCOMMON_WORD MANUAL_ZERO\n", "", nil)
	publishDoc(t, s, "demo", "manual.md", "---\ntitle: Manual File\nyear: 2023\n---\n# File\nCOMMON_WORD MANUAL_FILE\n", "", nil)
	publishDoc(t, s, "demo", "withdrawn.md", "---\nwithdrawn_only_field: secret\n---\n# Gone\nCOMMON_WORD\n", "", nil)
	if err := s.Withdraw(ctx, "demo", "withdrawn.md"); err != nil {
		t.Fatal(err)
	}

	publishDoc(t, s, "other", "goal.md", "---\ntitle: Other Goal\nyear: 2025\nother_only: yes\n---\n# Other\nCOMMON_WORD OTHER_GOAL\n", "", nil)
	publishDoc(t, s, "deleted_kb", "hidden.md", "---\ndeleted_only: nope\n---\n# Hidden\nCOMMON_WORD\n", "", nil)
	if err := s.DB.Do(ctx, func(c *db.Conn) error {
		return c.Exec("INSERT OR REPLACE INTO kb_options(kb,revision,data,deleted,updated) VALUES('deleted_kb',1,'{}',1,0)")
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		kbs      []string
		filters  []core.Filter
		withWiki bool
	}{
		{"single_file_eq", []string{"demo"}, []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}}, false},
		{"multi_file_in", []string{"demo"}, []core.Filter{{Field: "path", Op: "in", Value: []any{"goal.md", "manual/a.md", "missing.md"}}}, false},
		{"path_eq_with_array_value", []string{"demo"}, []core.Filter{{Field: "path", Op: "eq", Value: []any{"goal.md", "manual/a.md"}}}, false},
		{"path_eq_wrong_type", []string{"demo"}, []core.Filter{{Field: "path", Op: "eq", Value: 123}}, false},
		{"path_eq_disjoint_intersection", []string{"demo"}, []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}, {Field: "path", Op: "eq", Value: "manual/a.md"}}, false},
		{"prefix_boundary_no_slash", []string{"demo"}, []core.Filter{{Field: "path", Op: "prefix", Value: "manual"}}, true},
		{"prefix_boundary_with_slash", []string{"demo"}, []core.Filter{{Field: "path", Op: "prefix", Value: "manual/"}}, true},
		{"prefix_deep", []string{"demo"}, []core.Filter{{Field: "path", Op: "prefix", Value: "manual/sub"}}, true},
		{"prefix_double_slash", []string{"demo"}, []core.Filter{{Field: "path", Op: "prefix", Value: "manual//"}}, false},
		{"prefix_empty_matches_all", []string{"demo"}, []core.Filter{{Field: "path", Op: "prefix", Value: ""}}, false},
		{"prefix_root_slash_matches_none", []string{"demo"}, []core.Filter{{Field: "path", Op: "prefix", Value: "/"}}, false},
		{"prefix_nested_pair", []string{"demo"}, []core.Filter{{Field: "path", Op: "prefix", Value: "manual"}, {Field: "path", Op: "prefix", Value: "manual/sub"}}, false},
		{"prefix_disjoint_pair", []string{"demo"}, []core.Filter{{Field: "path", Op: "prefix", Value: "manual/sub"}, {Field: "path", Op: "prefix", Value: "manual-old"}}, false},
		{"prefix_plus_exact_match", []string{"demo"}, []core.Filter{{Field: "path", Op: "prefix", Value: "manual"}, {Field: "path", Op: "eq", Value: "manual/a.md"}}, false},
		{"prefix_plus_exact_disjoint", []string{"demo"}, []core.Filter{{Field: "path", Op: "prefix", Value: "manual"}, {Field: "path", Op: "eq", Value: "manual-old/a.md"}}, false},
		{"kb_filter_narrows_multi_kb", []string{"demo", "other"}, []core.Filter{{Field: "kb", Op: "eq", Value: "other"}, {Field: "path", Op: "eq", Value: "goal.md"}}, false},
		{"kb_filter_with_field_in_other_kb", []string{"demo", "other"}, []core.Filter{{Field: "kb", Op: "eq", Value: "demo"}, {Field: "fields.other_only", Op: "eq", Value: "yes"}}, false},
		{"title_eq", []string{"demo"}, []core.Filter{{Field: "title", Op: "eq", Value: "Manual A"}}, false},
		{"field_int_eq", []string{"demo"}, []core.Filter{{Field: "fields.year", Op: "eq", Value: 2025}}, false},
		{"field_float_eq", []string{"demo"}, []core.Filter{{Field: "fields.ratio", Op: "eq", Value: 3.5}}, false},
		{"field_int_wrong_string_type", []string{"demo"}, []core.Filter{{Field: "fields.year", Op: "eq", Value: "2025"}}, false},
		{"field_bool_true", []string{"demo"}, []core.Filter{{Field: "fields.active", Op: "eq", Value: true}}, false},
		{"field_bool_false", []string{"demo"}, []core.Filter{{Field: "fields.active", Op: "eq", Value: false}}, false},
		{"field_array_element_eq", []string{"demo"}, []core.Filter{{Field: "fields.products", Op: "eq", Value: "VSU"}}, false},
		{"field_array_element_in", []string{"demo"}, []core.Filter{{Field: "fields.products", Op: "in", Value: []any{"CORE", "AUX"}}}, false},
		{"field_html_escaped_string", []string{"demo"}, []core.Filter{{Field: "fields.html", Op: "eq", Value: "<tag>&x"}}, false},
		{"field_null_key_exists_returns_zero", []string{"demo"}, []core.Filter{{Field: "fields.nullable", Op: "eq", Value: "anything"}}, false},
		{"field_null_want_value_returns_zero", []string{"demo"}, []core.Filter{{Field: "fields.year", Op: "eq", Value: nil}}, false},
		{"field_empty_in_returns_zero", []string{"demo"}, []core.Filter{{Field: "fields.year", Op: "in", Value: []any{}}}, false},
		{"path_plus_known_field_missing_on_target", []string{"demo"}, []core.Filter{{Field: "path", Op: "eq", Value: "manual_2/a.md"}, {Field: "fields.products", Op: "eq", Value: "VSU"}}, false},
		{"prefix_plus_field_combo", []string{"demo"}, []core.Filter{{Field: "path", Op: "prefix", Value: "manual"}, {Field: "fields.year", Op: "eq", Value: 2025}}, false},
		{"unknown_field_rejected", []string{"demo"}, []core.Filter{{Field: "fields.typo", Op: "eq", Value: "x"}}, false},
		{"unknown_field_with_missing_path_still_rejected", []string{"demo"}, []core.Filter{{Field: "path", Op: "eq", Value: "nonexistent.md"}, {Field: "fields.typo", Op: "eq", Value: "x"}}, false},
		{"withdrawn_only_field_still_unknown", []string{"demo"}, []core.Filter{{Field: "fields.withdrawn_only_field", Op: "eq", Value: "secret"}}, false},
		{"deleted_kb_only_field_still_unknown", []string{"demo", "deleted_kb"}, []core.Filter{{Field: "fields.deleted_only", Op: "eq", Value: "nope"}}, false},
		{"empty_field_suffix_rejected", []string{"demo"}, []core.Filter{{Field: "fields.", Op: "eq", Value: "x"}}, false},
		{"invalid_field_rejected", []string{"demo"}, []core.Filter{{Field: "bogus", Op: "eq", Value: "x"}}, false},
		{"invalid_op_rejected", []string{"demo"}, []core.Filter{{Field: "path", Op: "gt", Value: "a"}}, false},
		{"prefix_on_title_rejected", []string{"demo"}, []core.Filter{{Field: "title", Op: "prefix", Value: "Manual"}}, false},
		{"prefix_on_fields_rejected", []string{"demo"}, []core.Filter{{Field: "fields.year", Op: "prefix", Value: "20"}}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, err := s.QueryView(ctx, tc.kbs, nil, tc.withWiki)
			if err != nil {
				t.Fatalf("base QueryView failed: %v", err)
			}
			wantView, wantErr := referenceFilterView(base, tc.filters)
			gotView, gotErr := s.QueryViewFiltered(ctx, tc.kbs, nil, tc.filters, tc.withWiki)
			if wantErr != nil {
				if gotErr == nil || core.AsError(gotErr).Code != core.AsError(wantErr).Code {
					t.Fatalf("QueryViewFiltered err=%v, want code %s", gotErr, core.AsError(wantErr).Code)
				}
			} else {
				if gotErr != nil {
					t.Fatalf("QueryViewFiltered unexpected err=%v", gotErr)
				}
				if !reflect.DeepEqual(docIDs(gotView), docIDs(wantView)) {
					t.Fatalf("QueryViewFiltered docs mismatch:\ngot:  %v\nwant: %v", docIDs(gotView), docIDs(wantView))
				}
			}

			// Verify SelectIndex("files.tree") matches exact same file set & error code.
			treeSel, treeErr := s.SelectIndex(ctx, "files.tree", core.Request{Kbs: tc.kbs, Filters: tc.filters}, 100)
			if wantErr != nil {
				if treeErr == nil || core.AsError(treeErr).Code != core.AsError(wantErr).Code {
					t.Fatalf("SelectIndex(files.tree) err=%v, want code %s", treeErr, core.AsError(wantErr).Code)
				}
			} else {
				if treeErr != nil {
					t.Fatalf("SelectIndex(files.tree) unexpected err=%v", treeErr)
				}
				if treeSel.Total != len(wantView.Documents) || len(treeSel.Dependencies) != len(wantView.Documents) {
					t.Fatalf("SelectIndex(files.tree) total=%d deps=%d, want %d", treeSel.Total, len(treeSel.Dependencies), len(wantView.Documents))
				}
				for i, d := range wantView.Documents {
					dep := treeSel.Dependencies[i]
					if dep.KB != d.KB || dep.Path != d.Path || dep.Edition != d.Edition {
						t.Fatalf("SelectIndex(files.tree) dep[%d]=%+v, want %s:%s:%s", i, dep, d.KB, d.Path, d.Edition)
					}
				}
			}

			// Verify SelectIndex("search.keyword") matches exact same document set (every doc has COMMON_WORD).
			kwSel, kwErr := s.SelectIndex(ctx, "search.keyword", core.Request{Kbs: tc.kbs, Q: "COMMON_WORD", Filters: tc.filters}, 100)
			if wantErr != nil {
				if kwErr == nil || core.AsError(kwErr).Code != core.AsError(wantErr).Code {
					t.Fatalf("SelectIndex(search.keyword) err=%v, want code %s", kwErr, core.AsError(wantErr).Code)
				}
			} else {
				if kwErr != nil {
					t.Fatalf("SelectIndex(search.keyword) unexpected err=%v", kwErr)
				}
				if kwSel.Total != len(wantView.Documents) || len(kwSel.Dependencies) != len(wantView.Documents) {
					t.Fatalf("SelectIndex(search.keyword) total=%d deps=%d, want %d", kwSel.Total, len(kwSel.Dependencies), len(wantView.Documents))
				}
			}
		})
	}
}

func TestB3SingleFileAndPrefixDoNotScanFullKB(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	publishDoc(t, s, "demo", "goal.md", "---\ncategory: target\nyear: 2025\n---\n# Goal\nTARGET_TOKEN\n", "", nil)
	publishDoc(t, s, "demo", "target/inside.md", "---\ncategory: target\nyear: 2025\n---\n# Inside\nDIR_TOKEN\n", "", nil)
	publishDoc(t, s, "demo", "target-old/outside.md", "---\ncategory: old\nyear: 2023\n---\n# Outside\nDIR_TOKEN\n", "", nil)
	publishDoc(t, s, "demo", "clean.md", "---\ncategory: clean\nyear: 2024\n---\n# Clean\nNothing absent.\n", "", nil)

	var longBody strings.Builder
	longBody.WriteString("---\ncategory: manual\nyear: 2023\n---\n# Long Manual\n")
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&longBody, "## Sec %02d\nLONG_SHARED paragraph %d\n", i, i)
	}
	publishDoc(t, s, "demo", "long_manual.md", longBody.String(), "", nil)

	for i := 0; i < 150; i++ {
		publishDoc(t, s, "demo", fmt.Sprintf("filler/doc_%03d.md", i), fmt.Sprintf("---\ncategory: filler\nyear: 2024\n---\n# Filler %d\nRoutine text %d\n", i, i), "", nil)
	}

	// 1. Single-file files.tree scans exactly 1 catalog row.
	var st QueryStats
	sel, err := s.SelectIndex(WithQueryStats(ctx, &st), "files.tree", core.Request{
		Kbs:     []string{"demo"},
		Filters: []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
	}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Total != 1 || st.CatalogRowsScanned != 1 {
		t.Fatalf("single-file files.tree: total=%d stats=%+v", sel.Total, st)
	}

	// 2. Single-file search.keyword scans 1 catalog row and runs 1 FTS query.
	st = QueryStats{}
	sel, err = s.SelectIndex(WithQueryStats(ctx, &st), "search.keyword", core.Request{
		Kbs:     []string{"demo"},
		Q:       "TARGET_TOKEN",
		Filters: []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
	}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Total != 1 || st.CatalogRowsScanned != 1 || st.FTSQueriesRun != 1 {
		t.Fatalf("single-file search.keyword: total=%d stats=%+v", sel.Total, st)
	}

	// 3. Directory prefix scans ONLY target/inside.md (1 row), never target-old/outside.md or fillers.
	st = QueryStats{}
	sel, err = s.SelectIndex(WithQueryStats(ctx, &st), "search.keyword", core.Request{
		Kbs:     []string{"demo"},
		Q:       "DIR_TOKEN",
		Filters: []core.Filter{{Field: "path", Op: "prefix", Value: "target"}},
	}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Total != 1 || sel.Items[0].Path != "target/inside.md" || st.CatalogRowsScanned != 1 || st.FTSQueriesRun != 1 {
		t.Fatalf("prefix search.keyword: total=%d items=%+v stats=%+v", sel.Total, sel.Items, st)
	}

	// 4. Single-file QueryViewFiltered loads 1 doc / 1 chunk directly (does NOT materialize 80-chunk long_manual.md or 150 fillers).
	st = QueryStats{}
	v, err := s.QueryViewFiltered(WithQueryStats(ctx, &st), []string{"demo"}, nil, []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Documents) != 1 || v.Documents[0].Path != "goal.md" || st.QueryDocsLoaded != 1 || st.ChunksMaterialized != 1 || st.CatalogRowsScanned != 0 {
		t.Fatalf("single-file QueryViewFiltered: docs=%d stats=%+v", len(v.Documents), st)
	}

	// 5. Prefix QueryViewFiltered loads ONLY target/inside.md (1 doc / 1 chunk), excluding target-old/.
	st = QueryStats{}
	v, err = s.QueryViewFiltered(WithQueryStats(ctx, &st), []string{"demo"}, nil, []core.Filter{{Field: "path", Op: "prefix", Value: "target"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Documents) != 1 || v.Documents[0].Path != "target/inside.md" || st.QueryDocsLoaded != 1 || st.ChunksMaterialized != 1 {
		t.Fatalf("prefix QueryViewFiltered: docs=%d stats=%+v", len(v.Documents), st)
	}

	// 6. Metadata filter QueryViewFiltered loads query_document ONLY for the 2 matching year=2025 docs,
	// never materializing the 80 chunks of long_manual.md (year=2023).
	st = QueryStats{}
	v, err = s.QueryViewFiltered(WithQueryStats(ctx, &st), []string{"demo"}, nil, []core.Filter{{Field: "fields.year", Op: "eq", Value: 2025}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Documents) != 2 || st.QueryDocsLoaded != 2 || st.ChunksMaterialized != 2 {
		t.Fatalf("metadata QueryViewFiltered: docs=%d stats=%+v", len(v.Documents), st)
	}

	// 7. Multi-chunk long file with per_file=1 runs 1 FTS query (not 3, not 80) and computes exact Total=80, SelectedTotal=1.
	st = QueryStats{}
	sel, err = s.SelectIndex(WithQueryStats(ctx, &st), "search.keyword", core.Request{
		Kbs:     []string{"demo"},
		Q:       "LONG_SHARED",
		Filters: []core.Filter{{Field: "path", Op: "eq", Value: "long_manual.md"}},
		PerFile: 1,
	}, 20000)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Total != 80 || sel.SelectedTotal != 1 || len(sel.Items) != 1 || st.CatalogRowsScanned != 1 || st.FTSQueriesRun != 1 {
		t.Fatalf("multichunk per_file=1: total=%d selected=%d items=%d stats=%+v", sel.Total, sel.SelectedTotal, len(sel.Items), st)
	}

	// 8. Bounded capacity hit (limit=3 < 80) still returns exact Total=80, SelectedTotal=80 (no per_file) and Total=80, SelectedTotal=1 (per_file=1).
	sel, err = s.SelectIndex(ctx, "search.keyword", core.Request{
		Kbs:     []string{"demo"},
		Q:       "LONG_SHARED",
		Filters: []core.Filter{{Field: "path", Op: "eq", Value: "long_manual.md"}},
	}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Total != 80 || sel.SelectedTotal != 80 || len(sel.Items) != 3 {
		t.Fatalf("bounded search.keyword without per_file: total=%d selected=%d items=%d", sel.Total, sel.SelectedTotal, len(sel.Items))
	}

	// 9. Zero-match keyword in existing file scans 1 row, runs 1 FTS query, and preserves clean.md dependency!
	st = QueryStats{}
	sel, err = s.SelectIndex(WithQueryStats(ctx, &st), "search.keyword", core.Request{
		Kbs:     []string{"demo"},
		Q:       "DEFINITELY_ABSENT_TOKEN",
		Filters: []core.Filter{{Field: "path", Op: "eq", Value: "clean.md"}},
	}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Total != 0 || len(sel.Items) != 0 || len(sel.Dependencies) != 1 || sel.Dependencies[0].Path != "clean.md" || st.CatalogRowsScanned != 1 || st.FTSQueriesRun != 1 {
		t.Fatalf("zero-match keyword: total=%d deps=%+v stats=%+v", sel.Total, sel.Dependencies, st)
	}
}

func TestB3PinnedRefsFilterPushdownAndValidation(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	var aBody strings.Builder
	aBody.WriteString("---\nyear: 2024\n---\n# A v1\n")
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&aBody, "## A %d\nold v1 content %d\n", i, i)
	}
	docAv1 := publishDoc(t, s, "demo", "a.md", aBody.String(), "", nil)

	var bBody strings.Builder
	bBody.WriteString("---\nyear: 2025\n---\n# B v1\n")
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&bBody, "## B %d\nheavy content %d\n", i, i)
	}
	docBv1 := publishDoc(t, s, "demo", "b.md", bBody.String(), "", nil)

	// Update a.md to v2 so docAv1 is retired.
	publishDoc(t, s, "demo", "a.md", "---\nyear: 2025\n---\n# A v2\nupdated\n", "", nil)

	refs := []core.Ref{
		{Origin: s.Origin, KB: "demo", Path: "a.md", Edition: docAv1.Edition, FileHash: docAv1.FileHash},
		{Origin: s.Origin, KB: "demo", Path: "b.md", Edition: docBv1.Edition, FileHash: docBv1.FileHash},
	}

	// Filtering pinned refs to a.md loads ONLY docAv1's chunks, never docBv1's 40 chunks!
	var st QueryStats
	v, err := s.QueryViewFiltered(WithQueryStats(ctx, &st), []string{"demo"}, refs, []core.Filter{{Field: "path", Op: "eq", Value: "a.md"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Documents) != 1 || v.Documents[0].Edition != docAv1.Edition || st.QueryDocsLoaded != 1 || st.ChunksMaterialized != len(docAv1.Chunks) {
		t.Fatalf("pinned path filter: docs=%d edition=%s stats=%+v", len(v.Documents), v.Documents[0].Edition, st)
	}

	// Filtering pinned refs by retired edition's field year=2024 selects docAv1 (not v2).
	st = QueryStats{}
	v, err = s.QueryViewFiltered(WithQueryStats(ctx, &st), []string{"demo"}, refs, []core.Filter{{Field: "fields.year", Op: "eq", Value: 2024}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Documents) != 1 || v.Documents[0].Edition != docAv1.Edition || st.QueryDocsLoaded != 1 {
		t.Fatalf("pinned field filter: docs=%+v stats=%+v", docIDs(v), st)
	}

	// Unknown field in pinned refs is rejected.
	if _, err := s.QueryViewFiltered(ctx, []string{"demo"}, refs, []core.Filter{{Field: "fields.missing", Op: "eq", Value: 1}}, false); err == nil || core.AsError(err).Code != "FILTER_UNSUPPORTED" {
		t.Fatalf("expected FILTER_UNSUPPORTED, got %v", err)
	}

	// Forged FileHash on b.md MUST still be rejected even when filtering to path eq a.md!
	forged := []core.Ref{
		refs[0],
		{Origin: s.Origin, KB: "demo", Path: "b.md", Edition: docBv1.Edition, FileHash: "forged-hash"},
	}
	if _, err := s.QueryViewFiltered(ctx, []string{"demo"}, forged, []core.Filter{{Field: "path", Op: "eq", Value: "a.md"}}, false); err == nil || core.AsError(err).Code != "REF_GONE" {
		t.Fatalf("expected REF_GONE for forged non-selected ref, got %v", err)
	}

	// Withdrawing b.md MUST still invalidate pinned scope even when filtering to path eq a.md!
	if err := s.Withdraw(ctx, "demo", "b.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.QueryViewFiltered(ctx, []string{"demo"}, refs, []core.Filter{{Field: "path", Op: "eq", Value: "a.md"}}, false); err == nil || core.AsError(err).Code != "REF_GONE" {
		t.Fatalf("expected REF_GONE after withdrawing pinned ref, got %v", err)
	}

	// VectorTop on empty filtered view still detects VIEW_INVALIDATED when epoch advances.
	emptyView, err := s.QueryViewFiltered(ctx, []string{"demo"}, nil, []core.Filter{{Field: "path", Op: "eq", Value: "does_not_exist.md"}}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Withdraw(ctx, "demo", "a.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.VectorTop(ctx, emptyView, []float64{1, 0}, 5); err == nil || core.AsError(err).Code != "VIEW_INVALIDATED" {
		t.Fatalf("expected VIEW_INVALIDATED on VectorTop with empty view after withdrawal, got %v", err)
	}
}
