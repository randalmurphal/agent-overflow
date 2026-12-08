package codex

import (
	"encoding/json"
	"strings"
	"testing"

	"agent-overflow/internal/provider"
)

// BenchmarkDispatchItemNotification measures one root-thread notification
// through the whole session dispatch: routing, ownership, review
// projection, classification and event preparation.
func BenchmarkDispatchItemNotification(b *testing.B) {
	output, _ := json.Marshal(strings.Repeat("build output line\n", 1024))
	frames := []struct {
		name, method, params string
	}{
		{"agentMessageDelta", "item/agentMessage/delta", `{"threadId":"root-provider-thread","turnId":"t1","itemId":"m1","delta":"hello world"}`},
		{"commandStarted", "item/started", `{"threadId":"root-provider-thread","turnId":"t1","item":{"type":"commandExecution","id":"c1","command":"go test ./...","cwd":"/work","status":"inProgress","processId":"42"}}`},
		{"commandCompleted", "item/completed", `{"threadId":"root-provider-thread","turnId":"t1","item":{"type":"commandExecution","id":"c1","command":"go test ./...","cwd":"/work","status":"completed","exitCode":0,"aggregatedOutput":` + string(output) + `}}`},
		{"agentMessageCompleted", "item/completed", `{"threadId":"root-provider-thread","turnId":"t1","item":{"type":"agentMessage","id":"m1","text":"The change is ready for review."}}`},
		{"collabSpawnCompleted", "item/completed", `{"threadId":"root-provider-thread","turnId":"t1","item":{"type":"collabAgentToolCall","id":"spawn-1","tool":"spawnAgent","status":"completed","senderThreadId":"root-provider-thread","receiverThreadIds":[],"prompt":"review the diff","agentsStates":{}}}`},
	}
	for _, frame := range frames {
		b.Run(frame.name, func(b *testing.B) {
			s := newMultiAgentV2RoutingSession(b, func(provider.ProviderEvent) {})
			params := json.RawMessage(frame.params)
			b.ReportAllocs()
			b.SetBytes(int64(len(params)))
			for b.Loop() {
				s.dispatchNotification(frame.method, params)
			}
		})
	}
}
