package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

// 仅暴露原 Repository 接口，验证 local/direct 等未实现可选接口时的退路。
type strictLexicalRepo struct{ core.Repository }

func TestAskQuestionRecallAndStrictKeyword(t *testing.T) {
	s, engine := setup(t)
	body, err := os.ReadFile("../examples/docs/02-errors.md")
	must(t, err)
	pub(t, s, "manual/02-errors.md", string(body))
	query := core.Request{Q: "日志丢失怎么排查", Limit: 5, Trace: true}
	ask := run(t, engine, "+ask", query)
	if ask.Returned == 0 || ask.Items[0].Path != "manual/02-errors.md" || ask.Total.Accuracy != "unknown" {
		t.Fatalf("question recall: %+v", ask)
	}
	keyword := run(t, engine, "search.keyword", query)
	if keyword.Returned != 0 || keyword.Total.Accuracy != "exact" || *keyword.Total.Value != 0 {
		t.Fatalf("strict keyword changed: %+v", keyword)
	}
	for _, mode := range []string{"local", "direct"} {
		fallback := &core.Engine{Repo: strictLexicalRepo{s}, Mode: mode}
		if got := run(t, fallback, "+ask", query); got.Returned != 0 {
			t.Fatalf("%s fallback changed: %+v", mode, got)
		}
	}
}

func TestCodeDefinitionWithDictionaryPrefixAtCandidateLimit(t *testing.T) {
	const body = "RT58 表示写入缓冲区溢出，请清除旧日志后重试。"
	for _, tc := range []struct {
		name, target, noise string
		dict                []string
		wantCandidates      int
	}{
		{"mixed boundaries", "RT58", "RT580 RT58.3 PRE_RT58 RT58-1", []string{"RT"}, 500},
		{"same prefix", body, "RT73", []string{"RT"}, 500},
		{"longer code", body, "RT580", []string{"RT"}, 500},
		{"unrelated dictionary", body, "RT73", []string{"温度"}, 1},
		{"no dictionary", body, "RT73", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, e := setup(t)
			target := pubInKBWithDict(t, s, "demo", "manual.md", tc.target, tc.dict)
			pubInKBWithDict(t, s, "demo", "near.md", strings.Repeat("## 其他\n"+tc.noise+"\n", 501), tc.dict)
			view, err := s.Snapshot(ctx, []string{"demo"})
			must(t, err)
			hits, err := s.RelaxedLexical(ctx, view, "RT58 是什么")
			must(t, err)
			if len(hits) != tc.wantCandidates || hits[0].ID != target.Chunks[0].ID {
				t.Errorf("expected manual.md first in %d candidates, got %d candidates", tc.wantCandidates, len(hits))
			}
			tree := run(t, e, "files.tree", core.Request{SaveScope: "required"})
			for _, h := range []string{"", tree.Handle} {
				strict := run(t, e, "search.keyword", core.Request{Q: "RT58", Within: h, CountBy: "files", RequireComplete: true})
				if *strict.Total.Value != 1 || strict.Items[0].Path != target.Path {
					t.Fatalf("strict query lost the exact identifier, within=%t", h != "")
				}
				for _, schedule := range []bool{false, true} {
					req := core.Request{Q: "RT58 是什么", Within: h, Semantic: boolP(false), Schedule: boolP(schedule), Limit: 100}
					got := run(t, e, "+ask", req)
					if got.Returned == 0 || got.Items[0].ChunkID != target.Chunks[0].ID {
						t.Errorf("definition missing at rank 1, within=%t schedule=%t", h != "", schedule)
					}
					req.Filters = []core.Filter{{Field: "path", Op: "eq", Value: "near.md"}}
					for _, item := range run(t, e, "+ask", req).Items {
						if item.Path != "near.md" {
							t.Fatal("definition lookup crossed the requested scope")
						}
					}
				}
			}
		})
	}
}

func TestCodeDefinitionRetainsDictionaryAlternatives(t *testing.T) {
	s, e := setup(t)
	pubInKBWithDict(t, s, "demo", "legacy.md", "RT 58 设备状态。", []string{"RT"})
	strict := run(t, e, "search.keyword", core.Request{Q: "RT58", RequireComplete: true})
	relaxed := run(t, e, "+ask", core.Request{Q: "RT58 是什么", Semantic: boolP(false)})
	if *strict.Total.Value != 0 || relaxed.Returned != 1 || relaxed.Items[0].Path != "legacy.md" {
		t.Fatal("the separated spelling should only be recalled by the relaxed query")
	}
}

func TestRelaxedLexicalCandidateWindowAndBM25(t *testing.T) {
	s, _ := setup(t)
	var body strings.Builder
	for i := 0; i < 505; i++ {
		fmt.Fprintf(&body, "## 条目 %d\nE203 shared\n\n", i)
	}
	pub(t, s, "many.md", body.String())
	pub(t, s, "rare.md", "# 稀有\nE203 raretarget\n")
	view, err := s.Snapshot(ctx, []string{"demo"})
	must(t, err)
	ranked, err := s.RelaxedLexical(ctx, view, "E203 raretarget 怎么")
	must(t, err)
	if len(ranked) != 500 {
		t.Fatalf("candidate count = %d, want 500", len(ranked))
	}
	var topPath string
	for _, doc := range view.Documents {
		for _, chunk := range doc.Chunks {
			if chunk.ID == ranked[0].ID {
				topPath = doc.Path
			}
		}
	}
	if topPath != "rare.md" {
		t.Fatalf("BM25 top path = %q", topPath)
	}
	for i := 1; i < len(ranked); i++ {
		prev, next := ranked[i-1], ranked[i]
		if prev.Score < next.Score || (prev.Score == next.Score && prev.ID > next.ID) {
			t.Fatal("candidates must be ordered by BM25 and chunk ID")
		}
	}
	strict, err := s.Lexical(ctx, view, "E203")
	must(t, err)
	if len(strict) != 506 {
		t.Fatalf("strict candidate count = %d, want 506", len(strict))
	}
}

func scopedRecallFiller() string {
	words := make([]string, 55)
	for i := range words {
		words[i] = fmt.Sprintf("ordinary%02d", i+1)
	}
	return strings.Join(words, " ")
}

func scopedNoiseBody(n int, term string) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "## 干扰 %04d\n%s %s %s %s %s\n\n", i, term, term, term, term, term)
	}
	return b.String()
}

func scopedGoalBody(term string) string {
	return fmt.Sprintf("# 目标\n%s %s\n", term, scopedRecallFiller())
}

func scopedSingleFileBody(n int, uniqueTerm, term string) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "## 干扰 %04d\n%s %s %s %s %s\n\n", i, term, term, term, term, term)
	}
	fmt.Fprintf(&b, "## 目标段\n%s %s %s\n", uniqueTerm, term, scopedRecallFiller())
	return b.String()
}

func pubInKBWithDict(t *testing.T, s *store.Store, kb, p, body string, dict []string) core.Document {
	t.Helper()
	d, err := core.Parse(kb, p, body, core.ID("ed_"), "manual")
	must(t, err)
	d.Supports = core.ExplicitSupports(d)
	d.Dictionary = dict
	must(t, s.Stage(ctx, d))
	must(t, s.Publish(ctx, d, store.Job{}, "", ""))
	return d
}

func assertExactChunkHit(t *testing.T, label string, resp core.Response, wantDoc core.Document, wantChunk core.Chunk, wantExactTotal bool) {
	t.Helper()
	if resp.Coverage.ExecutionPartial {
		t.Fatalf("%s: unexpected execution_partial=true: %+v", label, resp)
	}
	if resp.Returned != 1 || len(resp.Items) != 1 {
		t.Fatalf("%s: returned=%d len(items)=%d, want 1 (target=%s kb=%s path=%s ed=%s); trace=%s",
			label, resp.Returned, len(resp.Items), wantChunk.ID, wantDoc.KB, wantDoc.Path, wantDoc.Edition, core.JSON(resp.Trace))
	}
	got := resp.Items[0]
	if got.ChunkID != wantChunk.ID || got.KB != wantDoc.KB || got.Path != wantDoc.Path || got.Edition != wantDoc.Edition || got.FileHash != wantDoc.FileHash {
		t.Fatalf("%s: got chunk=(id=%s kb=%s path=%s ed=%s hash=%s), want (id=%s kb=%s path=%s ed=%s hash=%s)",
			label, got.ChunkID, got.KB, got.Path, got.Edition, got.FileHash,
			wantChunk.ID, wantDoc.KB, wantDoc.Path, wantDoc.Edition, wantDoc.FileHash)
	}
	ref := decode(t, got.Ref)
	if ref.ChunkID != wantChunk.ID || ref.KB != wantDoc.KB || ref.Path != wantDoc.Path || ref.Edition != wantDoc.Edition || ref.FileHash != wantDoc.FileHash {
		t.Fatalf("%s: ref mismatch got=%+v want chunk=%s kb=%s path=%s ed=%s hash=%s",
			label, ref, wantChunk.ID, wantDoc.KB, wantDoc.Path, wantDoc.Edition, wantDoc.FileHash)
	}
	if wantExactTotal {
		if resp.Total.Accuracy != "exact" || !resp.Total.CalculationComplete || resp.Total.Value == nil || *resp.Total.Value != 1 || resp.Total.Unit != "chunks" {
			t.Fatalf("%s: want exact total 1 chunk, got %+v", label, resp.Total)
		}
	} else {
		if resp.Total.Accuracy != "unknown" || resp.Total.Value != nil {
			t.Fatalf("%s: want unknown total for +ask, got %+v", label, resp.Total)
		}
	}
}

func assertEmptyScopeResult(t *testing.T, label string, resp core.Response, wantExactTotal bool) {
	t.Helper()
	if resp.Coverage.ExecutionPartial {
		t.Fatalf("%s: unexpected execution_partial=true: %+v", label, resp)
	}
	if resp.Returned != 0 || len(resp.Items) != 0 || resp.Handle != "" {
		t.Fatalf("%s: expected empty scope result with no handle, got returned=%d items=%d handle=%q", label, resp.Returned, len(resp.Items), resp.Handle)
	}
	if wantExactTotal {
		if resp.Total.Accuracy != "exact" || !resp.Total.CalculationComplete || resp.Total.Value == nil || *resp.Total.Value != 0 {
			t.Fatalf("%s: want exact total 0, got %+v", label, resp.Total)
		}
	} else {
		if resp.Total.Accuracy != "unknown" || resp.Total.Value != nil {
			t.Fatalf("%s: want unknown total for +ask, got %+v", label, resp.Total)
		}
	}
}

type leakingRelaxedRepo struct {
	*store.Store
	extraID string
}

func (r leakingRelaxedRepo) RelaxedLexical(ctx context.Context, v core.View, q string) ([]core.Ranked, error) {
	rs, err := r.Store.RelaxedLexical(ctx, v, q)
	if err != nil {
		return nil, err
	}
	return append([]core.Ranked{{ID: r.extraID, Score: 9999}}, rs...), nil
}

func TestScopedRecallBeforeTruncationServer(t *testing.T) {
	for _, distractors := range []int{499, 500, 501} {
		t.Run(fmt.Sprintf("distractors_%d", distractors), func(t *testing.T) {
			s, engine := setup(t)
			noise := pubInKBWithDict(t, s, "demo", "noise.md", scopedNoiseBody(distractors, "pump42"), nil)
			goal := pubInKBWithDict(t, s, "demo", "goal.md", scopedGoalBody("pump42"), nil)
			if len(noise.Chunks) != distractors || len(goal.Chunks) != 1 {
				t.Fatalf("unexpected chunk counts: noise=%d goal=%d", len(noise.Chunks), len(goal.Chunks))
			}
			goalFilter := []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}}

			kw := run(t, engine, "search.keyword", core.Request{
				Q:               "pump42",
				Filters:         goalFilter,
				Limit:           5,
				RequireComplete: true,
				SaveScope:       "required",
			})
			t.Run("strict_keyword", func(t *testing.T) {
				assertExactChunkHit(t, "strict_keyword", kw, goal, goal.Chunks[0], true)
			})
			t.Run("direct_filters", func(t *testing.T) {
				askDirect := run(t, engine, "+ask", core.Request{
					Q:       "pump42",
					Filters: goalFilter,
					Limit:   5,
					Trace:   true,
				})
				assertExactChunkHit(t, "ask_direct_filters", askDirect, goal, goal.Chunks[0], false)
			})
			t.Run("within_tree", func(t *testing.T) {
				tree := run(t, engine, "files.tree", core.Request{
					Filters:         goalFilter,
					SaveScope:       "required",
					RequireComplete: true,
				})
				if tree.Handle == "" || tree.Returned != 1 {
					t.Fatalf("files.tree failed: %+v", tree)
				}
				askWithinTree := run(t, engine, "+ask", core.Request{
					Q:      "pump42",
					Within: tree.Handle,
					Limit:  5,
					Trace:  true,
				})
				assertExactChunkHit(t, "ask_within_tree", askWithinTree, goal, goal.Chunks[0], false)
			})
			t.Run("within_keyword_handle", func(t *testing.T) {
				askWithinKW := run(t, engine, "+ask", core.Request{
					Q:      "pump42",
					Within: kw.Handle,
					Limit:  5,
					Trace:  true,
				})
				assertExactChunkHit(t, "ask_within_keyword_handle", askWithinKW, goal, goal.Chunks[0], false)
			})
		})
	}

	t.Run("same_file_chunk_handle", func(t *testing.T) {
		s, engine := setup(t)
		doc := pubInKBWithDict(t, s, "demo", "single.md", scopedSingleFileBody(501, "uniquexx", "pump42"), nil)
		if len(doc.Chunks) != 502 {
			t.Fatalf("expected 502 chunks in single.md, got %d", len(doc.Chunks))
		}
		targetChunk := doc.Chunks[len(doc.Chunks)-1]
		if !strings.Contains(targetChunk.Text, "uniquexx") {
			t.Fatalf("last chunk missing uniquexx: %q", targetChunk.Text)
		}

		seed := run(t, engine, "search.keyword", core.Request{
			Q:               "uniquexx",
			SaveScope:       "required",
			RequireComplete: true,
		})
		assertExactChunkHit(t, "seed_keyword", seed, doc, targetChunk, true)
		if seed.Handle == "" {
			t.Fatal("expected saved handle from seed keyword search")
		}

		strictFollow := run(t, engine, "search.keyword", core.Request{
			Q:               "pump42",
			Within:          seed.Handle,
			RequireComplete: true,
		})
		assertExactChunkHit(t, "same_file_strict_followup", strictFollow, doc, targetChunk, true)

		askFollow := run(t, engine, "+ask", core.Request{
			Q:      "pump42",
			Within: seed.Handle,
			Limit:  5,
			Trace:  true,
		})
		assertExactChunkHit(t, "same_file_ask_followup", askFollow, doc, targetChunk, false)
	})

	t.Run("empty_filtered_set", func(t *testing.T) {
		s, engine := setup(t)
		pubInKBWithDict(t, s, "demo", "noise.md", scopedNoiseBody(501, "pump42"), nil)
		pubInKBWithDict(t, s, "demo", "goal.md", scopedGoalBody("pump42"), nil)

		missingFilter := []core.Filter{{Field: "path", Op: "eq", Value: "missing.md"}}
		assertEmptyScopeResult(t, "strict_empty_filter", run(t, engine, "search.keyword", core.Request{
			Q:               "pump42",
			Filters:         missingFilter,
			RequireComplete: true,
		}), true)
		assertEmptyScopeResult(t, "ask_empty_filter", run(t, engine, "+ask", core.Request{
			Q:       "pump42",
			Filters: missingFilter,
			Trace:   true,
		}), false)

		tree := run(t, engine, "files.tree", core.Request{
			Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
			SaveScope: "required",
		})
		assertEmptyScopeResult(t, "ask_within_tree_contradicting_filter", run(t, engine, "+ask", core.Request{
			Q:       "pump42",
			Within:  tree.Handle,
			Filters: []core.Filter{{Field: "path", Op: "eq", Value: "noise.md"}},
			Trace:   true,
		}), false)

		kw := run(t, engine, "search.keyword", core.Request{
			Q:         "pump42",
			Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
			SaveScope: "required",
		})
		assertEmptyScopeResult(t, "ask_within_kw_contradicting_filter", run(t, engine, "+ask", core.Request{
			Q:       "pump42",
			Within:  kw.Handle,
			Filters: missingFilter,
			Trace:   true,
		}), false)

		_, err := engine.Run(ctx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "?!", Filters: missingFilter}, "tester")
		code(t, err, "INVALID_ARGUMENT")
	})

	t.Run("same_filename_different_kbs", func(t *testing.T) {
		s, engine := setup(t)
		must(t, s.CreateKB(ctx, "other", "Other"))
		pubInKBWithDict(t, s, "demo", "noise.md", scopedNoiseBody(501, "pump42"), nil)
		demoGoal := pubInKBWithDict(t, s, "demo", "goal.md", scopedGoalBody("pump42"), nil)
		otherGoal := pubInKBWithDict(t, s, "other", "goal.md", scopedNoiseBody(501, "pump42"), nil)
		if len(demoGoal.Chunks) != 1 || len(otherGoal.Chunks) != 501 {
			t.Fatalf("unexpected multi-kb chunk counts: demo=%d other=%d", len(demoGoal.Chunks), len(otherGoal.Chunks))
		}

		bothKBs := []string{"demo", "other"}
		demoOnly := []core.Filter{
			{Field: "kb", Op: "eq", Value: "demo"},
			{Field: "path", Op: "eq", Value: "goal.md"},
		}

		kw := run(t, engine, "search.keyword", core.Request{
			Kbs:             bothKBs,
			Q:               "pump42",
			Filters:         demoOnly,
			RequireComplete: true,
			SaveScope:       "required",
		})
		assertExactChunkHit(t, "multi_kb_strict", kw, demoGoal, demoGoal.Chunks[0], true)

		askDirect := run(t, engine, "+ask", core.Request{
			Kbs:     bothKBs,
			Q:       "pump42",
			Filters: demoOnly,
			Limit:   5,
			Trace:   true,
		})
		assertExactChunkHit(t, "multi_kb_ask_filters", askDirect, demoGoal, demoGoal.Chunks[0], false)

		tree := run(t, engine, "files.tree", core.Request{
			Kbs:             bothKBs,
			Filters:         demoOnly,
			SaveScope:       "required",
			RequireComplete: true,
		})
		askWithinTree := run(t, engine, "+ask", core.Request{
			Kbs:    bothKBs,
			Q:      "pump42",
			Within: tree.Handle,
			Limit:  5,
			Trace:  true,
		})
		assertExactChunkHit(t, "multi_kb_ask_within_tree", askWithinTree, demoGoal, demoGoal.Chunks[0], false)

		askWithinKW := run(t, engine, "+ask", core.Request{
			Kbs:    bothKBs,
			Q:      "pump42",
			Within: kw.Handle,
			Limit:  5,
			Trace:  true,
		})
		assertExactChunkHit(t, "multi_kb_ask_within_kw", askWithinKW, demoGoal, demoGoal.Chunks[0], false)
	})

	t.Run("dictionary_grouping_preserved", func(t *testing.T) {
		s, engine := setup(t)
		dict := []string{"专有术语"}
		pubInKBWithDict(t, s, "demo", "noise.md", scopedNoiseBody(501, "专有术语"), dict)
		goal := pubInKBWithDict(t, s, "demo", "goal.md", scopedGoalBody("专有术语"), dict)
		ask := run(t, engine, "+ask", core.Request{
			Q:       "专有术语怎么处理",
			Filters: []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
			Limit:   5,
			Trace:   true,
		})
		assertExactChunkHit(t, "dict_scoped_ask", ask, goal, goal.Chunks[0], false)
	})

	t.Run("returned_member_check_preserved", func(t *testing.T) {
		s, _ := setup(t)
		noise := pubInKBWithDict(t, s, "demo", "noise.md", scopedNoiseBody(501, "pump42"), nil)
		goal := pubInKBWithDict(t, s, "demo", "goal.md", scopedGoalBody("pump42"), nil)
		engine := &core.Engine{
			Repo: leakingRelaxedRepo{Store: s, extraID: noise.Chunks[0].ID},
			Mode: "server",
		}
		ask := run(t, engine, "+ask", core.Request{
			Q:       "pump42",
			Filters: []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
			Limit:   5,
			Trace:   true,
		})
		assertExactChunkHit(t, "member_check_filters_leak", ask, goal, goal.Chunks[0], false)
	})
}

func callMCPTool(t *testing.T, url, token, name string, args map[string]any) core.Response {
	t.Helper()
	status, _, body := postMCP9(t, url+"/mcp", token, rpc9("tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	}), "application/json")
	if status != 200 {
		t.Fatalf("MCP %s status=%d body=%s", name, status, string(body))
	}
	var envelope struct {
		Error  any `json:"error"`
		Result struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	must(t, json.Unmarshal(body, &envelope))
	if envelope.Error != nil || envelope.Result.IsError || len(envelope.Result.StructuredContent) == 0 {
		t.Fatalf("MCP %s unexpected payload: %s", name, string(body))
	}
	var resp core.Response
	must(t, json.Unmarshal(envelope.Result.StructuredContent, &resp))
	return resp
}

func TestScopedRecallHTTPMCPAsk(t *testing.T) {
	for _, distractors := range []int{499, 500, 501} {
		t.Run(fmt.Sprintf("distractors_%d", distractors), func(t *testing.T) {
			s, _, h, token := mcpApp9(t)
			pubInKBWithDict(t, s, "demo", "noise.md", scopedNoiseBody(distractors, "pump42"), nil)
			goal := pubInKBWithDict(t, s, "demo", "goal.md", scopedGoalBody("pump42"), nil)

			resp := callMCPTool(t, h.URL, token, "ask", map[string]any{
				"kbs":     []string{"demo"},
				"q":       "pump42",
				"filters": []map[string]any{{"field": "path", "op": "eq", "value": "goal.md"}},
				"limit":   5,
				"trace":   true,
			})
			t.Logf("HTTP MCP ask (distractors=%d): returned=%d items=%s coverage=%s trace=%s",
				distractors, resp.Returned, core.JSON(resp.Items), core.JSON(resp.Coverage), core.JSON(resp.Trace))
			assertExactChunkHit(t, fmt.Sprintf("http_mcp_ask_%d", distractors), resp, goal, goal.Chunks[0], false)

			keywordStageFound := false
			for _, step := range resp.Trace {
				if step.Stage == "keyword" {
					keywordStageFound = true
					if step.Count != 1 || len(step.IDs) != 1 || step.IDs[0] != goal.Chunks[0].ID {
						t.Fatalf("unexpected keyword trace step: %+v", step)
					}
				}
			}
			if !keywordStageFound {
				t.Fatalf("missing keyword trace step in %+v", resp.Trace)
			}
		})
	}

	t.Run("same_file_within_and_empty", func(t *testing.T) {
		s, _, h, token := mcpApp9(t)
		doc := pubInKBWithDict(t, s, "demo", "single.md", scopedSingleFileBody(501, "uniquexx", "pump42"), nil)
		targetChunk := doc.Chunks[len(doc.Chunks)-1]

		seed := callMCPTool(t, h.URL, token, "search_keyword", map[string]any{
			"kbs":              []string{"demo"},
			"q":                "uniquexx",
			"save_scope":       "required",
			"require_complete": true,
		})
		assertExactChunkHit(t, "http_mcp_seed_kw", seed, doc, targetChunk, true)

		follow := callMCPTool(t, h.URL, token, "ask", map[string]any{
			"kbs":    []string{"demo"},
			"q":      "pump42",
			"within": seed.Handle,
			"limit":  5,
			"trace":  true,
		})
		t.Logf("HTTP MCP ask within chunk handle: returned=%d trace=%s", follow.Returned, core.JSON(follow.Trace))
		assertExactChunkHit(t, "http_mcp_ask_within", follow, doc, targetChunk, false)

		empty := callMCPTool(t, h.URL, token, "ask", map[string]any{
			"kbs":     []string{"demo"},
			"q":       "pump42",
			"filters": []map[string]any{{"field": "path", "op": "eq", "value": "missing.md"}},
			"limit":   5,
			"trace":   true,
		})
		t.Logf("HTTP MCP ask empty filter: returned=%d trace=%s", empty.Returned, core.JSON(empty.Trace))
		assertEmptyScopeResult(t, "http_mcp_ask_empty", empty, false)
	})
}

// pagedDirectBackend is a protocol fixture (not Qdrant) with offset pagination and
// score-ordered sparse query truncation to verify Direct scoped lexical recall.
type pagedDirectBackend struct {
	mu       sync.Mutex
	points   map[string]map[string]any
	scores   map[string]float64
	descs    map[string]map[string]any
	requests []map[string]any
}

func (f *pagedDirectBackend) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body := map[string]any{}
	if r.Method == "POST" {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	f.requests = append(f.requests, map[string]any{"path": r.URL.Path, "method": r.Method, "body": body})
	if strings.Contains(r.URL.Path, "xrag_demo_meta/points/") {
		pointID := strings.TrimPrefix(r.URL.Path, "/collections/xrag_demo_meta/points/")
		json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"payload": f.descs[pointID]}})
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/collections/"), "/")
	col := parts[0]

	ids := []string{}
	if strings.HasSuffix(r.URL.Path, "/points") {
		for _, id := range body["ids"].([]any) {
			ids = append(ids, id.(string))
		}
	} else {
		for id, p := range f.points {
			if p["physical_collection"] == col {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
	}
	if offset, ok := body["offset"].(string); ok && offset != "" && strings.HasSuffix(r.URL.Path, "/points/scroll") {
		filtered := []string{}
		for _, id := range ids {
			if id > offset {
				filtered = append(filtered, id)
			}
		}
		ids = filtered
	}
	filter, _ := body["filter"].(map[string]any)
	type hit struct {
		id      string
		payload map[string]any
		score   float64
	}
	hits := []hit{}
	for _, id := range ids {
		p, ok := f.points[id]
		if !ok || p["physical_collection"] != col {
			continue
		}
		matches := true
		clauses, _ := filter["must"].([]any)
		for _, v := range clauses {
			cond := v.(map[string]any)
			if scope, ok := cond["has_id"].([]any); ok {
				found := false
				for _, allowed := range scope {
					found = found || allowed == id
				}
				matches = matches && found
			}
			key, _ := cond["key"].(string)
			mt, _ := cond["match"].(map[string]any)
			if key != "" {
				actual := p[key]
				if strings.HasPrefix(key, "fields.") {
					actual = p["fields"].(map[string]any)[strings.TrimPrefix(key, "fields.")]
				}
				if value, ok := mt["value"]; ok && fmt.Sprint(actual) != fmt.Sprint(value) {
					matches = false
				}
				if values, ok := mt["any"].([]any); ok {
					one := false
					for _, value := range values {
						one = one || fmt.Sprint(actual) == fmt.Sprint(value)
					}
					matches = matches && one
				}
				if text, ok := mt["text"].(string); ok && !strings.Contains(fmt.Sprint(p["text"]), text) {
					matches = false
				}
			}
		}
		if !matches {
			continue
		}
		payload := p
		if fields, ok := body["with_payload"].([]any); ok {
			payload = map[string]any{}
			for _, k := range fields {
				if value, yes := p[k.(string)]; yes {
					payload[k.(string)] = value
				}
			}
		}
		score := f.scores[id]
		if score == 0 {
			score = 1
		}
		hits = append(hits, hit{id: id, payload: payload, score: score})
	}
	if strings.HasSuffix(r.URL.Path, "/points/query") {
		sort.Slice(hits, func(i, j int) bool {
			if hits[i].score == hits[j].score {
				return hits[i].id < hits[j].id
			}
			return hits[i].score > hits[j].score
		})
	}
	matched := make([]map[string]any, 0, len(hits))
	for _, h := range hits {
		matched = append(matched, map[string]any{"id": h.id, "payload": h.payload, "score": h.score})
	}
	if strings.HasSuffix(r.URL.Path, "/points") {
		json.NewEncoder(w).Encode(map[string]any{"result": matched})
		return
	}
	var next any
	if n, ok := body["limit"].(float64); ok && len(matched) > int(n) {
		next = matched[int(n)-1]["id"]
		matched = matched[:int(n)]
	}
	if strings.HasSuffix(r.URL.Path, "/points/query") {
		json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": matched}})
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": matched, "next_page_offset": next}})
}

func (f *pagedDirectBackend) addDoc(t *testing.T, col, origin string, doc core.Document, scoreFor func(core.Chunk) float64) {
	t.Helper()
	for _, c := range doc.Chunks {
		c.MentionNames = []string{}
		p := map[string]any{}
		must(t, json.Unmarshal([]byte(core.JSON(c)), &p))
		p["origin_id"] = origin
		p["physical_collection"] = col
		f.points[c.ID] = p
		f.scores[c.ID] = scoreFor(c)
	}
}

func TestDirectScopedLexicalRecallBeforeTruncation(t *testing.T) {
	newFixture := func(t *testing.T, kbs []string) (*pagedDirectBackend, *httptest.Server, map[string]*adapters.Direct) {
		t.Helper()
		f := &pagedDirectBackend{
			points: map[string]map[string]any{},
			scores: map[string]float64{},
			descs:  map[string]map[string]any{},
		}
		ts := httptest.NewServer(http.HandlerFunc(f.serve))
		t.Cleanup(ts.Close)
		readers := map[string]*adapters.Direct{}
		for _, kb := range kbs {
			q := &adapters.Qdrant{Endpoint: adapters.Endpoint{URL: ts.URL}, Origin: "origin-a1"}
			col := "xrag_" + kb
			f.descs[core.UUID(col)] = map[string]any{
				"physical_collection": col,
				"origin_id":           "origin-a1",
				"kb":                  kb,
				"payload_schema":      "demo8",
				"lexical_schema":      core.LexicalSchema,
			}
			readers[kb] = &adapters.Direct{Q: q, Collection: col, KB: kb, Origin: "origin-a1", CacheDir: t.TempDir()}
		}
		return f, ts, readers
	}

	for _, distractors := range []int{499, 500, 501} {
		t.Run(fmt.Sprintf("distractors_%d", distractors), func(t *testing.T) {
			f, _, readers := newFixture(t, []string{"demo"})
			d := readers["demo"]
			noise, err := core.Parse("demo", "noise.md", scopedNoiseBody(distractors, "pump42"), core.ID("ed_"), "manual")
			must(t, err)
			goal, err := core.Parse("demo", "goal.md", scopedGoalBody("pump42"), core.ID("ed_"), "manual")
			must(t, err)
			f.addDoc(t, d.Collection, "origin-a1", noise, func(core.Chunk) float64 { return 100 })
			f.addDoc(t, d.Collection, "origin-a1", goal, func(core.Chunk) float64 { return 1 })
			engine := &core.Engine{Repo: d, Mode: "direct"}

			// Native pushdown path (path eq).
			nativeResp := run(t, engine, "+ask", core.Request{
				Q:       "pump42",
				Filters: []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
				Limit:   5,
			})
			assertExactChunkHit(t, "direct_native_eq", nativeResp, goal, goal.Chunks[0], false)

			// Scoped SelectLexical path (path prefix forces shared planner -> subsetView -> SelectLexical with has_id).
			f.requests = nil
			scopedResp := run(t, engine, "+ask", core.Request{
				Q:       "pump42",
				Filters: []core.Filter{{Field: "path", Op: "prefix", Value: "goal.md"}},
				Limit:   5,
				Trace:   true,
			})
			assertExactChunkHit(t, "direct_scoped_prefix", scopedResp, goal, goal.Chunks[0], false)
			queryCalls := 0
			for _, req := range f.requests {
				if strings.HasSuffix(req["path"].(string), "/points/query") {
					queryCalls++
					body := req["body"].(map[string]any)
					filterJSON := core.JSON(body["filter"])
					if !strings.Contains(filterJSON, `"has_id":["`+goal.Chunks[0].ID+`"]`) {
						t.Fatalf("expected has_id restricted to target chunk %s, got filter=%s", goal.Chunks[0].ID, filterJSON)
					}
				}
			}
			if queryCalls != 1 {
				t.Fatalf("expected 1 scoped /points/query call, got %d", queryCalls)
			}

			// files.tree -> within -> +ask
			tree := run(t, engine, "files.tree", core.Request{
				Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
				SaveScope: "required",
			})
			withinResp := run(t, engine, "+ask", core.Request{
				Q:      "pump42",
				Within: tree.Handle,
				Limit:  5,
			})
			assertExactChunkHit(t, "direct_within_tree", withinResp, goal, goal.Chunks[0], false)
		})
	}

	t.Run("same_file_and_empty_and_multi_kb", func(t *testing.T) {
		f, _, readers := newFixture(t, []string{"demo", "other"})
		single, err := core.Parse("demo", "single.md", scopedSingleFileBody(501, "uniquexx", "pump42"), core.ID("ed_"), "manual")
		must(t, err)
		targetChunk := single.Chunks[len(single.Chunks)-1]
		f.addDoc(t, readers["demo"].Collection, "origin-a1", single, func(c core.Chunk) float64 {
			if c.ID == targetChunk.ID {
				return 1
			}
			return 100
		})
		demoGoal, err := core.Parse("demo", "goal.md", scopedGoalBody("pump42"), core.ID("ed_"), "manual")
		must(t, err)
		f.addDoc(t, readers["demo"].Collection, "origin-a1", demoGoal, func(core.Chunk) float64 { return 1 })
		otherGoal, err := core.Parse("other", "goal.md", scopedNoiseBody(501, "pump42"), core.ID("ed_"), "manual")
		must(t, err)
		f.addDoc(t, readers["other"].Collection, "origin-a1", otherGoal, func(core.Chunk) float64 { return 100 })

		singleEngine := &core.Engine{Repo: readers["demo"], Mode: "direct"}
		seed := run(t, singleEngine, "search.keyword", core.Request{
			Q:         "uniquexx",
			SaveScope: "required",
		})
		if seed.Handle == "" || seed.Returned != 1 || seed.Items[0].ChunkID != targetChunk.ID {
			t.Fatalf("direct seed keyword failed: %+v", seed)
		}
		follow := run(t, singleEngine, "+ask", core.Request{
			Q:      "pump42",
			Within: seed.Handle,
			Limit:  5,
		})
		assertExactChunkHit(t, "direct_same_file_within", follow, single, targetChunk, false)

		// Empty filtered set via scoped path must return empty without any /points/query call.
		f.requests = nil
		empty := run(t, singleEngine, "+ask", core.Request{
			Q:       "pump42",
			Filters: []core.Filter{{Field: "path", Op: "prefix", Value: "missing.md"}},
		})
		assertEmptyScopeResult(t, "direct_empty_prefix", empty, false)
		for _, req := range f.requests {
			if strings.HasSuffix(req["path"].(string), "/points/query") {
				t.Fatalf("empty Direct scope must not issue /points/query: %+v", req)
			}
		}

		// Multi-KB same filename (DirectGroup): demo:goal.md must not be crowded out by other:goal.md (501 distractors).
		groupEngine := &core.Engine{
			Repo: &adapters.DirectGroup{Readers: readers, CacheDir: t.TempDir()},
			Mode: "direct",
		}
		bothKBs := []string{"demo", "other"}
		nativeMulti := run(t, groupEngine, "+ask", core.Request{
			Kbs: bothKBs,
			Q:   "pump42",
			Filters: []core.Filter{
				{Field: "kb", Op: "eq", Value: "demo"},
				{Field: "path", Op: "eq", Value: "goal.md"},
			},
			Limit: 5,
		})
		assertExactChunkHit(t, "direct_group_native_multi_kb", nativeMulti, demoGoal, demoGoal.Chunks[0], false)

		scopedMulti := run(t, groupEngine, "+ask", core.Request{
			Kbs: bothKBs,
			Q:   "pump42",
			Filters: []core.Filter{
				{Field: "kb", Op: "eq", Value: "demo"},
				{Field: "path", Op: "prefix", Value: "goal.md"},
			},
			Limit: 5,
		})
		assertExactChunkHit(t, "direct_group_scoped_multi_kb", scopedMulti, demoGoal, demoGoal.Chunks[0], false)
	})
}
