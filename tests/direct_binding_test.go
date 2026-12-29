package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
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
