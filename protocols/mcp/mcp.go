// Package mcp implements the explicitly advertised MCP operations.
// HTTP transport and resource-server authorization are separate from core operations.
package mcp

import (
	"context"
	"encoding/json"
	"github.com/BlueSkyXN/XRAG/contracts"
	"github.com/BlueSkyXN/XRAG/core"
	"strings"
)

type Executor func(context.Context, string, []byte) (any, error)
type Server struct {
	Execute    Executor
	AllowWrite bool
	AllowTasks bool
	AllowImage bool
	Semantic   bool
	External   bool
	Graph      bool
	// ChunksOnly hides operations that require whole files (direct mode).
	ChunksOnly bool
	// 旧 Server 未声明笔记、文件统计和区间过滤时，stdio 不对外承诺这些能力。
	LegacyQueries bool
	Toolsets   string
	// Assets enables static usage resources, reference reads and retrieval prompts.
	Assets bool
}
type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// MCP 只用 outputSchema 校验成功响应。错误走 content，工具列表不重复声明错误体。
func (s Server) querySchemas(action contracts.Action) (map[string]any, map[string]any) {
	chunksOnly := s.ChunksOnly
	input, output := contracts.Input(action), contracts.Output()
	delete(input, "title")
	delete(output, "title")
	props := output["properties"].(map[string]any)
	delete(props, "failure")
	if (action.Action != "search.keyword" && action.Action != "results.page") || chunksOnly {
		delete(props, "matched_chunks")
	}
	if action.Action == "kb.discover" || action.Action == "handles.describe" || action.Action == "files.read" || action.Action == "data.aggregate" {
		delete(props, "handle")
		delete(props, "saved_scope")
		if action.Action != "data.aggregate" {
			delete(props, "summary_ref")
		}
		delete(output, "dependentRequired")
	}
	if chunksOnly && action.Action == "search.keyword" {
		delete(input["properties"].(map[string]any), "count_by")
	}
	if chunksOnly || s.LegacyQueries {
		if filters, ok := input["properties"].(map[string]any)["filters"].(map[string]any); ok {
			op := filters["items"].(map[string]any)["properties"].(map[string]any)["op"].(map[string]any)
			op["enum"] = []any{"eq", "in", "prefix"}
			op["description"] = "eq 等于，in 等于数组中任一值，prefix 仅用于 path。"
		}
	}
	return input, output
}

// 清单与实际调用共用可用性检查。单次调用无需重新组装所有工具的 Schema。
func (s Server) available(a contracts.Action) bool {
	groups := s.Toolsets
	if groups == "" {
		groups = "core"
	}
	if !strings.Contains(","+groups+",", ","+a.Group+",") {
		return false
	}
	switch {
	case a.Group == "write":
		return s.AllowWrite
	case a.Group == "research":
		return s.AllowTasks
	case a.Action == "image.describe":
		return s.AllowImage
	case a.Action == "search.semantic":
		return s.Semantic
	case a.Action == "search.external":
		return s.External
	case strings.HasPrefix(a.Action, "graph.") || a.Action == "+context":
		return s.Graph
	case a.Action == "search.notes" || a.Action == "data.aggregate":
		return !s.ChunksOnly && !s.LegacyQueries
	case a.Action == "files.tree" || a.Action == "files.grep":
		return !s.ChunksOnly
	}
	return true
}

func (s Server) Tools() []map[string]any {
	ts := []map[string]any{}
	for _, a := range contracts.All {
		if !s.available(a) {
			continue
		}
		var input, output map[string]any
		if a.Action == "image.describe" {
			input, output = contracts.Input(a), contracts.ImageOutput()
		} else {
			input, output = s.querySchemas(a)
		}
		ts = append(ts, map[string]any{"name": a.Tool, "description": a.Description, "inputSchema": input, "outputSchema": output, "annotations": map[string]any{"readOnlyHint": true, "openWorldHint": true}})
	}
	for _, a := range contracts.WriteActions {
		if s.available(a) {
			ts = append(ts, map[string]any{"name": a.Tool, "description": a.Description, "inputSchema": contracts.Input(a), "outputSchema": contracts.WriteOutput(a), "annotations": map[string]any{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": false}})
		}
	}
	for _, a := range contracts.TaskActions {
		if s.available(a) {
			ts = append(ts, map[string]any{"name": a.Tool, "description": a.Description, "inputSchema": contracts.Input(a), "outputSchema": contracts.TaskOutput(a), "annotations": map[string]any{"readOnlyHint": a.Action == "task.status", "destructiveHint": false, "openWorldHint": true}})
		}
	}
	return ts
}
func (s Server) Handle(ctx context.Context, b []byte) any {
	r, err := parseRequest(b)
	if err != nil {
		return err
	}
	if r.Method == "" || len(r.ID) == 0 {
		return nil
	}
	out := map[string]any{"jsonrpc": "2.0", "id": r.ID}
	rpcerr := func(code int, msg string) any {
		out["error"] = map[string]any{"code": code, "message": msg}
		return out
	}
	switch r.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(r.Params) > 0 && json.Unmarshal(r.Params, &p) != nil {
			return rpcerr(-32602, "invalid initialization parameters")
		}
		version := negotiate(p.ProtocolVersion)
		caps := map[string]any{"tools": map[string]any{}}
		if s.Assets {
			caps["resources"] = map[string]any{}
			caps["prompts"] = map[string]any{}
		}
		out["result"] = map[string]any{"protocolVersion": version, "serverInfo": map[string]any{"name": "xrag", "version": core.Version}, "capabilities": caps, "instructions": "Use kb_discover when the KB, fields or capabilities are unclear. For shorter query results request compact=true. Use saved_scope to check a handle before passing it as within. Read pinned sources with files_read, continue with results_page. On Server/local, count files with search_keyword(count_by=files). Research jobs persist after disconnect. Resources and prompts grant no privileges."}

	case "ping":
		out["result"] = map[string]any{}
	case "tools/list":
		if err := noCursor(r.Params); err != nil {
			return rpcerr(-32602, err.Error())
		}
		out["result"] = map[string]any{"tools": s.Tools()}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(r.Params, &p) != nil {
			return rpcerr(-32602, "invalid call parameters")
		}
		a, ok := contracts.Find(p.Name)
		if !ok && s.AllowWrite {
			a, ok = contracts.FindWrite(p.Name)
		}
		if !ok && s.AllowTasks {
			a, ok = contracts.FindTask(p.Name)
		}
		if !ok {
			return rpcerr(-32602, "unknown tool")
		}
		if p.Name != a.Tool || !s.available(a) {
			return rpcerr(-32602, "tool unavailable in selected toolsets")
		}
		if len(p.Arguments) == 0 {
			p.Arguments = []byte(`{}`)
		}
		if s.Execute == nil {
			return rpcerr(-32603, "tool executor unavailable")
		}
		v, e := s.Execute(ctx, a.Action, p.Arguments)
		if e != nil {
			// outputSchema describes successful results and clients validate any structuredContent
			// against it, so an error travels only as JSON text.
			v = map[string]any{"error": core.AsError(e)}
			out["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": core.JSON(v)}}, "isError": true}
			return out
		}
		out["result"] = map[string]any{"content": []any{map[string]any{"type": "text", "text": core.JSON(v)}}, "structuredContent": v, "isError": false}
	case "resources/list", "resources/templates/list", "resources/read", "prompts/list", "prompts/get":
		if !s.Assets {
			return rpcerr(-32601, "method not advertised")
		}
		value, code, err := s.asset(ctx, r.Method, r.Params)
		if err != nil {
			return rpcerr(code, err.Error())
		}
		out["result"] = value
	default:
		return rpcerr(-32601, "method not supported")
	}
	return out
}
