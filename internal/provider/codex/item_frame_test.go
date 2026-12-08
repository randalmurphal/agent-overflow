package codex

import (
	"encoding/json"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
)

// A frame answers exactly what the params readers it replaces answer, for
// well-formed and malformed params alike.
func TestDecodeItemFrameMatchesParamsReaders(t *testing.T) {
	t.Parallel()
	for _, params := range []string{
		`{"threadId":"th","turnId":"t1","item":{"type":"commandExecution","id":"c1","status":"completed"}}`,
		`{"turnId":"t1","item":{"type":"fileChange","id":"f1"}}`,
		`{"turnId":"t1","item":{"type":"collabAgentToolCall","id":"w1","tool":"wait"}}`,
		`{"turnId":"t1","item":{"type":"collabAgentToolCall","id":"s1","tool":"spawnAgent"}}`,
		`{"turnId":7,"item":{"type":"agentMessage","id":3}}`,
		`{"turnId":"t1"}`,
		`{"turnId":"t1","item":null}`,
		`{"turnId":"t1","item":[1]}`,
		`{"turnId":"t1","item":"text"}`,
		`{"item":{"type":"plan","id":"p1"},"item":{"type":"reasoning","id":"r1"}}`,
		`null`,
		`[1]`,
		`{`,
		``,
	} {
		raw := json.RawMessage(params)
		for _, method := range []string{"item/started", "item/completed"} {
			frame := decodeItemFrame(method, raw)
			if frame == nil {
				t.Fatalf("decodeItemFrame(%q, %s) = nil", method, params)
			}
			if frame.method != method || string(frame.params) != params {
				t.Fatalf("frame for %s carries method %q params %s", params, frame.method, frame.params)
			}
			if got, want := frame.item, readNestedObject(raw, "item"); !reflect.DeepEqual(got, want) {
				t.Fatalf("frame item for %s = %v, readNestedObject = %v", params, got, want)
			}
			if got, want := frame.itemType, classifyCodexItemTypeFromItem(readNestedObject(raw, "item")); got != want {
				t.Fatalf("frame item type for %s = %q, read from params = %q", params, got, want)
			}
			if got, want := frame.turnID(), readTopLevelString(raw, "turnId"); got != want {
				t.Fatalf("frame turn id for %s = %q, readTopLevelString = %q", params, got, want)
			}
			if got, want := frame.itemID(), readNestedString(raw, "item", "id"); got != want {
				t.Fatalf("frame item id for %s = %q, readNestedString = %q", params, got, want)
			}
		}
	}
	for _, method := range []string{"item/agentMessage/delta", "item/updated", "turn/started", "rawResponseItem/completed"} {
		if frame := decodeItemFrame(method, json.RawMessage(`{"item":{"type":"agentMessage"}}`)); frame != nil {
			t.Fatalf("decodeItemFrame(%q) = %+v, want nil", method, frame)
		}
	}
}

// The classifier gives the same events whether it decodes the frame itself
// or is handed the one the dispatch decoded.
func TestClassifyDecodedNotificationMatchesClassifyNotification(t *testing.T) {
	t.Parallel()
	for _, params := range []string{
		`{"turnId":"t1","item":{"type":"commandExecution","id":"c1","command":"ls","status":"completed","exitCode":0,"aggregatedOutput":"out"}}`,
		`{"turnId":"t1","item":{"type":"agentMessage","id":"a1","text":"hi","questions":[{"id":"q"}]}}`,
		`{"turnId":"t1","item":{"type":"plan","id":"p1","text":"1. step"}}`,
		`{"turnId":"t1","item":{"type":"userMessage","id":"u1","clientId":"c","content":[{"type":"text","text":"hello"}]}}`,
		`{"turnId":"t1","item":{"type":"subAgentActivity","id":"s1","kind":"started","agentThreadId":"child","agentPath":"/root/r"}}`,
		`{"turnId":"t1","item":{"type":"enteredReviewMode","id":"r1","review":"diff"}}`,
		`{`,
	} {
		for _, method := range []string{"item/started", "item/completed"} {
			raw := json.RawMessage(params)
			want, wantHandled := classifyNotification("ao", method, raw)
			got, gotHandled := classifyDecodedNotification("ao", method, raw, decodeItemFrame(method, raw))
			clearTimestamps(want)
			clearTimestamps(got)
			if gotHandled != wantHandled || !reflect.DeepEqual(got, want) {
				t.Fatalf("%s %s: decoded frame gave %+v (%v), want %+v (%v)", method, params, got, gotHandled, want, wantHandled)
			}
		}
	}
}

func clearTimestamps(events []provider.ProviderEvent) {
	for i := range events {
		events[i].Timestamp = time.Time{}
	}
}

// Decoding params copies an item's large field twice: the item's raw object,
// then the field's raw value. The dispatch decodes the item frame once, so
// its allocation stays within a small multiple of that field: the frame and
// the strings the events carry. A reader that decodes params again adds two
// more copies and exceeds the budget.
// Not parallel: it reads the process-wide allocation counter.
func TestDispatchDecodesItemParamsOnce(t *testing.T) {
	text := strings.Repeat("build output line\n", 4096)
	encoded, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, item string }{
		{"completed command", `{"type":"commandExecution","id":"c1","command":"go test ./...","status":"completed","exitCode":0,"aggregatedOutput":` + string(encoded) + `}`},
		{"completed plan", `{"type":"plan","id":"p1","text":` + string(encoded) + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMultiAgentV2RoutingSession(t, func(provider.ProviderEvent) {})
			params := json.RawMessage(`{"threadId":"root-provider-thread","turnId":"t1","item":` + tc.item + `}`)
			s.dispatchNotification("item/completed", params)

			const runs = 20
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for range runs {
				s.dispatchNotification("item/completed", params)
			}
			runtime.ReadMemStats(&after)
			perDispatch := (after.TotalAlloc - before.TotalAlloc) / runs
			t.Logf("%d bytes per dispatch, %.1fx the %d-byte field", perDispatch, float64(perDispatch)/float64(len(text)), len(text))
			if budget := uint64(6 * len(text)); perDispatch > budget {
				t.Fatalf("dispatching a %s with a %d-byte field allocated %d bytes, budget %d: params are decoded more than once", tc.name, len(text), perDispatch, budget)
			}
		})
	}
}

// A completed plan's markdown is the first non-empty field in a fixed order:
// the item's text, summary and title, its result's text and summary, the
// params' text, summary and message, then the result's command.
func TestExtractCodexPlanMarkdownPrecedence(t *testing.T) {
	t.Parallel()
	fields := []struct{ where, key string }{
		{"item", "text"}, {"item", "summary"}, {"item", "title"},
		{"result", "text"}, {"result", "summary"},
		{"top", "text"}, {"top", "summary"}, {"top", "message"},
		{"result", "command"},
	}
	for first := range fields {
		top := map[string]any{"turnId": "t1"}
		item := map[string]any{"type": "plan", "id": "p1"}
		result := map[string]any{}
		for i := first; i < len(fields); i++ {
			field := fields[i]
			value := field.where + "." + field.key
			switch field.where {
			case "item":
				item[field.key] = value
			case "result":
				result[field.key] = value
			case "top":
				top[field.key] = value
			}
		}
		// An empty field earlier in the order does not win.
		if first > 0 {
			item["text"] = ""
		}
		item["result"] = result
		top["item"] = item
		params, err := json.Marshal(top)
		if err != nil {
			t.Fatal(err)
		}
		want := fields[first].where + "." + fields[first].key
		if got := extractCodexPlanMarkdown(decodeItemFrame("item/completed", params)); got != want {
			t.Fatalf("plan markdown from %s = %q, want %q", params, got, want)
		}
	}
	if got := extractCodexPlanMarkdown(decodeItemFrame("item/completed", json.RawMessage(`{"item":{"type":"plan","result":"text"}}`))); got != "" {
		t.Fatalf("plan with no markdown field = %q, want empty", got)
	}
}
