package core

import "testing"

func TestPerFileLimitSeparatesServicesWithIdenticalPaths(t *testing.T) {
	items := []Item{
		{KB: "demo", Path: "guide.md", ChunkID: "local"},
		{KB: "demo", Path: "guide.md", External: &ExternalReference{Provider: "peer", UpstreamRef: "a"}},
		{KB: "demo", Path: "guide.md", External: &ExternalReference{Provider: "peer", UpstreamRef: "b"}},
		{KB: "demo", Path: "guide.md", External: &ExternalReference{Provider: "other", UpstreamRef: "a"}},
	}
	direct, removed := ApplyPerFile(items, 1)
	scheduled, _, _, _, _, _ := mergeCodeVariantItems(items, nil, nil, 1, 10, 1000)
	if removed != 1 {
		t.Fatalf("removed %d candidates, want one duplicate", removed)
	}
	for _, got := range [][]Item{direct, scheduled} {
		if len(got) != 3 || got[0].ChunkID != "local" || got[1].External != items[1].External || got[2].External != items[3].External {
			t.Fatalf("unexpected per-file result: %+v", got)
		}
	}
}

func TestScheduledPerFileCheckUsesExternalBinding(t *testing.T) {
	peer := func(provider, revision, ref string) Item {
		return Item{KB: "demo", Path: "shared.md", External: &ExternalReference{
			Provider: provider, Revision: revision, UpstreamRef: ref,
		}}
	}
	items := []Item{peer("a", "v1", "one"), peer("b", "v1", "one"), peer("a", "v2", "one")}
	if err := verifyScheduledItems(items, nil, []string{"demo"}, "", 1, 10); err != nil {
		t.Errorf("不同服务或修订应分别计数：%v", err)
	}
	// 两条原文引用不同，仍共用同一来源、同一文件的名额。
	same := []Item{items[0], peer("a", "v1", "two")}
	if err := verifyScheduledItems(same, nil, []string{"demo"}, "", 1, 10); err == nil {
		t.Fatal("未拒绝同一来源超限的文件")
	}
	if err := verifyScheduledItems(same, nil, []string{"demo"}, "", 2, 10); err != nil {
		t.Fatalf("两条引用在限额 2 内应同时保留：%v", err)
	}
}
