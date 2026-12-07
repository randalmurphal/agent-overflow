package acp

import (
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/provider"
)

func newTestCoalescer(emit func(provider.ProviderEvent)) *chunkCoalescer {
	c := &chunkCoalescer{}
	c.init("t-chunks", emit, func() string { return "turn-1" }, func() bool { return false })
	return c
}

// Close waits for an emit in progress, so a coalesce-timer flush that began
// before Close cannot deliver after it.
func TestChunkCoalescerCloseWaitsForInFlightEmit(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	c := newTestCoalescer(func(provider.ProviderEvent) {
		once.Do(func() {
			close(entered)
			<-release
		})
	})
	go c.Buffer(provider.EventTextDelta, strings.Repeat("x", chunkCoalesceBytes))
	<-entered

	closed := make(chan struct{})
	go func() {
		c.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned while a chunk emit was in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return after the emit ended")
	}
}

// Text that arrives after Close arms no timer and is never emitted.
func TestChunkCoalescerRefusesTextAfterClose(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	c := newTestCoalescer(func(e provider.ProviderEvent) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	})
	c.Buffer(provider.EventTextDelta, "before")
	c.Close()
	c.Buffer(provider.EventTextDelta, "after")
	c.Flush()
	c.CloseBlock()

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 0 {
		t.Fatalf("events after Close = %+v, want none", events)
	}
	if c.timerArmed || c.BlockOpen() {
		t.Fatalf("after Close timerArmed=%v blockOpen=%v, want both false", c.timerArmed, c.BlockOpen())
	}
}

// Switching kinds flushes the previous block and closes it before the new
// kind's text, and CloseBlock ends the new block.
func TestChunkCoalescerOrdersFlushStopAndText(t *testing.T) {
	t.Parallel()
	var events []provider.ProviderEvent
	c := newTestCoalescer(func(e provider.ProviderEvent) { events = append(events, e) })
	c.Buffer(provider.EventThinking, "plan")
	c.Buffer(provider.EventTextDelta, "answer")
	if !c.BlockOpen() {
		t.Fatal("BlockOpen = false with text buffered")
	}
	c.CloseBlock()
	c.Close()

	var got []string
	for _, e := range events {
		got = append(got, string(e.Kind)+":"+e.Content+string(e.Meta))
	}
	want := []string{
		string(provider.EventThinking) + ":plan",
		string(provider.EventContentBlockStop) + `:{"blockType":"thinking"}`,
		string(provider.EventTextDelta) + ":answer",
		string(provider.EventContentBlockStop) + `:{"blockType":"text"}`,
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("events =\n%v\nwant\n%v", got, want)
	}
}
