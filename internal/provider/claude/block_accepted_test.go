package claude

import (
	"encoding/json"
	"testing"

	"agent-overflow/internal/provider"
)

// A text block's stop says its response is kept only when the block's
// assistant message came before it: not for a stop with no message, for the
// next block, for a thinking block, or after a subagent's message.
func TestATextBlockStopSaysItsResponseIsKept(t *testing.T) {
	t.Parallel()
	p := NewParser()
	stop := func(lines ...string) bool {
		t.Helper()
		var accepted bool
		for _, line := range lines {
			events, err := p.ParseLine(testThread, []byte(line))
			if err != nil {
				t.Fatal(err)
			}
			for _, evt := range events {
				if evt.Kind != provider.EventContentBlockStop {
					continue
				}
				var meta map[string]any
				if err := json.Unmarshal(evt.Meta, &meta); err != nil {
					t.Fatal(err)
				}
				accepted, _ = meta[provider.MetaBlockAcceptedKey].(bool)
			}
		}
		return accepted
	}
	const (
		message   = `{"type":"stream_event","event":{"type":"message_start","message":{"id":"msg_1"}},"parent_tool_use_id":null}`
		textStart = `{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}},"parent_tool_use_id":null}`
		thinkOpen = `{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}},"parent_tool_use_id":null}`
		text      = `{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}},"parent_tool_use_id":null}`
		whole     = `{"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"hi"}]},"parent_tool_use_id":null}`
		child     = `{"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"hi"}]},"parent_tool_use_id":"toolu_agent"}`
		blockStop = `{"type":"stream_event","event":{"type":"content_block_stop","index":0},"parent_tool_use_id":null}`
	)
	if !stop(message, textStart, text, whole, blockStop) {
		t.Error("a block whose message came first is not kept")
	}
	if stop(textStart, text, blockStop) {
		t.Error("a block with no message is kept")
	}
	if stop(whole, textStart, text, blockStop) {
		t.Error("an earlier block's message kept the next one")
	}
	if stop(textStart, text, child, blockStop) {
		t.Error("a subagent's message kept the main agent's block")
	}
	if stop(thinkOpen, whole, blockStop) {
		t.Error("a thinking block's stop says it is kept")
	}
}

// A frame of the model's output whose parent is neither a string, null nor
// absent is refused: read as the main agent's, a subagent's text would post.
func TestAnUnreadableParentIsNotTheMainAgent(t *testing.T) {
	t.Parallel()
	bodies := map[string]string{
		"message": `"type":"assistant","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"<ao:quiet/>"}]}`,
		"delta":   `"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"<ao:quiet/>"}}`,
		"stop":    `"type":"stream_event","event":{"type":"content_block_stop","index":0}`,
		"wrapped": `"type":"stream_event","event":"content_block_delta","data":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
	}
	for name, body := range bodies {
		for _, parent := range []string{`7`, `{}`, `["toolu_agent"]`, `true`} {
			events, err := NewParser().ParseLine(testThread, []byte(`{`+body+`,"parent_tool_use_id":`+parent+`}`))
			if err == nil || len(events) != 0 {
				t.Errorf("%s with parent %s: %d events, %v; want it refused", name, parent, len(events), err)
			}
		}
		for _, parent := range []string{``, `,"parent_tool_use_id":null`} {
			if events, err := NewParser().ParseLine(testThread, []byte(`{`+body+parent+`}`)); err != nil || len(events) == 0 {
				t.Errorf("%s with parent %q: %d events, %v; want it read", name, parent, len(events), err)
			}
		}
	}
}
