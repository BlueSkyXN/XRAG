package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

// 在服务端实际接收请求的地方计数，避免把结果裁剪误判为没有外发。
type targetedPeer struct {
	config       adapters.ExternalConfig
	search, read atomic.Int32
	filtered     atomic.Bool
}

func newTargetedPeer(t *testing.T, id, kind string) *targetedPeer {
	t.Helper()
	peer := &targetedPeer{}
	kb := "upstream-" + id
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req core.Request
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&req) != nil || !slices.Equal(req.Kbs, []string{kb}) || req.External != nil || req.ExternalProviders != nil {
			t.Error("peer received an unexpected request, local scope or external selector")
			http.Error(w, "invalid request", 400)
			return
		}
		switch r.URL.Path {
		case "/v1/ask":
			peer.search.Add(1)
			peer.filtered.Store(len(req.Filters) == 1 && req.Filters[0].Field == "path" && req.Filters[0].Op == "eq" && req.Filters[0].Value == "guide.md")
			items := []core.Item{}
			for _, label := range []string{"first", "second"} {
				items = append(items, core.Item{KB: kb, Path: id + ".md", Text: id + " " + label, Ref: id + "-" + label})
			}
			json.NewEncoder(w).Encode(core.Response{Items: items})
		case "/v1/files/read":
			peer.read.Add(1)
			if req.Ref != id+"-second" {
				t.Error("reader did not use the selected upstream reference")
			}
			json.NewEncoder(w).Encode(core.Response{Data: map[string]any{"text": id + " read", "ref": req.Ref}})
		default:
			t.Errorf("unexpected route for %s", id)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	peer.config = adapters.ExternalConfig{ID: id, Kind: kind, URL: ts.URL, Kbs: []string{kb}}
	return peer
}

func targetedRequest(t *testing.T, h productTest, key, path string, args map[string]any, status int, code string) map[string]any {
	t.Helper()
	n, b := h.request(t, "POST", "/v1/"+path, args, key)
	obj := object(t, b)
	err, _ := obj["error"].(map[string]any)
	if n != status || (code != "" && err["code"] != code) {
		t.Fatalf("%s: expected %d %s, got %d %v", path, status, code, n, err["code"])
	}
	return obj
}

func TestTargetedExternalRejectsDifferentIdentitiesBeforeQuery(t *testing.T) {
	h := productSetup(t)
	must(t, h.s.CreateKB(ctx, "other", "Other"))
	peer := newTargetedPeer(t, "shared", "")
	for _, kb := range []string{"demo", "other"} {
		cfg := peer.config
		cfg.Key = "env:TEST_KEY_" + kb
		t.Setenv("TEST_KEY_"+kb, "test-only")
		_, err := h.s.SetKBSettings(ctx, kb, store.KBSettings{Providers: &adapters.Config{External: []adapters.ExternalConfig{cfg}}}, 0)
		must(t, err)
	}
	for _, kbs := range [][]string{{"demo", "other"}, {"other", "demo"}} {
		targetedRequest(t, h, h.key, "search/external", map[string]any{
			"q": "E203", "kbs": kbs, "external_providers": []string{"shared"},
		}, 409, "VERSION_CONFLICT")
	}
	if peer.search.Load() != 0 {
		t.Fatal("selected one of two different upstream identities")
	}
}

func TestTargetedExternalDiscoveryAndPreflight(t *testing.T) {
	h := productSetup(t)
	must(t, h.s.CreateKB(ctx, "other", "Other"))
	reader, err := h.s.CreateKey(ctx, "scoped", "reader", []string{"demo"})
	must(t, err)
	peer, graph := newTargetedPeer(t, "peer", ""), newTargetedPeer(t, "graph", "graphrag")
	var nativeCalls atomic.Int32
	native := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nativeCalls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/api/v1/knowledge-bases/upstream-wiki/hybrid-search" || r.Header.Get("X-API-Key") != "synthetic-token" {
			t.Error("unexpected WeKnora target or authentication")
		}
		json.NewEncoder(w).Encode(map[string]any{"success": true, "data": []any{}})
	}))
	defer native.Close()
	t.Setenv("TEST_TARGETED_WK", "synthetic-token")
	wk := adapters.ExternalConfig{ID: "wiki", Kind: "weknora", URL: native.URL, Kbs: []string{"upstream-wiki"}, Key: "env:TEST_TARGETED_WK"}
	off := wk
	off.ID, off.Disabled = "off", true
	models := newCountedModelServers(t, false)
	ep := &adapters.Endpoint{URL: models.embedURL, Model: "test", Dimension: 2}
	pubInKB(t, h.s, "demo", "guide.md", "E203", ep, []float64{1, 0})
	setopts(t, h.s, store.KBSettings{Providers: &adapters.Config{Embedding: ep, External: []adapters.ExternalConfig{peer.config, graph.config, wk, off}}})
	alt := graph.config
	alt.ID = "wiki"
	private := peer.config
	private.ID = "private"
	_, err = h.s.SetKBSettings(ctx, "other", store.KBSettings{Providers: &adapters.Config{External: []adapters.ExternalConfig{alt, private}}}, 0)
	must(t, err)

	discover := func(key string) map[string]any {
		t.Helper()
		res := targetedRequest(t, h, key, "discover", map[string]any{}, 200, "")
		for _, privateValue := range []string{"TEST_TARGETED_WK", "synthetic-token", "upstream-", native.URL, peer.config.URL, graph.config.URL, models.embedURL} {
			if strings.Contains(core.JSON(res), privateValue) {
				t.Fatal("discovery leaked a backend or credential")
			}
		}
		return res["data"].(map[string]any)["by_kb"].(map[string]any)
	}
	check := func(info map[string]any, kb string, want map[string]string) {
		t.Helper()
		entry := info[kb].(map[string]any)
		providers := entry["external_providers"].([]any)
		got := map[string]string{}
		for _, v := range providers {
			p := v.(map[string]any)
			if len(p) != 2 {
				t.Fatal("provider metadata should only expose id and kind")
			}
			got[p["id"].(string)] = p["kind"].(string)
		}
		if len(providers) != len(want) || core.JSON(got) != core.JSON(want) {
			t.Fatalf("unexpected provider bindings for %s: %v", kb, got)
		}
	}
	scoped := discover(reader)
	if len(scoped) != 1 || scoped["other"] != nil {
		t.Fatal("discover exceeded reader scope")
	}
	check(scoped, "demo", map[string]string{"peer": "xrag", "wiki": "weknora", "graph": "graphrag"})
	all := discover(h.key)
	check(all, "other", map[string]string{"wiki": "graphrag", "private": "xrag"})
	if all["demo"].(map[string]any)["vector_backend"] != "sqlite" || all["other"].(map[string]any)["vector_backend"] != "none" {
		t.Fatal("lost per-KB backend information")
	}

	both := []string{"demo", "other"}
	targetedRequest(t, h, reader, "search/external", map[string]any{"q": "E203", "kbs": both, "external_providers": []string{"private"}}, 403, "PERMISSION_DENIED")
	filter := []core.Filter{{Field: "path", Op: "eq", Value: "guide.md"}}
	for _, tc := range []struct {
		path   string
		args   map[string]any
		status int
		code   string
	}{
		{"ask", map[string]any{"external_providers": []string{"peer"}}, 400, "INVALID_ARGUMENT"},
		{"ask", map[string]any{"external": false, "external_providers": []string{"peer"}}, 400, "INVALID_ARGUMENT"},
		{"search/external", map[string]any{"external_providers": nil}, 400, "INVALID_ARGUMENT"},
		{"search/external", map[string]any{"external_providers": []string{"not/valid"}}, 400, "INVALID_ARGUMENT"},
		{"search/external", map[string]any{"external_providers": []string{}}, 400, "INVALID_ARGUMENT"},
		{"search/external", map[string]any{"external_providers": []string{"peer", "peer"}}, 400, "INVALID_ARGUMENT"},
		{"search/external", map[string]any{"external_providers": []string{"peer", "missing"}}, 422, "CAPABILITY_UNAVAILABLE"},
		{"search/external", map[string]any{"external_providers": []string{"off"}}, 422, "CAPABILITY_UNAVAILABLE"},
		{"search/external", map[string]any{"external_providers": []string{"private"}}, 422, "CAPABILITY_UNAVAILABLE"},
		{"search/external", map[string]any{"kbs": both, "external_providers": []string{"wiki"}}, 409, "VERSION_CONFLICT"},
		{"search/external", map[string]any{"kbs": both}, 409, "VERSION_CONFLICT"},
		{"ask", map[string]any{"external": true, "semantic": true, "external_providers": []string{"peer", "missing"}}, 422, "CAPABILITY_UNAVAILABLE"},
		{"ask", map[string]any{"external": true, "semantic": true, "external_providers": []string{"peer", "wiki"}, "filters": filter}, 422, "FILTER_UNSUPPORTED"},
		{"search/external", map[string]any{"external_providers": []string{"peer", "graph"}, "filters": filter}, 422, "FILTER_UNSUPPORTED"},
	} {
		tc.args["q"] = "E203"
		if tc.args["kbs"] == nil {
			tc.args["kbs"] = []string{"demo"}
		}
		targetedRequest(t, h, h.key, tc.path, tc.args, tc.status, tc.code)
	}
	if models.embedCalls.Load() != 0 || peer.search.Load() != 0 || graph.search.Load() != 0 || nativeCalls.Load() != 0 {
		t.Fatal("discovery or rejected selection sent a query upstream")
	}
	// 未选中的同名服务冲突不影响查询，支持过滤的 peer 应收到完整条件。
	targetedRequest(t, h, h.key, "search/external", map[string]any{"q": "E203", "kbs": both, "external_providers": []string{"peer"}, "filters": filter}, 200, "")
	if peer.search.Load() != 1 || !peer.filtered.Load() || graph.search.Load() != 0 || nativeCalls.Load() != 0 {
		t.Fatal("unselected providers affected the filtered query")
	}
	// 选定服务零命中时，不能自动扩展到其他服务。
	empty := targetedRequest(t, h, reader, "search/external", map[string]any{"q": "E203", "external_providers": []string{"wiki"}}, 200, "")
	if empty["returned"] != float64(0) || nativeCalls.Load() != 1 || peer.search.Load() != 1 || graph.search.Load() != 0 {
		t.Fatal("an empty selected result widened the query")
	}
}

func TestTargetedExternalSelectionPageAndRead(t *testing.T) {
	h := productSetup(t)
	pub(t, h.s, "guide.md", "E203")
	peer, graph := newTargetedPeer(t, "peer", ""), newTargetedPeer(t, "graph", "graphrag")
	p := &adapters.Config{External: []adapters.ExternalConfig{peer.config, graph.config}}
	setopts(t, h.s, store.KBSettings{Providers: p})
	ask := func(path string, args map[string]any) map[string]any {
		t.Helper()
		return targetedRequest(t, h, h.key, path, args, 200, "")
	}
	checkCalls := func(a, b, reads int32) {
		t.Helper()
		if peer.search.Load() != a || graph.search.Load() != b || graph.read.Load() != reads || peer.read.Load() != 0 {
			t.Fatalf("unexpected peer/graph calls: %d/%d searches, %d/%d reads", peer.search.Load(), graph.search.Load(), peer.read.Load(), graph.read.Load())
		}
	}
	ask("ask", map[string]any{"q": "E203"})
	checkCalls(0, 0, 0)
	res := ask("search/external", map[string]any{"q": "E203", "external_providers": []string{"graph"}, "limit": 1, "compact": true})
	checkCalls(0, 1, 0)
	if res["returned"] != float64(1) || res["next_cursor"] == nil {
		t.Fatal("missing first page or cursor")
	}
	page := ask("results/page", map[string]any{"result_id": res["result_id"], "cursor": res["next_cursor"]})
	checkCalls(0, 1, 0)
	item := page["items"].([]any)[0].(map[string]any)
	external := item["external"].(map[string]any)
	if item["text"] != "graph second" || page["next_cursor"] != nil || external["provider"] != "graph" || external["kind"] != "graphrag" || external["binding_kb"] != "demo" {
		t.Fatal("page lost its selected binding")
	}
	otherKey, err := h.s.CreateKey(ctx, "second", "reader", []string{"demo"})
	must(t, err)
	targetedRequest(t, h, otherKey, "files/read", map[string]any{"ref": item["ref"]}, 403, "PERMISSION_DENIED")
	read := ask("files/read", map[string]any{"ref": item["ref"]})["data"].(map[string]any)
	if read["ref"] != item["ref"] || read["text"] != "graph read" {
		t.Fatal("wrong reading target or lost local reference")
	}
	checkCalls(0, 1, 1)
	ask("ask", map[string]any{"q": "E203", "external": true, "external_providers": []string{"peer"}})
	checkCalls(1, 1, 1)
	for _, args := range []map[string]any{{"q": "E203", "external_providers": []string{"graph", "peer"}}, {"q": "E203"}} {
		res := ask("search/external", args)
		if res["returned"] != float64(4) {
			t.Fatal("missing selected candidates")
		}
	}
	checkCalls(3, 3, 1)
	// 同一个服务被两个本地库复用时，每轮只调用一次。
	must(t, h.s.CreateKB(ctx, "other", "Other"))
	_, err = h.s.SetKBSettings(ctx, "other", store.KBSettings{Providers: p}, 0)
	must(t, err)
	ask("search/external", map[string]any{"q": "E203", "kbs": []string{"demo", "other"}, "external_providers": []string{"graph"}})
	checkCalls(3, 4, 1)
	p.External[1].Disabled = true
	setopts(t, h.s, store.KBSettings{Providers: p})
	targetedRequest(t, h, h.key, "files/read", map[string]any{"ref": item["ref"], "kbs": []string{"demo", "other"}}, 409, "REF_ORIGIN_MISMATCH")
	checkCalls(3, 4, 1)
}

func TestScheduledAskPerFileAcrossPeers(t *testing.T) {
	var peers []adapters.ExternalConfig
	for _, id := range []string{"one", "two", "three", "four"} {
		up := productSetup(t)
		pub(t, up.s, "shared.md", "E203 报警 "+id)
		key, err := up.s.CreateKey(ctx, "peer", "reader", []string{"demo"})
		must(t, err)
		t.Setenv("XRAG_TEST_PEER_"+id, key)
		peers = append(peers, adapters.ExternalConfig{ID: id, URL: up.url, Kbs: []string{"demo"}, Key: "env:XRAG_TEST_PEER_" + id})
	}
	for _, tc := range []struct {
		name, local    string
		peers, perFile int
	}{
		{"two_peers", "local.md", 2, 1},
		{"default_limit", "local.md", 4, 0},
		{"local_same_path", "shared.md", 1, 1},
		{"different_paths", "local.md", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := productSetup(t)
			doc := pub(t, h.s, tc.local, "# 本地手册\nＥ２０３ 本地定义。")
			setopts(t, h.s, store.KBSettings{Providers: &adapters.Config{External: peers}})
			var ids []string
			for _, peer := range peers[:tc.peers] {
				ids = append(ids, peer.ID)
			}
			q := core.Request{Kbs: []string{"demo"}, Q: "E203", Semantic: boolP(false), External: boolP(true), ExternalProviders: ids, PerFile: tc.perFile}
			ask := func() core.Response {
				t.Helper()
				status, body := h.request(t, "POST", "/v1/ask", q, h.key)
				if status != http.StatusOK {
					t.Fatalf("+ask 返回 %d", status)
				}
				var r core.Response
				must(t, json.Unmarshal(body, &r))
				return r
			}
			base := ask()
			if base.Returned != tc.peers {
				t.Fatalf("首轮应保留 %d 个来源，实际 %d", tc.peers, base.Returned)
			}
			q.Schedule = boolP(true)
			got := ask()
			rep, ok := core.ExtractScheduleReport(got.Strategy)
			if !ok || rep.StopReason != core.ScheduleStopCompleted || rep.FallbackToBaseline || rep.CallsUsed != 1 || rep.AddedCandidates != 1 || got.Returned != tc.peers+1 {
				t.Fatalf("编号补查未保留本地定义：stop=%s detail=%q added=%d returned=%d", rep.StopReason, rep.StopDetail, rep.AddedCandidates, got.Returned)
			}
			for i, id := range ids {
				it := got.Items[i]
				if it.External == nil || it.External.Provider != id || it.External.BindingKB != "demo" || it.External.Revision != peers[i].Revision() || it.Path != "shared.md" || it.Text != base.Items[i].Text {
					t.Fatalf("来源 %s 的首轮命中或绑定发生变化", id)
				}
				read := targetedRequest(t, h, h.key, "files/read", map[string]any{"ref": it.Ref}, 200, "")["data"].(map[string]any)
				if read["text"] != "E203 报警 "+id || read["ref"] != it.Ref {
					t.Fatalf("未回读到来源 %s 的原文", id)
				}
			}
			local := got.Items[tc.peers]
			if local.External != nil || local.Path != tc.local || local.Edition != doc.Edition || local.FileHash != doc.FileHash || !strings.Contains(local.Text, "Ｅ２０３ 本地定义") {
				t.Fatal("补查结果未指向本地定义的原文件版")
			}
			read := targetedRequest(t, h, h.key, "files/read", map[string]any{"ref": local.Ref}, 200, "")["data"].(map[string]any)
			if read["edition_id"] != doc.Edition || read["text"] != local.Text {
				t.Fatal("本地补查引用未能回读同一段定义")
			}
			other, err := h.s.CreateKey(ctx, "other", "reader", []string{"demo"})
			must(t, err)
			targetedRequest(t, h, other, "files/read", map[string]any{"ref": got.Items[0].Ref}, 403, "PERMISSION_DENIED")
		})
	}
}

func TestTargetedExternalAcrossMCP(t *testing.T) {
	h := productSetup(t)
	peer, graph := newTargetedPeer(t, "peer", ""), newTargetedPeer(t, "graph", "graphrag")
	setopts(t, h.s, store.KBSettings{Providers: &adapters.Config{External: []adapters.ExternalConfig{peer.config, graph.config}}})
	base := append(imageCLI(t, h), "--toolsets", "core,external")
	for _, call := range []func(string, map[string]any) map[string]any{
		func(tool string, args map[string]any) map[string]any {
			return runHTTPMCPCall(t, h.url, h.key, tool, args)
		},
		func(tool string, args map[string]any) map[string]any { return runStdioMCPCall(t, base, tool, args) },
	} {
		info := checkedMCP(t, call("kb_discover", map[string]any{}))
		if !strings.Contains(core.JSON(info["data"]), `"kind":"graphrag"`) {
			t.Fatal("missing discovery metadata over MCP")
		}
		res := checkedMCP(t, call("search_external", map[string]any{"q": "E203", "external_providers": []string{"graph"}}))
		if res["returned"] != float64(2) || res["items"].([]any)[0].(map[string]any)["text"] != "graph first" {
			t.Fatal("target selection lost over MCP")
		}
	}
	if peer.search.Load() != 0 || graph.search.Load() != 2 {
		t.Fatal("MCP widened external selection")
	}
}
