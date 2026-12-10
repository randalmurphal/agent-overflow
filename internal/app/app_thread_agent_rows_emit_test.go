package app

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadtools"
)

// Every request transition reaches the caller's pane as a frame with the row
// as it stands, and so does the target becoming blocked on a person.
func TestThreadAgentRowsChangesAreEmitted(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	// The fixture routes no prompt to a spawner, so the worker's approval
	// is the person's.
	f.app.setTriageRouter(f.bus.triageRouter(f.app, nil))
	f.watchAgentRows()
	f.mockClaudeHoldingTheTurn(t, "working")
	ack := f.runningRequest(t, "rerun the deploy")
	frames := func() int {
		f.bus.mu.Lock()
		defer f.bus.mu.Unlock()
		n := 0
		for _, event := range f.bus.all {
			if event.Name != "thread:agent_rows_changed" {
				continue
			}
			change, ok := event.Data.(ThreadAgentRowChange)
			if !ok {
				t.Fatalf("frame data %T", event.Data)
			}
			if change.ID == ack.Token {
				if change.ThreadID != f.caller.ID {
					t.Fatalf("frame addressed to %q; want the caller", change.ThreadID)
				}
				n++
			}
		}
		return n
	}
	// after waits for a frame naming the request past those seen before,
	// and for the row it names to read as want says.
	after := func(seen int, want func(ThreadAgentRow) bool) ThreadAgentRow {
		t.Helper()
		var row ThreadAgentRow
		waitUntil(t, 10*time.Second, func() bool {
			if frames() <= seen {
				return false
			}
			reads, err := f.app.GetThreadAgentRows(t.Context(), f.caller.ID, []string{ack.Token})
			if err != nil {
				t.Fatalf("GetThreadAgentRows: %v", err)
			}
			read := reads[0]
			if !read.Listed || read.Row == nil {
				return false
			}
			row = *read.Row
			return want(row)
		})
		return row
	}
	after(0, func(r ThreadAgentRow) bool { return r.State == threadtools.RequestRunning })

	approval, err := json.Marshal(provider.ApprovalRequest{RequestID: "approval-1", ToolName: "Bash", Description: "rm -rf build", Kind: "command"})
	if err != nil {
		t.Fatal(err)
	}
	seen := frames()
	if err := f.app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventApprovalRequest, ThreadID: ack.ThreadID, ItemID: "approval-1", Meta: approval, Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("approval request: %v", err)
	}
	blocked := after(seen, func(r ThreadAgentRow) bool { return r.State == threadtools.RequestBlocked })
	if blocked.BlockedOn != "approval" || !strings.Contains(blocked.BlockedDetail, "Bash") || !blocked.needsYou() {
		t.Fatalf("blocked row = %+v; want what it is blocked on, waiting on the person", blocked)
	}

	// A rename reaches the row through the target's thread:updated frame.
	seen = frames()
	if err := f.app.RenameThread(ack.ThreadID, "Deploy rerun"); err != nil {
		t.Fatalf("RenameThread: %v", err)
	}
	after(seen, func(r ThreadAgentRow) bool { return r.Title == "Deploy rerun" })

	seen = frames()
	if _, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, ack.Token); err != nil {
		t.Fatalf("StopThreadAgentRow: %v", err)
	}
	after(seen, func(r ThreadAgentRow) bool { return r.State == threadtools.RequestCancelled })
}

// A row of a thread no request runs on costs nothing: the running check
// comes before the line is read.
//
// Serial: it measures the process's allocations.
func TestThreadAgentActivityIgnoresThreadsNoRequestRuns(t *testing.T) {
	a := &App{}
	item := store.Item{Kind: "tool_call", Summary: strings.Repeat("output ", 4096)}
	if allocs := testing.AllocsPerRun(20, func() { a.noteThreadAgentActivity("idle-thread", item) }); allocs != 0 {
		t.Fatalf("a row of a thread nothing runs on allocated %v times", allocs)
	}
}

func TestForgetThreadAgentActivityCancelsPendingThrottleTimer(t *testing.T) {
	t.Parallel()
	app := newTestAppWithStore(t)

	var drains atomic.Int32
	app.setThreadAgentDrainForTest(func() { drains.Add(1) })

	const threadID = "worker-thread"
	e := &app.threadAgentEmits
	e.mu.Lock()
	e.activity = map[string]string{threadID: "running tests"}
	e.lastActivity = map[string]time.Time{threadID: time.Now()}
	e.activityTimers = map[string]*time.Timer{}
	e.lastCall = map[string]string{threadID: "call-1"}
	app.frameThreadAgentProgressLocked(threadID)

	e.mu.Lock()
	if e.activityTimers[threadID] == nil {
		e.mu.Unlock()
		t.Fatal("expected pending activity timer to be registered")
	}
	e.mu.Unlock()

	app.forgetThreadAgentActivity(threadID)

	// Also prove that a timer callback already waiting on e.mu when forget
	// clears the slot neither recreates lastActivity nor starts a drain. The
	// timer is armed an hour out, so it cannot fire before the test holds
	// e.mu, and then fired while the test holds it.
	e.mu.Lock()
	e.lastActivity[threadID] = time.Now().Add(time.Hour)
	app.frameThreadAgentProgressLocked(threadID)

	e.mu.Lock()
	unlock := sync.OnceFunc(e.mu.Unlock)
	defer unlock() // a failed wait releases e.mu before the fixture's cleanup takes it
	timer := e.activityTimers[threadID]
	if timer == nil {
		t.Fatal("expected the hour-long progress timer to be registered")
	}
	timer.Reset(0)
	const progressCallback = "(*App).frameThreadAgentProgressLocked.func1("
	waitfor.Until(t, "the progress timer's callback to block on e.mu", func() bool {
		return goroutineParked("", progressCallback, "sync.(*Mutex).Lock")
	})
	timer.Stop()
	delete(e.activityTimers, threadID)
	delete(e.activity, threadID)
	delete(e.lastActivity, threadID)
	delete(e.lastCall, threadID)
	unlock()

	waitfor.Until(t, "the blocked callback to take e.mu and return", func() bool {
		return !goroutineParked("", progressCallback)
	})

	e.mu.Lock()
	if _, leaked := e.lastActivity[threadID]; leaked {
		e.mu.Unlock()
		t.Fatal("cancelled progress timer recreated lastActivity entry")
	}
	if _, pending := e.activityTimers[threadID]; pending {
		e.mu.Unlock()
		t.Fatal("cancelled progress timer left entry in activityTimers")
	}
	if _, queued := e.targets[threadID]; queued {
		e.mu.Unlock()
		t.Fatal("cancelled progress timer queued a stale target emit")
	}
	if got := drains.Load(); got != 0 {
		e.mu.Unlock()
		t.Fatalf("cancelled progress timer triggered %d drains, want 0", got)
	}

	// A fresh turn starting after forget must emit immediately instead of
	// being swallowed by stale throttle state.
	app.frameThreadAgentProgressLocked(threadID)

	e.mu.Lock()
	if _, recorded := e.lastActivity[threadID]; !recorded {
		e.mu.Unlock()
		t.Fatal("new turn after forget did not emit immediately")
	}
	if e.activityTimers[threadID] != nil {
		e.mu.Unlock()
		t.Fatal("new turn after forget unexpectedly deferred behind a timer")
	}
	e.mu.Unlock()
}
