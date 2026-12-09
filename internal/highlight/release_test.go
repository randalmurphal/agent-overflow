package highlight

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// releaseLog records when a heapRelease released.
type releaseLog struct {
	mu sync.Mutex
	at []time.Time
}

func (l *releaseLog) release() {
	l.mu.Lock()
	l.at = append(l.at, time.Now())
	l.mu.Unlock()
}

func (l *releaseLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.at)
}

func compute(h *heapRelease, d time.Duration) {
	h.begin()
	time.Sleep(d)
	h.end()
}

func TestHeapReleaseRunsOnceIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log releaseLog
		h := &heapRelease{release: log.release, maxDelay: releaseMaxDelay}
		compute(h, 0)
		time.Sleep(releaseIdle / 2)
		compute(h, 0)
		// The second computation restarts the idle wait.
		time.Sleep(releaseIdle - time.Millisecond)
		synctest.Wait()
		if n := log.count(); n != 0 {
			t.Fatalf("released %d times before the highlighter was idle for %v", n, releaseIdle)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if n := log.count(); n != 1 {
			t.Fatalf("released %d times after %v idle, want 1", n, releaseIdle)
		}
		// Idle with nothing new computed: no further release.
		time.Sleep(10 * releaseIdle)
		synctest.Wait()
		if n := log.count(); n != 1 {
			t.Fatalf("released %d times with nothing computed since, want 1", n)
		}
		// The next computation arms a new release.
		compute(h, 0)
		time.Sleep(releaseIdle)
		synctest.Wait()
		if n := log.count(); n != 2 {
			t.Fatalf("released %d times after a second computation, want 2", n)
		}
	})
}

func TestHeapReleaseWaitsForComputationsInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log releaseLog
		h := &heapRelease{release: log.release, maxDelay: releaseMaxDelay}
		compute(h, 0)
		// A long computation starts before the idle release fires.
		h.begin()
		time.Sleep(5 * releaseIdle)
		synctest.Wait()
		if n := log.count(); n != 0 {
			t.Fatalf("released %d times while a computation was in flight", n)
		}
		h.end()
		time.Sleep(releaseIdle - time.Millisecond)
		synctest.Wait()
		if n := log.count(); n != 0 {
			t.Fatalf("released %d times less than %v after the computation finished", n, releaseIdle)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if n := log.count(); n != 1 {
			t.Fatalf("released %d times once idle, want 1", n)
		}
	})
}

func TestHeapReleaseBoundsDelayUnderSustainedWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log releaseLog
		h := &heapRelease{release: log.release, maxDelay: releaseMaxDelay}
		start := time.Now()
		// Computations keep arriving with gaps shorter than releaseIdle.
		for time.Since(start) < 3*releaseMaxDelay {
			compute(h, releaseIdle/4)
			time.Sleep(releaseIdle / 4)
		}
		synctest.Wait()
		log.mu.Lock()
		defer log.mu.Unlock()
		if len(log.at) < 2 {
			t.Fatalf("released %d times over %v of sustained work, want at least 2", len(log.at), 3*releaseMaxDelay)
		}
		prev := start
		for _, at := range log.at {
			if gap := at.Sub(prev); gap > releaseMaxDelay+releaseIdle {
				t.Fatalf("release came %v after the previous one, want at most %v", gap, releaseMaxDelay+releaseIdle)
			}
			prev = at
		}
	})
}

// swapParseHeap makes h the release parses report to for the rest of the
// test. Safe because no test in this package runs in parallel.
func swapParseHeap(t *testing.T, h *heapRelease) {
	t.Helper()
	prev := parseHeap
	parseHeap = h
	t.Cleanup(func() { parseHeap = prev })
}

// Every parse path reports to parseHeap, so the C heap a parse frees is
// returned once the highlighter is idle whether or not a Cache ran it. A
// live code fence's Stream is the largest holder: its tree is freed by
// Close, not by a parse.
func TestEveryParsePathReleasesItsHeapOnceIdle(t *testing.T) {
	const source = "package main\n\nfunc main() {\n\tprintln(\"x\")\n}\n"
	const patch = "--- a/x.go\n+++ b/x.go\n@@ -1,2 +1,2 @@\n package main\n-var a = 1\n+var a = 2\n"
	cases := []struct {
		name string
		// setup runs before the release under test is installed.
		setup func(*testing.T) *Stream
		run   func(*testing.T, *Stream)
	}{
		{"Highlight", nil, func(*testing.T, *Stream) { Highlight(LangGo, []byte(source)) }},
		{"HighlightPatchText", nil, func(*testing.T, *Stream) { HighlightPatchText(LangGo, patch) }},
		{"HighlightPatchTextPrimed", nil, func(*testing.T, *Stream) { HighlightPatchTextPrimed(LangGo, patch, "package main\nvar a = 2\n") }},
		{"Cache.Code", nil, func(*testing.T, *Stream) { NewCache().Code(LangGo, source) }},
		{"Stream.Append", nil, func(*testing.T, *Stream) { NewStream(LangGo).Append([]byte(source), false) }},
		{"Stream.Append keeping its tree", nil, func(t *testing.T, _ *Stream) {
			s := NewStream(LangGo)
			s.Append([]byte(source), true)
			if !s.HoldsTree() {
				t.Fatal("the stream kept no tree")
			}
		}},
		{"Stream.Close", heldStream(source), func(_ *testing.T, s *Stream) { s.Close() }},
		{"Stream.Append over the cap", heldStream(source), func(t *testing.T, s *Stream) {
			if _, state := s.Append(make([]byte, maxInputBytes), true); state != StreamOverCap || s.HoldsTree() {
				t.Fatalf("an over-cap append left state %v, tree held %v", state, s.HoldsTree())
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var s *Stream
			if tc.setup != nil {
				s = tc.setup(t)
			}
			synctest.Test(t, func(t *testing.T) {
				var log releaseLog
				h := &heapRelease{release: log.release, maxDelay: releaseMaxDelay}
				swapParseHeap(t, h)
				tc.run(t, s)
				<-time.After(releaseIdle) // the bubble's clock
				synctest.Wait()
				if n := log.count(); n != 1 {
					t.Fatalf("released %d times once idle, want 1", n)
				}
				h.mu.Lock()
				active := h.active
				h.mu.Unlock()
				if active != 0 {
					t.Fatalf("%d parses still counted in flight", active)
				}
			})
		})
	}
}

// heldStream returns a setup that makes a stream holding source's tree.
func heldStream(source string) func(*testing.T) *Stream {
	return func(t *testing.T) *Stream {
		s := NewStream(LangGo)
		s.Append([]byte(source), true)
		if !s.HoldsTree() {
			t.Fatal("the stream kept no tree")
		}
		return s
	}
}

// Work that touches no tree-sitter memory arms no release: closing a
// stream that holds no tree, or streaming a language with no grammar.
func TestStreamWithoutATreeDoesNotRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log releaseLog
		swapParseHeap(t, &heapRelease{release: log.release, maxDelay: releaseMaxDelay})
		NewStream(LangGo).Close()
		plain := NewStream(LangFromName("no-such-language"))
		plain.Append([]byte("text\n"), true)
		plain.Close()
		<-time.After(releaseIdle) // the bubble's clock
		synctest.Wait()
		if n := log.count(); n != 0 {
			t.Fatalf("released %d times with no tree-sitter work, want 0", n)
		}
	})
}
