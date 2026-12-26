package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/server"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

// B2 Step 2 tests: prove query assembly is separated from build assembly,
// queries do not depend on missing build-time plugins (parsers/OCR/extractors),
// App.Execute can run purely on read-only QueryAssembler without a Builder,
// and build diagnostics (/v1/system, Builder.Capabilities, build jobs) still
// detect and report missing build plugins accurately.
func TestB2Step2QueryAssemblyDecoupledFromBuildPlugins(t *testing.T) {
	var embedCalls atomic.Int32
	var rerankCalls atomic.Int32
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/embeddings"):
			embedCalls.Add(1)
			_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}],"usage":{"prompt_tokens":2,"total_tokens":2}}`))
		case strings.HasSuffix(r.URL.Path, "/rerank"):
			rerankCalls.Add(1)
			var rr struct {
				Documents []string `json:"documents"`
			}
			_ = json.NewDecoder(r.Body).Decode(&rr)
			results := make([]map[string]any, 0, len(rr.Documents))
			for i := range rr.Documents {
				results = append(results, map[string]any{"index": i, "relevance_score": float64(len(rr.Documents)-i) / float64(len(rr.Documents)+1)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results, "usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 1}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer modelSrv.Close()

	s, _ := setup(t)
	pub(t, s, "manual/ocr-case.md", "# 故障说明\n\nE203 表示日志写入队列已满，需要清理积压。")

	epEmbed := adapters.Endpoint{URL: modelSrv.URL, Model: "sim-embed", Dimension: 2, Revision: "v1"}
	epRerank := adapters.Endpoint{URL: modelSrv.URL, Model: "sim-rerank"}

	// First build vectors while plugins are clean so semantic projection exists.
	cleanBuilder := &build.Builder{
		Store:  s,
		Config: adapters.Config{Embedding: &epEmbed, Rerank: &epRerank},
	}
	jVec := claim(t, s, "build", map[string]any{"mode": "vectors_only"})
	cleanBuilder.Execute(ctx, jVec)
	embedCalls.Store(0)
	rerankCalls.Store(0)

	// Now configure missing build-time parser (e.g. OCR) and extractor plugins on KB settings.
	setopts(t, s, store.KBSettings{
		ParserPlugin: "ocr-parser-missing",
		Graph:        adapters.GraphOptions{Plugin: "extractor-missing"},
		Providers:    &adapters.Config{Embedding: &epEmbed, Rerank: &epRerank},
	})

	b := &build.Builder{Store: s}
	key, err := s.CreateKey(ctx, "b2-step2-admin", "admin", []string{"demo"})
	must(t, err)
	app := server.New(s, b, nil)
	ts := httptest.NewServer(app)
	defer ts.Close()

	// 1. Server HTTP queries (+ask with semantic & rerank, search.keyword, kb.discover) succeed despite missing build plugins.
	askBody := []byte(`{"kbs":["demo"],"q":"E203 队列","rerank":true,"limit":5}`)
	req, err := http.NewRequest("POST", ts.URL+"/v1/ask", strings.NewReader(string(askBody)))
	must(t, err)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	httpResp, err := http.DefaultClient.Do(req)
	must(t, err)
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP /v1/ask blocked by missing build plugin: status=%d", httpResp.StatusCode)
	}
	var askRes core.Response
	must(t, json.NewDecoder(httpResp.Body).Decode(&askRes))
	if askRes.Returned != 1 || askRes.Strategy["rerank"] != true || embedCalls.Load() != 1 || rerankCalls.Load() != 1 {
		t.Fatalf("unexpected HTTP /v1/ask result: ret=%d strat=%+v embed=%d rerank=%d", askRes.Returned, askRes.Strategy, embedCalls.Load(), rerankCalls.Load())
	}

	// 2. HTTP MCP ask & kb_discover succeed despite missing build plugins.
	mcpAsk := mcpToolStructured(t, runHTTPMCPCall(t, ts.URL, key, "ask", map[string]any{"kbs": []string{"demo"}, "q": "E203", "semantic": false}))
	if int(mcpAsk["returned"].(float64)) != 1 {
		t.Fatalf("HTTP MCP ask failed with missing build plugins: %+v", mcpAsk)
	}

	// 3. Read-only server.App wired ONLY with QueryAssembler (Builder == nil) still executes queries cleanly.
	readOnlyApp := &server.App{
		Store: s,
		Query: &build.QueryAssembler{Store: s},
	}
	principal, err := s.Authenticate(ctx, key)
	must(t, err)
	roRes, err := readOnlyApp.Execute(ctx, principal, "+ask", []byte(`{"kbs":["demo"],"q":"E203","semantic":false}`))
	must(t, err)
	roResp := roRes.(core.Response)
	if roResp.Returned != 1 || roResp.Items[0].Path != "manual/ocr-case.md" {
		t.Fatalf("read-only App without Builder failed to query: %+v", roResp)
	}

	// 4. Build diagnostics (/v1/system, Builder.Capabilities, build job) STILL detect and report missing build plugins!
	sysReq, err := http.NewRequest("GET", ts.URL+"/v1/system", nil)
	must(t, err)
	sysReq.Header.Set("Authorization", "Bearer "+key)
	sysResp, err := http.DefaultClient.Do(sysReq)
	must(t, err)
	defer sysResp.Body.Close()
	var sysData map[string]any
	must(t, json.NewDecoder(sysResp.Body).Decode(&sysData))
	demoDiag := sysData["by_kb"].(map[string]any)["demo"].(map[string]any)
	cfgErr, _ := demoDiag["configuration_error"].(string)
	if !strings.Contains(cfgErr, "parser plugin not found") {
		t.Fatalf("/v1/system must still report missing parser plugin in by_kb.demo.configuration_error, got %+v", demoDiag)
	}
	if demoDiag["embedding"] != true || demoDiag["rerank"] != true {
		t.Fatalf("build diagnostics hid working query capabilities: %+v", demoDiag)
	}

	if _, err := b.Capabilities(ctx, "demo"); err == nil || core.AsError(err).Code != "CAPABILITY_UNAVAILABLE" {
		t.Fatalf("Builder.Capabilities must report CAPABILITY_UNAVAILABLE, got %v", err)
	}

	jBuild := claim(t, s, "build", map[string]any{"mode": "incremental"})
	b.Execute(ctx, jBuild)
	job, err := s.Job(ctx, jBuild.ID)
	must(t, err)
	if job.State != "failed" || !strings.Contains(job.Error, "parser plugin not found") {
		t.Fatalf("build job must fail with missing parser plugin diagnostic: %+v", job)
	}
}
