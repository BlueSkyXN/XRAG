package tests

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/cli"
	"github.com/BlueSkyXN/XRAG/internal/server"
)

func runStdioMCPCall(t *testing.T, cliArgs []string, tool string, arguments map[string]any) map[string]any {
	t.Helper()
	input := filepath.Join(t.TempDir(), "mcp_in.jsonl")
	msg := rpc9("tools/call", map[string]any{"name": tool, "arguments": arguments})
	must(t, os.WriteFile(input, append(msg, '\n'), 0600))
	in, err := os.Open(input)
	must(t, err)
	defer in.Close()
	prev := os.Stdin
	os.Stdin = in
	defer func() { os.Stdin = prev }()
	var out, errout bytes.Buffer
	must(t, cli.Main(append(append([]string{}, cliArgs...), "mcp"), &out, &errout))
	return object(t, bytes.TrimSpace(out.Bytes()))
}

func runHTTPMCPCall(t *testing.T, url, token, tool string, arguments map[string]any) map[string]any {
	t.Helper()
	status, _, body := postMCP9(t, url+"/mcp", token, rpc9("tools/call", map[string]any{"name": tool, "arguments": arguments}), "application/json")
	if status != http.StatusOK {
		t.Fatalf("HTTP MCP status %d: %s", status, body)
	}
	return object(t, body)
}

func mcpToolErrorCode(t *testing.T, rpcResp map[string]any) string {
	t.Helper()
	res, ok := rpcResp["result"].(map[string]any)
	if !ok {
		t.Fatalf("expected MCP tool result, got %v", rpcResp)
	}
	if res["isError"] != true {
		t.Fatalf("expected isError=true, got %v", res)
	}
	if _, hasStructured := res["structuredContent"]; hasStructured {
		t.Fatalf("error tool result must omit structuredContent: %v", res)
	}
	content := res["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	var body struct {
		Error core.Error `json:"error"`
	}
	must(t, json.Unmarshal([]byte(text), &body))
	return body.Error.Code
}

func mcpToolStructured(t *testing.T, rpcResp map[string]any) map[string]any {
	t.Helper()
	res, ok := rpcResp["result"].(map[string]any)
	if !ok || res["isError"] != false {
		t.Fatalf("expected successful MCP tool result, got %v", rpcResp)
	}
	sc, ok := res["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("expected structuredContent on success: %v", res)
	}
	return sc
}

// A2d / T06: Under the same identity & explicit kbs, CLI (json + table), HTTP MCP,
// and stdio MCP clearly distinguish error, partial success, zero matches, unknown totals,
// truncated pagination, candidate handles, and files.read data.text.
func TestA2dEntrypointsDistinguishErrorPartialZeroUnknownAndReadText(t *testing.T) {
	// Failing embedding server so +ask produces a real execution_partial=true partial success.
	badEmbed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream embedding down", http.StatusServiceUnavailable)
	}))
	defer badEmbed.Close()

	s, _ := setup(t)
	pub(t, s, "cases/c1.md", "---\nproducts: [VSU]\nyear: 2025\nstatus: done\n---\n# Case C1\n## Timeline\n三月完成整改，五月又出现一次 E203 复发。\n")
	pub(t, s, "six.md", sixChunkDoc("ENTRYTOKEN"))
	key, err := s.CreateKey(ctx, "a2d-user", "admin", []string{"demo"})
	must(t, err)
	ep := adapters.Endpoint{URL: badEmbed.URL, Model: "broken-embed", Dimension: 2, Revision: "r1"}
	b := &build.Builder{Store: s, Config: adapters.Config{Embedding: &ep}}
	app := server.New(s, b, nil)
	ts := httptest.NewServer(app)
	defer ts.Close()

	keyFile := filepath.Join(t.TempDir(), "api.key")
	must(t, os.WriteFile(keyFile, []byte(key), 0600))
	cfgFile := filepath.Join(t.TempDir(), "client.json")
	cliBase := []string{"--config", cfgFile, "--server", ts.URL, "--key-file", keyFile, "--kb", "demo"}

	runCLI := func(extra ...string) (string, error) {
		var out, errout bytes.Buffer
		err := cli.Main(append(append([]string{}, cliBase...), extra...), &out, &errout)
		return out.String(), err
	}

	// 1. ERROR state: require_complete=true on +ask -> INCOMPLETE_RESULT across CLI, HTTP MCP, stdio MCP.
	t.Run("error_state_parity", func(t *testing.T) {
		args := map[string]any{"kbs": []string{"demo"}, "q": "ENTRYTOKEN", "require_complete": true}
		_, cliErr := runCLI("+ask", "--data", core.JSON(args))
		code(t, cliErr, "INCOMPLETE_RESULT")
		if got := mcpToolErrorCode(t, runHTTPMCPCall(t, ts.URL, key, "ask", args)); got != "INCOMPLETE_RESULT" {
			t.Fatalf("HTTP MCP error code=%q", got)
		}
		if got := mcpToolErrorCode(t, runStdioMCPCall(t, cliBase, "ask", args)); got != "INCOMPLETE_RESULT" {
			t.Fatalf("stdio MCP error code=%q", got)
		}

		// Unknown filter field -> FILTER_UNSUPPORTED across all three entrypoints (not zero matches).
		badFilter := map[string]any{"kbs": []string{"demo"}, "q": "ENTRYTOKEN", "filters": []map[string]any{{"field": "fields.nonexistent", "op": "eq", "value": "x"}}}
		_, cliErr = runCLI("search", "keyword", "--data", core.JSON(badFilter))
		code(t, cliErr, "FILTER_UNSUPPORTED")
		if got := mcpToolErrorCode(t, runHTTPMCPCall(t, ts.URL, key, "search_keyword", badFilter)); got != "FILTER_UNSUPPORTED" {
			t.Fatalf("HTTP MCP bad filter=%q", got)
		}
		if got := mcpToolErrorCode(t, runStdioMCPCall(t, cliBase, "search_keyword", badFilter)); got != "FILTER_UNSUPPORTED" {
			t.Fatalf("stdio MCP bad filter=%q", got)
		}
	})

	// 2. PARTIAL SUCCESS + UNKNOWN TOTAL: +ask when semantic fails -> execution_partial=true, total.value=null.
	t.Run("partial_success_and_unknown_total", func(t *testing.T) {
		args := map[string]any{"kbs": []string{"demo"}, "q": "ENTRYTOKEN", "limit": 2}
		cliJSON, err := runCLI("+ask", "--data", core.JSON(args))
		must(t, err)
		cliObj := object(t, []byte(cliJSON))
		httpObj := mcpToolStructured(t, runHTTPMCPCall(t, ts.URL, key, "ask", args))
		stdioObj := mcpToolStructured(t, runStdioMCPCall(t, cliBase, "ask", args))

		for name, obj := range map[string]map[string]any{"cli": cliObj, "http_mcp": httpObj, "stdio_mcp": stdioObj} {
			total := obj["total"].(map[string]any)
			cov := obj["coverage"].(map[string]any)
			if total["value"] != nil || total["accuracy"] != "unknown" || total["calculation_complete"] != false {
				t.Fatalf("%s partial ask must have unknown total: %v", name, total)
			}
			if cov["execution_partial"] != true {
				t.Fatalf("%s partial ask must set execution_partial=true: %v", name, cov)
			}
			if int(obj["returned"].(float64)) != 2 {
				t.Fatalf("%s expected 2 lexical candidates: %v", name, obj["returned"])
			}
		}

		// CLI table format must visibly distinguish partial execution and unknown total + scope.
		cliTable, err := runCLI("+ask", "--format", "table", "--data", core.JSON(args))
		must(t, err)
		if !strings.Contains(cliTable, "total unknown") || !strings.Contains(cliTable, "partial") || !strings.Contains(cliTable, "scope=") {
			t.Fatalf("CLI table must show unknown total, partial flag, and scope:\n%s", cliTable)
		}
	})

	// 3. ZERO MATCHES: strict keyword zero (exact 0, no handle) vs +ask candidate zero (unknown total, no handle).
	t.Run("zero_matches_strict_vs_candidate", func(t *testing.T) {
		strictArgs := map[string]any{"kbs": []string{"demo"}, "q": "TOTALLY_ABSENT_XYZ"}
		cliJSON, err := runCLI("search", "keyword", "--data", core.JSON(strictArgs))
		must(t, err)
		cliObj := object(t, []byte(cliJSON))
		httpObj := mcpToolStructured(t, runHTTPMCPCall(t, ts.URL, key, "search_keyword", strictArgs))
		stdioObj := mcpToolStructured(t, runStdioMCPCall(t, cliBase, "search_keyword", strictArgs))

		for name, obj := range map[string]map[string]any{"cli": cliObj, "http_mcp": httpObj, "stdio_mcp": stdioObj} {
			total := obj["total"].(map[string]any)
			cov := obj["coverage"].(map[string]any)
			if total["value"] != float64(0) || total["accuracy"] != "exact" || total["calculation_complete"] != true {
				t.Fatalf("%s strict zero must be exact 0: %v", name, total)
			}
			if cov["execution_partial"] != false {
				t.Fatalf("%s strict zero must not be partial: %v", name, cov)
			}
			if h, _ := obj["handle"].(string); h != "" {
				t.Fatalf("%s zero matches must not emit handle: %q", name, h)
			}
		}

		// Candidate empty (+ask with semantic=false) -> value=null (unknown), no handle.
		candArgs := map[string]any{"kbs": []string{"demo"}, "q": "TOTALLY_ABSENT_XYZ", "semantic": false}
		cliCandJSON, err := runCLI("+ask", "--data", core.JSON(candArgs))
		must(t, err)
		cliCand := object(t, []byte(cliCandJSON))
		httpCand := mcpToolStructured(t, runHTTPMCPCall(t, ts.URL, key, "ask", candArgs))
		stdioCand := mcpToolStructured(t, runStdioMCPCall(t, cliBase, "ask", candArgs))
		for name, obj := range map[string]map[string]any{"cli": cliCand, "http_mcp": httpCand, "stdio_mcp": stdioCand} {
			total := obj["total"].(map[string]any)
			if total["value"] != nil || total["accuracy"] != "unknown" || int(obj["returned"].(float64)) != 0 {
				t.Fatalf("%s candidate empty must distinguish unknown total from exact 0: %v", name, total)
			}
			if h, _ := obj["handle"].(string); h != "" {
				t.Fatalf("%s candidate empty must not emit handle: %q", name, h)
			}
		}
	})

	// 4. SPEC §5.1 / files.read uses data.text (with returned=0) + pagination & candidate trim table output.
	t.Run("read_uses_data_text_and_pagination_table", func(t *testing.T) {
		treeArgs := map[string]any{
			"kbs": []string{"demo"},
			"filters": []map[string]any{
				{"field": "fields.products", "op": "eq", "value": "VSU"},
				{"field": "fields.year", "op": "eq", "value": 2025},
				{"field": "fields.status", "op": "eq", "value": "done"},
			},
			"save_scope":       "required",
			"require_complete": true,
		}
		treeObj := mcpToolStructured(t, runHTTPMCPCall(t, ts.URL, key, "files_tree", treeArgs))
		handle := treeObj["handle"].(string)
		kwObj := mcpToolStructured(t, runHTTPMCPCall(t, ts.URL, key, "search_keyword", map[string]any{
			"kbs":              []string{"demo"},
			"within":           handle,
			"q":                "复发",
			"require_complete": true,
		}))
		ref := kwObj["items"].([]any)[0].(map[string]any)["ref"].(string)

		readArgs := map[string]any{"kbs": []string{"demo"}, "ref": ref, "context_lines": 4}
		cliReadJSON, err := runCLI("files", "read", "--data", core.JSON(readArgs))
		must(t, err)
		cliRead := object(t, []byte(cliReadJSON))
		httpRead := mcpToolStructured(t, runHTTPMCPCall(t, ts.URL, key, "files_read", readArgs))
		stdioRead := mcpToolStructured(t, runStdioMCPCall(t, cliBase, "files_read", readArgs))
		for name, obj := range map[string]map[string]any{"cli": cliRead, "http_mcp": httpRead, "stdio_mcp": stdioRead} {
			if int(obj["returned"].(float64)) != 0 {
				t.Fatalf("%s files.read has returned=0: %v", name, obj["returned"])
			}
			data := obj["data"].(map[string]any)
			if !strings.Contains(data["text"].(string), "E203") {
				t.Fatalf("%s files.read must expose body in data.text: %v", name, data)
			}
			win := data["window"].(map[string]any)
			if !strings.Contains(win["text"].(string), "三月完成") {
				t.Fatalf("%s files.read context window missing text: %v", name, win)
			}
		}

		// CLI table for files.read must render data.text instead of empty list.
		readTable, err := runCLI("files", "read", "--format", "table", "--data", core.JSON(readArgs))
		must(t, err)
		if !strings.Contains(readTable, "E203") {
			t.Fatalf("CLI table for files.read must display data.text:\n%s", readTable)
		}

		// CLI table for truncated page shows truncated, next_cursor, and handle.
		pageTable, err := runCLI("search", "keyword", "--format", "table", "--data", core.JSON(map[string]any{
			"kbs": []string{"demo"}, "q": "ENTRYTOKEN", "limit": 1, "save_scope": "required",
		}))
		must(t, err)
		if !strings.Contains(pageTable, "total 6 chunks") || !strings.Contains(pageTable, "truncated") || !strings.Contains(pageTable, "next_cursor:") || !strings.Contains(pageTable, "handle:") {
			t.Fatalf("CLI table must show total 6, truncated, next_cursor, and handle:\n%s", pageTable)
		}
	})

	// 5. Trimmed per_file=1 candidate handle & follow-up parity across CLI, HTTP MCP, and stdio MCP.
	t.Run("trimmed_candidate_scope_parity", func(t *testing.T) {
		trimArgs := map[string]any{"kbs": []string{"demo"}, "q": "ENTRYTOKEN", "per_file": 1, "save_scope": "required"}
		cliTrimJSON, err := runCLI("search", "keyword", "--data", core.JSON(trimArgs))
		must(t, err)
		cliTrim := object(t, []byte(cliTrimJSON))
		httpTrim := mcpToolStructured(t, runHTTPMCPCall(t, ts.URL, key, "search_keyword", trimArgs))
		stdioTrim := mcpToolStructured(t, runStdioMCPCall(t, cliBase, "search_keyword", trimArgs))

		for name, obj := range map[string]map[string]any{"cli": cliTrim, "http_mcp": httpTrim, "stdio_mcp": stdioTrim} {
			total := obj["total"].(map[string]any)
			if total["value"] != float64(6) || total["scope"] != "corpus" || int(obj["returned"].(float64)) != 1 {
				t.Fatalf("%s per_file=1 raw total must stay 6 corpus with 1 returned: total=%v ret=%v", name, total, obj["returned"])
			}
		}

		// Follow-up within the HTTP MCP candidate handle via HTTP MCP, stdio MCP, and CLI (same key identity!).
		candHandle := httpTrim["handle"].(string)
		followArgs := map[string]any{"kbs": []string{"demo"}, "q": "ENTRYTOKEN", "within": candHandle}
		cliFollowJSON, err := runCLI("search", "keyword", "--data", core.JSON(followArgs))
		must(t, err)
		cliFollow := object(t, []byte(cliFollowJSON))
		httpFollow := mcpToolStructured(t, runHTTPMCPCall(t, ts.URL, key, "search_keyword", followArgs))
		stdioFollow := mcpToolStructured(t, runStdioMCPCall(t, cliBase, "search_keyword", followArgs))
		for name, obj := range map[string]map[string]any{"cli": cliFollow, "http_mcp": httpFollow, "stdio_mcp": stdioFollow} {
			total := obj["total"].(map[string]any)
			cov := obj["coverage"].(map[string]any)
			if total["value"] != float64(1) || total["scope"] != "candidate" || cov["scope_basis"] != "candidate" {
				t.Fatalf("%s candidate follow-up must report 1 chunk in candidate scope: total=%v cov=%v", name, total, cov)
			}
		}

		followTable, err := runCLI("search", "keyword", "--format", "table", "--data", core.JSON(followArgs))
		must(t, err)
		if !strings.Contains(followTable, "scope=candidate") || !strings.Contains(followTable, "total 1 chunks") {
			t.Fatalf("CLI table must show candidate scope:\n%s", followTable)
		}
	})
}
