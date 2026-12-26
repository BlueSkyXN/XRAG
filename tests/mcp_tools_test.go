package tests

import (
	"bytes"
	"net/http"
	"net/http/httptest"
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
	names := stdioToolNames(t, []string{"--config", config, "--profile", "d", "--toolsets", "core,files,external"})
	if !names["search_keyword"] || !names["files_read"] || names["files_tree"] || names["files_grep"] || names["search_external"] {
		t.Fatalf("direct MCP tools: %v", names)
	}
}

func TestMCPExternalSearchFollowsVisibleAndDefaultKBs(t *testing.T) {
	h := productSetup(t)
	must(t, h.s.CreateKB(ctx, "other", "Other"))
	otherKey, err := h.s.CreateKey(ctx, "other-reader", "reader", []string{"other"})
	must(t, err)
	httpVisible := func(key string) bool {
		t.Helper()
		n, _, body := postMCP9(t, h.url+"/mcp", key, rpc9("tools/list", map[string]any{}), "application/json")
		if n != http.StatusOK {
			t.Fatalf("HTTP MCP tools/list status %d", n)
		}
		return toolNames(t, object(t, body)["result"].(map[string]any))["search_external"]
	}
	base := append(imageCLI(t, h), "--toolsets", "core,external")
	if httpVisible(h.key) || stdioToolNames(t, base)["search_external"] {
		t.Fatal("external search listed without a provider")
	}
	peer := productSetup(t)
	pub(t, peer.s, "peer.md", "E203")
	t.Setenv("XRAG_MCP_TEST_PEER", peer.key)
	provider := adapters.ExternalConfig{ID: "peer", URL: peer.url, Key: "env:XRAG_MCP_TEST_PEER", Kbs: []string{"demo"}, Disabled: true}
	configure := func() {
		setopts(t, h.s, store.KBSettings{Providers: &adapters.Config{External: []adapters.ExternalConfig{provider}}})
	}
	configure()
	if httpVisible(h.key) || stdioToolNames(t, base)["search_external"] {
		t.Fatal("disabled peer advertised as available")
	}
	args := map[string]any{"q": "E203", "kbs": []string{"demo"}}
	for _, rpc := range []map[string]any{runHTTPMCPCall(t, h.url, h.key, "search_external", args), runStdioMCPCall(t, base, "search_external", args)} {
		rpcError, _ := rpc["error"].(map[string]any)
		if rpcError["code"] != float64(-32602) {
			t.Fatal("hidden tool must be unavailable", rpc)
		}
	}
	provider.Disabled = false
	configure()
	if !httpVisible(h.key) || httpVisible(otherKey) || !stdioToolNames(t, base)["search_external"] || stdioToolNames(t, append(base, "--kb", "other"))["search_external"] {
		t.Fatal("external search visibility does not match selected knowledge bases")
	}
	for _, rpc := range []map[string]any{runHTTPMCPCall(t, h.url, h.key, "search_external", args), runStdioMCPCall(t, base, "search_external", args)} {
		if checkedMCP(t, rpc)["returned"] != float64(1) {
			t.Fatal("enabled peer did not return the expected match")
		}
	}
}

func TestMCPExternalSearchLocalAndLegacyServer(t *testing.T) {
	t.Setenv("XRAG_API_KEY", "")
	base := []string{"--config", filepath.Join(t.TempDir(), "client.json"), "--toolsets", "external"}
	if stdioToolNames(t, append(base, "--local", t.TempDir()))["search_external"] {
		t.Fatal("local mode cannot query an external peer")
	}
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/discover" {
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
		w.Write([]byte(`{"data":{"semantic":false}}`))
	}))
	defer legacy.Close()
	if !stdioToolNames(t, append(base, "--server", legacy.URL))["search_external"] {
		t.Fatal("legacy discovery omitted external capability, keep explicitly selected tool")
	}
}
