package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/BlueSkyXN/XRAG/contracts"
	"github.com/BlueSkyXN/XRAG/core"
)

func TestToolInvocationMatchesAdvertisedCapabilities(t *testing.T) {
	actions := append([]contracts.Action{}, contracts.All...)
	actions = append(actions, contracts.WriteActions...)
	actions = append(actions, contracts.TaskActions...)
	const groups = "core,files,utility,graph,research,write,external"
	for _, server := range []Server{
		{}, {Toolsets: "core,files", ChunksOnly: true}, {Toolsets: groups},
		{Toolsets: "research", AllowWrite: true, AllowTasks: true},
		{Toolsets: groups, Graph: true, Semantic: true, ChunksOnly: true},
		{Toolsets: groups, Graph: true, Semantic: true, AllowImage: true, AllowWrite: true, AllowTasks: true},
	} {
		called := ""
		server.Execute = func(_ context.Context, action string, _ []byte) (any, error) {
			called = action
			return map[string]any{}, nil
		}
		visible := map[string]bool{}
		for _, tool := range server.Tools() {
			name := tool["name"].(string)
			visible[name] = true
			if name == "search_keyword" {
				props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
				if (props["count_by"] != nil) == server.ChunksOnly {
					t.Fatal("file count advertised in the wrong mode")
				}
			}
		}
		for _, a := range actions {
			for _, name := range []string{a.Tool, a.Action, a.Path} {
				called = ""
				request, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name}})
				server.Handle(context.Background(), request)
				if (called != "") != visible[name] || called != "" && called != a.Action {
					t.Fatalf("toolsets %q: %s visible=%v, called %q", server.Toolsets, name, visible[name], called)
				}
			}
		}
		if (!server.AllowWrite && visible["knowledge_submit"]) || (!server.AllowTasks && visible["research_submit"]) || (!server.Semantic && visible["search_semantic"]) || (server.ChunksOnly && visible["files_tree"]) {
			t.Fatalf("unexpected capability: %v", visible)
		}
	}
}

func BenchmarkMCPReadDispatch(b *testing.B) {
	s := Server{Toolsets: "core,files,graph,utility,external", Graph: true, Semantic: true, Execute: func(context.Context, string, []byte) (any, error) { return core.Response{}, nil }}
	b.ReportAllocs()
	req := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search_keyword","arguments":{"q":"E203"}}}`)
	for i := 0; i < b.N; i++ {
		s.Handle(context.Background(), req)
	}
}
