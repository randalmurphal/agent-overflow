package agy

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const (
	capturedMain   = "00000000-0000-4000-8000-0000000000c1"
	capturedParent = "00000000-0000-4000-8000-0000000000c2"
)

// capturedCallParams are the params of the calls agy sent: a main agent's
// and a native subagent's.
func capturedCallParams(t *testing.T) (main, sub json.RawMessage) {
	t.Helper()
	data, err := os.ReadFile("../wirecaptures/agy/mcp_tool_call_meta_20261211.ndjson")
	if err != nil {
		t.Fatal(err)
	}
	var params []json.RawMessage
	for line := range bytes.Lines(data) {
		var frame struct {
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(line, &frame); err != nil {
			t.Fatal(err)
		}
		params = append(params, frame.Params)
	}
	if len(params) != 2 {
		t.Fatalf("the capture has %d calls, want 2", len(params))
	}
	return params[0], params[1]
}

func TestMCPCallersPlaceCapturedCalls(t *testing.T) {
	t.Parallel()
	main, sub := capturedCallParams(t)
	var callers MCPCallers
	for _, params := range []json.RawMessage{main, sub} {
		if _, _, err := callers.Resolve(params, callers.Mark()); err == nil {
			t.Fatal("a call was placed before any session was bound")
		}
	}
	// The one bound session does not get a call of another conversation.
	if err := callers.Bind(capturedMain, "thread-1", "session-1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := callers.Resolve(sub, callers.Mark()); err == nil {
		t.Fatal("another conversation's subagent was placed on the only session")
	}
	if err := callers.Bind(capturedParent, "thread-2", "session-2"); err != nil {
		t.Fatal(err)
	}
	for want, params := range map[string]json.RawMessage{"1": main, "2": sub} {
		thread, session, err := callers.Resolve(params, callers.Mark())
		if err != nil || thread != "thread-"+want || session != "session-"+want {
			t.Fatalf("placed on %q/%q (%v), want %s", thread, session, err, want)
		}
	}
	callers.Release("session-2")
	if _, _, err := callers.Resolve(sub, callers.Mark()); err == nil {
		t.Fatal("a subagent outlived its parent's session")
	}
}

func TestMCPCallersRefuseWhatTheyCannotPlace(t *testing.T) {
	t.Parallel()
	var callers MCPCallers
	for conversation, session := range map[string]string{"c1": "session-1", "c2": "session-2"} {
		if err := callers.Bind(conversation, "thread-"+conversation, session); err != nil {
			t.Fatal(err)
		}
	}
	meta := func(conversation, parent, root string) string {
		fields := map[string]string{}
		for key, value := range map[string]string{mcpConversationKey: conversation, mcpParentConversationKey: parent, mcpRootConversationKey: root} {
			if value != "" {
				fields[key] = value
			}
		}
		raw, err := json.Marshal(map[string]any{"name": "t", "_meta": fields})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for name, tc := range map[string]struct {
		params string
		thread string
	}{
		"main":                             {meta("c1", "", "c1"), "thread-c1"},
		"main without a root":              {meta("c1", "", ""), "thread-c1"},
		"child":                            {meta("x", "c1", "c1"), "thread-c1"},
		"child without a root":             {meta("x", "c1", ""), "thread-c1"},
		"no params":                        {``, ""},
		"no meta":                          {`{"name":"t"}`, ""},
		"meta that is not an object":       {`{"_meta":"c1"}`, ""},
		"no conversation":                  {meta("", "c1", "c1"), ""},
		"conversation that is not text":    {`{"_meta":{"` + mcpConversationKey + `":3}}`, ""},
		"null parent":                      {`{"_meta":{"` + mcpConversationKey + `":"c1","` + mcpParentConversationKey + `":null}}`, ""},
		"unknown conversation":             {meta("x", "", ""), ""},
		"unknown conversation, known root": {meta("x", "", "c1"), ""},
		"unknown parent":                   {meta("x", "y", "y"), ""},
		"nested child":                     {meta("x", "y", "c1"), ""},
		"child with another root":          {meta("x", "c1", "c2"), ""},
		"session named as a child":         {meta("c2", "c1", "c1"), ""},
		"session under another root":       {meta("c2", "", "c1"), ""},
		"conversation in the arguments":    {`{"name":"t","arguments":{"_meta":{"` + mcpConversationKey + `":"c1"}}}`, ""},
	} {
		thread, session, err := callers.Resolve(json.RawMessage(tc.params), callers.Mark())
		if (err == nil) != (tc.thread != "") || thread != tc.thread || (session == "") != (tc.thread == "") {
			t.Errorf("%s: placed on %q/%q (%v), want %q", name, thread, session, err, tc.thread)
		}
		if err != nil && (strings.Contains(err.Error(), "c1") || strings.Contains(err.Error(), "c2")) {
			t.Errorf("%s: the error names a conversation: %v", name, err)
		}
	}
}

func TestMCPCallersRebinding(t *testing.T) {
	t.Parallel()
	var callers MCPCallers
	call := json.RawMessage(`{"_meta":{"` + mcpConversationKey + `":"c1"}}`)
	bind := func(conversation, session string) error { return callers.Bind(conversation, "thread", session) }
	if err := bind("c1", "old"); err != nil {
		t.Fatal(err)
	}
	if bind("c1", "new") == nil {
		t.Fatal("a conversation was bound twice")
	}
	if bind("c2", "old") == nil {
		t.Fatal("one session took a second conversation")
	}
	arrived := callers.Mark()
	callers.Release("old")
	if err := bind("c1", "new"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := callers.Resolve(call, arrived); err == nil {
		t.Fatal("a call that arrived before the rebinding was given to the new session")
	}
	// Cleanup of the replaced session leaves its successor's binding.
	callers.Release("old")
	if _, session, err := callers.Resolve(call, callers.Mark()); err != nil || session != "new" {
		t.Fatalf("placed on %q (%v), want new", session, err)
	}
	for _, args := range [][3]string{{"", "t", "s"}, {"c", "", "s"}, {"c", "t", ""}} {
		if callers.Bind(args[0], args[1], args[2]) == nil {
			t.Errorf("bound %v", args)
		}
	}
}
