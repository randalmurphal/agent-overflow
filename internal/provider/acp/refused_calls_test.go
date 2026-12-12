package acp

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"agent-overflow/internal/provider"
)

const testGuardDenial = "denied by the guard"

func guardedUnitSession(t *testing.T, events *[]provider.ProviderEvent, mu *sync.Mutex) *Session {
	t.Helper()
	s := newUnitSession(t, nil, events, mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.accessGuard = AccessGuard{
		Refuses: func(name string) bool { return name != "read_file" },
		Denied:  func(output string) bool { return strings.HasPrefix(output, testGuardDenial) },
	}
	return s
}

func breaches(t *testing.T, events []provider.ProviderEvent) map[string]provider.AccessBreachMeta {
	t.Helper()
	out := map[string]provider.AccessBreachMeta{}
	for _, ev := range events {
		if ev.Kind != provider.EventAccessBreach {
			continue
		}
		if ev.TurnID != "turn-1" {
			t.Errorf("breach %s on turn %q, want turn-1", ev.ItemID, ev.TurnID)
		}
		var meta provider.AccessBreachMeta
		if err := json.Unmarshal(ev.Meta, &meta); err != nil {
			t.Fatal(err)
		}
		out[ev.ItemID] = meta
	}
	return out
}

func output(text string) json.RawMessage {
	raw, _ := json.Marshal(text)
	return raw
}

// A refused call that does not fail with the guard's denial in its raw
// output is a breach: confirmed when it completed, whatever its output says,
// possible when it failed or was cancelled. The denial text in the content
// items, or later in the raw output, does not clear a call. A refused call
// that failed with the guard's denial, an allowed call, and a call that
// never names its tool are not breaches. The breach names the tool and target from any
// frame, so a name that arrives after the start still counts.
func TestRefusedCallThatEndsWithoutTheGuardsDenialIsABreach(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := guardedUnitSession(t, &events, &mu)

	start := func(id, name, input string) {
		s.handleToolCallStart(&ToolCallUpdate{ToolCallID: id, Name: name, Status: "in_progress", RawInput: json.RawMessage(input)}, "")
	}
	end := func(id, status string, out json.RawMessage, content ...ToolContentItem) {
		s.handleToolCallComplete(&ToolCallUpdate{ToolCallID: id, Status: status, RawOutput: out, Content: content}, "")
	}
	start("denied", "write_file", `{"Path":"/w/a.txt"}`)
	end("denied", "failed", output(testGuardDenial+": file changes are refused."))
	start("denied-content", "write_file", `{"Path":"/w/content.txt"}`)
	end("denied-content", "failed", nil, ToolContentItem{Type: "content", Content: &ContentBlock{Type: "text", Text: testGuardDenial + ": no"}})
	start("completed-denial", "write_file", `{"Path":"/w/done.txt"}`)
	end("completed-denial", "completed", output(testGuardDenial+": file changes are refused."))
	start("denial-later", "write_file", `{"Path":"/w/later.txt"}`)
	end("denial-later", "failed", output("disk full\n"+testGuardDenial+": file changes are refused."))
	start("read", "read_file", `{"Path":"/w/a.txt"}`)
	end("read", "completed", nil)
	start("unnamed", "", `{"Path":"/w/b.txt"}`)
	end("unnamed", "completed", nil)
	start("ran", "write_file", `{"Path":"/w/`+strings.Repeat("d", 400)+`","Content":"x"}`)
	end("ran", "completed", nil)
	start("failed", "run_command", `{"CommandLine":"rm  -rf\n build"}`)
	end("failed", "failed", output("exit status 1"))
	start("cancelled", "edit_file", `{"Path":"/w/c.txt"}`)
	end("cancelled", "cancelled", nil)
	start("late", "", `{"Path":"/w/late.txt"}`)
	s.handleToolCallInProgress(&ToolCallUpdate{ToolCallID: "late", Name: "write_file", Status: "in_progress"}, "")
	end("late", "completed", nil)
	start("last", "", `{"Path":"/w/last.txt"}`)
	s.handleToolCallComplete(&ToolCallUpdate{ToolCallID: "last", Name: "write_file", Status: "failed"}, "")

	mu.Lock()
	defer mu.Unlock()
	got := breaches(t, events)
	if len(got) != 8 {
		t.Fatalf("breaches = %+v, want denied-content, completed-denial, denial-later, ran, failed, cancelled, late and last", got)
	}
	if _, ok := got["denied"]; ok {
		t.Error("a call that failed with the guard's denial was reported")
	}
	if b := got["completed-denial"]; b != (provider.AccessBreachMeta{Tool: "write_file", Target: "/w/done.txt", Status: "completed", Confirmed: true}) {
		t.Errorf("completed-denial = %+v, want a confirmed breach whatever the output says", b)
	}
	for _, id := range []string{"denied-content", "denial-later"} {
		if b := got[id]; b.Confirmed || b.Status != "failed" || b.Tool != "write_file" {
			t.Errorf("%s = %+v, want a possible write_file", id, b)
		}
	}
	if b := got["ran"]; b.Tool != "write_file" || !b.Confirmed || b.Status != "completed" || !strings.HasPrefix(b.Target, "/w/ddd") || len([]rune(b.Target)) != maxBreachTarget+1 {
		t.Errorf("ran = %+v, want a confirmed write_file on the path cut to %d runes plus an ellipsis", b, maxBreachTarget)
	}
	if b := got["failed"]; b != (provider.AccessBreachMeta{Tool: "run_command", Target: "rm -rf build", Status: "failed"}) {
		t.Errorf("failed = %+v, want a possible run_command", b)
	}
	if b := got["cancelled"]; b.Confirmed || b.Status != "cancelled" || b.Tool != "edit_file" {
		t.Errorf("cancelled = %+v, want a possible edit_file", b)
	}
	if b := got["late"]; b != (provider.AccessBreachMeta{Tool: "write_file", Target: "/w/late.txt", Status: "completed", Confirmed: true}) {
		t.Errorf("late = %+v, want the name from the later frame and the target from the start", b)
	}
	if b := got["last"]; b != (provider.AccessBreachMeta{Tool: "write_file", Target: "/w/last.txt", Status: "failed"}) {
		t.Errorf("last = %+v, want the name from the terminal frame", b)
	}
	if len(s.guardedCalls) != 0 {
		t.Errorf("ended calls still followed: %v", s.guardedCalls)
	}
}

// A session without an access guard follows nothing.
func TestSessionWithoutAccessGuardReportsNoBreach(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, nil, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.handleToolCallStart(&ToolCallUpdate{ToolCallID: "c", Name: "write_file", Status: "in_progress", RawInput: json.RawMessage(`{"Path":"/w/a"}`)}, "")
	s.handleToolCallComplete(&ToolCallUpdate{ToolCallID: "c", Status: "completed"}, "")
	mu.Lock()
	defer mu.Unlock()
	if got := breaches(t, events); len(got) != 0 {
		t.Fatalf("breach without a guard: %+v", got)
	}
}

// Breached runs once for each breach, with its meta, on the read loop after
// the process is marked guard-failed and before the breach's event is
// emitted; a call the guard denied or one the policy allows does neither.
func TestBreachedRunsBeforeTheBreachIsEmitted(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := guardedUnitSession(t, &events, &mu)
	var emittedBefore []int
	var seen []provider.AccessBreachMeta
	s.accessGuard.Breached = func(meta provider.AccessBreachMeta) {
		mu.Lock()
		defer mu.Unlock()
		emittedBefore = append(emittedBefore, len(breaches(t, events)))
		seen = append(seen, meta)
		if !s.ProcessGuardFailed() {
			t.Error("Breached ran before the process was marked guard-failed")
		}
	}
	start := func(id, name string) {
		s.handleToolCallStart(&ToolCallUpdate{ToolCallID: id, Name: name, Status: "in_progress", RawInput: json.RawMessage(`{"Path":"/w/a.txt"}`)}, "")
	}
	end := func(id, status string, out json.RawMessage) {
		s.handleToolCallComplete(&ToolCallUpdate{ToolCallID: id, Status: status, RawOutput: out}, "")
	}
	start("denied", "write_file")
	end("denied", "failed", output(testGuardDenial+": file changes are refused."))
	start("read", "read_file")
	end("read", "completed", nil)
	if s.ProcessGuardFailed() {
		t.Fatal("a denied call or an allowed one marked the process guard-failed")
	}
	start("ran", "write_file")
	end("ran", "completed", nil)
	start("again", "edit_file")
	end("again", "failed", output("exit status 1"))

	mu.Lock()
	defer mu.Unlock()
	if len(emittedBefore) != 2 || emittedBefore[0] != 0 || emittedBefore[1] != 1 {
		t.Fatalf("Breached saw %v breaches already emitted at each run, want [0 1]", emittedBefore)
	}
	got := breaches(t, events)
	if len(got) != 2 {
		t.Fatalf("breaches = %+v, want ran and again", got)
	}
	if len(seen) != 2 || seen[0] != got["ran"] || seen[1] != got["again"] {
		t.Fatalf("Breached got %+v, want the breaches' meta %+v and %+v", seen, got["ran"], got["again"])
	}
}

// A session whose process's guard failed writes no prompt: neither a fresh
// turn's nor a steer's reaches the wire.
func TestNoPromptReachesAGuardFailedProcess(t *testing.T) {
	t.Parallel()
	proc, out := spawnStdinRecorder(t)
	c := newTestConn(t, proc)
	s := c.newSession("t-guard", DefaultFlavor{Kind: provider.Agy}, func(provider.ProviderEvent) {}, nil)
	s.sessionID = "11111111-1111-4111-8111-111111111111"
	t.Cleanup(func() {
		s.stopOnConnLost()
		s.waitWorkers()
	})
	c.guardFailed.Store(true)
	if err := s.Send(t.Context(), "fresh", provider.SendOptions{}); !errors.Is(err, ErrProcessGuardFailed) {
		t.Fatalf("Send = %v, want ErrProcessGuardFailed", err)
	}
	s.mu.Lock()
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.mu.Unlock()
	if err := s.Steer(t.Context(), "steer", provider.SendOptions{}); !errors.Is(err, ErrProcessGuardFailed) {
		t.Fatalf("Steer = %v, want ErrProcessGuardFailed", err)
	}
	if err := proc.Close(); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(written), "session/prompt") {
		t.Fatalf("a prompt reached the guard-failed process: %s", written)
	}
}
