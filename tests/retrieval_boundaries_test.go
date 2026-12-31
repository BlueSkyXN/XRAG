package tests

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
)

func TestSyntheticRetrievalBoundaries(t *testing.T) {
	var fixture struct {
		Documents []struct{ Path, Body string }
		Cases     []struct {
			ID, Q, Action, Expected, Excluded, Release string
			Empty                                      bool
			ReadContains                               string `json:"read_contains"`
		}
	}
	raw, err := os.ReadFile("testdata/retrieval-boundaries.json")
	must(t, err)
	must(t, json.Unmarshal(raw, &fixture))
	s, server := setup(t)
	root := t.TempDir()
	for _, doc := range fixture.Documents {
		pub(t, s, doc.Path, doc.Body)
		must(t, os.WriteFile(filepath.Join(root, doc.Path), []byte(doc.Body), 0600))
	}
	local := &core.Engine{Repo: &adapters.Local{Root: root, Origin: "synthetic-boundaries", KB: "demo", CacheDir: t.TempDir()}, Mode: "local"}
	for _, engine := range []*core.Engine{server, local} {
		t.Run(engine.Mode, func(t *testing.T) {
			for _, tc := range fixture.Cases {
				t.Run(tc.ID, func(t *testing.T) {
					request := core.Request{Q: tc.Q, Limit: 5}
					if tc.Release != "" {
						request.Filters = []core.Filter{{Field: "fields.release", Op: "eq", Value: tc.Release}}
					}
					got := run(t, engine, tc.Action, request)
					paths := []string{}
					found := false
					for _, item := range got.Items {
						paths = append(paths, item.Path)
						if tc.Excluded != "" && item.Path == tc.Excluded {
							t.Errorf("unexpected path %s for %q", item.Path, tc.Q)
						}
						if item.Path == tc.Expected {
							found = true
							if tc.ReadContains != "" {
								read := run(t, engine, "files.read", core.Request{Ref: item.Ref})
								if !strings.Contains(core.JSON(read.Data), tc.ReadContains) {
									t.Fatalf("reference lost original condition: %s", core.JSON(read.Data))
								}
							}
						}
					}
					if tc.Empty && got.Returned != 0 || !tc.Empty && !found {
						t.Fatalf("query %q returned %v; expected %q, empty=%v", tc.Q, paths, tc.Expected, tc.Empty)
					}
				})
			}
		})
	}
}

func retrievalEngines(t *testing.T, docs map[string]string) []*core.Engine {
	t.Helper()
	s, server := setup(t)
	root := t.TempDir()
	for path, body := range docs {
		pub(t, s, path, body)
		must(t, os.WriteFile(filepath.Join(root, path), []byte(body), 0600))
	}
	local := &core.Engine{Mode: "local", Repo: &adapters.Local{Root: root, KB: "demo", Origin: "local-test", CacheDir: t.TempDir()}}
	return []*core.Engine{server, local}
}

func TestIdentifierQuestionsAndSentenceEnd(t *testing.T) {
	for _, e := range retrievalEngines(t, map[string]string{
		"goal.md":  "A-203. Use in-cluster. Check is.valid. See README.md. Retry E203.",
		"noise.md": "B-203. Error number 203. Check cluster and valid.",
	}) {
		for action, queries := range map[string][]string{
			"+ask":           {"A-203 是什么", "What is A-203?", "in-cluster", "is.valid.", "README.md", "E203"},
			"search.keyword": {"A-203", "in-cluster", "is.valid", "README.md", "E203", "E203."},
		} {
			for _, q := range queries {
				got := run(t, e, action, core.Request{Q: q})
				if got.Returned != 1 || got.Items[0].Path != "goal.md" {
					t.Errorf("%s %s %q: expected only goal.md, got %v", e.Mode, action, q, got.Items)
				}
			}
		}
	}
}

func TestStrictIdentifierCountsBeforeSelection(t *testing.T) {
	s, server := setup(t)
	root := t.TempDir()
	for path, body := range map[string]string{
		"one.md":   "# First\nAPI_KEY. search.keyword... A-203.\n## Second\nAPI_KEY search.keyword A-203",
		"two.md":   "api_key SEARCH.KEYWORD a-203",
		"dict.md":  "API_KEY search.keyword A-203",
		"alias.md": "API KEY API.KEY API-KEY search.keyword A-203",
		"part.md":  "API_KEY search keyword search.keyword.extra A-203",
		"code.md":  "API_KEY search.keyword A-203-1 A.203 A 203",
		"long.md":  "PRE_API_KEY API_KEY_BACKUP search.keyword A-203",
	} {
		var dict []string
		if path == "dict.md" || path == "long.md" {
			dict = []string{"API_KEY"}
		}
		pubInKBWithDict(t, s, "demo", path, body, dict)
		must(t, os.WriteFile(filepath.Join(root, path), []byte(body), 0600))
	}
	local := &core.Engine{Mode: "local", Repo: &adapters.Local{Root: root, KB: "demo", Origin: "strict", CacheDir: t.TempDir()}}
	req := core.Request{Q: "api_key search.keyword A-203.", CountBy: "files", RequireComplete: true, PerFile: 1}
	check := func(e *core.Engine, q core.Request, returned int) {
		t.Helper()
		got := run(t, e, "search.keyword", q)
		if got.Total.Value == nil || *got.Total.Value != 3 || got.MatchedChunks == nil || *got.MatchedChunks != 4 || got.Returned != returned {
			t.Fatalf("%s: expected 3 files / 4 chunks and %d results, got %+v", e.Mode, returned, got)
		}
		for _, it := range got.Items {
			if it.Path != "one.md" && it.Path != "two.md" && it.Path != "dict.md" {
				t.Errorf("%s: identifier mismatch in %s", e.Mode, it.Path)
			}
		}
	}
	for _, e := range []*core.Engine{server, local} {
		check(e, req, 3)
		scoped := req
		scoped.Within = run(t, e, "files.tree", core.Request{SaveScope: "required"}).Handle
		if scoped.Within == "" {
			t.Fatal("missing tree scope")
		}
		check(e, scoped, 3)
	}
	// 缓存窗口小于命中数，索引路径另行聚合，必须与完整选择使用同一过滤条件。
	server.MaxItems = 1
	check(server, req, 1)
}

func TestStrictIdentifierBoundaries(t *testing.T) {
	docs := map[string]string{
		"plain.md":  "E203. API_KEY",
		"anchor.md": "统计提到-e203-的文件",
		"em.md":     "_API_KEY_",
		"bold.md":   "__API_KEY__.",
		"long.md":   "PRE_E203 E203.1 E203-1 E203_1 PRE_API_KEY API_KEY_BACKUP API_KEY_",
		"split.md":  "API-KEY API.KEY API KEY E-203",
		"number.md": "# 设备203告警\n独立编号。",
		"point.md":  "203. 记录。",
		"part.md":   "设备203.1告警，E-203 203_1 203-1。",
	}
	for _, e := range retrievalEngines(t, docs) {
		scope := run(t, e, "files.tree", core.Request{SaveScope: "required"})
		for _, within := range []string{"", scope.Handle} {
			for q, want := range map[string][]string{
				"E203": {"plain.md", "anchor.md"}, "API_KEY": {"plain.md", "em.md", "bold.md"},
				"203.": {"number.md", "point.md"}, "设备203告警": {"number.md"},
			} {
				got := run(t, e, "search.keyword", core.Request{Q: q, Within: within, CountBy: "files", RequireComplete: true})
				if got.Returned != len(want) || *got.Total.Value != len(want) || *got.MatchedChunks != len(want) {
					t.Errorf("%s %s: want %v, got %d files and %d chunks", e.Mode, q, want, *got.Total.Value, *got.MatchedChunks)
				}
				for _, hit := range got.Items {
					if !slices.Contains(want, hit.Path) {
						t.Errorf("%s %s: unexpected hit in %s", e.Mode, q, hit.Path)
					}
				}
			}
		}
	}
}

func TestStrictNumericToken(t *testing.T) {
	docs := map[string]string{"number.md": "203", "code.md": "E-203", "decimal.md": "203.1"}
	for _, e := range retrievalEngines(t, docs) {
		scope := run(t, e, "files.tree", core.Request{SaveScope: "required"})
		if scope.Handle == "" {
			t.Fatal("missing tree scope")
		}
		for _, within := range []string{"", scope.Handle} {
			for path, q := range docs {
				got := run(t, e, "search.keyword", core.Request{Q: q, Within: within, CountBy: "files", RequireComplete: true})
				if got.Total.Value == nil || *got.Total.Value != 1 || got.MatchedChunks == nil || *got.MatchedChunks != 1 || len(got.Items) != 1 || got.Items[0].Path != path {
					t.Errorf("%s within=%t q=%s: want only %s, got %s / %s chunks", e.Mode, within != "", q, path, core.JSON(got.Total), core.JSON(got.MatchedChunks))
					continue
				}
				read := run(t, e, "files.read", core.Request{Ref: got.Items[0].Ref}).Data.(core.ReadData)
				if read.Path != path || read.Text != q || read.Edition != got.Items[0].Edition {
					t.Errorf("%s q=%s: wrong source %s %q", e.Mode, q, read.Path, read.Text)
				}
			}
		}
	}
}

func TestStrictIdentifierAcrossDictionariesAndSamePaths(t *testing.T) {
	s, e := setup(t)
	must(t, s.CreateKB(ctx, "other", "Other"))
	kbs := []string{"demo", "other"}
	plain := pubInKBWithDict(t, s, "demo", "manual.md", "# 北站\n设备RX77异常。\n## 跟进\n设备RX77异常已处理。", nil)
	dict := []string{"RX", "设备"}
	other := pubInKBWithDict(t, s, "other", "manual.md", "# 南站\n设备RX77异常。", dict)
	pubInKBWithDict(t, s, "other", "near.md", "设备RX770异常。设备RX77-2异常。", dict)
	tree := run(t, e, "files.tree", core.Request{Kbs: kbs, SaveScope: "required"})
	for _, within := range []string{"", tree.Handle} {
		req := core.Request{Kbs: kbs, Within: within, Q: "设备RX77异常", CountBy: "files", RequireComplete: true, Limit: 1, PerFile: 1, SaveScope: "required"}
		got := run(t, e, "search.keyword", req)
		if got.Total.Unit != "files" || *got.Total.Value != 2 || got.MatchedChunks == nil || *got.MatchedChunks != 3 || got.Returned != 1 || got.NextCursor == "" {
			t.Fatalf("within=%t: got total=%s matched_chunks=%s, want 2 files / 3 chunks", within != "", core.JSON(got.Total), core.JSON(got.MatchedChunks))
		}
		checkSavedScope(t, e, got, core.SavedScope{Members: 2, Unit: "chunks", Basis: "candidate", Reason: "per_file"})
		page := run(t, e, "results.page", core.Request{Kbs: kbs, ResultID: got.ResultID, Cursor: got.NextCursor})
		if page.Returned != 1 || page.NextCursor != "" || got.Items[0].KB == page.Items[0].KB {
			t.Fatal("missing same-path result from another KB")
		}
		for _, item := range []core.Item{got.Items[0], page.Items[0]} {
			want := map[string]core.Document{"demo": plain, "other": other}[item.KB]
			read := run(t, e, "files.read", core.Request{Kbs: kbs, Ref: item.Ref}).Data.(core.ReadData)
			if read.KB != want.KB || read.Path != want.Path || read.Edition != want.Edition || !strings.Contains(read.Text, "设备RX77异常") {
				t.Fatalf("wrong source for %s: %s/%s %q", item.KB, read.KB, read.Path, read.Text)
			}
		}
		scoped := run(t, e, "files.grep", core.Request{Kbs: kbs, Within: got.Handle, Pattern: "RX77", GrepUnit: "files", RequireComplete: true})
		if scoped.Total.Scope != "candidate" || *scoped.Total.Value != 2 || scoped.Returned != 2 {
			t.Fatal(scoped.Total, scoped.Returned)
		}
	}
}
