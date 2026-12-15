package tests

import (
	"strings"
	"testing"
	"github.com/BlueSkyXN/XRAG/adapters"
	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/build"
	"github.com/BlueSkyXN/XRAG/internal/store"
	"github.com/BlueSkyXN/XRAG/research"
)

func TestMissingBuildPluginsDoNotBlockRetrieval(t *testing.T) {
	s, _ := setup(t)
	pub(t, s, "manual/errors.md", "# 错误码\n\nE203 表示日志写入队列已满。")
	setopts(t, s, store.KBSettings{ParserPlugin: "parser-missing", Graph: adapters.GraphOptions{Plugin: "extractor-missing"}})
	b := &build.Builder{Store: s}
	_, err := b.ForKB(ctx, "demo")
	code(t, err, "CAPABILITY_UNAVAILABLE")
	eng, err := b.EngineFor(ctx, []string{"demo"})
	must(t, err)
	if r := run(t, eng, "search.keyword", core.Request{Q: "E203"}); r.Returned == 0 {
		t.Fatal(r)
	}
	if r := run(t, eng, "+ask", core.Request{Q: "E203 是什么错误"}); r.Returned == 0 {
		t.Fatal(r)
	}
	j := claim(t, s, "build", map[string]any{"mode": "incremental"})
	b.Execute(ctx, j)
	job, err := s.Job(ctx, j.ID)
	must(t, err)
	if job.State != "failed" || !strings.Contains(job.Error, "plugin not found") {
		t.Fatalf("build must still report the missing plugin: %+v", job)
	}
	rec := research.Recipe{Version: "xrag.recipe/v1", Name: "plugin-missing", Steps: []research.RecipeStep{{Action: "search.keyword", Arguments: core.Request{Q: "$input"}}, {Action: "files.read", Arguments: core.Request{Ref: "$last.ref"}}}}
	j = claim(t, s, "recipe", build.InvestigationRequest{Task: research.Task{KB: "demo", Goal: "E203"}, Recipe: &rec})
	b.Execute(ctx, j)
	job, err = s.Job(ctx, j.ID)
	must(t, err)
	if job.State != "succeeded" || !strings.Contains(string(job.Result), "recipe_completed") {
		t.Fatalf("a read-only recipe must run without build plugins: %+v", job)
	}
}
