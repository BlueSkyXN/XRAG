package tests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/contracts"
	"github.com/BlueSkyXN/XRAG/core"
)

func TestSourceBatchValidation(t *testing.T) {
	spec, _ := contracts.Find("files.read")
	for _, bad := range []string{
		`{}`, `{"refs":[]}`, `{"refs":[""]}`, `{"refs":["a"],"ref":"b"}`,
		`{"refs":["a"],"path":"a.md"}`, `{"refs":["a"],"path":"a.md","kbs":["demo"]}`,
		`{"refs":["a"],"max_chars":0}`, `{"ref":"a","max_chars":10}`, `{"refs":["a"],"within":"abc"}`,
		`{"refs":[` + strings.Repeat(`"x",`, 32) + `"x"]}`,
	} {
		_, err := contracts.Decode(spec, []byte(bad))
		code(t, err, "INVALID_ARGUMENT")
	}
	_, err := contracts.Decode(spec, []byte(`{"refs":["a","b"],"max_chars":20,"context_lines":2}`))
	must(t, err)
}

func TestSourceBatchOrderVersionAndBudget(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "a.md", "甲乙🙂丁旧版")
	pub(t, s, "b.md", "B second")
	tree := run(t, e, "files.tree", core.Request{})
	a, b := tree.Items[0].Ref, tree.Items[1].Ref
	pub(t, s, "a.md", "新版本")
	ref, err := core.DecodeRef(a)
	must(t, err)
	ref.KB = "other"
	refs := []string{a, "invalid", core.EncodeRef(ref), tree.SummaryRef, b, a}
	r := run(t, e, "files.read", core.Request{Refs: refs})
	batch := r.Data.(core.ReadBatch)
	if !r.Coverage.ExecutionPartial || r.Coverage.DisplayTruncated || len(batch.Reads) != 6 || *r.Total.Value != 6 {
		t.Fatal(r)
	}
	for i, entry := range batch.Reads {
		if entry.Index != i {
			t.Fatal(entry)
		}
		if want := map[int]string{1: "LEGACY_REF_UNVERSIONED", 2: "PERMISSION_DENIED", 3: "INVALID_ARGUMENT"}[i]; want != "" {
			if entry.Status != "error" || entry.Data != nil || entry.Error == nil || entry.Error.Code != want {
				t.Fatalf("index %d: %+v", i, entry)
			}
		} else if entry.Status != "ok" || entry.Data.Ref != refs[i] || entry.Error != nil {
			t.Fatal(entry)
		}
	}
	if batch.Reads[0].Data.Freshness != "historical" || !strings.Contains(batch.Reads[0].Data.Text, "旧版") {
		t.Fatal(batch.Reads[0].Data)
	}
	r = run(t, e, "files.read", core.Request{Refs: []string{a, b}, MaxChars: 3})
	batch = r.Data.(core.ReadBatch)
	if !r.Coverage.ExecutionPartial || !r.Coverage.DisplayTruncated || batch.CharsUsed != 3 || batch.Reads[0].Data.Text != "甲乙🙂" || *batch.Reads[0].Data.NextOffset != 3 || batch.Reads[0].Status != "truncated" || batch.Reads[1].Status != "budget_exhausted" || batch.Reads[1].Data != nil {
		t.Fatal(core.JSON(r))
	}
	must(t, s.Withdraw(ctx, "demo", "a.md"))
	r = run(t, e, "files.read", core.Request{Refs: []string{a, b}})
	batch = r.Data.(core.ReadBatch)
	if batch.Reads[0].Error.Code != "REF_WITHDRAWN" || batch.Reads[0].Data != nil || batch.Reads[1].Status != "ok" {
		t.Fatal(batch)
	}
}

func TestSourceBatchLocalFreshnessAndContextBudget(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "doc.md")
	must(t, os.WriteFile(file, []byte(sixChunkSplitDoc()), 0600))
	e := &core.Engine{Mode: "local", Repo: &adapters.Local{Root: root, KB: "demo", Origin: "batch-local", CacheDir: t.TempDir()}}
	hit := run(t, e, "search.keyword", core.Request{Q: "KEEP2"}).Items[0]
	req := core.Request{Refs: []string{hit.Ref}, ContextLines: 3, MaxChars: 1000}
	got := run(t, e, "files.read", req).Data.(core.ReadBatch)
	data := got.Reads[0].Data
	if data.Window == nil || got.CharsUsed != utf8.RuneCountInString(data.Text+data.Window.Text) {
		t.Fatal(got)
	}
	req.MaxChars = data.Length + 1
	r := run(t, e, "files.read", req)
	first := r.Data.(core.ReadBatch).Reads[0]
	if first.Data.Window != nil || !first.ContextOmitted || !r.Coverage.DisplayTruncated || first.Status != "truncated" {
		t.Fatal(first)
	}
	must(t, os.WriteFile(file, []byte("changed"), 0600))
	r = run(t, e, "files.read", req)
	if err := r.Data.(core.ReadBatch).Reads[0].Error; err == nil || err.Code != "SCOPE_CHANGED" {
		t.Fatal(r.Data)
	}
}

type withdrawalDuringRead struct {
	core.Repository
	epoch int64
}

func (r *withdrawalDuringRead) Epoch(context.Context) (int64, error) { return r.epoch, nil }
func (r *withdrawalDuringRead) Read(ctx context.Context, ref core.Ref) (core.Document, *core.Chunk, string, error) {
	r.epoch++
	return r.Repository.Read(ctx, ref)
}

func TestSourceBatchWithdrawalDuringRead(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "a.md", "secret fixture")
	ref := run(t, e, "files.tree", core.Request{}).Items[0].Ref
	e.Repo = &withdrawalDuringRead{Repository: s}
	r, err := e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Refs: []string{ref}}, "tester")
	code(t, err, "VIEW_INVALIDATED")
	if r.Data != nil {
		t.Fatal("invalidated batch retained content")
	}
}

func graphBatch(t *testing.T, r core.Response) core.ReadBatch {
	t.Helper()
	data, ok := r.Data.(map[string]any)
	if !ok {
		t.Fatal("missing page evidence")
	}
	batch, ok := data["evidence"].(core.ReadBatch)
	if !ok {
		t.Fatal(data)
	}
	return batch
}

func TestGraphEvidenceEachHopFrozenPagesAndScope(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "one.md", "# One\n[[A]] --feeds--> [[B]]\n")
	pub(t, s, "two.md", "# Two\n[[B]] --feeds--> [[C]]\n")
	req := core.Request{FromID: "A", ToID: "C", Direction: "out", IncludeEvidence: true}
	path := run(t, e, "graph.path", req)
	batch := graphBatch(t, path)
	if len(batch.Reads) != 2 || len(path.Items[0].Edges) != 2 {
		t.Fatal(path)
	}
	for _, edge := range path.Items[0].Edges {
		if edge.EvidenceIndex == nil {
			t.Fatalf("no index: %+v", edge)
		}
		d := batch.Reads[*edge.EvidenceIndex].Data
		if d.Path != edge.Path || d.Edition != edge.Edition || !strings.Contains(d.Text, edge.Evidence) {
			t.Fatal(d)
		}
	}
	old := run(t, e, "files.read", core.Request{Ref: path.Items[0].Ref}).Data.(core.Item)
	if old.Edges[0].EvidenceIndex != nil {
		t.Fatal("page-only evidence index was cached")
	}
	req = core.Request{Name: "A", Direction: "out", IncludeEvidence: true, Limit: 1}
	first := run(t, e, "graph.neighbors", req)
	if graphBatch(t, first).Reads[0].Data.Path != "one.md" || first.NextCursor == "" {
		t.Fatal(first)
	}
	pub(t, s, "two.md", "# Replacement\n[[B]] --feeds--> [[D]]")
	second := run(t, e, "results.page", core.Request{Cursor: first.NextCursor, ResultID: first.ResultID, Limit: 1})
	got := graphBatch(t, second).Reads[0].Data
	if got.Path != "two.md" || got.Freshness != "historical" || !strings.Contains(got.Text, "[[C]]") || *second.Items[0].Edges[0].EvidenceIndex != 0 {
		t.Fatal(got)
	}
	scope := run(t, e, "files.tree", core.Request{Filters: []core.Filter{{Field: "path", Op: "eq", Value: "one.md"}}})
	req.Within = scope.Handle
	req.Limit = 10
	scoped := run(t, e, "graph.neighbors", req)
	if scoped.Returned != 1 || len(graphBatch(t, scoped).Reads) != 1 || strings.Contains(core.JSON(scoped), "two.md") {
		t.Fatal(scoped)
	}
	req.IncludeEvidence = false
	if plain := run(t, e, "graph.neighbors", req); plain.Data != nil || plain.Items[0].Edges[0].EvidenceIndex != nil {
		t.Fatal(plain)
	}
}

func TestGraphEvidenceDedupAndLimit(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "joint.md", "[[A]] --feeds--> [[B]]\n[[A]] --feeds--> [[C]]\n")
	q := core.Request{Name: "A", Direction: "out", IncludeEvidence: true, Limit: 100}
	r := run(t, e, "graph.neighbors", q)
	if r.Returned != 2 || len(graphBatch(t, r).Reads) != 1 || *r.Items[0].Edges[0].EvidenceIndex != *r.Items[1].Edges[0].EvidenceIndex {
		t.Fatal(r)
	}
	for i := 0; i < 32; i++ {
		pub(t, s, fmt.Sprintf("d%d.md", i), fmt.Sprintf("[[A]] --feeds--> [[D%d]]", i))
	}
	r = run(t, e, "graph.neighbors", q)
	b := graphBatch(t, r)
	if len(b.Reads) != 32 || b.Omitted != 1 || !r.Coverage.ExecutionPartial || !r.Coverage.DisplayTruncated {
		t.Fatal(b)
	}
	q.MaxChars = 4
	r = run(t, e, "graph.neighbors", q)
	if b = graphBatch(t, r); b.CharsUsed != 4 || b.Reads[0].Status != "truncated" || b.Reads[1].Status != "budget_exhausted" {
		t.Fatal(b)
	}
}

func TestSourceBatchDirectReadsOnlySelectedPoints(t *testing.T) {
	e, _, f := direct8(t, 8)
	hits := run(t, e, "search.semantic", core.Request{Q: "needle", Limit: 3})
	f.mu.Lock()
	f.requests = nil
	f.fullReads = 0
	f.mu.Unlock()
	req := core.Request{Refs: []string{hits.Items[1].Ref, hits.Items[0].Ref}}
	batch := run(t, e, "files.read", req).Data.(core.ReadBatch)
	if f.fullReads != 2 || len(batch.Reads) != 2 || batch.Reads[0].Data.Path != hits.Items[1].Path || batch.Reads[1].Data.Path != hits.Items[0].Path {
		t.Fatal(batch)
	}
	for _, call := range f.requests {
		if endpoint := call["path"].(string); strings.HasSuffix(endpoint, "/scroll") || strings.HasSuffix(endpoint, "/embeddings") {
			t.Fatal(endpoint)
		}
	}
	f.mu.Lock()
	f.points = map[string]map[string]any{}
	f.mu.Unlock()
	r := run(t, e, "files.read", req)
	if !r.Coverage.ExecutionPartial || r.Data.(core.ReadBatch).Reads[0].Error.Code != "REF_GONE" {
		t.Fatal(r)
	}
}
