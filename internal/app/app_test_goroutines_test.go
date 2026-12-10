package app

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"testing"

	"agent-overflow/internal/testutil/waitfor"
)

// goroutineTestLabel is the pprof label ownGoroutines puts on a test's
// goroutines.
const goroutineTestLabel = "ao-test"

// testGoroutines finds one test's goroutines by their stacks. ownGoroutines
// labels the test's goroutine, and a goroutine inherits the labels of the
// goroutine that starts it, so everything the test starts from then on, its
// fixture's App included, carries the test's name, and a parallel test's
// goroutines never match. A goroutine a runtime timer starts (time.AfterFunc)
// takes the labels of whichever goroutine ran the timer, so it is not one of
// them.
type testGoroutines struct {
	label string
}

// ownGoroutines scopes goroutine probes to t. Call it before starting what
// a probe looks for, on t's own goroutine.
func ownGoroutines(t *testing.T) testGoroutines {
	t.Helper()
	pprof.SetGoroutineLabels(pprof.WithLabels(context.Background(), pprof.Labels(goroutineTestLabel, t.Name())))
	return testGoroutines{label: fmt.Sprintf("%q:%q", goroutineTestLabel, t.Name())}
}

// in counts the test's goroutines whose stacks hold every one of frames,
// runtime frames such as "runtime.selectgo" or "sync.runtime_SemacquireMutex"
// included.
func (g testGoroutines) in(t *testing.T, frames ...string) int {
	t.Helper()
	var profile bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&profile, 1); err != nil {
		t.Fatalf("read the goroutine profile: %v", err)
	}
	count := 0
	for _, record := range strings.Split(profile.String(), "\n\n") {
		var header string
		labelled := false
		for _, line := range strings.Split(record, "\n") {
			switch {
			case strings.Contains(line, " @ 0x"):
				header = line
			case strings.HasPrefix(line, "# labels: "):
				labelled = strings.Contains(line, g.label)
			}
		}
		if header == "" || !labelled {
			continue
		}
		n, stack := parseGoroutineRecord(t, header)
		if stackHolds(stack, frames) {
			count += n
		}
	}
	return count
}

// parseGoroutineRecord reads a debug=1 goroutine profile record's header,
// "N @ pc pc ...": how many goroutines share the stack, and the stack's
// function names, inlined ones included.
func parseGoroutineRecord(t *testing.T, header string) (int, string) {
	t.Helper()
	countText, pcsText, _ := strings.Cut(header, " @ ")
	n, err := strconv.Atoi(strings.TrimSpace(countText))
	if err != nil {
		t.Fatalf("goroutine profile record %q: %v", header, err)
	}
	var pcs []uintptr
	for _, field := range strings.Fields(pcsText) {
		pc, err := strconv.ParseUint(strings.TrimPrefix(field, "0x"), 16, 64)
		if err != nil {
			t.Fatalf("goroutine profile record %q: %v", header, err)
		}
		pcs = append(pcs, uintptr(pc))
	}
	var names strings.Builder
	callers := runtime.CallersFrames(pcs)
	for {
		frame, more := callers.Next()
		names.WriteString(frame.Function)
		names.WriteByte('\n')
		if !more {
			break
		}
	}
	return n, names.String()
}

func stackHolds(stack string, frames []string) bool {
	for _, frame := range frames {
		if !strings.Contains(stack, frame) {
			return false
		}
	}
	return true
}

//go:noinline
func parkedForGoroutineProbe(release <-chan struct{}) {
	select {
	case <-release:
	case <-make(chan struct{}):
	}
}

// A probe counts only the goroutines its test started after it took them:
// one parked the same way but started before, as a parallel test's would
// be, is not counted, and the runtime frame of the wait is seen.
func TestOwnGoroutinesCountsOnlyTheTestsGoroutines(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	go parkedForGoroutineProbe(release) // carries no label of this test
	waitfor.Until(t, "the unlabelled goroutine to park", func() bool {
		return goroutineParked("[select", "parkedForGoroutineProbe(")
	})
	g := ownGoroutines(t)
	if n := g.in(t, "parkedForGoroutineProbe", "runtime.selectgo"); n != 0 {
		t.Fatalf("the probe counted %d goroutines the test did not start after taking them", n)
	}
	go parkedForGoroutineProbe(release)
	waitfor.Until(t, "the test's own goroutine to park", func() bool {
		return g.in(t, "parkedForGoroutineProbe", "runtime.selectgo") == 1
	})
	if n := g.in(t, "parkedForGoroutineProbe", "runtime.chanrecv"); n != 0 {
		t.Fatalf("the probe matched a frame the stack does not hold: %d", n)
	}
}
