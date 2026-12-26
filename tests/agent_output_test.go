package tests

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/cli"
	"github.com/BlueSkyXN/XRAG/internal/server"
)

func cliQuery(t *testing.T, base []string, args ...string) []byte {
	t.Helper()
	var out, errOut bytes.Buffer
	must(t, cli.Main(append(append([]string{}, base...), args...), &out, &errOut))
	return out.Bytes()
}

func checkedMCP(t *testing.T, rpc map[string]any) map[string]any {
	t.Helper()
	sc := mcpToolStructured(t, rpc)
	content := rpc["result"].(map[string]any)["content"].([]any)[0].(map[string]any)
	var body map[string]any
	must(t, json.Unmarshal([]byte(content["text"].(string)), &body))
	if !reflect.DeepEqual(sc, body) {
		t.Fatal("MCP structuredContent and content disagree")
	}
	return sc
}

func TestCLITableContinuation(t *testing.T) {
	root := t.TempDir()
	must(t, os.WriteFile(filepath.Join(root, "a.md"), []byte("前一行\nE203\n后一行\n"), 0600))
	must(t, os.WriteFile(filepath.Join(root, "b.md"), []byte("E203"), 0600))
	base := []string{"--config", filepath.Join(t.TempDir(), "client.json"), "--local", root, "--kb", "demo"}
	field := func(table, name string) string {
		t.Helper()
		for _, line := range strings.Split(table, "\n") {
			if value, ok := strings.CutPrefix(line, name+": "); ok && value != "" {
				return value
			}
		}
		t.Fatalf("missing %s in table: %s", name, table)
		return ""
	}
	first := string(cliQuery(t, base, "search", "keyword", "E203", "--limit", "1", "--format", "table"))
	page := object(t, cliQuery(t, base, "results", "page", "--result", field(first, "result_id"), "--cursor", field(first, "next_cursor")))
	if page["returned"] != float64(1) || page["next_cursor"] != nil {
		t.Fatal("cannot continue to final page from table", page)
	}
	read := string(cliQuery(t, base, "files", "read", "--path", "a.md", "--length", "3", "--format", "table"))
	next := object(t, cliQuery(t, base, "files", "read", "--ref", field(read, "ref"), "--offset", field(read, "next_offset")))
	if next["data"].(map[string]any)["text"] != "\nE203\n后一行\n" {
		t.Fatal("cannot continue reading from table", next)
	}
	matches := object(t, cliQuery(t, base, "files", "grep", "E203"))
	ref := matches["items"].([]any)[0].(map[string]any)["ref"].(string)
	window := string(cliQuery(t, base, "files", "read", "--ref", ref, "--data", `{"context_lines":1}`, "--format", "table"))
	if !strings.Contains(window, "L1–3: 前一行\nE203\n后一行") || strings.Contains(window, "next_offset:") {
		t.Fatal("incorrect source window", window)
	}
}

func TestAgentCompactAcrossEntryPoints(t *testing.T) {
	s, _ := setup(t)
	pub(t, s, "a.md", sixChunkDoc("EXAMPLE"))
	pub(t, s, "b.md", "EXAMPLE last")
	key, err := s.CreateKey(ctx, "agent-output", "reader", []string{"demo"})
	must(t, err)
	principal, err := s.Authenticate(ctx, key)
	must(t, err)
	app := server.New(s, &build.Builder{Store: s}, nil)
	ts := httptest.NewServer(app)
	defer ts.Close()
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	must(t, os.WriteFile(keyFile, []byte(key), 0600))
	base := []string{"--config", filepath.Join(dir, "profile.json"), "--kb", "demo", "--server", ts.URL, "--key-file", keyFile}
	args := map[string]any{"q": "EXAMPLE", "kbs": []string{"demo"}, "limit": 1, "compact": true, "count_by": "files", "per_file": 1}
	responses := []map[string]any{
		checkedMCP(t, runHTTPMCPCall(t, ts.URL, key, "search_keyword", args)),
		checkedMCP(t, runStdioMCPCall(t, base, "search_keyword", args)),
		object(t, cliQuery(t, base, "search", "keyword", "EXAMPLE", "--limit", "1", "--count-by", "files", "--compact", "--data", `{"per_file":1}`)),
	}
	for _, v := range responses {
		var r core.Response
		must(t, json.Unmarshal([]byte(core.JSON(v)), &r))
		if v["matched_chunks"] != float64(7) || r.Total.Unit != "files" || *r.Total.Value != 2 || r.SavedScope == nil || r.SavedScope.Members != 2 || r.SavedScope.Basis != "candidate" || r.SavedScope.Unit != "chunks" || r.Handle == "" || r.SummaryRef == "" || r.NextCursor == "" {
			t.Fatal(r)
		}
		it := r.Items[0]
		if it.Text == "" || it.Edition == "" || it.Ref == "" || it.ChunkID != "" || it.FileHash != "" || it.Path == "" || len(r.Trace) > 0 {
			t.Fatal(it)
		}
		record, err := s.Queries(ctx, principal, r.QueryID)
		must(t, err)
		if len(record) != 1 || record[0].Response.Items[0].ChunkID == "" || record[0].Response.Strategy["by_kb"] == nil || record[0].Response.Items[0].Text != "" {
			t.Fatal("compact query corrupted history")
		}
		full := object(t, cliQuery(t, base, "results", "page", "--result", r.ResultID))
		if full["items"].([]any)[0].(map[string]any)["chunk_id"] != nil && full["items"].([]any)[0].(map[string]any)["ref"] == it.Ref {
			if len(core.JSON(full)) <= len(core.JSON(v)) {
				t.Fatal("compact result was not smaller")
			}
		} else {
			t.Fatal("compact query altered frozen page")
		}
		next := checkedMCP(t, runHTTPMCPCall(t, ts.URL, key, "results_page", map[string]any{"result_id": r.ResultID, "cursor": r.NextCursor, "compact": true}))
		if next["items"].([]any)[0].(map[string]any)["chunk_id"] != nil || !reflect.DeepEqual(next["saved_scope"], v["saved_scope"]) {
			t.Fatal("scope or compact page lost")
		}
	}
	args["trace"] = true
	traced := checkedMCP(t, runHTTPMCPCall(t, ts.URL, key, "search_keyword", args))
	if traced["trace"] == nil || traced["strategy"].(map[string]any)["by_kb"] == nil {
		t.Fatal("trace should retain diagnostics")
	}
	if c := mcpToolErrorCode(t, runHTTPMCPCall(t, ts.URL, key, "search_keyword", map[string]any{"q": "x", "count_by": "events"})); c != "INVALID_ARGUMENT" {
		t.Fatal(c)
	}
}

func TestAgentBatchAndEvidenceTransports(t *testing.T) {
	s, _ := setup(t)
	pub(t, s, "a.md", "[[A]] --uses--> [[B]]")
	pub(t, s, "b.md", "[[B]] --uses--> [[C]]")
	key, err := s.CreateKey(ctx, "read-sources", "reader", []string{"demo"})
	must(t, err)
	ts := httptest.NewServer(server.New(s, &build.Builder{Store: s}, nil))
	defer ts.Close()
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	must(t, os.WriteFile(keyFile, []byte(key), 0600))
	base := []string{"--config", filepath.Join(dir, "client.json"), "--server", ts.URL, "--key-file", keyFile, "--kb", "demo"}
	args := map[string]any{"from_id": "A", "to_id": "C", "include_evidence": true, "compact": true}
	paths := []map[string]any{
		checkedMCP(t, runHTTPMCPCall(t, ts.URL, key, "graph_path", args)),
		checkedMCP(t, runStdioMCPCall(t, base, "graph_path", args)),
		object(t, cliQuery(t, base, "graph", "path", "--from", "A", "--to", "C", "--include-evidence", "--compact")),
	}
	for _, p := range paths {
		evidence := p["data"].(map[string]any)["evidence"].(map[string]any)["reads"].([]any)
		if len(evidence) != 2 {
			t.Fatal(p)
		}
	}
	refs := paths[0]["items"].([]any)[0].(map[string]any)["support_refs"].([]any)
	batch := map[string]any{"refs": refs, "compact": true}
	for _, r := range []map[string]any{
		checkedMCP(t, runHTTPMCPCall(t, ts.URL, key, "files_read", batch)),
		checkedMCP(t, runStdioMCPCall(t, base, "files_read", batch)),
		object(t, cliQuery(t, base, "files", "read", refs[0].(string), refs[1].(string), "--compact")),
	} {
		reads := r["data"].(map[string]any)["reads"].([]any)
		if len(reads) != 2 {
			t.Fatal(r)
		}
		for i, row := range reads {
			item := row.(map[string]any)
			if item["status"] != "ok" || item["data"].(map[string]any)["ref"] != refs[i] {
				t.Fatal(row)
			}
		}
	}
	table := string(cliQuery(t, base, "files", "read", refs[0].(string), "invalid", "--format", "table"))
	if !strings.Contains(table, "[1] ok") || !strings.Contains(table, "[2] error") || !strings.Contains(table, "--uses-->") || !strings.Contains(table, "requested 2 references") || strings.Contains(table, "returned 0") {
		t.Fatal(table)
	}
	graph := string(cliQuery(t, base, "graph", "path", "--from", "A", "--to", "C", "--include-evidence", "--format", "table"))
	if !strings.Contains(graph, "A --uses--> B [") || !strings.Contains(graph, "[2] ok") {
		t.Fatal(graph)
	}
	short := string(cliQuery(t, base, "graph", "path", "--from", "A", "--to", "C", "--include-evidence", "--max-chars", "2", "--format", "table"))
	if !strings.Contains(short, "source characters: 2") || !strings.Contains(short, "[2] budget_exhausted") || !strings.Contains(short, refs[1].(string)) {
		t.Fatal("unread source cannot be retried from the table", short)
	}
}

func TestAgentCompactLocalStdioDefaultAndOverride(t *testing.T) {
	root := t.TempDir()
	must(t, os.WriteFile(filepath.Join(root, "a.md"), []byte(sixChunkDoc("LOCALTEST")), 0600))
	base := []string{"--config", filepath.Join(t.TempDir(), "client.json"), "--local", root, "--compact"}
	traced := checkedMCP(t, runStdioMCPCall(t, base, "search_keyword", map[string]any{"q": "LOCALTEST", "trace": true, "limit": 1}))
	if traced["trace"] == nil || traced["items"].([]any)[0].(map[string]any)["chunk_id"] == nil {
		t.Fatal("trace must override session compact output")
	}
	page := checkedMCP(t, runStdioMCPCall(t, base, "results_page", map[string]any{"result_id": traced["result_id"], "cursor": traced["next_cursor"]}))
	if page["trace"] != nil || page["items"].([]any)[0].(map[string]any)["chunk_id"] != nil {
		t.Fatal("the original query's trace must not override a compact page request")
	}
	for _, tc := range []struct {
		request  map[string]any
		wantFull bool
	}{
		{map[string]any{"q": "LOCALTEST", "count_by": "files"}, false},
		{map[string]any{"q": "LOCALTEST", "count_by": "files", "compact": false}, true},
	} {
		r := checkedMCP(t, runStdioMCPCall(t, base, "search_keyword", tc.request))
		it := r["items"].([]any)[0].(map[string]any)
		if (it["chunk_id"] != nil) != tc.wantFull || r["matched_chunks"] != float64(6) {
			t.Fatal(it)
		}
	}
}
