package agy

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

// agy names the conversation behind every MCP tools/call in params._meta,
// which it writes itself: the model's arguments never reach it
// (wirecaptures/agy/mcp_tool_call_meta_20261211.ndjson). A main agent's call
// carries its ACP session id as the conversation and the root; a native
// subagent's carries its own conversation, with the parent and the root.
const (
	mcpConversationKey       = "antigravity.google/conversation_id"
	mcpParentConversationKey = "antigravity.google/parent_conversation_id"
	mcpRootConversationKey   = "antigravity.google/root_conversation_id"
)

// mcpCallLineage is the conversation that made a tools/call and where it
// came from.
type mcpCallLineage struct{ conversation, parent, root string }

func readMCPCallLineage(params json.RawMessage) (mcpCallLineage, error) {
	var call struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(params, &call); err != nil {
		return mcpCallLineage{}, errors.New("the call's metadata cannot be read")
	}
	var lineage mcpCallLineage
	for key, field := range map[string]*string{
		mcpConversationKey: &lineage.conversation, mcpParentConversationKey: &lineage.parent, mcpRootConversationKey: &lineage.root,
	} {
		raw, ok := call.Meta[key]
		if !ok {
			continue
		}
		if err := json.Unmarshal(raw, field); err != nil || *field == "" {
			return mcpCallLineage{}, fmt.Errorf("the call's %s is not an id", key)
		}
	}
	if lineage.conversation == "" {
		return mcpCallLineage{}, errors.New("the call names no conversation")
	}
	return lineage, nil
}

// MCPCallers says which app session each conversation of one agy process
// belongs to, so a call that arrives over a connection the process's
// sessions share is run as the session that made it. A conversation nobody
// bound, or bound since the call arrived, is refused: no call is ever given
// to a session because it is the only or the newest one. Errors name no
// conversation.
type MCPCallers struct {
	mu sync.Mutex
	// bindings counts Binds, so a call can be told from a later binding.
	bindings uint64
	bound    map[string]mcpCaller
}

type mcpCaller struct {
	threadID, session string
	binding           uint64
}

// Mark is the point a call arrived at, for Resolve.
func (c *MCPCallers) Mark() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bindings
}

// Bind gives conversation, the id of a session agy just opened, to one app
// session. It fails when another session holds the conversation or session
// holds another.
func (c *MCPCallers) Bind(conversation, threadID, session string) error {
	if conversation == "" || threadID == "" || session == "" {
		return errors.New("bind agy MCP calls: a conversation, a thread and a session are required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, held := c.bound[conversation]; held {
		return errors.New("bind agy MCP calls: another session holds the conversation")
	}
	for _, caller := range c.bound {
		if caller.session == session {
			return errors.New("bind agy MCP calls: the session holds another conversation")
		}
	}
	if c.bound == nil {
		c.bound = make(map[string]mcpCaller)
	}
	c.bindings++
	c.bound[conversation] = mcpCaller{threadID: threadID, session: session, binding: c.bindings}
	return nil
}

// Release takes session's conversation back. A session that holds none,
// such as one whose conversation a later session took, changes nothing.
func (c *MCPCallers) Release(session string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for conversation, caller := range c.bound {
		if caller.session == session {
			delete(c.bound, conversation)
		}
	}
}

// Resolve returns the app session that made the tools/call params belong to;
// mark is Mark's answer when the call arrived. A main agent's call belongs
// to the session bound to its conversation. A native subagent's belongs to
// its parent's, when the parent is a bound main agent and also the root: a
// deeper subagent, or metadata that disagrees with a binding, is refused.
func (c *MCPCallers) Resolve(params json.RawMessage, mark uint64) (threadID, session string, err error) {
	lineage, err := readMCPCallLineage(params)
	if err != nil {
		return "", "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	caller, main := c.bound[lineage.conversation]
	if main {
		if lineage.parent != "" || (lineage.root != "" && lineage.root != lineage.conversation) {
			return "", "", errors.New("the call names a session's own conversation as a subagent")
		}
	} else {
		if lineage.parent == "" {
			return "", "", errors.New("the call's conversation has no session")
		}
		if lineage.root != "" && lineage.root != lineage.parent {
			return "", "", errors.New("the call comes from a subagent of a subagent")
		}
		var ok bool
		if caller, ok = c.bound[lineage.parent]; !ok {
			return "", "", errors.New("the calling subagent's parent has no session")
		}
	}
	if caller.binding > mark {
		return "", "", errors.New("the conversation changed sessions while the call arrived")
	}
	return caller.threadID, caller.session, nil
}
