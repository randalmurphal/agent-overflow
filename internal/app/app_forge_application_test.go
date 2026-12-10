package app

import (
	"reflect"
	"testing"

	"agent-overflow/internal/forgeapp"
)

// Every pump frame reaches the client on its own channel, as the payload
// it was emitted with.
func TestForgeEventsAreEmittedOnTheirChannels(t *testing.T) {
	t.Parallel()
	app := NewApp()
	type emitted struct {
		name string
		data any
	}
	var got []emitted
	app.setTestEmitHook(func(name string, data any) { got = append(got, emitted{name, data}) })
	cases := []struct {
		evt  forgeapp.Event
		name string
	}{
		{PRUpdatedEvent{PRKey: "pr", Seq: 1}, "pr:updated"},
		{PRCIUpdatedEvent{PRKey: "pr", Seq: 2}, "pr:ci_updated"},
		{PRCILogEvent{PRKey: "pr", JobID: "7"}, "pr:ci_log"},
		{PipelineUpdatedEvent{Key: "pipeline", Seq: 3}, "ci:pipeline_updated"},
		{PRListSnapshot{Seq: 4}, "pulls:updated"},
	}
	for _, c := range cases {
		app.emitForgeEvent(c.evt)
	}
	if len(got) != len(cases) {
		t.Fatalf("emitted %d frames, want %d: %+v", len(got), len(cases), got)
	}
	for i, c := range cases {
		if got[i].name != c.name || !reflect.DeepEqual(got[i].data, any(c.evt)) {
			t.Errorf("frame %d = %s %+v, want %s %+v", i, got[i].name, got[i].data, c.name, c.evt)
		}
	}
}
