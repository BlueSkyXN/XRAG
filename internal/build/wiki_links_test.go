package build

import (
	"context"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/core"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func TestWikiLinksPublishedEvidence(t *testing.T) {
	ctx := context.Background()
	s := openScopedTestStore(t, "demo", "other")
	b := Builder{Store: s}
	add := func(kb, title, kind string, publish bool) store.Knowledge {
		t.Helper()
		evidence, err := core.Parse(kb, core.ID("ref_")+".md", "资料", core.ID("ed_"), "manual")
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Stage(ctx, evidence); err != nil {
			t.Fatal(err)
		}
		if err = s.Publish(ctx, evidence, store.Job{}, "", ""); err != nil {
			t.Fatal(err)
		}
		ref := core.ChunkItem(evidence.Chunks[0], s.OriginID()).Ref
		k, err := s.SaveKnowledge(ctx, store.Knowledge{KB: kb, Title: title, Kind: kind, Body: "合成内容", Refs: []string{ref}})
		if err != nil {
			t.Fatal(err)
		}
		if publish {
			page, err := core.Parse(kb, "_knowledge/"+k.ID+".md", "# "+title+"\n"+k.Body, core.ID("ed_"), "managed")
			if err != nil {
				t.Fatal(err)
			}
			page.Kind = kind
			if err = s.Stage(ctx, page); err != nil {
				t.Fatal(err)
			}
			if err = s.Publish(ctx, page, store.Job{}, k.ID, k.Draft); err != nil {
				t.Fatal(err)
			}
		}
		return k
	}
	target := add("demo", "目标", "wiki", true)
	add("other", "目标", "wiki", true)
	add("demo", "重名", "wiki", true)
	add("demo", "重名", "wiki", true)
	add("demo", "草稿", "wiki", false)
	add("demo", "普通", "case", true)
	add("demo", "引文", "wiki", true)
	add("demo", "代码", "wiki", true)
	add("demo", "跨块", "wiki", true)
	target.Expected, target.Title = target.Draft, "改名草稿"
	if _, err := s.SaveKnowledge(ctx, target); err != nil {
		t.Fatal(err)
	}

	body := "# 引文\n🙂 [[目标#结论|短名]] [[目标]] [[目标#^block]]\n[[改名草稿]] [[重名]] [[草稿]] [[引文]] [[普通]]\n" +
		"[代码](代码.md) `[[代码]]`\n```\n" + strings.Repeat("甲", 120) + "\n[[代码]]\n```\n## 续\n![[目标#^block]]"
	d, err := core.ParseWithLimit("demo", "entry.md", body, "ed", "managed", 100)
	if err != nil {
		t.Fatal(err)
	}
	got := b.WikiLinks(ctx, d)
	if len(got) != 2 || got[0].ChunkID == got[1].ChunkID || got[0].Evidence != "[[目标#结论|短名]]" || got[1].Evidence != "![[目标#^block]]" {
		t.Fatal(core.JSON(got))
	}
	for _, edge := range got {
		if edge.From != "Wiki:引文" || edge.To != "Wiki:目标" || edge.Relation != "links_to" || edge.Origin != "wiki" {
			t.Fatal(edge)
		}
	}

	cross, err := core.ParseWithLimit("demo", "entry.md", strings.Repeat("中", 98)+"[[跨块]]", "ed", "managed", 100)
	if err != nil {
		t.Fatal(err)
	}
	if edges := b.WikiLinks(ctx, cross); len(edges) != 0 {
		t.Fatal(edges)
	}

	chunks := []core.Chunk{{ID: "x", Text: "```\n[[代码]]"}, {ID: "y", Text: "[[代码]]\n```\n[[目标|别名]]"}}
	legacy := core.Document{KB: "demo", Title: "引文", Chunks: chunks}
	got = b.WikiLinks(ctx, legacy)
	if len(got) != 1 || got[0].Evidence != "[[目标|别名]]" || got[0].ChunkID != "y" || chunks[1].Start != 0 {
		t.Fatal(got)
	}
}
