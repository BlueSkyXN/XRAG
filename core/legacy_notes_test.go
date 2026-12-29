package core

import (
	"slices"
	"testing"
)

func TestProjectLegacyNotePreservesPublishedFieldsAndPositions(t *testing.T) {
	body := "---\nTitle: Maritime\nAliases: ['Delta, Ocean', RO]\nTags: [旧版, Projects/A]\nscore: 77\n---\n# Header\n[[参考]]"
	d, err := Parse("demo", "a.md", body, "old", "manual")
	if err != nil {
		t.Fatal(err)
	}
	// 旧轻量解析器未识别 Title，按逗号拆开了单引号中的别名。score 经过了库字段类型转换。
	d.Title = "Header"
	d.Fields = map[string]any{"Title": "Maritime", "aliases": []any{"stale"}, "Aliases": []any{"Delta", "Ocean", "RO"}, "Tags": []any{"旧版", "Projects/A"}, "score": "77"}
	d.Chunks[0].Fields = d.Fields
	d.Chunks[0].Title = d.Title
	original := JSON(d)
	copy := d
	ProjectLegacyNote(&copy)
	if copy.Title != "Maritime" || copy.Fields["score"] != "77" || copy.Fields["Aliases"] != nil || copy.Fields["Tags"] != nil ||
		!slices.Equal(copy.Note.Aliases, []string{"Delta, Ocean", "RO"}) || !slices.Equal(NoteTags(copy.Fields), []string{"旧版", "Projects/A"}) ||
		len(copy.Note.Links) != 1 || copy.Note.Links[0].Line != 8 {
		t.Fatalf("旧投影未校准：%s", JSON(copy))
	}
	if JSON(d) != original || JSON(copy.Chunks) != JSON(d.Chunks) || copy.Body != body || copy.Edition != d.Edition || copy.FileHash != d.FileHash {
		t.Fatal("旧版本被修改")
	}
}

func TestProjectLegacyNoteFallsBackAsOneUnit(t *testing.T) {
	d := Document{Title: "已发布", Body: "---\ntitle: 不能只取一半\ncustom:\n  nested: YAML\n---\n# 段落\n#正文标签", Fields: map[string]any{"Aliases": []any{"历史别名"}, "Tags": "历史标签"}}
	ProjectLegacyNote(&d)
	if d.Title != "已发布" || !slices.Equal(d.Note.Aliases, []string{"历史别名"}) || !slices.Equal(d.Note.Tags, []string{"历史标签", "正文标签"}) {
		t.Fatal(JSON(d))
	}
	note := d.Note
	ProjectLegacyNote(&d)
	if d.Note != note {
		t.Fatal("已校准投影不应重复加载")
	}
}
