package agy

import (
	"bytes"
	"encoding/json"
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
