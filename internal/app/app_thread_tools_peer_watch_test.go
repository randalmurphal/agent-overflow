package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/threadtools"
)

// TestThreadToolsForwardedWatchEndsWithItsCaller: a thread_status wait
// forwarded to another computer stops there as soon as the calling
// computer gives up on it, instead of reading that computer's live state
// until its slice runs out.
func TestThreadToolsForwardedWatchEndsWithItsCaller(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	var faults *peerFaults
	pair := newReachPairServedBy(t, func(t *testing.T, app *App) *pairedBackend {
		wire, served := serveFaultyApp(t, app)
		faults = served
		return wire
	})
	faults.watchEnded = make(chan struct{}, 4)
	// The spawned thread's turn stays open, so a wait on it parks there.
	installMockClaudeTurns(t, pair.dest, [][]string{{
		mockClaudeInitLine,
		`{"type":"assistant","message":{"id":"msg-1","role":"assistant","content":[{"type":"text","text":"working"}]}}`,
	}})
	ack := pair.spawnThere(t, "keep working", nil)
	target := pair.receipt(t, ack.Token).TargetThreadID
	waitUntil(t, 30*time.Second, func() bool {
		report, err := pair.dest.threadToolsAdapter().RequestStates(t.Context(), pair.callerIdentity(),
			threadtools.StatusCall{ThreadIDs: []string{target}})
		return err == nil && len(report.Threads) == 1 && !threadtools.Rests(report.Threads[0])
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan error, 1)
	go func() {
		_, err := pair.source.threadToolsServer().Call(ctx, pair.callerIdentity(), "thread_status",
			json.RawMessage(`{"thread_ids":["`+target+`"],"wait_seconds":50}`))
		returned <- err
	}()
	waitUntil(t, 30*time.Second, func() bool { return pair.dest.requestWaitActive(threadWatchKey(target)) })

	cancel()
	<-returned
	select {
	case <-faults.watchEnded:
	case <-time.After(20 * time.Second):
		t.Fatal("the forwarded wait was still running on the destination after its caller left")
	}
	if pair.dest.requestWaitActive(threadWatchKey(target)) {
		t.Fatal("the destination still holds a wait whose caller left")
	}
}

// TestThreadToolWatchRunsOnlyAThreadWait. ThreadToolWatch is caller-bound
// because it runs one branch of one read tool; anything else it carried
// would run on a context its caller's disconnect cuts.
func TestThreadToolWatchRunsOnlyAThreadWait(t *testing.T) {
	t.Parallel()
	app, granted, _ := autonomyApp(t)
	before := threadIDsInStore(t, app)
	source := threadtools.Caller{ThreadID: uuid.NewString()}
	for _, call := range []ThreadPeerCall{
		{Tool: "thread_spawn", Args: []byte(`{"prompt":"go"}`), Source: source},
		{Tool: "thread_search", Args: []byte(`{}`), Source: source},
		{Tool: "thread_options", Args: []byte(`{}`), Source: source},
		{Tool: "thread_status", Args: []byte(`{}`), Source: source},
	} {
		_, err := app.ThreadToolWatch(callFrom(granted, false), call)
		if code, _, ok := errorsx.PublicDetails(err); !ok || code != threadtools.CodeInvalidRequest {
			t.Errorf("ThreadToolWatch(%s %s) = %v, want %s", call.Tool, call.Args, err, threadtools.CodeInvalidRequest)
		}
	}
	if after := threadIDsInStore(t, app); len(after) != len(before) {
		t.Fatalf("threads before %v, after %v", before, after)
	}
}
