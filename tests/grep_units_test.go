package tests

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/contracts"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/server"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func TestGrepUnitsPreserveCountsAndReferences(t *testing.T) {
	const pattern = `\bRV-742\b`
	for _, e := range retrievalEngines(t, map[string]string{
		"a.md": "# 巡检\n🙂 RV-742 / RV-742\n## 复核\n再次出现 RV-742。\n## 备注\n未处理\n",
		"b.md": "RV-7420 与 RV-742A\nRV-742 复测",
		"c.md": "RV-7420\n",
	}) {
		t.Run(e.Mode, func(t *testing.T) {
			for _, tc := range []struct {
				unit string
				want int
			}{{"matches", 4}, {"lines", 3}, {"files", 2}} {
				req := core.Request{Pattern: pattern, GrepUnit: tc.unit, RequireComplete: true, SaveScope: "required", Limit: 1, MaxChars: 2}
				r := run(t, e, "files.grep", req)
				if r.Total.Unit != tc.unit || *r.Total.Value != tc.want || r.Total.Accuracy != "exact" || r.Returned != 1 || !r.Items[0].More || r.NextCursor == "" {
					t.Fatal(tc.unit, r.Total, r.Items)
				}
				next := run(t, e, "results.page", core.Request{ResultID: r.ResultID, Cursor: r.NextCursor, Limit: 10, MaxChars: 500})
				if next.Returned != tc.want-1 || core.JSON(next.Total) != core.JSON(r.Total) || next.NextCursor != "" {
					t.Fatal(tc.unit, next.Total, next.Items)
				}
				first := r.Items[0]
				read := run(t, e, "files.read", core.Request{Ref: first.Ref}).Data.(core.ReadData)
				want := "🙂 RV-742 / RV-742"
				if tc.unit == "matches" {
					want = "RV-742"
				}
				if read.Text != want || first.LineStart != 2 || first.LineEnd != 2 || first.CharEnd-first.CharStart != len([]rune(want)) {
					t.Fatal(tc.unit, first, read)
				}
				if tc.unit == "files" {
					checkSavedScope(t, e, r, core.SavedScope{Members: 2, Unit: "files", Basis: "corpus"})
					if next.Items[0].Path != "b.md" || next.Items[0].Text != "RV-742 复测" {
						t.Fatal(next.Items)
					}
				}
				// 文件范围保留备注，匹配和行范围只保留相关块。
				notes := run(t, e, "files.grep", core.Request{Pattern: "未处理", Within: r.Handle})
				if (tc.unit == "files") != (notes.Returned == 1) {
					t.Fatal(tc.unit, notes.Total)
				}
			}
			for _, unit := range []string{"", "matches", "lines", "files"} {
				r := run(t, e, "files.grep", core.Request{Pattern: "复核\n再次", GrepUnit: unit})
				if (unit == "" || unit == "matches") != (r.Returned == 1) {
					t.Fatal(unit, r.Total)
				}
			}
		})
	}
}

func TestGrepFilesPreservesInputScope(t *testing.T) {
	for _, e := range retrievalEngines(t, map[string]string{
		"a.md": "---\nid: META\n---\n## 一\nTARGET ready\n## 二\nTARGET retry\n## 三\nexcluded",
		"b.md": "---\nid: META\n---\n",
	}) {
		t.Run(e.Mode, func(t *testing.T) {
			files := run(t, e, "files.grep", core.Request{Pattern: "META", GrepUnit: "files", SaveScope: "required"})
			checkSavedScope(t, e, files, core.SavedScope{Members: 2, Unit: "files", Basis: "corpus"})
			lines := run(t, e, "files.grep", core.Request{Pattern: "META", GrepUnit: "lines", Within: files.Handle})
			if lines.Handle != "" || lines.Returned != 2 {
				t.Fatal(lines)
			}
			seed := run(t, e, "search.keyword", core.Request{Q: "TARGET", PerFile: 1, SaveScope: "required"})
			r := run(t, e, "files.grep", core.Request{Pattern: "TARGET", GrepUnit: "files", Within: seed.Handle, SaveScope: "required"})
			checkSavedScope(t, e, r, core.SavedScope{Members: 1, Unit: "chunks", Basis: "candidate"})
			if r.Total.Scope != "candidate" || *r.Total.Value != 1 {
				t.Fatal(r.Total)
			}
			miss := run(t, e, "files.grep", core.Request{Pattern: "excluded", GrepUnit: "files", Within: r.Handle, RequireComplete: true})
			if miss.Total.Scope != "candidate" || miss.Total.Accuracy != "exact" || *miss.Total.Value != 0 || miss.Handle != "" {
				t.Fatal(miss.Total, miss.Handle)
			}
			again := run(t, e, "files.grep", core.Request{Pattern: "excluded|META|TARGET", GrepUnit: "lines", Within: r.Handle})
			if again.Returned != 1 || again.Items[0].Text != r.Items[0].Text {
				t.Fatal("file grouping widened the original block scope", again.Items)
			}
		})
	}
}

func TestGrepUnitsCapacityAndLifecycle(t *testing.T) {
	s, e := setup(t)
	pub(t, s, "rows.md", strings.Repeat("x", 400)+"\nx again")
	e.MaxItems = 1
	for _, unit := range []string{"matches", "lines"} {
		_, err := e.Run(ctx, "files.grep", core.Request{Kbs: []string{"demo"}, Pattern: "x", GrepUnit: unit}, "tester")
		code(t, err, "RESULT_TOO_LARGE")
	}
	one := run(t, e, "files.grep", core.Request{Pattern: "x{2}", GrepUnit: "lines"})
	if *one.Total.Value != 1 || len(one.Items[0].Text) != 400 {
		t.Fatal(one)
	}
	first := run(t, e, "files.grep", core.Request{Pattern: "x", GrepUnit: "files", SaveScope: "required"})
	pub(t, s, "rows.md", "changed")
	old := run(t, e, "files.grep", core.Request{Within: first.Handle, Pattern: "again", GrepUnit: "lines"})
	if old.Returned != 1 || old.Items[0].Text != "x again" || old.Items[0].Edition != first.Items[0].Edition {
		t.Fatal(old)
	}
	must(t, s.Withdraw(ctx, "demo", "rows.md"))
	_, err := e.Run(ctx, "files.read", core.Request{Kbs: []string{"demo"}, Ref: first.Items[0].Ref}, "tester")
	code(t, err, "REF_WITHDRAWN")
	_, err = e.Run(ctx, "files.grep", core.Request{Kbs: []string{"demo"}, Pattern: "x", Within: first.Handle, GrepUnit: "files"}, "tester")
	code(t, err, "VIEW_INVALIDATED")
}

func TestGrepUnitTransports(t *testing.T) {
	s, _ := setup(t)
	pub(t, s, "one.md", "M-42 M-42\nM-42")
	must(t, s.CreateKB(ctx, "other", "Other"))
	doc, err := core.Parse("other", "one.md", "M-42", core.ID("ed_"), "manual")
	must(t, err)
	must(t, s.Stage(ctx, doc))
	must(t, s.Publish(ctx, doc, store.Job{}, "", ""))
	key, err := s.CreateKey(ctx, "grep", "reader", []string{"demo", "other"})
	must(t, err)
	ts := httptest.NewServer(server.New(s, &build.Builder{Store: s}, nil))
	defer ts.Close()
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	must(t, os.WriteFile(keyFile, []byte(key), 0600))
	base := []string{"--config", filepath.Join(dir, "profile.json"), "--kb", "demo,other", "--server", ts.URL, "--key-file", keyFile}
	args := map[string]any{"pattern": "M-42", "kbs": []string{"demo", "other"}, "grep_unit": "files", "compact": true}
	for _, v := range []map[string]any{
		checkedMCP(t, runHTTPMCPCall(t, ts.URL, key, "files_grep", args)),
		checkedMCP(t, runStdioMCPCall(t, base, "files_grep", args)),
		object(t, cliQuery(t, base, "files", "grep", "M-42", "--grep-unit", "files", "--compact")),
	} {
		var r core.Response
		must(t, json.Unmarshal([]byte(core.JSON(v)), &r))
		if r.Returned != 2 || *r.Total.Value != 2 || r.Total.Unit != "files" || r.Items[0].KB == r.Items[1].KB || r.Items[0].Text != "M-42 M-42" || r.Items[0].Ref == "" {
			t.Fatal(r)
		}
	}
	for action, payload := range map[string]string{
		"files.grep":     `{"pattern":"x","grep_unit":"bad"}`,
		"search.keyword": `{"q":"x","grep_unit":"files"}`,
	} {
		spec, _ := contracts.Find(action)
		_, err := contracts.Decode(spec, []byte(payload))
		code(t, err, "INVALID_ARGUMENT")
	}
}

func TestLocalGrepFileScopeAcrossDirectoryChanges(t *testing.T) {
	root := t.TempDir()
	for _, sub := range []string{"north", "south"} {
		must(t, os.Mkdir(filepath.Join(root, sub), 0700))
		must(t, os.WriteFile(filepath.Join(root, sub, "manual.md"), []byte("RX77 "+sub+"\n## 跟进\n待复核"), 0600))
	}
	base := []string{"--config", filepath.Join(t.TempDir(), "client.json"), "--local", root, "--kb", "demo", "--compact"}
	search := func() core.Response {
		t.Helper()
		var r core.Response
		must(t, json.Unmarshal(cliQuery(t, base, "files", "grep", "RX77", "--grep-unit", "files"), &r))
		return r
	}
	both := search()
	if both.Returned != 2 || both.Items[0].Ref == both.Items[1].Ref || both.Total.Unit != "files" {
		t.Fatal("same-named files must have distinct source references")
	}
	north := filepath.Join(root, "north", "manual.md")
	south := filepath.Join(root, "south", "manual.md")
	must(t, os.Remove(south))
	one := search()
	if one.Returned != 1 || one.Items[0].Ref != both.Items[0].Ref || one.Items[0].Path != "north/manual.md" {
		t.Fatal("deleting a nonmember changed the remaining file reference")
	}
	// 同名文件重新出现后，已保存的文件范围仍只覆盖原来入选的那一份。
	must(t, os.WriteFile(south, []byte("RX77 south\n待复核"), 0600))
	args := map[string]any{"within": one.Handle, "pattern": "待复核", "grep_unit": "lines"}
	rows := checkedMCP(t, runStdioMCPCall(t, base, "files_grep", args))
	if rows["returned"] != float64(1) || rows["items"].([]any)[0].(map[string]any)["path"] != "north/manual.md" {
		t.Fatal("file scope included a new same-named file")
	}
	st, err := os.Stat(north)
	must(t, err)
	must(t, os.WriteFile(north, []byte("RX99 north\n## 跟进\n待复核"), 0600))
	must(t, os.Chtimes(north, st.ModTime(), st.ModTime()))
	for tool, input := range map[string]map[string]any{"files_grep": args, "files_read": {"ref": one.Items[0].Ref}} {
		if got := mcpToolErrorCode(t, runStdioMCPCall(t, base, tool, input)); got != "SCOPE_CHANGED" {
			t.Fatalf("%s on modified member: got %s", tool, got)
		}
	}
	if fresh := search(); fresh.Returned != 1 || fresh.Items[0].Path != "south/manual.md" {
		t.Fatal("fresh search did not reflect the equal-size edit")
	}
}
