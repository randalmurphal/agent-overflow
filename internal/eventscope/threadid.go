package eventscope

import (
	"encoding/json"
	"reflect"
	"strings"
)

// ThreadIDProvider is an optional fast-path interface event payload structs
// may implement to report their thread id without reflection or JSON fallback.
type ThreadIDProvider interface {
	EventThreadID() string
}

// ThreadIDFromEvent does a best-effort lookup of the thread id on an
// event payload. The transport's Emit takes `any`, so the payload can
// be almost anything; this helper handles the common shapes rather than
// trying to enumerate every event struct in the codebase.
//
// Lookup order:
//  1. ThreadIDProvider interface (zero-reflection fast path).
//  2. map[string]any / map[string]string with a "threadId" key (the
//     most common shape for frontend-visible events). A map is answered
//     here, absent key included, so the rest of its content is never
//     encoded.
//  3. Struct (or pointer-to-struct) with an exported ThreadID field —
//     the shape on provider.ProviderEvent.
//  4. JSON round-trip fallback for anonymous struct literals that embed
//     a `threadId` tag without exposing a direct Go field name we can
//     reach via reflection.
//
// Returns the empty string if no thread id is found. The id is always
// space-trimmed before return so callers can use string-equality
// against thread-row PKs without re-trimming.
func ThreadIDFromEvent(data any) string {
	if data == nil {
		return ""
	}

	switch payload := data.(type) {
	case ThreadIDProvider:
		return strings.TrimSpace(payload.EventThreadID())
	case map[string]any:
		return threadIDFromMapValue(payload["threadId"])
	case map[string]string:
		return strings.TrimSpace(payload["threadId"])
	case string:
		return ""
	}

	v := reflect.ValueOf(data)
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	if v.Kind() == reflect.Struct {
		if f := v.FieldByName("ThreadID"); f.IsValid() && f.Kind() == reflect.String {
			return strings.TrimSpace(f.String())
		}
	}

	encoded, err := json.Marshal(data)
	if err != nil {
		return ""
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &generic); err != nil {
		return ""
	}
	raw, ok := generic["threadId"]
	if !ok {
		return ""
	}
	var id string
	if err := json.Unmarshal(raw, &id); err != nil {
		return ""
	}
	return strings.TrimSpace(id)
}

// threadIDFromMapValue reads a map payload's "threadId" value. A value of
// another type is read as JSON encodes it, so a named string type or a
// json.RawMessage string still answers; only that value is encoded.
func threadIDFromMapValue(value any) string {
	switch id := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(id)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	var id string
	if err := json.Unmarshal(encoded, &id); err != nil {
		return ""
	}
	return strings.TrimSpace(id)
}
