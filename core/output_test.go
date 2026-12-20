package core

import (
	"reflect"
	"testing"
)

func TestCompactKeepsPartialAndMultiKBEnvelopes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      string
		partial     bool
		multi       bool
		wantDetails bool
	}{
		{"ordinary", ExecStatusExecuted, false, false, false},
		{"multiple", ExecStatusExecuted, false, true, true},
		{"incomplete", ExecStatusExecuted, true, false, true},
		{"failed route", ExecStatusFailed, false, false, true},
		{"unknown route", ExecStatusInsufficientRecord, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			byKB := map[string]KBExecution{"a": {KB: "a", Status: ExecStatusExecuted, Routes: []RouteExecution{{Route: "semantic", Status: tc.status, Reason: "test"}}}}
			if tc.multi {
				byKB["b"] = KBExecution{KB: "b", Status: ExecStatusExecuted}
			}
			r := Response{Action: "+ask", Items: []Item{
				{Kind: "chunk", Ref: "source", Text: "保留内容", Path: "doc.md", FileHash: "hash", Edition: "v1", ChunkID: "c", More: true},
				{Kind: "entity", EntityID: "id", Refs: []string{"e1"}},
			}, Strategy: map[string]any{"by_kb": byKB, "semantic": false, "cached_members": 2, "selected_total": 5}, Coverage: Coverage{ScopeBasis: "candidate", ExecutionPartial: tc.partial, DisplayTruncated: true}, Total: Unknown("chunks", "candidate"), SummaryRef: "summary", Handle: "h", SavedScope: &SavedScope{Basis: "candidate", Unit: "chunks", Members: 2}, NextCursor: "next", Notes: []string{"note"}}
			original := JSON(r)
			short := r.ForOutput(true)
			if JSON(r) != original || !reflect.DeepEqual(r, r.ForOutput(false)) {
				t.Fatal("modified ordinary response")
			}
			if (short.Strategy["by_kb"] != nil) != tc.wantDetails || short.Strategy["semantic"] != false || short.Strategy["selected_total"] != 5 {
				t.Fatal(short.Strategy)
			}
			if short.Items[0].FileHash != "" || short.Items[0].ChunkID != "" || !short.Items[0].More || short.Items[0].Text != "保留内容" || short.Items[0].Ref != "source" || short.Items[0].Edition != "v1" || !reflect.DeepEqual(r.Items[1], short.Items[1]) {
				t.Fatal(short.Items)
			}
			if short.Coverage != r.Coverage || short.Total != r.Total || !reflect.DeepEqual(short.SavedScope, r.SavedScope) || short.Handle != "h" || short.SummaryRef != "summary" || short.NextCursor != "next" || !reflect.DeepEqual(short.Notes, r.Notes) {
				t.Fatal("lost evidence metadata")
			}
		})
	}
}
