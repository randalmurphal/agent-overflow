package app

import (
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
)

// replyRefusal calls thread_reply as threadID and returns the refusal's
// code and text.
func replyRefusal(t *testing.T, f *requestFixture, threadID, token string) (string, string) {
	t.Helper()
	_, err := f.adapter().Reply(t.Context(), f.targetIdentity(t, threadID), threadtools.ReplyCall{Token: token, Text: "the answer"})
	if err == nil {
		t.Fatalf("reply with %s was accepted", token)
	}
	code, message, _ := errorsx.PublicDetails(err)
	return code, message
}

// settleReceipt settles token's receipt, and its request when it was made
// here, in state with no cause.
func settleReceipt(t *testing.T, a *App, token, state string) {
	t.Helper()
	got, err := a.store.SettleLocalThreadRequest(token, store.ThreadReceiptOpenStates(), store.ThreadRequestSettlement{
		State: state, Answer: []byte("the turn ended"), AnswerKind: store.ThreadAnswerError,
	}, store.ThreadRequestStateForReceipt(state))
	if err != nil || !got.Settled {
		t.Fatalf("settle %s %s: %+v, %v", token, state, got, err)
	}
}

// A reply to a request that errored or was interrupted is refused, and the
// refusal tells the worker how its answer can still reach the thread that
// asked: thread_send, with that thread's address. Any other settled state
// keeps its refusal as it was.
func TestARefusedReplyToAnEndedRequestNamesTheRequester(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	worker, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	send := fmt.Sprintf("Use thread_send with thread_id %q to send your answer to its sender.", f.caller.ID)
	for state, want := range map[string]string{
		store.ThreadReceiptErrored:     "That request is errored and no longer takes a reply. " + send,
		store.ThreadReceiptInterrupted: "That request is interrupted and no longer takes a reply. " + send,
		store.ThreadReceiptCancelled:   "That request is cancelled and no longer takes a reply.",
	} {
		token := uuid.NewString()
		acceptRequest(t, f.app, token, f.caller.ID, store.ThreadRequestSend, worker.ID)
		settleReceipt(t, f.app, token, state)
		if code, message := replyRefusal(t, f, worker.ID, token); code != threadtools.CodeInvalidRequest || message != want {
			t.Errorf("%s: refusal = %s %q, want %q", state, code, message, want)
		}
	}
}

// A paired computer's request names the requester with the computer_id
// thread_send takes, but only from a thread that can send and to a computer
// this one holds a pairing with: pairing is directional, and a hidden
// thread (an ask's read-only copy) is not told to send anything.
func TestARefusedReplyNamesAPairedRequesterOnlyWhereItCanBeReached(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	backends := t.TempDir()
	var err error
	if f.app.backends, err = newTestBackends(t, backends, "worker", "test"); err != nil {
		t.Fatal(err)
	}
	paired := uuid.NewString()
	if err := deviceclient.SaveSession(backends, deviceclient.Session{
		BackendID: paired, SessionID: "test", Credential: "test", Endpoint: "https://127.0.0.1:1",
	}); err != nil {
		t.Fatal(err)
	}
	worker, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	// An ask's copy is made by the ask itself, never by thread creation.
	scratch := store.Thread{ID: uuid.NewString(), ProjectID: worker.ProjectID, Title: "copy", Provider: worker.Provider,
		Model: worker.Model, Mode: threadmode.ModeScratch, WorkspacePath: worker.WorkspacePath, RuntimeMode: worker.RuntimeMode,
		CreatedAt: 1000, UpdatedAt: 1000}
	if err := f.app.store.CreateThread(scratch); err != nil {
		t.Fatal(err)
	}
	device := reachableDevice(t, f.app.store)
	const ended = "That request is errored and no longer takes a reply."
	for _, tc := range []struct {
		name, computer, target, want string
	}{
		{"reachable", paired, worker.ID, ended + fmt.Sprintf(
			" Use thread_send with thread_id %q and computer_id %q to send your answer to its sender.", "desk-lead", paired)},
		{"no pairing back", uuid.NewString(), worker.ID, ended},
		{"hidden thread", paired, scratch.ID, ended},
	} {
		token := uuid.NewString()
		if _, _, err := f.app.store.AcceptThreadRequestReceipt(store.ThreadRequestReceipt{
			Token: token, OwnerDeviceID: device, SourceComputerID: tc.computer, SourceThreadID: "desk-lead",
			Kind: store.ThreadRequestSend, TargetThreadID: tc.target, CreatedAt: 1,
		}); err != nil {
			t.Fatal(err)
		}
		settleReceipt(t, f.app, token, store.ThreadReceiptErrored)
		if _, message := replyRefusal(t, f, tc.target, token); message != tc.want {
			t.Errorf("%s: refusal = %q, want %q", tc.name, message, tc.want)
		}
	}
}

// A thread that answers a reply's question with that reply's token is
// using its own request's token: the refusal says so and names the thread
// to continue with thread_send. A token for a request between two other
// threads keeps its refusal.
func TestAReplyWithTheCallersOwnTokenSaysToUseThreadSend(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	worker, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	token := uuid.NewString()
	acceptRequest(t, f.app, token, f.caller.ID, store.ThreadRequestSend, worker.ID)
	settleTaken(t, f.app, token)

	code, message := replyRefusal(t, f, f.caller.ID, token)
	want := "That token is for a request this thread made, not one it was asked; thread_reply answers only the requests this thread was asked. " +
		fmt.Sprintf("Use thread_send with thread_id %q to answer that thread.", worker.ID)
	if code != threadtools.CodeRequestNotYours || message != want {
		t.Errorf("own token refusal = %s %q, want %q", code, message, want)
	}

	stranger, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	code, message = replyRefusal(t, f, stranger.ID, token)
	if want := "That token belongs to a request addressed to another thread. Reply only to the requests this thread was asked."; code != threadtools.CodeRequestNotYours || message != want {
		t.Errorf("another thread's token refusal = %s %q, want %q", code, message, want)
	}

	// The same for a request this thread made of a paired computer, whose
	// receipt is on that computer.
	remote := uuid.NewString()
	computer := uuid.NewString()
	if err := f.app.store.InsertThreadRequest(store.ThreadRequest{Token: remote, CallerThreadID: f.caller.ID, Kind: store.ThreadRequestSpawn,
		TargetThreadID: "far-worker", TargetComputerID: computer, State: store.ThreadRequestRunning, CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	code, message = replyRefusal(t, f, f.caller.ID, remote)
	if !strings.HasSuffix(message, fmt.Sprintf("Use thread_send with thread_id %q and computer_id %q to answer that thread.", "far-worker", computer)) ||
		code != threadtools.CodeRequestUnknown {
		t.Errorf("own remote token refusal = %s %q", code, message)
	}
}
