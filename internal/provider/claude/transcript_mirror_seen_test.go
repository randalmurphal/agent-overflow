package claude

import (
	"fmt"
	"testing"
)

// Evicting the oldest source id clears its slot, so the order's backing
// array does not keep the evicted string reachable.
func TestMirrorProjectionEvictionReleasesTheOldestID(t *testing.T) {
	p := &mirrorProjection{
		seenSourceUUIDs: make(map[string]struct{}),
		// Room past the window, so remember never reallocates and the
		// original backing array is the one under test.
		seenSourceOrder: make([]string, 0, maxSeenMirrorSourceUUIDs+8),
	}
	backing := p.seenSourceOrder[:maxSeenMirrorSourceUUIDs+8]
	ids := make([]string, maxSeenMirrorSourceUUIDs+2)
	for i := range ids {
		ids[i] = fmt.Sprintf("u-%d", i)
	}
	p.remember(ids)
	if len(p.seenSourceOrder) != maxSeenMirrorSourceUUIDs || len(p.seenSourceUUIDs) != maxSeenMirrorSourceUUIDs {
		t.Fatalf("window holds %d ids in order and %d in the set, want %d", len(p.seenSourceOrder), len(p.seenSourceUUIDs), maxSeenMirrorSourceUUIDs)
	}
	for i := range 2 {
		if backing[i] != "" {
			t.Fatalf("evicted slot %d still holds %q", i, backing[i])
		}
	}
	if got := p.seenSourceOrder[0]; got != "u-2" {
		t.Fatalf("oldest kept id %q, want u-2", got)
	}
}
