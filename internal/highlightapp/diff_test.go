package highlightapp

import (
	"strings"
	"testing"

	"agent-overflow/internal/highlight"
	"agent-overflow/internal/testutil/waitfor"
)

const testPatch = "diff --git a/demo.go b/demo.go\n--- a/demo.go\n+++ b/demo.go\n@@ -1 +1 @@\n-old\n+new\n"

func TestComputePatchSpanSeedsBoundsAndPriming(t *testing.T) {
	service := New(Config{})
	seeds := service.computePatchSpanSeeds(testPatch, func(path string) string {
		if path == "demo.go" {
			return "new\n"
		}
		return ""
	})
	if len(seeds) != 1 || !seeds[0].Primed || seeds[0].ContentKey == "" {
		t.Fatalf("seeds = %+v", seeds)
	}
	drifted := service.computePatchSpanSeeds(testPatch, func(string) string { return "different\n" })
	if len(drifted) != 1 || drifted[0].Primed {
		t.Fatalf("drifted = %+v", drifted)
	}
	invalid := strings.Replace(testPatch, "+new", "+\xff", 1)
	if got := service.computePatchSpanSeeds(invalid, nil); got != nil {
		t.Fatalf("invalid seeds = %+v", got)
	}
	over := strings.Replace(testPatch, "+new", "+"+strings.Repeat("x", diffSeedMaxFileBytes), 1)
	if got := service.computePatchSpanSeeds(over, nil); got != nil {
		t.Fatalf("oversize seeds = %+v", got)
	}
}

func TestCapPatchSpanSeedBytesSkipsLargeWithoutStarvingLater(t *testing.T) {
	seed := func(path string, lines int) PatchSpanSeed {
		out := PatchSpanSeed{Path: path}
		for range lines {
			out.Lines = append(out.Lines, highlight.EncodedLine{})
		}
		return out
	}
	got := capPatchSpanSeedBytes([]PatchSpanSeed{seed("a", 1), seed("big", 10), seed("c", 1)}, 16)
	if len(got) != 2 || got[0].Path != "a" || got[1].Path != "c" {
		t.Fatalf("got = %+v", got)
	}
}

func TestObserveDiffPayloadDropsPastWorkerCap(t *testing.T) {
	service := New(Config{})
	service.diffWorkers.Store(diffSeedMaxWorkers)
	service.ObserveDiffPayload("thread", "", "payload", nil, testPatch)
	if got := service.diffWorkers.Load(); got != diffSeedMaxWorkers {
		t.Fatalf("workers = %d", got)
	}
}

// Close joins a diff seeder still running, since a seeder writes to the store
// the App closes after it, and refuses seeders after it.
func TestCloseJoinsDiffSeeders(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	reads := 0
	service := New(Config{ReadWorkspaceFile: func(string, string, int64) (string, error) {
		reads++
		if reads == 1 {
			close(entered)
			<-release
		}
		return "", nil
	}})
	service.ObserveDiffPayload("thread", "/workspace", "payload", nil, testPatch)
	waitfor.Until(t, "the seeder to read the workspace", func() bool { return isClosed(entered) })
	closed := make(chan struct{})
	go func() {
		service.Close()
		close(closed)
	}()
	waitfor.Until(t, "Close to wait on the seeder or return", func() bool {
		if isClosed(closed) {
			t.Fatal("Close returned while a diff seeder ran")
		}
		return service.workers.Waiting()
	})
	close(release)
	waitfor.Until(t, "Close to return", func() bool { return isClosed(closed) })
	service.ObserveDiffPayload("thread", "/workspace", "payload", nil, testPatch)
	if reads != 1 || service.diffWorkers.Load() != 0 {
		t.Fatalf("after Close: %d reads, %d workers, want 1 and 0", reads, service.diffWorkers.Load())
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
