package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestLocalDataEmbeddedCLI(t *testing.T) {
	if err := exec.Command("python3", "-P", "-B", "-c", "import sys; sys.exit(sys.version_info < (3, 11))").Run(); err != nil {
		t.Skip("需 Python 3.11+ 才能测试离线表查询")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "小型 工单.csv")
	out := filepath.Join(dir, "notes")
	mapping := filepath.Join(dir, "mapping.json")
	for name, data := range map[string]string{
		source:  "id,team,title,body\n01,研发,标题,第一条\n02,研发,标题,第二条\n",
		mapping: `{"source_id":"sample","id":"id","title":"title","body":"body","fields":{"team":{"column":"team","type":"string"}}}`,
	} {
		if err := os.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) map[string]any {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if err := Main(args, &stdout, &stderr); err != nil || stderr.Len() != 0 {
			t.Fatalf("%v: %v %s", args, err, stderr.String())
		}
		var result map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if v := run("data", "inspect", source); v["source_type"] != "csv" {
		t.Fatal(v)
	}
	if v := run("data", "query", source, "--group-by", "team", "--distinct-by", "id", "--limit", "0"); v["distinct_count"] != float64(2) || v["total"] != float64(1) || v["returned"] != float64(0) {
		t.Fatal(v)
	}
	exp := []string{"data", "export", source, "--mapping", mapping, "--out", out}
	if v := run(append(exp, "--dry-run")...); v["dry_run"] != true || v["files"] != float64(2) {
		t.Fatal(v)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("预览不应写入目录", err)
	}
	run(exp...)
	args := []string{"--local", out, "--kb", "demo", "--config", filepath.Join(dir, "config.json")}
	hit := run(append(args, "+ask", "01", "--limit", "1")...)
	doc := hit["items"].([]any)[0].(map[string]any)
	if doc["fields"].(map[string]any)["record_id"] != "01" || doc["ranking"] != "exact_record_id" {
		t.Fatal(doc)
	}
	if v := run(append(args, "data", "aggregate", "--group-by", "fields.team", "--distinct-by", "fields.record_id")...); v["data"].(map[string]any)["distinct_count"] != float64(2) {
		t.Fatal(v)
	}
	for _, args := range [][]string{exp, {"data", "query", source, "--filters", "[]", "--filters=[]"}, {"data", "query", source, "--sql", "select 1"}} {
		var stdout, stderr bytes.Buffer
		if err := Main(args, &stdout, &stderr); err == nil || stdout.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("invalid request succeeded or emitted a partial response: %v %v", args, err)
		}
	}
}
