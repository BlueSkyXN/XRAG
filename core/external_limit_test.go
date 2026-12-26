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
