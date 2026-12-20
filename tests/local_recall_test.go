package tests

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
)

func TestLocalTwentyThousandFileBoundary(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 20000; i++ {
		must(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("%05d.md", i)), nil, 0600))
	}
	repo := &adapters.Local{Root: root, Origin: "local-limit", KB: "demo", CacheDir: t.TempDir()}
	view, err := repo.Snapshot(ctx, []string{"demo"})
	must(t, err)
	if len(view.Documents) != 20000 {
		t.Fatal(len(view.Documents))
	}
	must(t, os.WriteFile(filepath.Join(root, "20000.md"), nil, 0600))
	_, err = repo.Snapshot(ctx, []string{"demo"})
	code(t, err, "SOURCE_LIMIT")
}

func TestLocalFileByteLimitRemains(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "large.md")
	must(t, os.WriteFile(p, nil, 0600))
	must(t, os.Truncate(p, (5<<20)+1))
	repo := &adapters.Local{Root: root, Origin: "local-limit", KB: "demo", CacheDir: t.TempDir()}
	_, err := repo.Snapshot(ctx, []string{"demo"})
	code(t, err, "SOURCE_LIMIT")
}

func TestLocalQuestionRecallAndKeywordBaseline(t *testing.T) {
	var suite struct {
		Cases []struct {
			ID, Question  string
			ExpectedEmpty bool `json:"expected_empty"`
			Expected      []struct{ Path string }
		}
	}
	data, err := os.ReadFile("../examples/eval-questions.json")
	must(t, err)
	must(t, json.Unmarshal(data, &suite))
	var baseline map[string]core.Response
	data, err = os.ReadFile("testdata/local-keyword-before.json")
	must(t, err)
	must(t, json.Unmarshal(data, &baseline))
	repo := &adapters.Local{Root: "../examples/docs", Origin: "local-eval", KB: "demo", CacheDir: t.TempDir()}
	engine := &core.Engine{Repo: repo, Mode: "local"}
	totals := map[string]int{}
	for _, c := range suite.Cases {
		t.Run(c.ID, func(t *testing.T) {
			q := core.Request{Q: c.Question, Limit: 5}
			ask := run(t, engine, "+ask", q)
			hit := c.ExpectedEmpty && len(ask.Items) == 0
			for _, want := range c.Expected {
				for _, item := range ask.Items {
					if item.Path == strings.TrimPrefix(want.Path, "manual/") {
						hit = true
					}
				}
			}
			paths := []string{}
			for _, item := range ask.Items {
				paths = append(paths, item.Path)
			}
			t.Logf("%s | %s | hit=%v | %v", c.ID, c.Question, hit, paths)
			if !hit {
				t.Errorf("file hit@5 failed: %v", paths)
			}
			group := "question"
			if strings.HasPrefix(c.ID, "short") {
				group = "short"
			}
			if c.ExpectedEmpty {
				group = "empty"
			}
			if hit {
				totals[group]++
			}
			keyword := run(t, engine, "search.keyword", q)
			keyword.QueryID = ""
			keyword.ResultID = ""
			keyword.Handle = ""
			keyword.NextCursor = ""
			keyword.SummaryRef = ""
			// 旧快照没有 saved_scope。这组查询未设 per_file，保存成员应为原始匹配全集。
			want := baseline[c.ID]
			if want.Total.Value != nil && *want.Total.Value > 0 {
				want.SavedScope = &core.SavedScope{Members: *want.Total.Value, Unit: want.Total.Unit, Basis: want.Total.Scope}
			}
			if core.JSON(keyword) != core.JSON(want) {
				t.Errorf("keyword changed for %s\nGOT %s\nWANT %s", c.ID, core.JSON(keyword), core.JSON(want))
			}
		})
	}
	if !reflect.DeepEqual(totals, map[string]int{"question": 14, "short": 4, "empty": 2}) {
		t.Fatalf("totals: %v", totals)
	}
	t.Logf("totals: %v; keyword 20/20 unchanged", totals)
}

func TestLocalRelaxedLimitsAndBM25(t *testing.T) {
	repo := &adapters.Local{}
	chunks := []core.Chunk{}
	for i := 504; i >= 0; i-- {
		chunks = append(chunks, core.Chunk{ID: fmt.Sprintf("chunk-%04d", i), Text: "shared common"})
	}
	chunks = append(chunks, core.Chunk{ID: "rare", Text: "shared raretarget"})
	view := core.View{Documents: []core.Document{{Chunks: chunks}}}
	ranked, err := repo.RelaxedLexical(ctx, view, "shared raretarget 怎么")
	must(t, err)
	if len(ranked) != 500 || ranked[0].ID != "rare" {
		t.Fatalf("BM25/candidate cap: %v", ranked)
	}
	for i := 1; i < len(ranked); i++ {
		a, b := ranked[i-1], ranked[i]
		if a.Score < b.Score || (a.Score == b.Score && a.ID > b.ID) {
			t.Fatal("score/ID order")
		}
	}
	strict, err := repo.Lexical(ctx, view, "shared")
	must(t, err)
	if len(strict) != 506 {
		t.Fatal("keyword candidates truncated")
	}
	terms := []string{}
	for i := 0; i < 49; i++ {
		terms = append(terms, fmt.Sprintf("term%02d", i))
	}
	view.Documents[0].Chunks = []core.Chunk{{ID: "included", Text: "term47"}, {ID: "excluded", Text: "term48"}}
	ranked, err = repo.RelaxedLexical(ctx, view, strings.Join(terms, " "))
	must(t, err)
	if len(ranked) != 1 || ranked[0].ID != "included" {
		t.Fatalf("48 term truncation: %v", ranked)
	}
	view.Documents[0].Chunks = []core.Chunk{{ID: "fallback", Text: "如何"}}
	ranked, err = repo.RelaxedLexical(ctx, view, "如何")
	must(t, err)
	if len(ranked) != 1 {
		t.Fatal("empty stripping fallback")
	}
	_, err = repo.RelaxedLexical(ctx, view, "?!")
	code(t, err, "INVALID_ARGUMENT")
}

func TestLocalScopedRecallBeforeTruncation(t *testing.T) {
	setupLocal := func(t *testing.T, kb string, files map[string]string) (*adapters.Local, *core.Engine, map[string]core.Document) {
		t.Helper()
		root := t.TempDir()
		for rel, content := range files {
			full := filepath.Join(root, filepath.FromSlash(rel))
			must(t, os.MkdirAll(filepath.Dir(full), 0700))
			must(t, os.WriteFile(full, []byte(content), 0600))
		}
		repo := &adapters.Local{Root: root, Origin: "local-scoped-" + kb, KB: kb, CacheDir: t.TempDir()}
		view, err := repo.Snapshot(ctx, []string{kb})
		must(t, err)
		docs := map[string]core.Document{}
		for _, d := range view.Documents {
			docs[d.Path] = d
		}
		return repo, &core.Engine{Repo: repo, Mode: "local"}, docs
	}

	for _, distractors := range []int{499, 500, 501} {
		t.Run(fmt.Sprintf("distractors_%d", distractors), func(t *testing.T) {
			_, engine, docs := setupLocal(t, "demo", map[string]string{
				"noise.md": scopedNoiseBody(distractors, "pump42"),
				"goal.md":  scopedGoalBody("pump42"),
			})
			noise := docs["noise.md"]
			goal := docs["goal.md"]
			if len(noise.Chunks) != distractors || len(goal.Chunks) != 1 {
				t.Fatalf("unexpected local chunk counts: noise=%d goal=%d", len(noise.Chunks), len(goal.Chunks))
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
				assertExactChunkHit(t, "local_strict_keyword", kw, goal, goal.Chunks[0], true)
			})
			t.Run("direct_filters", func(t *testing.T) {
				askDirect := run(t, engine, "+ask", core.Request{
					Q:       "pump42",
					Filters: goalFilter,
					Limit:   5,
					Trace:   true,
				})
				assertExactChunkHit(t, "local_ask_direct_filters", askDirect, goal, goal.Chunks[0], false)
			})
			t.Run("within_tree", func(t *testing.T) {
				tree := run(t, engine, "files.tree", core.Request{
					Filters:         goalFilter,
					SaveScope:       "required",
					RequireComplete: true,
				})
				if tree.Handle == "" || tree.Returned != 1 {
					t.Fatalf("local files.tree failed: %+v", tree)
				}
				askWithinTree := run(t, engine, "+ask", core.Request{
					Q:      "pump42",
					Within: tree.Handle,
					Limit:  5,
					Trace:  true,
				})
				assertExactChunkHit(t, "local_ask_within_tree", askWithinTree, goal, goal.Chunks[0], false)
			})
			t.Run("within_keyword_handle", func(t *testing.T) {
				askWithinKW := run(t, engine, "+ask", core.Request{
					Q:      "pump42",
					Within: kw.Handle,
					Limit:  5,
					Trace:  true,
				})
				assertExactChunkHit(t, "local_ask_within_keyword_handle", askWithinKW, goal, goal.Chunks[0], false)
			})
		})
	}

	t.Run("same_file_chunk_handle", func(t *testing.T) {
		_, engine, docs := setupLocal(t, "demo", map[string]string{
			"single.md": scopedSingleFileBody(501, "uniquexx", "pump42"),
		})
		doc := docs["single.md"]
		if len(doc.Chunks) != 502 {
			t.Fatalf("expected 502 chunks in local single.md, got %d", len(doc.Chunks))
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
		assertExactChunkHit(t, "local_seed_keyword", seed, doc, targetChunk, true)

		strictFollow := run(t, engine, "search.keyword", core.Request{
			Q:               "pump42",
			Within:          seed.Handle,
			RequireComplete: true,
		})
		assertExactChunkHit(t, "local_same_file_strict_followup", strictFollow, doc, targetChunk, true)

		askFollow := run(t, engine, "+ask", core.Request{
			Q:      "pump42",
			Within: seed.Handle,
			Limit:  5,
			Trace:  true,
		})
		assertExactChunkHit(t, "local_same_file_ask_followup", askFollow, doc, targetChunk, false)
	})

	t.Run("empty_filtered_set_and_kb_mismatch", func(t *testing.T) {
		_, engine, docs := setupLocal(t, "demo", map[string]string{
			"noise.md": scopedNoiseBody(501, "pump42"),
			"goal.md":  scopedGoalBody("pump42"),
		})
		goal := docs["goal.md"]

		missingFilter := []core.Filter{{Field: "path", Op: "eq", Value: "missing.md"}}
		assertEmptyScopeResult(t, "local_strict_empty_filter", run(t, engine, "search.keyword", core.Request{
			Q:               "pump42",
			Filters:         missingFilter,
			RequireComplete: true,
		}), true)
		assertEmptyScopeResult(t, "local_ask_empty_filter", run(t, engine, "+ask", core.Request{
			Q:       "pump42",
			Filters: missingFilter,
			Trace:   true,
		}), false)

		wrongKB := []core.Filter{
			{Field: "kb", Op: "eq", Value: "other"},
			{Field: "path", Op: "eq", Value: "goal.md"},
		}
		assertEmptyScopeResult(t, "local_ask_wrong_kb_same_filename", run(t, engine, "+ask", core.Request{
			Q:       "pump42",
			Filters: wrongKB,
			Trace:   true,
		}), false)

		matchingKB := []core.Filter{
			{Field: "kb", Op: "eq", Value: "demo"},
			{Field: "path", Op: "eq", Value: "goal.md"},
		}
		assertExactChunkHit(t, "local_ask_matching_kb", run(t, engine, "+ask", core.Request{
			Q:       "pump42",
			Filters: matchingKB,
			Trace:   true,
		}), goal, goal.Chunks[0], false)

		tree := run(t, engine, "files.tree", core.Request{
			Filters:   []core.Filter{{Field: "path", Op: "eq", Value: "goal.md"}},
			SaveScope: "required",
		})
		assertEmptyScopeResult(t, "local_ask_within_contradicting_filter", run(t, engine, "+ask", core.Request{
			Q:       "pump42",
			Within:  tree.Handle,
			Filters: []core.Filter{{Field: "path", Op: "eq", Value: "noise.md"}},
			Trace:   true,
		}), false)

		_, err := engine.Run(ctx, "+ask", core.Request{Kbs: []string{"demo"}, Q: "?!", Filters: missingFilter}, "tester")
		code(t, err, "INVALID_ARGUMENT")
	})
}
