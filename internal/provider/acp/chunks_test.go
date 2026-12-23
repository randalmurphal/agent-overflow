package acp

import (
	"encoding/json"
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
	// Short text arms the coalesce timer, whose flush blocks in the emit.
	c.Buffer(provider.EventTextDelta, "timer flush")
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
	// The timer may legally have flushed "before" ahead of Close.
	mu.Lock()
	events = nil
	mu.Unlock()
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

func TestACPContentBlockStopSeparatesConsecutiveModelTurns(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"

	sendChunk := func(kind, text string) {
		raw, _ := json.Marshal(ContentBlock{Type: "text", Text: text})
		s.handleUpdate(SessionUpdate{SessionUpdate: kind, Content: raw})
	}

	sendChunk("agent_thought_chunk", "Thinking 1")
	sendChunk("agent_message_chunk", "Reply 1")
	s.handleUpdate(SessionUpdate{SessionUpdate: "usage_update", Used: 1000, Size: 100000})
	sendChunk("agent_thought_chunk", "Thinking 2")
	sendChunk("agent_message_chunk", "Reply 2")
	s.handleUpdate(SessionUpdate{SessionUpdate: "usage_update", Used: 2000, Size: 100000})

	mu.Lock()
	defer mu.Unlock()
	var stops []string
	for _, ev := range events {
		if ev.Kind == provider.EventContentBlockStop {
			var m struct {
				BlockType string `json:"blockType"`
			}
			_ = json.Unmarshal(ev.Meta, &m)
			stops = append(stops, m.BlockType)
		}
	}
	want := []string{"thinking", "text", "thinking", "text"}
	if strings.Join(stops, ",") != strings.Join(want, ",") {
		t.Fatalf("EventContentBlockStop sequence = %v, want %v", stops, want)
	}
}

// The block reads as closed before its final text is emitted, so staged
// steer promotion running alongside the emit is not held back by a block
// that is only finishing.
func TestChunkCoalescerReportsBlockClosedBeforeFinalFlush(t *testing.T) {
	t.Parallel()
	var c *chunkCoalescer
	var openDuringFlush []bool
	c = newTestCoalescer(func(e provider.ProviderEvent) {
		if e.Kind == provider.EventTextDelta {
			openDuringFlush = append(openDuringFlush, c.BlockOpen())
		}
	})
	// Hold the coalesce timer off so the closing flush carries the text.
	c.timer = time.AfterFunc(time.Hour, func() {})
	c.timerArmed = true
	c.Buffer(provider.EventTextDelta, "tail")
	c.CloseBlock()
	c.Close()
	if len(openDuringFlush) != 1 || openDuringFlush[0] {
		t.Fatalf("BlockOpen during the closing flush = %v, want [false]", openDuringFlush)
	}
}

// A response that ends while its prompt goes on has its text emitted at once
// and its block left open; the text of the next response closes that block
// first, so the two never join, and an end with no more text closes it once.
func TestFlushResponseKeepsTheNextResponseApart(t *testing.T) {
	t.Parallel()
	var got []string
	c := newTestCoalescer(func(evt provider.ProviderEvent) {
		if evt.Kind == provider.EventContentBlockStop {
			got = append(got, "stop")
			return
		}
		got = append(got, evt.Content)
	})
	want := func(step string, events ...string) {
		t.Helper()
		if strings.Join(got, "|") != strings.Join(events, "|") {
			t.Fatalf("%s emitted %q, want %q", step, got, events)
		}
	}
	c.FlushResponse()
	want("a flush of nothing")
	c.Buffer(provider.EventTextDelta, "<ao:quiet/>")
	c.FlushResponse()
	want("the flush", "<ao:quiet/>")
	if !c.BlockOpen() {
		t.Fatal("the flush closed the block")
	}
	c.Buffer(provider.EventTextDelta, "after")
	c.Buffer(provider.EventTextDelta, " all")
	c.CloseBlock()
	want("the next response", "<ao:quiet/>", "stop", "after all", "stop")
}
