package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func weKnoraProvider(url string) adapters.ExternalConfig {
	return adapters.ExternalConfig{Kind: "weknora", ID: "wk", URL: url, Kbs: []string{"kb-1"}, Key: "env:TEST_XRAG_WK"}
}

func TestWeKnoraConfigAndBinding(t *testing.T) {
	p := weKnoraProvider("https://upstream.example")
	parse := func(c adapters.ExternalConfig) error {
		_, err := adapters.ParseConfig([]byte(core.JSON(adapters.Config{External: []adapters.ExternalConfig{c}})))
		return err
	}
	must(t, parse(p)) // 加载不解析凭据、不访问上游。
	for _, change := range []func(*adapters.ExternalConfig){
		func(c *adapters.ExternalConfig) { c.Key = "" },
		func(c *adapters.ExternalConfig) { c.Key = "inline" },
		func(c *adapters.ExternalConfig) { c.Key = "file:" },
		func(c *adapters.ExternalConfig) { c.Key = "env: " },
		func(c *adapters.ExternalConfig) { c.Kbs = []string{"one", "two"} },
		func(c *adapters.ExternalConfig) { c.Kbs = []string{"../other"} },
		func(c *adapters.ExternalConfig) { c.AuthHeader = "Cookie" },
		func(c *adapters.ExternalConfig) { c.Kind = "unregistered" },
		func(c *adapters.ExternalConfig) { c.Kind, c.AuthHeader, c.Kbs = "graphrag", "", []string{"a", "b"} },
		func(c *adapters.ExternalConfig) { c.Kind, c.AuthHeader = "", "X-API-Key" },
	} {
		bad := p
		change(&bad)
		code(t, parse(bad), "INVALID_ARGUMENT")
	}
	legacy := p
	legacy.Kind = ""
	if legacy.Revision() != core.Hash([]any{legacy.ID, legacy.URL, legacy.Kbs}) || legacy.Revision() == p.Revision() {
		t.Fatal("legacy revision or protocol binding changed")
	}
	for _, change := range []func(*adapters.ExternalConfig){
		func(c *adapters.ExternalConfig) { c.Kind = "graphrag" },
		func(c *adapters.ExternalConfig) { c.Key = "env:OTHER" },
		func(c *adapters.ExternalConfig) { c.Kbs = []string{"another"} },
		func(c *adapters.ExternalConfig) { c.AuthHeader = "Authorization" },
		func(c *adapters.ExternalConfig) { c.Disabled = true },
	} {
		other := p
		change(&other)
		_, err := (&adapters.External{Configs: []adapters.ExternalConfig{other}}).ReadExternal(ctx, core.ExternalReference{Provider: p.ID, Revision: p.Revision()})
		code(t, err, "REF_ORIGIN_MISMATCH")
	}
}

func TestWeKnoraLiveSearchAndPinnedReadHTTP(t *testing.T) {
	h := productSetup(t)
	pub(t, h.s, "guide.md", "E203 本地")
	var calls, searches, docs atomic.Int32
	var state atomic.Value
	state.Store("")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer wk-fixture" || r.Header.Get("X-API-Key") != "" || r.URL.RawQuery != "" {
			t.Error("wrong authentication mode or extra query parameters")
		}
		chunk := func(id string) map[string]any {
			return map[string]any{"id": id, "knowledge_id": "doc-1", "knowledge_base_id": "kb-1", "content": "前🙂核对原文" + id, "chunk_type": "text"}
		}
		write := func(data any) { json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data}) }
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/knowledge-bases/kb-1/hybrid-search":
			searches.Add(1)
			var body map[string]any
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 3 || body["query_text"] != "E203" || body["match_count"] != float64(2) || body["skip_context_enrichment"] != true {
				t.Error("unexpected native search payload")
			}
			a, b := chunk("chunk-a"), chunk("chunk-b")
			a["knowledge_title"], a["score"] = "日志手册", 0.88
			write([]any{a, b})
		case "GET /api/v1/knowledge/doc-1":
			docs.Add(1)
			doc := map[string]any{"id": "doc-1", "knowledge_base_id": "kb-1", "updated_at": "2026-01-01T00:00:00Z", "parse_status": "completed", "enable_status": "enabled"}
			switch state.Load() {
			case "withdrawn":
				doc["enable_status"] = "disabled"
			case "updated":
				doc["updated_at"] = "2026-01-02T00:00:00Z"
			case "forbidden":
				http.Error(w, "wk-fixture", 403)
				return
			}
			write(doc)
		case "GET /api/v1/chunks/by-id/chunk-a", "GET /api/v1/chunks/by-id/chunk-b":
			ch := chunk(filepath.Base(r.URL.Path))
			ch["content_revision"], ch["is_enabled"] = 0, true
			switch state.Load() {
			case "revision":
				ch["content_revision"] = 1
			case "body":
				ch["content"] = "different"
			case "disabled":
				ch["is_enabled"] = false
			case "missing":
				http.NotFound(w, r)
				return
			case "wrong-doc":
				ch["knowledge_id"] = "different"
			case "second-chunk":
				if ch["id"] == "chunk-b" {
					http.Error(w, "wk-fixture", 502)
					return
				}
			}
			write(ch)
		default:
			t.Errorf("unexpected upstream route %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer up.Close()
	file := filepath.Join(t.TempDir(), "token")
	must(t, os.WriteFile(file, []byte("wk-fixture\n"), 0600))
	cfg := weKnoraProvider(up.URL)
	cfg.AuthHeader, cfg.Key = "Authorization", "file:"+file
	settings := store.KBSettings{Providers: &adapters.Config{External: []adapters.ExternalConfig{cfg}}}
	status, _ := h.request(t, "PUT", "/v1/kbs/demo/settings", map[string]any{"expected_revision": 0, "settings": settings}, h.key)
	if status != 200 {
		t.Fatalf("configure status %d", status)
	}
	reader, err := h.s.CreateKey(ctx, "wk-reader", "reader", []string{"demo"})
	must(t, err)
	request := func(path string, args map[string]any, key string, wantStatus int, wantCode string) map[string]any {
		t.Helper()
		if args["kbs"] == nil {
			args["kbs"] = []string{"demo"}
		}
		n, b := h.request(t, "POST", "/v1/"+path, args, key)
		if strings.Contains(string(b), "wk-fixture") || strings.Contains(string(b), file) {
			t.Fatal("response exposed credentials")
		}
		result := object(t, b)
		if n != wantStatus || (wantCode != "" && !strings.Contains(string(b), `"code":"`+wantCode+`"`)) {
			t.Fatalf("%s expected %d %s, got %d %v", path, wantStatus, wantCode, n, result["error"])
		}
		return result
	}
	request("ask", map[string]any{"q": "E203"}, reader, 200, "")
	request("search/external", map[string]any{"q": "E203", "filters": []any{map[string]any{"field": "path", "op": "eq", "value": "guide.md"}}}, reader, 422, "FILTER_UNSUPPORTED")
	request("search/external", map[string]any{"q": "E203", "require_complete": true}, reader, 422, "INCOMPLETE_RESULT")
	must(t, h.s.CreateKB(ctx, "other", "Other"))
	other := cfg
	other.Key = "env:OTHER_WK"
	_, err = h.s.SetKBSettings(ctx, "other", store.KBSettings{Providers: &adapters.Config{External: []adapters.ExternalConfig{other}}}, 0)
	must(t, err)
	request("search/external", map[string]any{"q": "E203", "kbs": []string{"demo", "other"}}, h.key, 409, "VERSION_CONFLICT")
	request("search/external", map[string]any{"q": "E203", "kbs": []string{"other"}}, reader, 403, "")
	if calls.Load() != 0 {
		t.Fatal("unexpected request before explicit, authorized search")
	}
	query := map[string]any{"q": "E203", "limit": 2, "max_chars": 2}
	res := request("search/external", query, reader, 200, "")
	if res["returned"] != float64(1) || res["next_cursor"] == nil || res["total"].(map[string]any)["accuracy"] != "unknown" || docs.Load() != 1 {
		t.Fatal("candidate count, deduplication or pagination mismatch")
	}
	item := res["items"].([]any)[0].(map[string]any)
	fields := item["fields"].(map[string]any)
	if item["text"] != "前🙂" || item["title"] != "日志手册" || fields["knowledge_id"] != "doc-1" || fields["knowledge_base_id"] != "kb-1" || fields["chunk_id"] != "chunk-a" || fields["content_revision"] != float64(0) || item["external"].(map[string]any)["binding_kb"] != "demo" {
		t.Fatal("lost WeKnora provenance or chunk text")
	}
	page := request("results/page", map[string]any{"cursor": res["next_cursor"], "result_id": res["result_id"]}, reader, 200, "")
	if page["items"].([]any)[0].(map[string]any)["text"] != "前🙂核对原文chunk-b" || calls.Load() != 4 {
		t.Fatal("page did not use frozen candidates")
	}
	ref := item["ref"]
	request("files/read", map[string]any{"ref": ref, "context_lines": 2}, reader, 422, "CAPABILITY_UNAVAILABLE")
	if calls.Load() != 4 {
		t.Fatal("unsupported read reached upstream")
	}
	first := request("files/read", map[string]any{"ref": ref, "offset": 1, "length": 3}, reader, 200, "")["data"].(map[string]any)
	if first["text"] != "🙂核对" || first["next_offset"] != float64(4) || first["ref"] != ref {
		t.Fatal("incorrect rune range or reference")
	}
	last := request("files/read", map[string]any{"ref": ref, "offset": first["next_offset"]}, reader, 200, "")["data"].(map[string]any)
	if last["text"] != "原文chunk-a" || last["next_offset"] != nil || searches.Load() != 1 || calls.Load() != 8 {
		t.Fatal("read was not reverified against live upstream")
	}
	for _, tc := range []struct {
		mode   string
		status int
		code   string
	}{
		{"revision", 410, "REF_GONE"}, {"body", 410, "REF_GONE"}, {"updated", 410, "REF_GONE"}, {"withdrawn", 410, "REF_WITHDRAWN"}, {"disabled", 410, "REF_WITHDRAWN"}, {"missing", 410, "REF_GONE"}, {"wrong-doc", 409, "REF_ORIGIN_MISMATCH"}, {"forbidden", 403, "PERMISSION_DENIED"},
	} {
		state.Store(tc.mode)
		bad := request("files/read", map[string]any{"ref": ref}, reader, tc.status, tc.code)
		if bad["data"] != nil {
			t.Fatal("unverified evidence returned")
		}
	}
	state.Store("second-chunk")
	bad := request("search/external", query, reader, 503, "BACKEND_UNAVAILABLE")
	if bad["items"] != nil {
		t.Fatal("partial search was delivered as success")
	}
	state.Store("")
	request("ask", map[string]any{"q": "E203", "external": true, "limit": 2}, reader, 200, "")
	if searches.Load() != 3 {
		t.Fatal("explicit combined route did not search")
	}
}

func TestWeKnoraSearchEnvelopeAndTimeout(t *testing.T) {
	t.Setenv("TEST_XRAG_WK", "fixture")
	for _, tc := range []struct {
		status     int
		body, code string
	}{
		{200, `{"success":true,"data":null}`, ""}, {200, `{"success":true,"data":[]}`, ""},
		{200, `{"success":true}`, "BACKEND_UNAVAILABLE"}, {200, `{"success":false,"data":[]}`, "BACKEND_UNAVAILABLE"},
		{200, `{"success":true,"data":[],"has_more":true}`, "INCOMPLETE_RESULT"},
		{200, `{"success":true,"data":[],"page":1,"page_size":10,"total":20}`, "INCOMPLETE_RESULT"},
		{200, `{"success":true,"data":[],"coverage":{"execution_partial":true}}`, "INCOMPLETE_RESULT"},
		{206, `{"success":true,"data":[]}`, "INCOMPLETE_RESULT"},
		{200, `{"success":true,"data":[{"id":"c","knowledge_id":"d","knowledge_base_id":"other"}]}`, "INCOMPLETE_RESULT"},
		{200, `{"success":true,"data":[{"id":"../bad","knowledge_id":"d","knowledge_base_id":"kb-1"}]}`, "INCOMPLETE_RESULT"},
		{200, `{"success":true,"data":[{"id":"c","knowledge_id":"d","knowledge_base_id":"kb-1"},{"id":"c","knowledge_id":"d","knowledge_base_id":"kb-1"}]}`, "INCOMPLETE_RESULT"},
		{0, "", "BACKEND_UNAVAILABLE"},
	} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-API-Key") != "fixture" || r.Header.Get("Authorization") != "" || !strings.HasSuffix(r.URL.Path, "/hybrid-search") {
				t.Error("bad authentication or request scope")
			}
			if tc.status == 0 {
				time.Sleep(100 * time.Millisecond)
				return
			}
			w.WriteHeader(tc.status)
			w.Write([]byte(tc.body))
		}))
		e := adapters.External{Configs: []adapters.ExternalConfig{weKnoraProvider(up.URL)}}
		timeout := time.Second
		if tc.status == 0 {
			timeout = 30 * time.Millisecond
		}
		testCtx, cancel := context.WithTimeout(ctx, timeout)
		items, err := e.SearchExternal(testCtx, core.Request{Q: "E203"})
		cancel()
		up.Close()
		if len(items) != 0 {
			t.Fatal("unexpected evidence")
		}
		if tc.code == "" {
			must(t, err)
		} else {
			code(t, err, tc.code)
		}
	}
}

func TestGraphRAGFailureIsScopedAndRedacted(t *testing.T) {
	for _, tc := range []struct {
		kind        string
		status      int
		field, want string
	}{
		{"graphrag", 422, "failure", "GRAPHRAG_INSUFFICIENT_EVIDENCE"},
		{"graphrag", 422, "error", "GRAPHRAG_INSUFFICIENT_EVIDENCE"},
		{"graphrag", 200, "failure", "GRAPHRAG_INSUFFICIENT_EVIDENCE"},
		{"", 422, "failure", "BACKEND_UNAVAILABLE"},
	} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			json.NewEncoder(w).Encode(map[string]any{tc.field: map[string]string{"code": "GRAPHRAG_INSUFFICIENT_EVIDENCE", "message": "sensitive details"}})
		}))
		p := adapters.ExternalConfig{ID: "graph", URL: up.URL, Kind: tc.kind, Kbs: []string{"one"}}
		e := adapters.External{Configs: []adapters.ExternalConfig{p}}
		_, searchErr := e.SearchExternal(ctx, core.Request{Q: "E203"})
		_, readErr := e.ReadExternal(ctx, core.ExternalReference{Provider: p.ID, Revision: p.Revision(), UpstreamRef: "ref"})
		up.Close()
		for _, err := range []error{searchErr, readErr} {
			code(t, err, tc.want)
			if strings.Contains(err.Error(), "sensitive details") {
				t.Fatal("upstream error leaked")
			}
		}
	}
}
