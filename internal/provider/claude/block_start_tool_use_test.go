package claude

import (
	"testing"

	"agent-overflow/internal/provider"
)

// A tool_use block's start names its call, id and tool, before the input
// streams and the whole message names it again (live 2.1.300 capture); an
// MCP tool's start also carries the {server, tool} pair its tool row does,
// and every start keeps its message id and its parent.
// A block that is not a tool_use carries none of them.
func TestBlockStartNamesItsToolCall(t *testing.T) {
	const toolUse = "toolu_01FebFRbLUJ4sZfbqEpGciUZ"
	events := replayParser(t, NewParser(), fixtureSkillToolForkAgentID)
	var starts, wholes int
	for _, evt := range events {
		switch {
		case evt.Kind == provider.EventContentBlockStart && evt.ParentToolUseID == "" &&
			metaStringField(t, evt.Meta, provider.MetaToolUseIDKey) == toolUse:
			starts++
			if name := metaStringField(t, evt.Meta, provider.MetaToolUseNameKey); name != "Skill" {
				t.Fatalf("start names tool %q, want Skill", name)
			}
			if wholes != 0 {
				t.Fatal("the block start came after the whole message's tool start")
			}
		case evt.Kind == provider.EventToolStart && evt.ItemID == toolUse:
			wholes++
		}
	}
	if starts != 1 || wholes == 0 {
		t.Fatalf("block starts %d, whole-message tool starts %d; want 1 and at least 1", starts, wholes)
	}

	p := NewParser()
	mcp, err := p.ParseLine(testThread, []byte(`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_mcp","name":"mcp__ao-thread-tools__thread_post","input":{}}},"api_message_id":"msg_2"}`))
	if err != nil || len(mcp) != 1 {
		t.Fatalf("MCP tool start: %v %+v", err, mcp)
	}
	if got, want := string(mcp[0].Meta), `{"apiMessageId":"msg_2","blockType":"tool_use","index":1,"mcp":{"server":"ao-thread-tools","tool":"thread_post"},"toolUseId":"toolu_mcp","toolUseName":"mcp__ao-thread-tools__thread_post"}`; got != want {
		t.Fatalf("MCP tool start meta = %s, want %s", got, want)
	}

	// A subagent's tool_use start names its call too, under its parent.
	sub, err := p.ParseLine(testThread, []byte(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_sub","name":"mcp__ao-thread-tools__thread_post","input":{}}},"parent_tool_use_id":"toolu_agent"}`))
	if err != nil || len(sub) != 1 {
		t.Fatalf("subagent tool start: %v %+v", err, sub)
	}
	if sub[0].ParentToolUseID != "toolu_agent" || metaStringField(t, sub[0].Meta, provider.MetaToolUseIDKey) != "toolu_sub" {
		t.Fatalf("subagent tool start parent %q, meta %s", sub[0].ParentToolUseID, sub[0].Meta)
	}

	text, err := p.ParseLine(testThread, []byte(`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}},"api_message_id":"msg_1"}`))
	if err != nil || len(text) != 1 {
		t.Fatalf("text start: %v %+v", err, text)
	}
	if got, want := string(text[0].Meta), `{"apiMessageId":"msg_1","blockType":"text","index":0}`; got != want {
		t.Fatalf("text start meta = %s, want %s", got, want)
	}
}
