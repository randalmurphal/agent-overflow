package eventscope

import (
	"strings"
	"testing"
)

type providerEvent struct{ id string }

func (e providerEvent) EventThreadID() string { return e.id }

func BenchmarkThreadIDFromEvent(b *testing.B) {
	content := strings.Repeat("streamed text ", 512)
	for _, tc := range []struct {
		name  string
		event any
	}{
		{"provider", providerEvent{id: "t-1"}},
		{"mapWithID", map[string]any{"threadId": "t-1", "content": content}},
		{"mapWithoutID", map[string]any{"projectId": "p-1", "content": content}},
		{"structField", providerLikeEvent{Kind: "delta", ThreadID: "t-1"}},
		{"structWithoutField", struct {
			ProjectID string `json:"projectId"`
			Content   string `json:"content"`
		}{"p-1", content}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ThreadIDFromEvent(tc.event)
			}
		})
	}
}
