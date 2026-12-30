package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
)

func TestDirectSnapshotChecksEveryQdrantPoint(t *testing.T) {
	for _, field := range []string{"kb", "physical_collection", "origin_id", "chunk_id", "file_hash"} {
		t.Run(field, func(t *testing.T) {
			_, d, f := direct8(t, 2)
			for _, p := range f.points {
				p[field] = "foreign"
				if field == "origin_id" || field == "file_hash" {
					delete(p, field)
				}
				break
			}
			view, err := d.Snapshot(ctx, []string{"demo"})
			code(t, err, "REF_ORIGIN_MISMATCH")
			if len(view.Documents) != 0 {
				t.Fatal("invalid snapshot returned some documents")
			}
		})
	}
	_, d, _ := direct8(t, 2)
	view, err := d.Snapshot(ctx, []string{"demo"})
	must(t, err)
	if len(view.Documents) != 2 || view.Origin != "origin8" {
		t.Fatal("valid binding lost documents")
	}
}

func TestNeo4jDirectChecksMetadataRows(t *testing.T) {
	chunk := core.Chunk{ID: "a", KB: "demo", Path: "a.md", FileHash: "hash", Edition: "e", Text: "unexpected"}
	for _, tc := range []struct {
		name string
		rows []core.Chunk
		want string
	}{
		{"ok", []core.Chunk{chunk}, ""},
		{"other-kb", []core.Chunk{{ID: "a", KB: "other", Path: "a.md", FileHash: "hash", Edition: "e"}}, "REF_IDENTITY_MISMATCH"},
		{"missing-edition", []core.Chunk{{ID: "a", KB: "demo", Path: "a.md", FileHash: "hash"}}, "REF_IDENTITY_MISMATCH"},
		{"duplicate", []core.Chunk{chunk, chunk}, "REF_IDENTITY_MISMATCH"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rows := [][]core.Chunk{}
				for _, c := range tc.rows {
					rows = append(rows, []core.Chunk{c})
				}
				w.WriteHeader(http.StatusAccepted)
				json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"values": rows}})
			}))
			defer server.Close()
			n := &adapters.Neo4j{Config: adapters.NeoConfig{URL: server.URL, Database: "neo4j"}, Origin: "origin"}
			d := &adapters.Direct{KB: "demo", Origin: "origin", Neo: n}
			view, err := d.QueryView(ctx, []string{"demo"}, nil, false)
			chunks, readErr := n.ChunksByID(ctx, "demo", []string{"a", "b"})
			if tc.want == "" {
				must(t, err)
				must(t, readErr)
				if len(view.Documents) != 1 || len(chunks) != 1 || !chunks[0].TextMissing || chunks[0].Text != "" || view.Documents[0].Chunks[0].Text != "" {
					t.Fatal("expected one metadata-only graph chunk")
				}
				return
			}
			code(t, err, tc.want)
			code(t, readErr, tc.want)
			if len(view.Documents) != 0 || len(chunks) != 0 {
				t.Fatal("mixed graph result must not escape validation")
			}
		})
	}
}

func TestDirectQdrantRejectsRepeatedPages(t *testing.T) {
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, count := range []int{0, 1} {
		_, d, f := direct8(t, count)
		f.repeat = true
		_, err := d.Snapshot(bounded, []string{"demo"})
		code(t, err, "BACKEND_UNAVAILABLE")
		_, err = d.Lexical(bounded, core.View{}, "needle")
		code(t, err, "BACKEND_UNAVAILABLE")
		if bounded.Err() != nil {
			t.Fatal("repeated pages must stop before reaching the request deadline")
		}
	}
}

func TestDirectNeo4jRejectsDifferentAuthority(t *testing.T) {
	d := &adapters.Direct{KB: "demo", Origin: "first", Neo: &adapters.Neo4j{Origin: "other"}}
	_, err := d.Snapshot(ctx, []string{"demo"})
	code(t, err, "REF_ORIGIN_MISMATCH")
}

func TestDirectScrollFollowsOffsetsAndRejectsCycles(t *testing.T) {
	for _, mode := range []string{"complete", "cycle", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Offset string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				var id string
				var next any
				switch req.Offset {
				case "":
					id, next = "a", "second"
				case "second":
					id, next = "b", "third"
				case "third":
					id = "c"
					if mode == "cycle" {
						next = "second"
					} else if mode == "incomplete" {
						fmt.Fprint(w, `{"result":{"next_page_offset":null}}`)
						return
					}
				default:
					t.Errorf("unexpected offset %q", req.Offset)
					return
				}
				payload := map[string]any{
					"origin_id": "o", "physical_collection": "collection", "kb": "demo",
					"path": "a.md", "chunk_id": id, "edition_id": "e", "file_hash": "f",
				}
				points := []any{map[string]any{"id": id, "payload": payload}}
				json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": points, "next_page_offset": next}})
			}))
			defer srv.Close()
			q := &adapters.Qdrant{Endpoint: adapters.Endpoint{URL: srv.URL}}
			bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			chunks, origin, err := q.Scroll(bounded, "collection")
			if bounded.Err() != nil {
				t.Fatal("unexpected scroll timeout")
			}
			if mode == "complete" {
				must(t, err)
				if origin != "o" || len(chunks) != 3 || chunks[2].ID != "c" {
					t.Fatal("missing page")
				}
			} else {
				code(t, err, "BACKEND_UNAVAILABLE")
				if len(chunks) > 0 {
					t.Fatal("partial page result")
				}
			}
		})
	}
}

func TestDirectRejectsMismatchedSavedEvidence(t *testing.T) {
	_, d, _ := direct8(t, 2)
	v, err := d.QueryView(ctx, []string{"demo"}, nil, false)
	must(t, err)
	item := core.ChunkItem(v.Documents[0].Chunks[0], v.Origin)
	ref := decode(t, item.Ref)
	wrong := ref
	wrong.ChunkID = v.Documents[1].Chunks[0].ID
	item.Ref = core.EncodeRef(wrong)
	items, err := d.HydrateItems(ctx, []core.Item{item})
	code(t, err, "REF_IDENTITY_MISMATCH")
	if len(items) != 0 {
		t.Fatal("text associated with another chunk reference")
	}
	wrong = ref
	wrong.Generation = "another-model"
	for _, refs := range [][]core.Ref{{wrong}, {wrong, ref}} {
		got, err := d.ViewFromReferences(ctx, refs)
		code(t, err, "REF_IDENTITY_MISMATCH")
		if len(got.Documents) != 0 {
			t.Fatal("scope accepted stale model generation")
		}
	}
	legacy := ref
	legacy.Generation = ""
	got, err := d.ViewFromReferences(ctx, []core.Ref{legacy, ref, ref})
	must(t, err)
	if len(got.Documents) != 1 || got.Documents[0].Chunks[0].ID != ref.ChunkID {
		t.Fatal("compatible duplicate references should resolve to one point")
	}
}

func TestDirectLateIdentityMismatchDiscardsPartialView(t *testing.T) {
	_, d, f := direct8(t, 2)
	var ids []string
	for id := range f.points {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	f.points[ids[1]]["physical_collection"] = "other"
	got, err := d.QueryView(ctx, []string{"demo"}, nil, false)
	code(t, err, "REF_ORIGIN_MISMATCH")
	if len(got.Documents) != 0 {
		t.Fatal("compact view retained earlier points")
	}
	selection, err := d.SelectIndex(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "needle"}, 10)
	code(t, err, "REF_ORIGIN_MISMATCH")
	if len(selection.Items) != 0 {
		t.Fatal("native selection retained earlier points")
	}
}

func TestDirectScrollPreservesLargeOffset(t *testing.T) {
	const offset = "9007199254740993"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Offset json.RawMessage }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.Offset == nil {
			fmt.Fprintf(w, `{"result":{"points":[{"id":"a"}],"next_page_offset":%s}}`, offset)
			return
		}
		if string(req.Offset) != offset {
			t.Errorf("offset changed to %s", req.Offset)
		}
		fmt.Fprint(w, `{"result":{"points":[{"id":"b"}],"next_page_offset":null}}`)
	}))
	defer server.Close()
	d := adapters.Direct{KB: "demo", Origin: "o", Collection: "test", Q: &adapters.Qdrant{
		Endpoint: adapters.Endpoint{URL: server.URL}, Origin: "o"}}
	got, err := d.Lexical(ctx, core.View{}, "needle")
	must(t, err)
	if len(got) != 2 || got[1].ID != "b" {
		t.Fatal(got)
	}
}

func TestDirectSavedScopesKeepGenerationAcrossRoutes(t *testing.T) {
	for _, action := range []string{"search.keyword", "search.semantic", "+ask"} {
		t.Run(action, func(t *testing.T) {
			e, d, f := direct8(t, 2)
			first := run(t, e, action, core.Request{Q: "needle", Limit: 1, SaveScope: "required"})
			second := run(t, e, action, core.Request{Q: "needle", Within: first.Handle, SaveScope: "required"})
			filtered := run(t, e, action, core.Request{Q: "needle", SaveScope: "required",
				Filters: []core.Filter{{Field: "path", Op: "prefix", Value: "file-000.md"}}})
			if first.Handle == "" || second.Handle == "" || filtered.Handle == "" || filtered.Returned != 1 {
				t.Fatal("expected three saved scopes and one prefix match")
			}
			legacy := decode(t, first.Items[0].Ref)
			if legacy.Generation == "" {
				t.Fatal("new result reference lost its generation")
			}
			legacy.Generation = ""
			f.mu.Lock()
			for _, point := range f.points {
				point["generation"] = "another-generation"
			}
			f.mu.Unlock()
			for _, scope := range []struct{ name, handle string }{
				{"initial", first.Handle}, {"within", second.Handle}, {"prefix", filtered.Handle},
			} {
				t.Run(scope.name, func(t *testing.T) {
					out, err := e.Run(ctx, "search.keyword", core.Request{
						Kbs: []string{"demo"}, Q: "needle", Within: scope.handle,
					}, "tester")
					code(t, err, "REF_IDENTITY_MISMATCH")
					if len(out.Items) != 0 {
						t.Fatal("stale scope returned new text")
					}
				})
			}
			_, _, _, err := d.Read(ctx, decode(t, first.Items[0].Ref))
			code(t, err, "REF_IDENTITY_MISMATCH")
			_, c, _, err := d.Read(ctx, legacy)
			must(t, err)
			if c == nil || c.ID != legacy.ChunkID {
				t.Fatal("old references without a generation must still identify their original chunk")
			}
		})
	}
}

func TestDirectSemanticChecksPointGeneration(t *testing.T) {
	for _, generation := range []string{"", "different-model"} {
		for _, prefix := range []bool{false, true} {
			t.Run(fmt.Sprintf("generation=%s/prefix=%v", generation, prefix), func(t *testing.T) {
				e, _, f := direct8(t, 1)
				for _, point := range f.points {
					point["generation"] = generation
				}
				q := core.Request{Kbs: []string{"demo"}, Q: "needle"}
				if prefix {
					q.Filters = []core.Filter{{Field: "path", Op: "prefix", Value: "file-000.md"}}
				}
				got, err := e.Run(ctx, "search.semantic", q, "tester")
				code(t, err, "MODEL_MISMATCH")
				if len(got.Items) > 0 || got.Handle != "" {
					t.Fatal("mismatched vector query issued results")
				}
			})
		}
	}
}

func TestDirectReissuingLegacyScopePinsCurrentGeneration(t *testing.T) {
	e, d, f := direct8(t, 1)
	initial := run(t, e, "search.keyword", core.Request{Q: "needle", SaveScope: "required"})
	cached, err := d.GetCache(ctx, initial.Handle)
	must(t, err)
	var scope struct {
		Refs  []core.Ref `json:"refs"`
		IDs   []string   `json:"ids"`
		Basis string     `json:"basis"`
	}
	must(t, json.Unmarshal(cached.Data, &scope))
	if len(scope.Refs) != 1 {
		t.Fatal("expected one saved chunk")
	}
	scope.Refs[0].Generation = ""
	cached.Data = json.RawMessage(core.JSON(scope))
	legacy := core.ID("h_")
	must(t, d.PutCache(ctx, legacy, cached))
	current := run(t, e, "search.keyword", core.Request{Q: "needle", Within: legacy, SaveScope: "required"})
	if current.Returned != 1 || current.Handle == "" {
		t.Fatal("legacy scope was not usable")
	}
	f.mu.Lock()
	f.points[scope.Refs[0].ChunkID]["generation"] = "changed"
	f.mu.Unlock()
	_, err = e.Run(ctx, "search.keyword", core.Request{Kbs: []string{"demo"}, Q: "needle", Within: current.Handle}, "tester")
	code(t, err, "REF_IDENTITY_MISMATCH")
}

func TestDirectScopedSemanticValidatesReturnedIDs(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"valid", ""}, {"outside", "BACKEND_FILTER_MISMATCH"}, {"duplicate", "BACKEND_UNAVAILABLE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, d, f := direct8(t, 2)
			ids := map[string]string{}
			for id, row := range f.points {
				ids[row["path"].(string)] = id
			}
			points := []map[string]any{{"id": ids["file-000.md"], "score": 1}}
			if tc.name == "outside" {
				points = append(points, map[string]any{"id": ids["file-001.md"], "score": 0.5})
			} else if tc.name == "duplicate" {
				points = append(points, points[0])
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/points/query") {
					json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": points}})
					return
				}
				f.serve(w, r)
			}))
			defer srv.Close()
			d.Q.Endpoint.URL = srv.URL
			got, err := e.Run(ctx, "search.semantic", core.Request{Kbs: []string{"demo"}, Q: "needle",
				Filters: []core.Filter{{Field: "path", Op: "prefix", Value: "file-000.md"}}}, "tester")
			if tc.want == "" {
				must(t, err)
				if got.Returned != 1 || got.Items[0].Path != "file-000.md" {
					t.Fatal("legitimate scoped hit missing")
				}
			} else {
				code(t, err, tc.want)
				if got.Returned != 0 || got.Handle != "" {
					t.Fatal("malformed semantic response retained a hit")
				}
			}
		})
	}
}

func TestQdrantQueryDistinguishesEmptyFromMissingPoints(t *testing.T) {
	for _, tc := range []struct{ name, reply string }{
		{"missing-result", `{}`},
		{"missing-points", `{"result":{}}`},
		{"null-points", `{"result":{"points":null}}`},
		{"empty", `{"result":{"points":[]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, d, f := direct8(t, 1)
			f.desc["lexical_schema"] = core.LexicalSchema
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/points/query") {
					fmt.Fprint(w, tc.reply)
					return
				}
				f.serve(w, r)
			}))
			defer srv.Close()
			d.Q.Endpoint.URL = srv.URL
			for _, route := range []string{"native", "scoped", "sparse"} {
				t.Run(route, func(t *testing.T) {
					action := "search.semantic"
					q := core.Request{Kbs: []string{"demo"}, Q: "needle"}
					if route == "scoped" {
						q.Filters = []core.Filter{{Field: "path", Op: "prefix", Value: "file-000.md"}}
					} else if route == "sparse" {
						off := false
						action, q.Semantic = "+ask", &off
					}
					result, err := e.Run(ctx, action, q, "tester")
					if tc.name == "empty" {
						must(t, err)
					} else {
						code(t, err, "BACKEND_UNAVAILABLE")
					}
					if result.Returned != 0 || result.Handle != "" {
						t.Fatal("unexpected result or scope")
					}
				})
			}
		})
	}
}
