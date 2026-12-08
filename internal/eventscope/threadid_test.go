package eventscope

import (
	"encoding/json"
	"strings"
	"testing"
)

// providerLikeEvent emulates provider.ProviderEvent for the field-lookup
// branch without dragging in the provider package (which would cycle
// since provider's tests depend on store and friends).
type providerLikeEvent struct {
	Kind     string
	ThreadID string
}

type namedThreadID string

func TestThreadIDFromEvent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event any
		want  string
	}{
		{"map", map[string]any{"threadId": "abc"}, "abc"},
		{"string map", map[string]string{"threadId": "xyz"}, "xyz"},
		{"trims whitespace", map[string]any{"threadId": "  spaced  "}, "spaced"},
		{"struct field", providerLikeEvent{ThreadID: "t-1"}, "t-1"},
		// Anonymous struct with json-tagged threadId: reflection finds it
		// via the exported field name first, JSON fallback is unreachable.
		{"struct literal", struct {
			ThreadID string `json:"threadId"`
			Payload  string `json:"payload"`
		}{ThreadID: "literal-thread", Payload: "p"}, "literal-thread"},
		// Pure JSON payload where reflection finds no match but marshaling does.
		{"json fallback", json.RawMessage(`{"threadId":"raw-thread","extra":{"a":1}}`), "raw-thread"},
		{"pointer", &providerLikeEvent{ThreadID: "ptr-thread"}, "ptr-thread"},
		{"nil pointer", (*providerLikeEvent)(nil), ""},
		{"absent key", map[string]any{"other": "value"}, ""},
		{"map named string id", map[string]any{"threadId": namedThreadID(" named ")}, "named"},
		{"map raw string id", map[string]any{"threadId": json.RawMessage(`" raw "`)}, "raw"},
		{"map non-string id", map[string]any{"threadId": 42}, ""},
		{"map nil id", map[string]any{"threadId": nil}, ""},
		// The id is read from its own value: a sibling JSON cannot encode
		// does not hide it.
		{"map unencodable sibling", map[string]any{"threadId": namedThreadID("t-9"), "done": make(chan struct{})}, "t-9"},
		{"nil", nil, ""},
		{"bare string", "bare string", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ThreadIDFromEvent(tc.event); got != tc.want {
				t.Errorf("ThreadIDFromEvent(%#v) = %q, want %q", tc.event, got, tc.want)
			}
		})
	}
}

// A map payload is answered from its "threadId" value alone, so a frame
// without one (a project or settings event) costs no encoding of the rest
// of its content.
func TestThreadIDFromEventMapDoesNotEncodePayload(t *testing.T) {
	payload := map[string]any{"projectId": "p-1", "content": strings.Repeat("x", 4096)}
	if allocs := testing.AllocsPerRun(100, func() { ThreadIDFromEvent(payload) }); allocs != 0 {
		t.Fatalf("ThreadIDFromEvent(map without threadId) allocated %v times per call, want 0", allocs)
	}
	payload["threadId"] = " t-1 "
	if allocs := testing.AllocsPerRun(100, func() { ThreadIDFromEvent(payload) }); allocs != 0 {
		t.Fatalf("ThreadIDFromEvent(map with threadId) allocated %v times per call, want 0", allocs)
	}
}
