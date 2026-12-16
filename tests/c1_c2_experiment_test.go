package tests

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"testing"

	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
)

const (
	c1IDClass  = `[A-Za-z0-9_Ａ-Ｚａ-ｚ０-９＿]`
	c1SepClass = `[-－‐‑–−._．]`
	c1LeftExt  = `(?:` + c1IDClass + `+` + c1SepClass + `)*` + c1IDClass + `*`
	c1RightExt = c1IDClass + `*(?:` + c1SepClass + c1IDClass + `+)*`
)

// filterC1BoundedMatches mirrors scripts/route_eval.py:filter_bounded_code_matches
// on real files.grep items produced by Go RE2.
func filterC1BoundedMatches(items []core.Item, corePattern string) (kept []core.Item, rejected []string) {
	coreRE := regexp.MustCompile(`^(?:` + corePattern + `)$`)
	for _, it := range items {
		if coreRE.MatchString(it.Text) {
			kept = append(kept, it)
		} else {
			rejected = append(rejected, it.Text)
		}
	}
	return kept, rejected
}

// TestC1TokenizationVsFilesGrepAndReadback directly verifies R10/T10 against
// core/parse.go tokenization, real SQLite FTS5 / Local engines, Go RE2 files.grep,
// and files.read ref readback.
func TestC1TokenizationVsFilesGrepAndReadback(t *testing.T) {
	// 1. Direct inspection of core/parse.go tokenization semantics.
	if got := core.Terms("E203", true); !reflect.DeepEqual(got, []string{"e203"}) {
		t.Fatalf("Terms(E203) = %v", got)
	}
	if got := core.Terms("Ｅ２０３", true); !reflect.DeepEqual(got, []string{"ｅ２０３"}) {
		t.Fatalf("Terms(Ｅ２０３) = %v, expected no automatic fullwidth folding", got)
	}
	if got := core.Terms("E-417", true); !reflect.DeepEqual(got, []string{"e-417"}) {
		t.Fatalf("Terms(E-417) = %v", got)
	}
	if got := core.Terms("E417", true); !reflect.DeepEqual(got, []string{"e417"}) {
		t.Fatalf("Terms(E417) = %v", got)
	}
	if got := core.Terms("E－417", true); !reflect.DeepEqual(got, []string{"e", "417"}) {
		t.Fatalf("Terms(E－417) = %v, expected fullwidth hyphen split", got)
	}
	if got := core.Terms("E2030", false); !reflect.DeepEqual(got, []string{"e2030"}) {
		t.Fatalf("Terms(E2030) = %v", got)
	}

	docs := map[string]string{
		"codes/errors.md": `---
title: "采集网关错误码"
---
# 采集网关错误码

## E203
E203 表示日志写入队列已满，新的记录会被丢弃。

## E2030
E2030 表示远程采集服务握手失败，和 E203 无关。

## E2031
E2031 表示采集证书已过期。

## E-417
E-417 是旧版固件的编号写法，表示时钟同步失败。
`,
		"codes/legacy-scan.md": `---
title: "旧手册扫描件摘录"
---
# 旧手册扫描件摘录

扫描件把错误码写成全角字符：Ｅ２０３ 出现时表示缓冲区已满。
旧表也写过 Ｅ－４１７ 与小写 ｅ２０３。
`,
		"codes/edge-cases.md": `---
title: "编号边界与连续出现样本"
---
# 编号边界与连续出现样本

重复连续：E203,E203 E203/E203 Ｅ２０３、Ｅ２０３ (E203) See E203.
混合行：E2030,E203,E2031,Ｅ２０３
负例长编号：XE203 E203A E203_1 PRE_E203 E203-1 E203.1 v1.E203 E203E203 Ｅ２０３０ E-417-2 2025-E-417
同形异义：零件 M10 螺栓与模块 M-10 以及全角 Ｍ－１０ 属于不同业务编号。
`,
	}

	// Build both Server (SQLite FTS5) and Local engines on the exact same corpus.
	s, srvEngine := setup(t)
	localRoot := t.TempDir()
	for rel, content := range docs {
		pub(t, s, rel, content)
		full := filepath.Join(localRoot, filepath.FromSlash(rel))
		must(t, os.MkdirAll(filepath.Dir(full), 0755))
		must(t, os.WriteFile(full, []byte(content), 0600))
	}
	localRepo := &adapters.Local{Root: localRoot, Origin: "local-c1", KB: "demo", CacheDir: t.TempDir()}
	localEngine := &core.Engine{Repo: localRepo, Mode: "local"}

	engines := []struct {
		name   string
		engine *core.Engine
	}{
		{name: "server", engine: srvEngine},
		{name: "local", engine: localEngine},
	}

	e203Core := `[EeＥｅ][-－‐‑–−]?[2２][0０][3３]`
	e203Pattern := c1LeftExt + e203Core + c1RightExt
	if len(e203Pattern) > 512 {
		t.Fatalf("E203 bounded pattern exceeds 512 bytes: %d", len(e203Pattern))
	}
	e417Core := `[EeＥｅ][-－‐‑–−]?[4４][1１][7７]`
	e417Pattern := c1LeftExt + e417Core + c1RightExt
	m10LooseCore := `[MmＭｍ][-－‐‑–−]?[1１][0０]`
	m10StrictCore := `[MmＭｍ][-－‐‑–−][1１][0０]`
	absentCore := `[EeＥｅ][-－‐‑–−]?[9９][9９][9９][9９]`

	for _, tc := range engines {
		t.Run(tc.name, func(t *testing.T) {
			// A. Baseline exact search.keyword misses fullwidth Ｅ２０３ and hyphenated E-417.
			kwE203 := run(t, tc.engine, "search.keyword", core.Request{Q: "E203", Limit: 20})
			for _, it := range kwE203.Items {
				if it.Path == "codes/legacy-scan.md" {
					t.Fatalf("exact keyword unexpectedly matched fullwidth doc in %s", tc.name)
				}
			}
			kwE417 := run(t, tc.engine, "search.keyword", core.Request{Q: "E417", Limit: 20})
			if kwE417.Returned != 0 {
				t.Fatalf("exact keyword(E417) returned %d in %s, expected 0", kwE417.Returned, tc.name)
			}

			// B. C1 bounded files.grep recovers halfwidth + fullwidth + repeated/consecutive E203
			//    while rejecting every adjacent longer identifier.
			grepE203 := run(t, tc.engine, "files.grep", core.Request{Pattern: e203Pattern, Limit: 100})
			kept, rejected := filterC1BoundedMatches(grepE203.Items, e203Core)

			// Verify both target files are recovered and readable via files.read.
			var sawErrors, sawLegacy bool
			var edgeKeptTexts []string
			for _, it := range kept {
				if it.Path == "codes/errors.md" && it.Text == "E203" {
					sawErrors = true
					rd := run(t, tc.engine, "files.read", core.Request{Ref: it.Ref})
					data, ok := rd.Data.(core.ReadData)
					if !ok || data.Text != "E203" || data.Kind != "document_range" {
						t.Fatalf("readback failed for errors.md match: %+v", rd.Data)
					}
				}
				if it.Path == "codes/legacy-scan.md" && it.Text == "Ｅ２０３" {
					sawLegacy = true
					rd := run(t, tc.engine, "files.read", core.Request{Ref: it.Ref})
					data, ok := rd.Data.(core.ReadData)
					if !ok || data.Text != "Ｅ２０３" || data.Kind != "document_range" {
						t.Fatalf("readback failed for legacy-scan.md match: %+v", rd.Data)
					}
				}
				if it.Path == "codes/edge-cases.md" {
					edgeKeptTexts = append(edgeKeptTexts, it.Text)
				}
			}
			if !sawErrors || !sawLegacy {
				t.Fatalf("expected both errors.md and legacy-scan.md recovered, got errors=%v legacy=%v", sawErrors, sawLegacy)
			}
			// Repeated & consecutive occurrences must ALL be preserved (8 on line 6 + 2 on line 7 = 10).
			wantEdge := []string{"E203", "E203", "E203", "E203", "Ｅ２０３", "Ｅ２０３", "E203", "E203", "E203", "Ｅ２０３"}
			if !reflect.DeepEqual(edgeKeptTexts, wantEdge) {
				t.Fatalf("edge-cases kept = %v, want %v", edgeKeptTexts, wantEdge)
			}
			// Every negative long identifier must appear in rejected (not kept).
			rejSet := map[string]bool{}
			for _, r := range rejected {
				rejSet[r] = true
			}
			for _, bad := range []string{"E2030", "E2031", "XE203", "E203A", "E203_1", "PRE_E203", "E203-1", "E203.1", "v1.E203", "E203E203", "Ｅ２０３０"} {
				if !rejSet[bad] {
					t.Fatalf("expected extended token %q to be captured & rejected; rejected=%v", bad, rejected)
				}
			}

			// C. Hyphen variants: E417 recovers E-417 & Ｅ－４１７ and rejects E-417-2 & 2025-E-417.
			grepE417 := run(t, tc.engine, "files.grep", core.Request{Pattern: e417Pattern, Limit: 100})
			kept417, rej417 := filterC1BoundedMatches(grepE417.Items, e417Core)
			var texts417 []string
			for _, it := range kept417 {
				texts417 = append(texts417, it.Text)
			}
			if !reflect.DeepEqual(texts417, []string{"E-417", "E-417", "Ｅ－４１７"}) {
				t.Fatalf("E417 kept = %v", texts417)
			}
			if !reflect.DeepEqual(rej417, []string{"E-417-2", "2025-E-417"}) {
				t.Fatalf("E417 rejected = %v", rej417)
			}

			// D. Homographic different business codes (PRD D4 evidence):
			//    hyphen-loose merges M10 & M-10; hyphen-strict keeps only M-10 / Ｍ－１０.
			grepM10Loose := run(t, tc.engine, "files.grep", core.Request{Pattern: c1LeftExt + m10LooseCore + c1RightExt, Limit: 100})
			keptM10Loose, _ := filterC1BoundedMatches(grepM10Loose.Items, m10LooseCore)
			if len(keptM10Loose) != 3 {
				t.Fatalf("hyphen-loose M-10 matched %d items, want 3 (M10, M-10, Ｍ－１０)", len(keptM10Loose))
			}
			grepM10Strict := run(t, tc.engine, "files.grep", core.Request{Pattern: c1LeftExt + m10StrictCore + c1RightExt, Limit: 100})
			keptM10Strict, _ := filterC1BoundedMatches(grepM10Strict.Items, m10StrictCore)
			if len(keptM10Strict) != 2 {
				t.Fatalf("hyphen-strict M-10 matched %d items, want 2 (M-10, Ｍ－１０)", len(keptM10Strict))
			}

			// E. Absent code confirms exact zero.
			grepAbsent := run(t, tc.engine, "files.grep", core.Request{Pattern: c1LeftExt + absentCore + c1RightExt, Limit: 100})
			if grepAbsent.Returned != 0 || grepAbsent.Total.Accuracy != "exact" || !grepAbsent.Total.CalculationComplete || *grepAbsent.Total.Value != 0 {
				t.Fatalf("absent code grep = %+v", grepAbsent)
			}
		})
	}
}
