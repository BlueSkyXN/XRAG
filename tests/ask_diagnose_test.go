package tests

import (
	"fmt"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/server"
)

func TestDiagnoseAskExactStagesAtTraceLimit(t *testing.T) {
	s, _ := setup(t)
	app := server.New(s, nil, nil)
	// 短段落占满词法窗口，手册中的编号小节靠标题补回。两个精确阶段各记录前 30 个 ID。
	pub(t, s, "log.md", strings.Repeat("## 日志\nNV-418 NV-418 NV-418\n", 501))
	for n := 1; n <= 31; n++ {
		pub(t, s, fmt.Sprintf("guide-%02d.md", n), "# 手册\n## NV-418\n"+strings.Repeat("检查开关状态。", 20))
		if n < 30 {
			continue
		}
		t.Run(fmt.Sprintf("%d_sections", n), func(t *testing.T) {
			raw, err := app.Execute(ctx, admin6(), "+ask", []byte(`{"kbs":["demo"],"q":"NV-418","semantic":false,"limit":50,"max_chars":20000}`))
			must(t, err)
			r := raw.(core.Response)
			if r.Returned != n+3 || r.Items[0].Path != "guide-01.md" || r.Items[n].Path != "log.md" {
				t.Fatalf("预期补回 %d 篇手册并保留 3 个日志块，实际为 %v", n, headingHits(r))
			}
			check := func(path, wantStatus string) {
				t.Helper()
				d, err := s.Diagnose(ctx, admin6(), r.QueryID, "demo", path, "")
				must(t, err)
				if d["reran_query"] != false || d["model_calls"] != 0 || d["returned_on_recorded_page"] != true {
					t.Fatal("诊断应只使用已保存的查询和指定文件")
				}
				stages := map[string]map[string]any{}
				for _, st := range d["stages"].([]map[string]any) {
					stages[st["stage"].(string)] = st
				}
				if stages["keyword"]["stage_count"] != 500 || stages["fusion"]["stage_count"] != 200 ||
					stages["keyword_candidate_window"]["ids_complete"] != false {
					t.Fatal("未触发词法和融合截断，或误将只记数量的阶段视为存齐 ID")
				}
				for _, name := range []string{"exact_name", "exact_code_heading"} {
					st := stages[name]
					if st["stage_count"] != n || st["recorded_ids"] != 30 || st["ids_complete"] != (n == 30) || st["status"] != wantStatus {
						t.Errorf("%s 预期 %s，实际 %v", path, wantStatus, st)
					}
				}
			}
			check("guide-01.md", "observed")
			if n == 30 {
				check("log.md", "not_observed_in_recorded_stage")
			} else {
				check("guide-31.md", core.ExecStatusInsufficientRecord)
				check("log.md", core.ExecStatusInsufficientRecord)
			}
		})
	}
}
