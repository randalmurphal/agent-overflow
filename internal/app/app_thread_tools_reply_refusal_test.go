package app

import (
	"encoding/json"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/threadtools"
)

// replyRefusal calls thread_reply as threadID through the tool entry the
// agent's call reaches, and returns the refusal's code and text.
func replyRefusal(t *testing.T, f *requestFixture, threadID, token string) (string, string) {
	t.Helper()
	args, _ := json.Marshal(map[string]string{"token": token, "text": "the answer"})
	_, err := f.app.threadToolsServer().Call(t.Context(), f.targetIdentity(t, threadID), "thread_reply", args)
	if err == nil {
		t.Fatalf("reply with %s was accepted", token)
	}
	code, message, _ := errorsx.PublicDetails(err)
	return code, message
}

// advisedAddress is the thread_id a refusal tells the caller to use.
var advisedAddress = regexp.MustCompile(`Use thread_send with thread_id "([^"]+)"`)

// sendAsAdvised performs the thread_send a refusal advised, as from,
// through the tool entry, and returns its error.
func sendAsAdvised(t *testing.T, f *requestFixture, from, refusal string) error {
	t.Helper()
	match := advisedAddress.FindStringSubmatch(refusal)
	if match == nil {
		t.Fatalf("refusal %q advises no thread_send", refusal)
	}
	args, _ := json.Marshal(map[string]string{"thread_id": match[1], "message": "the answer"})
	_, err := f.app.threadToolsServer().Call(t.Context(), f.targetIdentity(t, from), "thread_send", args)
	return err
}

// mustSendAsAdvised is sendAsAdvised that fails unless the send is
// accepted.
func mustSendAsAdvised(t *testing.T, f *requestFixture, from, refusal string) {
	t.Helper()
	if err := sendAsAdvised(t, f, from, refusal); err != nil {
		t.Fatalf("the advised thread_send was refused: %v", err)
	}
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
	f.mockClaude(t, "noted", "noted")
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
		code, message := replyRefusal(t, f, worker.ID, token)
		if code != threadtools.CodeInvalidRequest || message != want {
			t.Errorf("%s: refusal = %s %q, want %q", state, code, message, want)
		}
		if state == store.ThreadReceiptErrored {
			mustSendAsAdvised(t, f, worker.ID, message)
		}
	}
}

// An assistant that moved to a new thread after asking is named by the
// thread it is now, which is where thread_send delivers to it.
func TestARefusedReplyNamesTheRequestingAssistantsCurrentThread(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaude(t, "noted")
	f.assistantCaller(t)
	worker, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	token := uuid.NewString()
	acceptRequest(t, f.app, token, f.caller.ID, store.ThreadRequestSend, worker.ID)
	settleReceipt(t, f.app, token, store.ThreadReceiptErrored)
	successor, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	placeInAssistantHome(t, f.app, successor.ID, f.caller.ID)
	if _, err := f.app.store.HandOffAssistant(f.caller.ID, successor.ID, time.Now().UnixMilli()); err != nil {
		t.Fatalf("HandOffAssistant: %v", err)
	}
	_, message := replyRefusal(t, f, worker.ID, token)
	if want := fmt.Sprintf("thread_id %q", successor.ID); !regexp.MustCompile(regexp.QuoteMeta(want)).MatchString(message) {
		t.Fatalf("refusal = %q, want it to name %s", message, want)
	}
	mustSendAsAdvised(t, f, worker.ID, message)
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
	f.mockClaude(t, "noted")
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
	mustSendAsAdvised(t, f, f.caller.ID, message)

	// A thread thread_send would no longer find is not named.
	gone, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	goneToken := uuid.NewString()
	acceptRequest(t, f.app, goneToken, f.caller.ID, store.ThreadRequestSend, gone.ID)
	settleTaken(t, f.app, goneToken)
	if err := f.app.deleteThread(gone.ID); err != nil {
		t.Fatalf("delete %s: %v", gone.ID, err)
	}
	if _, message := replyRefusal(t, f, f.caller.ID, goneToken); message != "That token is for a request this thread made, not one it was asked; thread_reply answers only the requests this thread was asked." {
		t.Errorf("own token for a deleted thread = %q", message)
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
	// receipt is on that computer: named with its computer_id while this
	// computer holds the pairing, and with no address once it does not.
	backends := t.TempDir()
	if f.app.backends, err = newTestBackends(t, backends, "lead", "test"); err != nil {
		t.Fatal(err)
	}
	paired := uuid.NewString()
	if err := deviceclient.SaveSession(backends, deviceclient.Session{
		BackendID: paired, SessionID: "test", Credential: "test", Endpoint: "https://127.0.0.1:1",
	}); err != nil {
		t.Fatal(err)
	}
	own := "That token is for a request this thread made, not one it was asked; thread_reply answers only the requests this thread was asked."
	for computer, want := range map[string]string{
		paired:           own + fmt.Sprintf(" Use thread_send with thread_id %q and computer_id %q to answer that thread.", "far-worker", paired),
		uuid.NewString(): own,
	} {
		remote := uuid.NewString()
		if err := f.app.store.InsertThreadRequest(store.ThreadRequest{Token: remote, CallerThreadID: f.caller.ID, Kind: store.ThreadRequestSpawn,
			TargetThreadID: "far-worker", TargetComputerID: computer, State: store.ThreadRequestRunning, CreatedAt: 1, UpdatedAt: 1}); err != nil {
			t.Fatal(err)
		}
		if code, message := replyRefusal(t, f, f.caller.ID, remote); code != threadtools.CodeRequestNotYours || message != want {
			t.Errorf("own remote token refusal = %s %q, want %q", code, message, want)
		}
	}
}

// A refusal names only a thread the replying thread's own thread_send would
// take: not an assistant's while assistants are off, and not an ask's copy
// that another thread made.
func TestARefusedReplyNamesNoThreadTheCallerCannotSendTo(t *testing.T) {
	t.Parallel()
	f := newAssistantFixture(t)
	f.mockClaude(t, "noted")
	f.assistantCaller(t)
	worker, err := createTestThread(t, f.app, string(provider.Claude), t.TempDir(), "claude-opus-4-7", threadmode.ModeChat)
	if err != nil {
		t.Fatal(err)
	}
	copyOfOther := store.Thread{ID: uuid.NewString(), ProjectID: worker.ProjectID, Title: "copy", Provider: worker.Provider,
		Model: worker.Model, Mode: threadmode.ModeScratch, WorkspacePath: worker.WorkspacePath, RuntimeMode: worker.RuntimeMode,
		CreatedAt: 1000, UpdatedAt: 1000}
	if err := f.app.store.CreateThread(copyOfOther); err != nil {
		t.Fatal(err)
	}
	const ended = "That request is interrupted and no longer takes a reply."
	for name, requester := range map[string]string{"paused assistant": f.caller.ID, "another thread's ask copy": copyOfOther.ID} {
		token := uuid.NewString()
		acceptRequest(t, f.app, token, requester, store.ThreadRequestSend, worker.ID)
		settleReceipt(t, f.app, token, store.ThreadReceiptInterrupted)
		f.app.store.PauseAssistants(name == "paused assistant")
		_, message := replyRefusal(t, f, worker.ID, token)
		if message != ended {
			t.Errorf("%s: refusal = %q, want %q; the advised send gives %v", name, message, ended, sendAsAdvised(t, f, worker.ID, message))
		}
	}
	f.app.store.PauseAssistants(false)
}
