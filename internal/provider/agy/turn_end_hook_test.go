package agy

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"

	"agent-overflow/internal/provider"
)

// The turn-end check is a flat Stop handler under a name of its own, the
// shape agy 1.5.29 ran (agy-wire.md, Stop hook).
func TestTheTurnEndCheckIsAFlatStopHandler(t *testing.T) {
	t.Parallel()
	got, err := HooksFile([]HookHandler{TurnEndHook(provider.TurnEndHook{Command: "'/opt/ao' __posts-turn-end '/c/posts-hooks/agy-1.json'", TimeoutSeconds: 5})})
	if err != nil {
		t.Fatal(err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, got); err != nil {
		t.Fatal(err)
	}
	if want := `{"agent-overflow-turn-end":{"Stop":[{"command":"'/opt/ao' __posts-turn-end '/c/posts-hooks/agy-1.json'","timeout":5,"type":"command"}]}}`; compact.String() != want {
		t.Fatalf("hooks.json = %s\nwant         %s", compact.String(), want)
	}
}

// A Stop input names the conversation whose turn ended by its ACP session
// id; an input that names none is refused.
func TestTurnEndConversation(t *testing.T) {
	t.Parallel()
	got, err := TurnEndConversation([]byte(`{"conversationId":"conv-1","rootConversationId":"conv-1","hookEventName":"Stop","continuationActive":false}`))
	if err != nil || got != "conv-1" {
		t.Fatalf("conversation = %q, %v", got, err)
	}
	for _, input := range []string{`{"hookEventName":"Stop"}`, `{"conversationId":""}`, `not json`} {
		if got, err := TurnEndConversation([]byte(input)); err == nil {
			t.Errorf("%s: conversation %q, want an error", input, got)
		}
	}
}

// A Stop input of a top-level conversation names its caller by the
// conversation; a subagent's, whose root is another conversation, and one
// a system error ended are not ends the check decides
// (antigravity.google/docs/hooks). An input missing either conversation
// id names no caller. terminationReason is not read. Only fullyIdle
// false says background work runs; true, null or missing does not.
func TestTurnEndCaller(t *testing.T) {
	t.Parallel()
	for input, pending := range map[string]provider.TurnEndPending{
		`{"conversationId":"conv-1","rootConversationId":"conv-1","terminationReason":"NO_TOOL_CALL","error":"","continuationActive":false,"executionNum":0,"fullyIdle":true}`:  provider.PendingNone,
		`{"conversationId":"conv-1","rootConversationId":"conv-1","terminationReason":"NO_TOOL_CALL","error":"","continuationActive":false,"executionNum":0,"fullyIdle":false}`: provider.PendingBackground,
		`{"conversationId":"conv-1","rootConversationId":"conv-1","fullyIdle":null}`:                                                                                            provider.PendingNone,
		`{"conversationId":"conv-1","rootConversationId":"conv-1","terminationReason":"MAX_INVOCATIONS"}`:                                                                       provider.PendingNone,
	} {
		got, err := TurnEndCaller([]byte(input))
		if err != nil || got.Caller == nil || *got.Caller != (provider.ToolCaller{Conversation: "conv-1"}) || got.Pending != pending {
			t.Fatalf("%s: %+v, %v; want pending %d", input, got, err, pending)
		}
	}
	for name, input := range map[string]string{
		"a subagent's end": `{"conversationId":"conv-sub","rootConversationId":"conv-1","terminationReason":"NO_TOOL_CALL","error":"","fullyIdle":false}`,
		"a system error":   `{"conversationId":"conv-1","rootConversationId":"conv-1","terminationReason":"ERROR","error":"model unavailable"}`,
	} {
		if _, err := TurnEndCaller([]byte(input)); !errors.Is(err, provider.ErrTurnEndNotChecked) {
			t.Errorf("%s: %v, want ErrTurnEndNotChecked", name, err)
		}
	}
	for name, input := range map[string]string{
		"no conversation": `{"rootConversationId":"conv-1"}`,
		"no root":         `{"conversationId":"conv-1"}`,
	} {
		if _, err := TurnEndCaller([]byte(input)); !errors.Is(err, provider.ErrNoToolCaller) {
			t.Errorf("%s: %v, want ErrNoToolCaller", name, err)
		}
	}
	if _, err := TurnEndCaller([]byte(`not json`)); err == nil || errors.Is(err, provider.ErrTurnEndNotChecked) {
		t.Fatalf("unreadable input: %v", err)
	}
}

// The reminder is agy's blocking Stop output: decision "continue".
func TestAgyTurnEndReminder(t *testing.T) {
	t.Parallel()
	got, err := TurnEndReminder("post it")
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"decision":"continue","reason":"post it"}`; string(got) != want {
		t.Fatalf("reminder = %s, want %s", got, want)
	}
}
