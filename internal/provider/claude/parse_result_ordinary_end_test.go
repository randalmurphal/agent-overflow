package claude

import (
	"testing"

	"agent-overflow/internal/provider"
)

// A result is an ordinary model end only when the model finished the turn
// on its own: success, no error, an end_turn or stop_sequence stop, and a
// turn started for a message rather than a direct slash command.
func TestParseResultOrdinaryModelEnd(t *testing.T) {
	const commandUUID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	cases := []struct {
		name     string
		before   []string
		command  bool
		interrup bool
		result   string
		want     bool
	}{
		{name: "end_turn", result: `{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn"}`, want: true},
		{name: "stop_sequence", result: `{"type":"result","subtype":"success","is_error":false,"stop_reason":"stop_sequence"}`, want: true},
		{name: "message turn", before: []string{`{"type":"command_lifecycle","command_uuid":"` + commandUUID + `","state":"started"}`},
			result: `{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn"}`, want: true},
		{name: "no stop reason", result: `{"type":"result","subtype":"success","is_error":false}`},
		{name: "max_tokens", result: `{"type":"result","subtype":"success","is_error":false,"stop_reason":"max_tokens"}`},
		{name: "refusal", result: `{"type":"result","subtype":"success","is_error":false,"stop_reason":"refusal"}`},
		{name: "success flagged is_error", result: `{"type":"result","subtype":"success","is_error":true,"stop_reason":"end_turn","result":"API Error"}`},
		{name: "success flagged is_error with no text", result: `{"type":"result","subtype":"success","is_error":true,"stop_reason":"end_turn"}`},
		{name: "error subtype with no text", result: `{"type":"result","subtype":"error_max_turns","is_error":true,"stop_reason":"end_turn"}`},
		{name: "error subtype", result: `{"type":"result","subtype":"error_max_turns","is_error":true,"stop_reason":"end_turn","errors":["max turns"]}`},
		{name: "interrupted", interrup: true, result: `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["x"]}`},
		{name: "direct slash command", command: true, before: []string{`{"type":"command_lifecycle","command_uuid":"` + commandUUID + `","state":"started"}`},
			result: `{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parser := NewParser()
			session := &Session{}
			if tc.command {
				session.directCommands.note(commandUUID, "/probe", provider.SendOptions{})
			}
			parser.peerTurns = session
			if tc.interrup {
				parser.MarkInterruptAcked()
			}
			for _, line := range tc.before {
				if _, err := parser.ParseLine(testThread, []byte(line)); err != nil {
					t.Fatalf("parse %s: %v", line, err)
				}
			}
			events, err := parser.ParseLine(testThread, []byte(tc.result))
			if err != nil {
				t.Fatalf("result: %v", err)
			}
			if got := requireWireTurnComplete(t, events).OrdinaryModelEnd; got != tc.want {
				t.Fatalf("OrdinaryModelEnd = %v, want %v", got, tc.want)
			}
		})
	}
}
