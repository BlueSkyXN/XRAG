package tests

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/internal/cli"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

// The MCP tool list matches what the selected mode and knowledge bases can run.

func toolNames(t *testing.T, result map[string]any) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	for _, item := range result["tools"].([]any) {
		names[item.(map[string]any)["name"].(string)] = true
	}
	return names
}

func stdioToolNames(t *testing.T, args []string) map[string]bool {
	t.Helper()
	input := filepath.Join(t.TempDir(), "input.jsonl")
	must(t, os.WriteFile(input, append(rpc9("tools/list", map[string]any{}), '\n'), 0600))
	in, err := os.Open(input)
	must(t, err)
	defer in.Close()
	previous := os.Stdin
	os.Stdin = in
	defer func() { os.Stdin = previous }()
	var out, errout bytes.Buffer
	must(t, cli.Main(append(args, "mcp"), &out, &errout))
	return toolNames(t, object(t, out.Bytes())["result"].(map[string]any))
}

// A knowledge-base embedding makes search_semantic visible over HTTP and stdio even
// when a build plugin is missing and no server-wide embedding is configured.
func TestMCPListsSemanticSearchFromQueryCapability(t *testing.T) {
	h := productSetup(t)
	setopts(t, h.s, store.KBSettings{ParserPlugin: "parser-missing", Providers: &adapters.Config{Embedding: &adapters.Endpoint{URL: "http://127.0.0.1:1", Model: "fixture", Dimension: 2}}})
	n, _, body := postMCP9(t, h.url+"/mcp", h.key, rpc9("tools/list", map[string]any{}), "application/json")
	if n != 200 || !toolNames(t, object(t, body)["result"].(map[string]any))["search_semantic"] {
		t.Fatalf("HTTP MCP must list search_semantic: %d %s", n, body)
	}
	n, _, body = postMCP9(t, h.url+"/mcp", h.key, rpc9("tools/call", map[string]any{"name": "kb_discover", "arguments": map[string]any{}}), "application/json")
	if n != 200 || object(t, body)["result"].(map[string]any)["structuredContent"].(map[string]any)["data"].(map[string]any)["semantic"] != true {
		t.Fatalf("kb_discover must report semantic search: %d %s", n, body)
	}
	if !stdioToolNames(t, imageCLI(t, h))["search_semantic"] {
		t.Fatal("stdio MCP must list search_semantic for a knowledge-base embedding")
	}
}

// Direct mode reads chunks only, so files_tree and files_grep are not listed.
func TestMCPDirectModeOmitsWholeFileTools(t *testing.T) {
	config := filepath.Join(t.TempDir(), "client.json")
	must(t, os.WriteFile(config, []byte(`{"default_profile":"d","profiles":{"d":{"profile_id":"d","type":"direct","default_kbs":["demo"],"origin_id":"o","physical_collection":"demo","qdrant":{"url":"http://127.0.0.1:1"}}}}`), 0600))
	names := stdioToolNames(t, []string{"--config", config, "--profile", "d"})
	if !names["search_keyword"] || !names["files_read"] || names["files_tree"] || names["files_grep"] {
		t.Fatalf("direct MCP tools: %v", names)
	}
}
