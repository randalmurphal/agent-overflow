package acp

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
)

func writeFakeACPServer(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-acp.py")
	mockexec.WriteFile(t, path, []byte(script), 0o755)
	return path
}

// standardFakeACPServer speaks multiplexed ACP v1 over stdio and supports:
// initialize, session/new, session/resume, session/load, session/list,
// session/close, session/set_config_option, session/set_mode, session/prompt,
// session/cancel, session/request_permission, spontaneous post-prompt wakes,
// mid-turn steering, and deliberate crashes ("CRASH").
const standardFakeACPServer = `#!/usr/bin/env python3
import json, sys, threading, time

write_lock = threading.Lock()
sessions = {}
session_counter = 0
pending_perms = {}
perm_counter = 0
state_lock = threading.Lock()

def send(obj):
    line = json.dumps(obj)
    with write_lock:
        sys.stdout.write(line + "\n")
        sys.stdout.flush()

def req_permission(sid, tool_call, options):
    global perm_counter
    with state_lock:
        perm_counter += 1
        pid = 9000 + perm_counter
        ev = threading.Event()
        pending_perms[pid] = {"event": ev, "result": None}
    send({
        "jsonrpc": "2.0",
        "id": pid,
        "method": "session/request_permission",
        "params": {
            "sessionId": sid,
            "toolCall": tool_call,
            "options": options,
        },
    })
    ev.wait(timeout=10.0)
    with state_lock:
        entry = pending_perms.pop(pid, {})
    return entry.get("result")

def handle_prompt(rpc_id, sid, prompt):
    text = " ".join(b.get("text", "") for b in prompt if b.get("type") == "text")
    st = sessions.get(sid, {})

    if text == "CRASH":
        os._exit(1)

    if text == "ASK_APPROVAL":
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": sid,
                "update": {
                    "sessionUpdate": "tool_call",
                    "toolCallId": "call_exec_1",
                    "name": "run_command",
                    "kind": "execute",
                    "title": "echo hi",
                    "status": "in_progress",
                    "rawInput": {"CommandLine": "echo hi"},
                },
            },
        })
        res = req_permission(sid, {
            "toolCallId": "call_exec_1",
            "name": "run_command",
            "kind": "execute",
            "title": "echo hi",
            "status": "pending",
            "rawInput": {"CommandLine": "echo hi"},
        }, [
            {"optionId": "allow", "name": "Allow", "kind": "allow_once"},
            {"optionId": "deny", "name": "Deny", "kind": "reject_once"},
        ])
        outcome = (res or {}).get("outcome", {})
        opt = outcome.get("optionId", "")
        status = "completed" if opt == "allow" else "failed"
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": sid,
                "update": {
                    "sessionUpdate": "tool_call_update",
                    "toolCallId": "call_exec_1",
                    "name": "run_command",
                    "kind": "execute",
                    "status": status,
                    "rawOutput": {"output": "outcome=" + opt, "exit_code": 0 if opt == "allow" else 1},
                },
            },
        })
        send({
            "jsonrpc": "2.0",
            "id": rpc_id,
            "result": {"stopReason": "end_turn", "usage": {"inputTokens": 100, "outputTokens": 20, "cachedReadTokens": 50, "thoughtTokens": 5}},
        })
        return

    if text == "ASK_INTERACTION":
        res = req_permission(sid, {
            "toolCallId": "interaction_choice_1",
            "title": "Pick a color",
            "kind": "other",
            "status": "pending",
        }, [
            {"optionId": "opt_blue", "name": "Blue", "kind": "allow_once"},
            {"optionId": "opt_red", "name": "Red", "kind": "allow_once"},
        ])
        opt = ((res or {}).get("outcome") or {}).get("optionId", "")
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": sid,
                "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "picked:" + opt}},
            },
        })
        send({"jsonrpc": "2.0", "id": rpc_id, "result": {"stopReason": "end_turn"}})
        return

    if text == "ASK_TOOL_Q":
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": sid,
                "update": {
                    "sessionUpdate": "tool_call",
                    "toolCallId": "call_q_1",
                    "name": "ask_question",
                    "kind": "other",
                    "status": "pending",
                    "rawInput": {"questions": [{"question": "Alpha or Beta?", "options": ["Alpha", "Beta"], "is_multi_select": False}]},
                },
            },
        })
        send({"jsonrpc": "2.0", "id": rpc_id, "result": {"stopReason": "end_turn"}})
        return

    if text == "STEER_SLOW":
        st["steer_ev"] = threading.Event()
        st["steer_ev"].wait(timeout=5.0)
        send({
            "jsonrpc": "2.0",
            "id": rpc_id,
            "result": {"stopReason": "end_turn", "usage": {"inputTokens": 10, "outputTokens": 5}},
        })
        return

    if text == "STEER_FAST":
        ev = st.get("steer_ev")
        if ev:
            ev.set()
        time.sleep(0.05)
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": sid,
                "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "steered-ok"}},
            },
        })
        send({
            "jsonrpc": "2.0",
            "id": rpc_id,
            "result": {"stopReason": "end_turn", "usage": {"inputTokens": 20, "outputTokens": 15}},
        })
        return

    if text == "WAIT_CANCEL":
        for _ in range(100):
            if st.get("cancelled"):
                send({"jsonrpc": "2.0", "id": rpc_id, "result": {"stopReason": "cancelled"}})
                return
            time.sleep(0.02)
        send({"jsonrpc": "2.0", "id": rpc_id, "result": {"stopReason": "end_turn"}})
        return

    if text == "BG_WAKE":
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": sid,
                "update": {"sessionUpdate": "tool_call", "toolCallId": "call_bg_1", "name": "run_command", "kind": "execute", "status": "in_progress"},
            },
        })
        send({"jsonrpc": "2.0", "id": rpc_id, "result": {"stopReason": "end_turn"}})
        def wake():
            time.sleep(0.08)
            send({
                "jsonrpc": "2.0",
                "method": "session/update",
                "params": {
                    "sessionId": sid,
                    "update": {"sessionUpdate": "tool_call_update", "toolCallId": "call_bg_1", "name": "run_command", "kind": "execute", "status": "completed", "rawOutput": {"output": "bg done", "exit_code": 0}},
                },
            })
            send({
                "jsonrpc": "2.0",
                "method": "session/update",
                "params": {
                    "sessionId": sid,
                    "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "background finished"}},
                },
            })
            send({
                "jsonrpc": "2.0",
                "method": "session/update",
                "params": {
                    "sessionId": sid,
                    "update": {"sessionUpdate": "usage_update", "used": 2048, "size": 1048576},
                },
            })
        threading.Thread(target=wake, daemon=True).start()
        return

    # Default echo turn with thinking, diff tool, usage_update, and title.
    send({
        "jsonrpc": "2.0",
        "method": "session/update",
        "params": {
            "sessionId": sid,
            "update": {"sessionUpdate": "agent_thought_chunk", "content": {"type": "text", "text": "thinking..."}},
        },
    })
    send({
        "jsonrpc": "2.0",
        "method": "session/update",
        "params": {
            "sessionId": sid,
            "update": {
                "sessionUpdate": "tool_call",
                "toolCallId": "call_edit_" + sid,
                "name": "edit_file",
                "kind": "edit",
                "status": "in_progress",
                "rawInput": {"Path": "foo.txt"},
            },
        },
    })
    send({
        "jsonrpc": "2.0",
        "method": "session/update",
        "params": {
            "sessionId": sid,
            "update": {
                "sessionUpdate": "tool_call_update",
                "toolCallId": "call_edit_" + sid,
                "name": "edit_file",
                "kind": "edit",
                "status": "completed",
                "content": [{"type": "diff", "path": "foo.txt", "oldText": "a\n", "newText": "b\n"}],
            },
        },
    })
    send({
        "jsonrpc": "2.0",
        "method": "session/update",
        "params": {
            "sessionId": sid,
            "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": f"reply[{sid}|{st.get('model')}|{st.get('effort')}|{st.get('mode')}]: {text}"}},
        },
    })
    send({
        "jsonrpc": "2.0",
        "method": "session/update",
        "params": {
            "sessionId": sid,
            "update": {"sessionUpdate": "usage_update", "used": 1000, "size": 1048576},
        },
    })
    send({
        "jsonrpc": "2.0",
        "id": rpc_id,
        "result": {
            "stopReason": "end_turn",
            "usage": {"inputTokens": 400, "outputTokens": 120, "cachedReadTokens": 500, "thoughtTokens": 80, "totalTokens": 1020},
        },
    })

import os

def make_config_options(model, effort, mode):
    return [
        {"id": "model", "name": "Model", "type": "select", "currentValue": model, "options": [
            {"value": "model-a", "name": "Model A"},
            {"value": "model-b", "name": "Model B"},
        ]},
        {"id": "thought_level", "name": "Thought", "type": "select", "currentValue": effort, "options": [
            {"value": "low", "name": "Low"},
            {"value": "high", "name": "High"},
        ]},
        {"id": "mode", "name": "Mode", "type": "select", "currentValue": mode, "options": [
            {"value": "default", "name": "Default"},
            {"value": "accept-edits", "name": "Accept Edits"},
            {"value": "auto", "name": "Auto"},
            {"value": "plan", "name": "Plan"},
        ]},
    ]

for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    # Response to our server-initiated permission request.
    if "method" not in msg and "id" in msg:
        with state_lock:
            entry = pending_perms.get(msg["id"])
        if entry:
            entry["result"] = msg.get("result")
            entry["event"].set()
        continue

    method = msg.get("method", "")
    rpc_id = msg.get("id")
    params = msg.get("params") or {}

    if method == "initialize":
        send({
            "jsonrpc": "2.0",
            "id": rpc_id,
            "result": {
                "protocolVersion": 1,
                "agentCapabilities": {
                    "loadSession": True,
                    "load_session": True,
                    "promptCapabilities": {"image": True, "audio": False, "embeddedContext": True},
                    "sessionCapabilities": {"resume": {}, "close": {}, "load": {}, "list": {}},
                    "mcpCapabilities": {"http": True},
                },
                "agentInfo": {"name": "Fake ACP", "version": "1.5.13"},
                "authMethods": [{"id": "oauth-personal", "name": "Google"}],
            },
        })
    elif method == "session/new":
        session_counter += 1
        sid = f"sess-{session_counter}"
        sessions[sid] = {"cwd": params.get("cwd", ""), "model": "model-a", "effort": "high", "mode": "default", "mcp": params.get("mcpServers", [])}
        send({
            "jsonrpc": "2.0",
            "id": rpc_id,
            "result": {
                "sessionId": sid,
                "modes": {"currentModeId": "default", "availableModes": [
                    {"id": "default", "name": "Default"},
                    {"id": "accept-edits", "name": "Accept Edits"},
                    {"id": "auto", "name": "Auto"},
                    {"id": "plan", "name": "Plan"},
                ]},
                "configOptions": make_config_options("model-a", "high", "default"),
            },
        })
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": sid,
                "update": {"sessionUpdate": "available_commands_update", "availableCommands": [{"name": "compact", "description": "Compact context"}]},
            },
        })
    elif method == "session/resume":
        sid = params.get("sessionId", "")
        sessions[sid] = {"cwd": params.get("cwd", ""), "model": "model-a", "effort": "high", "mode": "default"}
        send({
            "jsonrpc": "2.0",
            "id": rpc_id,
            "result": {
                "sessionId": sid,
                "modes": {"currentModeId": "default", "availableModes": [
                    {"id": "default", "name": "Default"},
                    {"id": "accept-edits", "name": "Accept Edits"},
                    {"id": "auto", "name": "Auto"},
                    {"id": "plan", "name": "Plan"},
                ]},
                "configOptions": make_config_options("model-a", "high", "default"),
            },
        })
    elif method == "session/load":
        sid = params.get("sessionId", "")
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {"sessionId": sid, "update": {"sessionUpdate": "user_message_chunk", "content": {"type": "text", "text": "hello imported"}}},
        })
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {"sessionId": sid, "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "world imported"}}},
        })
        send({"jsonrpc": "2.0", "id": rpc_id, "result": {"sessionId": sid}})
    elif method == "session/list":
        # Deliberately ignores params["cwd"] like agy 1.5.13 to verify client-side filter.
        send({
            "jsonrpc": "2.0",
            "id": rpc_id,
            "result": {"sessions": [
                {"sessionId": "s1", "cwd": "/work/alpha", "title": "Alpha"},
                {"sessionId": "s2", "cwd": "/work/beta", "title": "Beta"},
            ]},
        })
    elif method == "session/set_config_option":
        sid = params["sessionId"]
        cid = params["configId"]
        val = params["value"]
        st = sessions.setdefault(sid, {"model": "model-a", "effort": "high", "mode": "default"})
        if cid == "model":
            st["model"] = val
        elif cid == "thought_level":
            st["effort"] = val
        elif cid == "mode":
            st["mode"] = val
        send({"jsonrpc": "2.0", "id": rpc_id, "result": {"configOptions": make_config_options(st["model"], st["effort"], st["mode"])}})
    elif method == "session/set_mode":
        sid = params["sessionId"]
        st = sessions.setdefault(sid, {"model": "model-a", "effort": "high", "mode": "default"})
        st["mode"] = params["modeId"]
        send({"jsonrpc": "2.0", "id": rpc_id, "result": {}})
        send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": sid, "update": {"sessionUpdate": "current_mode_update", "currentModeId": params["modeId"]}}})
    elif method == "session/close":
        sessions.pop(params.get("sessionId"), None)
        send({"jsonrpc": "2.0", "id": rpc_id, "result": {}})
    elif method == "session/cancel":
        st = sessions.get(params.get("sessionId"))
        if st:
            st["cancelled"] = True
    elif method == "session/prompt":
        # Reset before the prompt thread starts so a session/cancel read
        # right after this line is never lost.
        sessions.get(params["sessionId"], {})["cancelled"] = False
        threading.Thread(target=handle_prompt, args=(rpc_id, params["sessionId"], params["prompt"]), daemon=True).start()
    else:
        send({"jsonrpc": "2.0", "id": rpc_id, "error": {"code": -32601, "message": "Method not found: " + method}})
`

type eventCollector struct {
	mu     sync.Mutex
	events []provider.ProviderEvent
	notify chan struct{}
}

func newEventCollector() *eventCollector {
	return &eventCollector{notify: make(chan struct{}, 1)}
}

func (c *eventCollector) record(evt provider.ProviderEvent) {
	c.mu.Lock()
	c.events = append(c.events, evt)
	c.mu.Unlock()
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

func (c *eventCollector) waitFor(t *testing.T, timeout time.Duration, pred func(provider.ProviderEvent) bool) provider.ProviderEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		c.mu.Lock()
		for _, e := range c.events {
			if pred(e) {
				c.mu.Unlock()
				return e
			}
		}
		c.mu.Unlock()
		select {
		case <-c.notify:
		case <-deadline:
			c.mu.Lock()
			kinds := make([]provider.EventKind, 0, len(c.events))
			for _, e := range c.events {
				kinds = append(kinds, e.Kind)
			}
			c.mu.Unlock()
			t.Fatalf("timed out waiting for event; observed kinds=%v", kinds)
		}
	}
}

func (c *eventCollector) all() []provider.ProviderEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]provider.ProviderEvent(nil), c.events...)
}

type questionTestFlavor struct {
	DefaultFlavor
}

func (questionTestFlavor) ExtractPendingQuestion(u *ToolCallUpdate) ([]provider.UserInputQuestion, bool) {
	if u.Name != "ask_question" {
		return nil, false
	}
	var payload struct {
		Questions []struct {
			Question      string   `json:"question"`
			Options       []string `json:"options"`
			IsMultiSelect bool     `json:"is_multi_select"`
		} `json:"questions"`
	}
	if json.Unmarshal(u.EffectiveInput(), &payload) != nil || len(payload.Questions) == 0 {
		return nil, false
	}
	var out []provider.UserInputQuestion
	for _, q := range payload.Questions {
		opts := make([]provider.UserInputQuestionOption, 0, len(q.Options))
		for _, o := range q.Options {
			opts = append(opts, provider.UserInputQuestionOption{Label: o})
		}
		out = append(out, provider.UserInputQuestion{
			Question:    q.Question,
			Options:     opts,
			MultiSelect: q.IsMultiSelect,
		})
	}
	return out, true
}

func TestACPMultiplexedSessionsLiveConfigAndCloseIsolation(t *testing.T) {
	t.Parallel()
	bin := writeFakeACPServer(t, standardFakeACPServer)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "acp",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if conn.AgentInfo().Version != "1.5.13" || !conn.Capabilities().LoadSession {
		t.Fatalf("unexpected initialize state: info=%+v caps=%+v", conn.AgentInfo(), conn.Capabilities())
	}

	evA := newEventCollector()
	evB := newEventCollector()
	var relA, relB bool
	sessA, err := conn.OpenPooled(context.Background(), "thread-a", SessionConfig{
		WorkDir:         t.TempDir(),
		Model:           "model-b",
		ReasoningEffort: "low",
		RuntimeMode:     provider.RuntimeAutoAcceptEdits,
	}, evA.record, func() { relA = true })
	if err != nil {
		t.Fatalf("Open A: %v", err)
	}
	sessB, err := conn.OpenPooled(context.Background(), "thread-b", SessionConfig{
		WorkDir:         t.TempDir(),
		Model:           "model-a",
		ReasoningEffort: "high",
		RuntimeMode:     provider.RuntimeFullAccess,
	}, evB.record, func() { relB = true })
	if err != nil {
		t.Fatalf("Open B: %v", err)
	}
	if sessA.PID() != sessB.PID() || sessA.PID() <= 0 {
		t.Fatalf("expected shared PID, got A=%d B=%d", sessA.PID(), sessB.PID())
	}

	// Send concurrently on both sessions over the single Conn.
	if err := sessA.Send(context.Background(), "hello A", provider.SendOptions{}); err != nil {
		t.Fatalf("Send A: %v", err)
	}
	if err := sessB.Send(context.Background(), "hello B", provider.SendOptions{}); err != nil {
		t.Fatalf("Send B: %v", err)
	}

	doneA := evA.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventTurnComplete })
	doneB := evB.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventTurnComplete })

	if wt, ok := doneA.TurnComplete.(*provider.WireTurnCompleteMeta); !ok || wt.Usage == nil || wt.Usage.InputTokens != 400 || wt.Usage.CacheReadInputTokens != 500 || wt.Usage.OutputTokens != 120 || wt.Usage.ReasoningOutputTokens != 80 {
		t.Fatalf("unexpected usage on A: %+v", doneA.TurnComplete)
	}
	_ = doneB

	// Verify text, diff, and live config isolation.
	textA := evA.waitFor(t, 2*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventTextDelta })
	if !strings.Contains(textA.Content, "model-b|low|accept-edits") || !strings.Contains(textA.Content, "hello A") {
		t.Fatalf("unexpected A reply: %q", textA.Content)
	}
	toolCompA := evA.waitFor(t, 2*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventToolComplete && e.ItemType == "file_change"
	})
	if !strings.Contains(string(toolCompA.Meta), "@@") || !strings.Contains(string(toolCompA.Meta), "+b") || !strings.Contains(string(toolCompA.Meta), `"changes"`) {
		t.Fatalf("unexpected file_change tool_complete meta: %s", string(toolCompA.Meta))
	}

	// Live config update on B without restarting.
	if err := sessB.ApplyLiveUpdate(context.Background(), LiveUpdate{
		Model:           "model-b",
		HasModel:        true,
		ReasoningEffort: "low",
		HasEffort:       true,
		RuntimeMode:     provider.RuntimeAuto,
		HasRuntimeMode:  true,
	}); err != nil {
		t.Fatalf("ApplyLiveUpdate B: %v", err)
	}

	// Close A; B and Conn must stay alive.
	if err := sessA.Close(); err != nil {
		t.Fatalf("Close A: %v", err)
	}
	if !relA || relB {
		t.Fatalf("expected relA=true relB=false, got relA=%v relB=%v", relA, relB)
	}

	// Send second turn on B and verify new live config took effect.
	if err := sessB.Send(context.Background(), "after live update", provider.SendOptions{}); err != nil {
		t.Fatalf("Send B #2: %v", err)
	}
	evB.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTextDelta && strings.Contains(e.Content, "model-b|low|auto")
	})

	if err := sessB.Close(); err != nil {
		t.Fatalf("Close B: %v", err)
	}
	if !relB {
		t.Fatal("expected relB=true after Close B")
	}
}

func TestACPRuntimeModePermissionsAndQuestions(t *testing.T) {
	t.Parallel()
	bin := writeFakeACPServer(t, standardFakeACPServer)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "acp",
		Flavor:       questionTestFlavor{DefaultFlavor{Kind: "acp"}},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// 1. RuntimeReadOnly auto-denies mutating run_command without prompting user.
	evRO := newEventCollector()
	sessRO, err := conn.Open(context.Background(), "t-ro", SessionConfig{
		WorkDir:     t.TempDir(),
		RuntimeMode: provider.RuntimeReadOnly,
	}, evRO.record)
	if err != nil {
		t.Fatalf("Open RO: %v", err)
	}
	if err := sessRO.Send(context.Background(), "ASK_APPROVAL", provider.SendOptions{}); err != nil {
		t.Fatalf("Send RO: %v", err)
	}
	evRO.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventTurnComplete })
	for _, e := range evRO.all() {
		if e.Kind == provider.EventApprovalRequest {
			t.Fatal("RuntimeReadOnly should auto-deny mutating tool without prompting user")
		}
	}
	tcRO := evRO.waitFor(t, 2*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventToolComplete })
	if !strings.Contains(tcRO.Content, "outcome=deny") {
		t.Fatalf("expected outcome=deny in read-only, got %q", tcRO.Content)
	}
	_ = sessRO.Close()

	// 2. RuntimeFullAccess auto-allows run_command, but still prompts interaction_* questions.
	evFA := newEventCollector()
	sessFA, err := conn.Open(context.Background(), "t-fa", SessionConfig{
		WorkDir:     t.TempDir(),
		RuntimeMode: provider.RuntimeFullAccess,
	}, evFA.record)
	if err != nil {
		t.Fatalf("Open FA: %v", err)
	}
	if err := sessFA.Send(context.Background(), "ASK_APPROVAL", provider.SendOptions{}); err != nil {
		t.Fatalf("Send FA approval: %v", err)
	}
	tcFA := evFA.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventToolComplete })
	if !strings.Contains(tcFA.Content, "outcome=allow") {
		t.Fatalf("expected outcome=allow in full-access, got %q", tcFA.Content)
	}
	evFA.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventTurnComplete })

	if err := sessFA.Send(context.Background(), "ASK_INTERACTION", provider.SendOptions{}); err != nil {
		t.Fatalf("Send FA interaction: %v", err)
	}
	uiEvt := evFA.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventUserInputRequest })
	var uiReq provider.UserInputRequest
	if err := json.Unmarshal(uiEvt.Meta, &uiReq); err != nil {
		t.Fatalf("unmarshal user input req: %v", err)
	}
	if err := sessFA.RespondToUserInput(context.Background(), provider.UserInputResponse{
		RequestID: uiReq.RequestID,
		Decision:  "accept",
		Answers:   map[string]provider.UserInputAnswer{uiReq.Questions[0].ID: {"Blue"}},
	}); err != nil {
		t.Fatalf("RespondToUserInput interaction: %v", err)
	}
	evFA.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTextDelta && strings.Contains(e.Content, "picked:opt_blue")
	})

	// 3. Pending ask_question tool answered via RespondToUserInput -> text session/prompt.
	if err := sessFA.Send(context.Background(), "ASK_TOOL_Q", provider.SendOptions{}); err != nil {
		t.Fatalf("Send ask_question: %v", err)
	}
	qEvt := evFA.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventUserInputRequest && e.ItemID == "call_q_1"
	})
	var qReq provider.UserInputRequest
	_ = json.Unmarshal(qEvt.Meta, &qReq)
	if err := sessFA.RespondToUserInput(context.Background(), provider.UserInputResponse{
		RequestID: qReq.RequestID,
		Decision:  "accept",
		Answers:   map[string]provider.UserInputAnswer{qReq.Questions[0].ID: {"Beta"}},
	}); err != nil {
		t.Fatalf("RespondToUserInput ask_question: %v", err)
	}
	evFA.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventToolComplete && e.ItemID == "call_q_1"
	})
	evFA.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTextDelta && strings.Contains(e.Content, ": 2")
	})
	_ = sessFA.Close()
}

func TestACPSteerCancelWakeAndCrashFanOut(t *testing.T) {
	t.Parallel()
	bin := writeFakeACPServer(t, standardFakeACPServer)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "acp",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// 1. Mid-turn steer sums usage and emits one TurnComplete after both prompts finish.
	ev := newEventCollector()
	sess, err := conn.Open(context.Background(), "t-ctrl", SessionConfig{WorkDir: t.TempDir()}, ev.record)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := sess.Send(context.Background(), "STEER_SLOW", provider.SendOptions{}); err != nil {
		t.Fatalf("Send slow: %v", err)
	}
	if err := sess.Send(context.Background(), "STEER_FAST", provider.SendOptions{}); err != nil {
		t.Fatalf("Send steer: %v", err)
	}
	done := ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventTurnComplete })
	if wt, ok := done.TurnComplete.(*provider.WireTurnCompleteMeta); !ok || wt.Usage == nil || wt.Usage.InputTokens != 30 || wt.Usage.OutputTokens != 20 {
		t.Fatalf("expected combined steer usage (30/20), got %+v", done.TurnComplete)
	}

	// 2. Interrupt via session/cancel -> stopReason=cancelled.
	if err := sess.Send(context.Background(), "WAIT_CANCEL", provider.SendOptions{}); err != nil {
		t.Fatalf("Send cancel: %v", err)
	}
	if err := sess.Interrupt(context.Background()); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		if e.Kind != provider.EventTurnComplete {
			return false
		}
		wt, ok := e.TurnComplete.(*provider.WireTurnCompleteMeta)
		return ok && wt.Aborted && wt.StopReason == "cancelled"
	})

	// 3. Spontaneous post-prompt wake opens a wake turn and closes on trailing usage_update.
	evWake := newEventCollector()
	sessWake, err := conn.Open(context.Background(), "t-wake", SessionConfig{WorkDir: t.TempDir()}, evWake.record)
	if err != nil {
		t.Fatalf("Open wake: %v", err)
	}
	if err := sessWake.Send(context.Background(), "BG_WAKE", provider.SendOptions{}); err != nil {
		t.Fatalf("Send BG_WAKE: %v", err)
	}
	// Wait for the second TurnComplete (first is BG_WAKE prompt end_turn, second is spontaneous wake usage_update).
	evWake.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTurnComplete && strings.HasPrefix(e.TurnID, "acp-wake-")
	})

	// 4. ListSessions client-side cwd filter & ReplayLoad bounded capture.
	filtered, err := conn.ListSessions(context.Background(), "/work/alpha")
	if err != nil || len(filtered) != 1 || filtered[0].SessionID != "s1" {
		t.Fatalf("ListSessions filtered = %+v, err=%v", filtered, err)
	}
	replay, err := conn.ReplayLoad(context.Background(), SessionLoadParams{SessionID: "s1", CWD: "/work/alpha"}, 100)
	if err != nil || len(replay.Updates) != 2 {
		t.Fatalf("ReplayLoad = %+v, err=%v", replay, err)
	}

	// 5. Crash fan-out to both attached sessions.
	_ = sess.Send(context.Background(), "CRASH", provider.SendOptions{})
	select {
	case <-conn.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("conn.Done did not close after crash")
	}
	ev.waitFor(t, 2*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventSessionStatus && e.Content == "error"
	})
	evWake.waitFor(t, 2*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventSessionStatus && e.Content == "disconnected"
	})
}

func TestRedactOutboundACPFrameMasksMCPSecrets(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w","mcpServers":[{"type":"http","name":"ao-thread-tools","url":"http://127.0.0.1:9999/mcp","headers":[{"name":"Authorization","value":"Bearer super-secret"}],"env":[{"name":"API_KEY","value":"top-secret"}]}]}}`)
	redacted := string(redactOutboundACPFrame("out", raw))
	if strings.Contains(redacted, "super-secret") || strings.Contains(redacted, "top-secret") {
		t.Fatalf("secrets leaked in redacted frame: %s", redacted)
	}
	if !strings.Contains(redacted, "[redacted]") {
		t.Fatalf("expected [redacted] marker: %s", redacted)
	}
	// Inbound frames are untouched.
	if got := string(redactOutboundACPFrame("in", raw)); got != string(raw) {
		t.Fatalf("inbound frame should not be modified")
	}
}

func TestPlanLiveUpdateAllowsLifecycleDriftAndLiveAxes(t *testing.T) {
	t.Parallel()
	base := provider.SessionOptions{
		WorkDir:         "/repo",
		Model:           "gemini-3.1-pro-high",
		ReasoningEffort: provider.EffortHigh,
		RuntimeMode:     provider.RuntimeAuto,
		Mode:            provider.ModeChat,
	}

	// Recording a newly assigned SessionRef or ForkSession flag on the thread
	// row must not force a restart when updating live-appliable axes.
	target := base
	target.Resume = "acp-sess-1"
	target.ForkSession = true
	target.Model = "gemini-3-flash"
	target.ReasoningEffort = provider.EffortLow
	target.RuntimeMode = provider.RuntimeApprovalRequired
	target.Mode = provider.ModePlan

	u, ok := PlanLiveUpdate(base, target)
	if !ok {
		t.Fatal("PlanLiveUpdate returned false when only lifecycle state + live axes changed")
	}
	if !u.HasModel || u.Model != "gemini-3-flash" ||
		!u.HasEffort || u.ReasoningEffort != "low" ||
		!u.HasRuntimeMode || u.RuntimeMode != provider.RuntimeApprovalRequired ||
		!u.HasInteraction || u.InteractionMode != provider.ModePlan {
		t.Fatalf("unexpected LiveUpdate: %+v", u)
	}

	// Spawn-only changes (WorkDir, SystemPrompt, DisabledTools) still require restart.
	for _, mutate := range []func(*provider.SessionOptions){
		func(o *provider.SessionOptions) { o.WorkDir = "/other" },
		func(o *provider.SessionOptions) { o.SystemPrompt = "custom" },
		func(o *provider.SessionOptions) { o.DisabledTools = []string{"bash"} },
	} {
		changed := base
		mutate(&changed)
		if _, ok := PlanLiveUpdate(base, changed); ok {
			t.Fatalf("PlanLiveUpdate unexpectedly allowed spawn-only change: %+v", changed)
		}
	}
}

func TestExtractStructuredJSONObject(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"raw", `{"status":"done","outputs":{"ok":true}}`, `{"status":"done","outputs":{"ok":true}}`},
		{"fenced", "```json\n{\"status\":\"done\"}\n```", `{"status":"done"}`},
		{"prose-wrapped", "Here is the result:\n{\"status\":\"stuck\",\"reason\":\"blocked\"}\nThanks!", `{"status":"stuck","reason":"blocked"}`},
		{"invalid", "not json at all", ""},
	}
	for _, tc := range cases {
		got := string(extractStructuredJSONObject(tc.in))
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestReplayUpdatesToEventsPreservesRichToolMetadata(t *testing.T) {
	t.Parallel()
	exitZero := 0
	rawIn, _ := json.Marshal(map[string]any{"command": "echo hi"})
	rawOut, _ := json.Marshal(map[string]any{"output": "hi\n", "exit_code": exitZero, "duration_ms": 42})
	updates := []SessionUpdate{
		{
			SessionUpdate: "user_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"run it"}`),
		},
		{
			SessionUpdate: "tool_call",
			ToolCallID:    "cmd-1",
			Name:          "Bash",
			Kind:          "execute",
			RawInput:      rawIn,
		},
		{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "cmd-1",
			Name:          "Bash",
			Kind:          "execute",
			Status:        "completed",
			RawInput:      rawIn,
			RawOutput:     rawOut,
		},
		{
			SessionUpdate: "tool_call",
			ToolCallID:    "edit-1",
			Name:          "Edit",
			Kind:          "edit",
		},
		{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "edit-1",
			Name:          "Edit",
			Kind:          "edit",
			Status:        "completed",
			Content:       json.RawMessage(`[{"type":"diff","path":"/repo/a.txt","oldText":"old\n","newText":"new\n"}]`),
		},
	}
	events := ReplayUpdatesToEvents(updates, DefaultFlavor{Kind: provider.Agy})
	var sawCmdOut, sawFileChangeMeta bool
	for _, ev := range events {
		if ev.Kind == provider.EventCommandOutput && ev.ItemID == "cmd-1" && ev.Content == "hi\n" {
			sawCmdOut = true
		}
		if ev.Kind == provider.EventToolComplete && ev.ItemID == "edit-1" {
			var meta map[string]any
			if json.Unmarshal(ev.Meta, &meta) == nil {
				if item, ok := meta["item"].(map[string]any); ok && item["type"] == "file_change" {
					sawFileChangeMeta = true
				}
			}
		}
	}
	if !sawCmdOut {
		t.Fatalf("ReplayUpdatesToEvents did not emit EventCommandOutput: %+v", events)
	}
	if !sawFileChangeMeta {
		t.Fatalf("ReplayUpdatesToEvents did not emit structured file_change item meta: %+v", events)
	}
}

func TestReplayUpdatesToEventsCompletesInlineTerminalToolCalls(t *testing.T) {
	t.Parallel()
	// Mirror real agy 1.5.14 `session/load` replay: each tool call arrives as a
	// single `tool_call` update already carrying status="completed" and output.
	updates := []SessionUpdate{
		{
			SessionUpdate: "user_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"run echo"}`),
		},
		{
			SessionUpdate: "tool_call",
			ToolCallID:    "cmd-inline",
			Name:          "Bash",
			Kind:          "execute",
			Status:        "completed",
			RawInput:      json.RawMessage(`{"command":"echo ok"}`),
			RawOutput:     json.RawMessage(`{"stdout":"ok\n","exitCode":0}`),
		},
		// A redundant follow-up tool_call_update must not duplicate completion.
		{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "cmd-inline",
			Name:          "Bash",
			Kind:          "execute",
			Status:        "completed",
			RawOutput:     json.RawMessage(`{"stdout":"ok\n","exitCode":0}`),
		},
		{
			SessionUpdate: "agent_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"done"}`),
		},
	}
	events := ReplayUpdatesToEvents(updates, DefaultFlavor{Kind: provider.Agy})
	var starts, completes, cmdOuts int
	for _, ev := range events {
		if ev.Kind == provider.EventToolStart {
			starts++
		} else if ev.Kind == provider.EventToolComplete {
			completes++
		} else if ev.Kind == provider.EventCommandOutput && ev.Content == "ok\n" {
			cmdOuts++
		}
	}
	if starts != 1 || completes != 1 || cmdOuts != 1 {
		t.Fatalf("got starts=%d completes=%d cmdOuts=%d, want 1/1/1: %+v", starts, completes, cmdOuts, events)
	}
	if len(events) < 2 || events[0].Kind != provider.EventTurnStart || events[1].Kind != provider.EventUserText {
		t.Fatalf("expected EventTurnStart before EventUserText, got: %+v", events[:min(3, len(events))])
	}
	last := events[len(events)-1]
	if last.Kind != provider.EventTurnComplete || last.TurnComplete == nil {
		t.Fatalf("expected typed EventTurnComplete last, got %+v", last)
	}
}

func TestSessionConfigSyncAndToolUpdateStreamingAndCancel(t *testing.T) {
	t.Parallel()
	var events []provider.ProviderEvent
	s := newTestConn(t, nil).newSession("t-sync", DefaultFlavor{Kind: provider.Agy},
		func(e provider.ProviderEvent) { events = append(events, e) }, nil)
	s.model = "gemini-4-neon"
	s.reasoningEffort = "medium"
	s.activeTurnID = "turn-1"
	s.turnOpen = true

	// 1. config_option_update syncs model and reasoningEffort live.
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "config_option_update",
		ConfigOptions: []ConfigOption{
			{ID: "model", CurrentValue: "gemini-4-hydrogen"},
			{ID: "thought_level", CurrentValue: "high"},
		},
	})
	if s.model != "gemini-4-hydrogen" || s.reasoningEffort != "high" {
		t.Fatalf("config_option_update sync = (%q, %q), want (gemini-4-hydrogen, high)", s.model, s.reasoningEffort)
	}

	// 2. tool_call -> in_progress streaming output -> cancelled terminal (mapped to killed).
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    "cmd-1",
		Name:          "Bash",
		Kind:          "execute",
		Status:        "in_progress",
		RawInput:      json.RawMessage(`{"command":"sleep 10"}`),
	})
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call_update",
		ToolCallID:    "cmd-1",
		Name:          "Bash",
		Kind:          "execute",
		Status:        "in_progress",
		RawOutput:     json.RawMessage(`{"stdout":"partial line\n"}`),
	})
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call_update",
		ToolCallID:    "cmd-1",
		Name:          "Bash",
		Kind:          "execute",
		Status:        "cancelled",
	})

	var sawStreamOut, sawKilled bool
	for _, ev := range events {
		if ev.Kind == provider.EventCommandOutput && ev.ItemID == "cmd-1" && ev.Content == "partial line\n" {
			sawStreamOut = true
		}
		if ev.Kind == provider.EventToolComplete && ev.ItemID == "cmd-1" {
			var meta map[string]any
			if json.Unmarshal(ev.Meta, &meta) == nil && meta["item_status"] == "killed" {
				sawKilled = true
			}
		}
	}
	if !sawStreamOut {
		t.Fatalf("expected streaming EventCommandOutput during in_progress: %+v", events)
	}
	if !sawKilled {
		t.Fatalf("expected cancelled tool_call_update to emit item_status=killed: %+v", events)
	}
}

func TestReadOnlyPolicyFailsClosedAndAvailableDecisionsMatchOptions(t *testing.T) {
	t.Parallel()
	f := DefaultFlavor{Kind: provider.Agy}

	// 1. RuntimeReadOnly + ModePlan MUST keep PolicyDenyMutating (never fail open to PolicyPrompt).
	modeID, policy := f.MapRuntimeMode(provider.RuntimeReadOnly, provider.ModePlan, []SessionMode{{ID: "plan"}, {ID: "default"}})
	if modeID != "plan" || policy != PolicyDenyMutating {
		t.Fatalf("MapRuntimeMode(ReadOnly, Plan) = (%q, %v), want (plan, PolicyDenyMutating)", modeID, policy)
	}

	// 2. PolicyDenyMutating fails closed on unknown / "other" MCP tools and allows explicit read kinds.
	mcpReq := RequestPermissionParams{
		ToolCall: ToolCallUpdate{ToolCallID: "t-mcp", Name: "mcp_github_create_issue", Kind: "other"},
		Options: []PermissionOption{
			{OptionID: "allow_1", Kind: "allow_once", Name: "Allow"},
			{OptionID: "deny_1", Kind: "reject_once", Name: "Reject"},
		},
	}
	clsMCP := f.ClassifyPermission("thr", "turn", "req-1", mcpReq, PolicyDenyMutating)
	if clsMCP.Action != PermissionAutoDeny {
		t.Fatalf("PolicyDenyMutating on kind=other MCP tool = %v, want PermissionAutoDeny", clsMCP.Action)
	}
	readReq := RequestPermissionParams{
		ToolCall: ToolCallUpdate{ToolCallID: "t-read", Name: "read_file", Kind: "read"},
		Options: []PermissionOption{
			{OptionID: "allow_1", Kind: "allow_once", Name: "Allow"},
		},
	}
	clsRead := f.ClassifyPermission("thr", "turn", "req-2", readReq, PolicyDenyMutating)
	if clsRead.Action != PermissionAutoAllow {
		t.Fatalf("PolicyDenyMutating on kind=read = %v, want PermissionAutoAllow", clsRead.Action)
	}

	// 3. AvailableDecisions advertises ONLY the scopes actually offered by ACP options.
	alwaysOnlyReq := RequestPermissionParams{
		ToolCall: ToolCallUpdate{ToolCallID: "t-bash", Name: "run_command", Kind: "execute"},
		Options: []PermissionOption{
			{OptionID: "allow_all", Kind: "allow_always", Name: "Always allow"},
			{OptionID: "deny_1", Kind: "reject_once", Name: "Reject"},
		},
	}
	clsAsk := f.ClassifyPermission("thr", "turn", "req-3", alwaysOnlyReq, PolicyPrompt)
	if clsAsk.Action != PermissionAskUser || clsAsk.Approval.AvailableDecisions == nil {
		t.Fatalf("ClassifyPermission(alwaysOnly) = %+v", clsAsk)
	}
	encodedAvail, _ := json.Marshal(*clsAsk.Approval.AvailableDecisions)
	availStr := string(encodedAvail)
	if strings.Contains(availStr, `"accept"`) || !strings.Contains(availStr, `"acceptForSession"`) || !strings.Contains(availStr, `"decline"`) || !strings.Contains(availStr, `"cancel"`) {
		t.Fatalf("AvailableDecisions = %s, want [cancel, decline, acceptForSession] without accept", availStr)
	}
	if _, hasAccept := clsAsk.OptionByKey["accept"]; hasAccept {
		t.Fatalf("OptionByKey unexpectedly mapped accept to allow_always: %+v", clsAsk.OptionByKey)
	}

	// 4. Distinct Session instances generate distinct turn IDs so reconnect never collides.
	conn := newTestConn(t, nil)
	s1 := conn.newSession("t1", DefaultFlavor{}, nil, nil)
	s2 := conn.newSession("t2", DefaultFlavor{}, nil, nil)
	if s1.nextTurnID("turn") == s2.nextTurnID("turn") {
		t.Fatalf("distinct sessions produced identical turn ID %q", s1.nextTurnID("turn"))
	}
}

func TestSessionOpenFailsOnRejectedInitialConfig(t *testing.T) {
	t.Parallel()
	const rejectModelScript = `#!/usr/bin/env python3
import json, sys
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    mid = msg.get("id")
    method = msg.get("method")
    if method == "initialize":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"agentInfo":{"name":"mock","version":"1.0"}}}), flush=True)
    elif method == "session/new":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"s-reject","configOptions":[{"id":"model","currentValue":"default-model","options":[{"value":"default-model","name":"Default"}]}]}}), flush=True)
    elif method == "session/set_config_option":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"error":{"code":-32602,"message":"unknown model"}}), flush=True)
    elif method == "session/close":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{}}), flush=True)
`
	bin := writeFakeACPServer(t, rejectModelScript)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "agy",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	_, err = conn.Open(context.Background(), "t-reject", SessionConfig{
		WorkDir: t.TempDir(),
		Model:   "nonexistent-model",
	}, func(provider.ProviderEvent) {})
	if err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("Open with rejected model err = %v, want error containing 'unknown model'", err)
	}
	if conn.HasActiveSession("s-reject") {
		t.Fatal("failed Open left session registered on Conn")
	}
}

func TestSessionSendEmitsTranscriptRecordedConfirmationAndCancelApproval(t *testing.T) {
	t.Parallel()
	const cancelCheckScript = `#!/usr/bin/env python3
import json, sys
cancelled_sessions = []
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    mid = msg.get("id")
    method = msg.get("method")
    params = msg.get("params") or {}
    if method == "initialize":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"agentInfo":{"name":"mock","version":"1.0"}}}), flush=True)
    elif method == "session/new":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"s-confirm","modes":{"currentModeId":"ask","availableModes":[{"id":"ask","name":"Ask"}]}}}), flush=True)
    elif method == "session/cancel":
        cancelled_sessions.append(params.get("sessionId"))
    elif method == "session/prompt":
        sid = params.get("sessionId")
        prompt = params.get("prompt") or []
        text = prompt[0].get("text", "") if prompt else ""
        if text == "REJECT_ME":
            print(json.dumps({"jsonrpc":"2.0","id":mid,"error":{"code":-32602,"message":"prompt rejected"}}), flush=True)
        elif text == "OVERLAP_SLOW":
            # Emit an update while steered prompt B may already be in flight, then wait for B and reject B before finishing A.
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"slow-a-1"}}}}), flush=True)
            b_line = sys.stdin.readline().strip()
            b_msg = json.loads(b_line)
            b_id = b_msg.get("id")
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"slow-a-2"}}}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"end_turn"}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","id":b_id,"error":{"code":-32602,"message":"steered b rejected"}}), flush=True)
        elif text == "CANCEL_ME":
            print(json.dumps({"jsonrpc":"2.0","id":99,"method":"session/request_permission","params":{"sessionId":sid,"toolCall":{"toolCallId":"tc-cancel","name":"run_command","kind":"execute"},"options":[{"optionId":"allow_1","kind":"allow_once","name":"Allow"},{"optionId":"deny_1","kind":"reject_once","name":"Reject"}]}}), flush=True)
            resp_line = sys.stdin.readline().strip()
            resp = json.loads(resp_line)
            outcome = ((resp.get("result") or {}).get("outcome") or {}).get("outcome")
            # Wait for the follow-up session/cancel notification.
            cancel_line = sys.stdin.readline().strip()
            cancel_msg = json.loads(cancel_line)
            got_cancel = cancel_msg.get("method") == "session/cancel"
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":f"outcome={outcome},cancel={got_cancel}"}}}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"cancelled"}}), flush=True)
        else:
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ok"}}}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"end_turn"}}), flush=True)
    elif method == "session/close":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{}}), flush=True)
`
	bin := writeFakeACPServer(t, cancelCheckScript)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "agy",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	ev := newEventCollector()
	sess, err := conn.Open(context.Background(), "t-confirm", SessionConfig{
		WorkDir:     t.TempDir(),
		RuntimeMode: provider.RuntimeApprovalRequired,
	}, ev.record)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// 1. Send with UserMessageUUID must emit EventUserText confirmation on
	// provider acceptance (before assistant text output).
	if err := sess.Send(context.Background(), "hello queue", provider.SendOptions{UserMessageUUID: "send-uuid-123"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventTurnComplete })
	all := ev.all()
	userIdx, textIdx := -1, -1
	for i, e := range all {
		if e.Kind == provider.EventUserText && userIdx < 0 {
			userIdx = i
			var meta map[string]any
			if err := json.Unmarshal(e.Meta, &meta); err != nil {
				t.Fatalf("unmarshal EventUserText meta: %v", err)
			}
			if meta["provider_item_id"] != "send-uuid-123" || meta[provider.MetaUserTextTranscriptRecordedKey] != true {
				t.Fatalf("unexpected EventUserText confirmation meta: %+v", meta)
			}
		}
		if e.Kind == provider.EventTextDelta && textIdx < 0 {
			textIdx = i
		}
	}
	if userIdx < 0 || textIdx < 0 || userIdx >= textIdx {
		t.Fatalf("expected EventUserText before EventTextDelta, got userIdx=%d textIdx=%d", userIdx, textIdx)
	}

	// 1b. A prompt rejected by the provider before any update MUST NOT emit
	// EventUserText confirmation (prevents false delivery receipts).
	beforeRejectCount := len(ev.all())
	if err := sess.Send(context.Background(), "REJECT_ME", provider.SendOptions{UserMessageUUID: "send-uuid-rejected"}); err != nil {
		t.Fatalf("Send REJECT_ME: %v", err)
	}
	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventError && strings.Contains(e.Content, "prompt rejected")
	})
	for _, e := range ev.all()[beforeRejectCount:] {
		if e.Kind == provider.EventUserText {
			t.Fatalf("rejected prompt falsely emitted EventUserText confirmation: %+v", e)
		}
	}

	// 1b-2. Overlapping prompt A updates and A's completion MUST NOT falsely
	// confirm a steered prompt B whose own RPC is rejected.
	beforeOverlapCount := len(ev.all())
	if err := sess.Send(context.Background(), "OVERLAP_SLOW", provider.SendOptions{UserMessageUUID: "send-uuid-a"}); err != nil {
		t.Fatalf("Send OVERLAP_SLOW: %v", err)
	}
	if err := sess.Send(context.Background(), "STEER_B_REJECT", provider.SendOptions{UserMessageUUID: "send-uuid-b-rejected"}); err != nil {
		t.Fatalf("Send STEER_B_REJECT: %v", err)
	}
	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventError && strings.Contains(e.Content, "steered b rejected")
	})
	// Wait for the logical turn to settle so subsequent sub-checks start cleanly.
	waitfor.Within(t, 10*time.Second, "the overlapping turn to settle", func() bool {
		settled := false
		for _, after := range ev.all()[beforeOverlapCount:] {
			if after.Kind == provider.EventTurnComplete {
				settled = true
				break
			}
		}
		return settled
	})
	var confirmedA bool
	for _, e := range ev.all()[beforeOverlapCount:] {
		if e.Kind == provider.EventUserText && strings.Contains(string(e.Meta), "send-uuid-a") {
			confirmedA = true
		}
		if e.Kind == provider.EventUserText && strings.Contains(string(e.Meta), "send-uuid-b-rejected") {
			t.Fatalf("overlapping prompt A falsely confirmed rejected steered prompt B: %+v", e)
		}
	}
	if !confirmedA {
		t.Fatalf("expected prompt A (send-uuid-a) to still be confirmed")
	}

	// 1c. ReplayLoad on an active sessionId on the same Conn must return ErrSessionBusy.
	if _, err := conn.ReplayLoad(context.Background(), SessionLoadParams{SessionID: "s-confirm", CWD: t.TempDir()}, 100); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("ReplayLoad on live session err = %v, want ErrSessionBusy", err)
	}

	// 2. RespondToApproval("cancel") must send ACP outcome=cancelled AND session/cancel.
	if err := sess.Send(context.Background(), "CANCEL_ME", provider.SendOptions{}); err != nil {
		t.Fatalf("Send CANCEL_ME: %v", err)
	}
	appEvt := ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventApprovalRequest })
	var req provider.ApprovalRequest
	if err := json.Unmarshal(appEvt.Meta, &req); err != nil {
		t.Fatalf("unmarshal approval req: %v", err)
	}
	if err := sess.RespondToApproval(context.Background(), provider.ApprovalResponse{
		RequestID: req.RequestID,
		Decision:  "cancel",
	}); err != nil {
		t.Fatalf("RespondToApproval(cancel): %v", err)
	}
	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTextDelta && strings.Contains(e.Content, "outcome=cancelled,cancel=True")
	})
}

func TestBuildPromptBlocksPreservesInlineImageOrderAndApprovalDiffPreview(t *testing.T) {
	t.Parallel()
	atts := []provider.ImageAttachment{
		{ID: "img-1", MimeType: "image/png", Data: []byte("PNG1")},
		{ID: "img-2", MimeType: "image/jpeg", Data: []byte("JPG2")},
	}
	blocks := buildPromptBlocks("Before [Image #1] middle [Image #2] after", atts)
	if len(blocks) != 5 {
		t.Fatalf("len(blocks) = %d, want 5: %+v", len(blocks), blocks)
	}
	if blocks[0].Type != "text" || blocks[0].Text != "Before " ||
		blocks[1].Type != "image" || blocks[1].MimeType != "image/png" ||
		blocks[2].Type != "text" || blocks[2].Text != " middle " ||
		blocks[3].Type != "image" || blocks[3].MimeType != "image/jpeg" ||
		blocks[4].Type != "text" || blocks[4].Text != " after" {
		t.Fatalf("inline image order mismatch: %+v", blocks)
	}

	var df DefaultFlavor
	cls := df.ClassifyPermission("t1", "turn-1", "req-1", RequestPermissionParams{
		ToolCall: ToolCallUpdate{
			ToolCallID: "tc-1",
			Name:       "edit_file",
			Title:      "Edit file",
			Kind:       "edit",
			Locations:  []ToolLocation{{Path: "/repo/main.go"}},
			Content: []ToolContentItem{{
				Type:    "diff",
				Path:    "/repo/main.go",
				OldText: "foo\n",
				NewText: "bar\n",
			}},
		},
		Options: []PermissionOption{
			{OptionID: "allow", Kind: "allow_once", Name: "Allow"},
			{OptionID: "deny", Kind: "reject_once", Name: "Deny"},
		},
	}, PolicyPrompt)
	if !strings.Contains(cls.Approval.Description, "/repo/main.go") {
		t.Fatalf("approval description = %q, want path included", cls.Approval.Description)
	}
	var in map[string]any
	if err := json.Unmarshal(cls.Approval.Input, &in); err != nil {
		t.Fatalf("unmarshal approval input: %v", err)
	}
	if in["path"] != "/repo/main.go" || !strings.Contains(in["diff"].(string), "-foo") || !strings.Contains(in["diff"].(string), "+bar") {
		t.Fatalf("approval input missing path/diff preview: %s", string(cls.Approval.Input))
	}
}

func TestSessionSteeredPromptConfirmsOnFirstUpdateAfterPredecessorEnds(t *testing.T) {
	t.Parallel()
	const steerConfirmScript = `#!/usr/bin/env python3
import json, sys
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    mid = msg.get("id")
    method = msg.get("method")
    params = msg.get("params") or {}
    if method == "initialize":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"agentInfo":{"name":"mock","version":"1.0"}}}), flush=True)
    elif method == "session/new":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"s-steer","modes":{"currentModeId":"ask","availableModes":[{"id":"ask","name":"Ask"}]}}}), flush=True)
    elif method == "session/prompt":
        sid = params.get("sessionId")
        prompt = params.get("prompt") or []
        text = prompt[0].get("text", "") if prompt else ""
        if text == "PROMPT_A":
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"from-a"}}}}), flush=True)
            b_msg = json.loads(sys.stdin.readline().strip())
            b_id = b_msg.get("id")
            # Prompt A resolves when steered prompt B arrives, then B streams updates while staying open until cancelled.
            print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"end_turn"}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking-b"}}}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"from-b"}}}}), flush=True)
            # Hold B open until session/cancel arrives so we prove B confirms BEFORE finishPrompt(B).
            for next_raw in sys.stdin:
                next_raw = next_raw.strip()
                if not next_raw:
                    continue
                next_msg = json.loads(next_raw)
                if next_msg.get("method") == "session/cancel":
                    print(json.dumps({"jsonrpc":"2.0","id":b_id,"result":{"stopReason":"cancelled"}}), flush=True)
                    break
    elif method == "session/close":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{}}), flush=True)
`
	bin := writeFakeACPServer(t, steerConfirmScript)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "agy",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	ev := newEventCollector()
	sess, err := conn.Open(context.Background(), "t-steer-confirm", SessionConfig{
		WorkDir:     t.TempDir(),
		RuntimeMode: provider.RuntimeApprovalRequired,
	}, ev.record)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if err := sess.Send(context.Background(), "PROMPT_A", provider.SendOptions{UserMessageUUID: "uuid-a"}); err != nil {
		t.Fatalf("Send PROMPT_A: %v", err)
	}
	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTextDelta && strings.Contains(e.Content, "from-a")
	})

	if err := sess.Send(context.Background(), "PROMPT_B", provider.SendOptions{UserMessageUUID: "uuid-b"}); err != nil {
		t.Fatalf("Send PROMPT_B: %v", err)
	}
	// Steered prompt B must confirm while B is STILL running (before EventTurnComplete).
	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventUserText && strings.Contains(string(e.Meta), "uuid-b")
	})
	for _, e := range ev.all() {
		if e.Kind == provider.EventTurnComplete {
			t.Fatalf("expected uuid-b confirmation before turn completion, but turn already completed")
		}
	}

	if err := sess.Interrupt(context.Background()); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTurnComplete
	})
}

func TestACPEarlyReturningSteerStaysStagedUntilToolCompletesAndModelReplies(t *testing.T) {
	t.Parallel()
	// Models real agy 1.5.16 steering: Prompt A stays open running cmd-1 while
	// steered Prompt B returns {"stopReason":"end_turn"} immediately. Prompt B
	// must stay unconfirmed (staged above the composer) until cmd-1 finishes and
	// the model begins its next step reacting to Prompt B.
	earlySteerScript := `#!/usr/bin/env python3
import json, sys, time
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    mid = msg.get("id")
    method = msg.get("method")
    params = msg.get("params") or {}
    if method == "initialize":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"agentInfo":{"name":"mock","version":"1.0"}}}), flush=True)
    elif method == "session/new":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"s-early-steer","modes":{"currentModeId":"ask","availableModes":[{"id":"ask","name":"Ask"}]}}}), flush=True)
    elif method == "session/prompt":
        sid = params.get("sessionId")
        prompt = params.get("prompt") or []
        text = prompt[0].get("text", "") if prompt else ""
        if text == "PROMPT_A":
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"tool_call","toolCallId":"cmd-1","title":"run_command","kind":"execute","status":"in_progress"}}}), flush=True)
            b_msg = json.loads(sys.stdin.readline().strip())
            b_id = b_msg.get("id")
            # Prompt B returns immediately while cmd-1 is still running!
            print(json.dumps({"jsonrpc":"2.0","id":b_id,"result":{"stopReason":"end_turn"}}), flush=True)
            time.sleep(0.15)
            # Now cmd-1 finishes, and then the model starts replying to Prompt B.
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"tool_call_update","toolCallId":"cmd-1","title":"run_command","kind":"execute","status":"completed"}}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"reply-to-b"}}}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"end_turn"}}), flush=True)
    elif method == "session/close":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{}}), flush=True)
`
	bin := writeFakeACPServer(t, earlySteerScript)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "agy",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	ev := newEventCollector()
	sess, err := conn.Open(context.Background(), "t-early-steer", SessionConfig{
		WorkDir:     t.TempDir(),
		RuntimeMode: provider.RuntimeApprovalRequired,
	}, ev.record)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if err := sess.Send(context.Background(), "PROMPT_A", provider.SendOptions{UserMessageUUID: "uuid-a"}); err != nil {
		t.Fatalf("Send PROMPT_A: %v", err)
	}
	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventToolStart && e.ItemID == "cmd-1"
	})

	if err := sess.Steer(context.Background(), "PROMPT_B", provider.SendOptions{UserMessageUUID: "uuid-b"}); err != nil {
		t.Fatalf("Steer PROMPT_B: %v", err)
	}

	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTurnComplete
	})

	all := ev.all()
	cmdCompleteIdx := -1
	uuidBIdx := -1
	replyBIdx := -1
	for i, e := range all {
		if e.Kind == provider.EventToolComplete && e.ItemID == "cmd-1" && cmdCompleteIdx < 0 {
			cmdCompleteIdx = i
		}
		if e.Kind == provider.EventUserText && strings.Contains(string(e.Meta), "uuid-b") && uuidBIdx < 0 {
			uuidBIdx = i
		}
		if e.Kind == provider.EventTextDelta && strings.Contains(e.Content, "reply-to-b") && replyBIdx < 0 {
			replyBIdx = i
		}
	}
	if cmdCompleteIdx < 0 || uuidBIdx < 0 || replyBIdx < 0 {
		t.Fatalf("missing expected events: cmdComplete=%d uuidB=%d replyB=%d; all=%+v", cmdCompleteIdx, uuidBIdx, replyBIdx, all)
	}
	if cmdCompleteIdx >= uuidBIdx || uuidBIdx >= replyBIdx {
		t.Fatalf("steered prompt B confirmed out of order: want cmdComplete (%d) < uuidB (%d) < replyB (%d)", cmdCompleteIdx, uuidBIdx, replyBIdx)
	}
}

func TestACPAgySteerHandoffStaysStagedWhileForegroundToolOrStreamRuns(t *testing.T) {
	t.Parallel()
	// Models real agy 1.5.16 FinishSteer handoff: when steered Prompt B (and
	// then Prompt C) arrive while cmd-1 is still running, agy immediately
	// returns the PREDECESSOR prompt's RPC (Prompt A, then Prompt B) and keeps
	// Prompt C open until the cascade finishes. Even if a stray update arrives
	// while cmd-1 is open, both B and C must stay staged until cmd-1 finishes
	// and the model starts its next step reacting to them.
	handoffScript := `#!/usr/bin/env python3
import json, sys, time
for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    msg = json.loads(raw)
    mid = msg.get("id")
    method = msg.get("method")
    params = msg.get("params") or {}
    if method == "initialize":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":1,"agentInfo":{"name":"mock","version":"1.0"}}}), flush=True)
    elif method == "session/new":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"sessionId":"s-agy-handoff","modes":{"currentModeId":"auto","availableModes":[{"id":"auto","name":"Auto"}]}}}), flush=True)
    elif method == "session/prompt":
        sid = params.get("sessionId")
        prompt = params.get("prompt") or []
        text = prompt[0].get("text", "") if prompt else ""
        if text == "PROMPT_A":
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"tool_call","toolCallId":"cmd-1","title":"run_command","kind":"execute","status":"in_progress"}}}), flush=True)
            b_msg = json.loads(sys.stdin.readline().strip())
            b_id = b_msg.get("id")
            # FinishSteer hands off turn from Prompt A to Prompt B: Prompt A returns immediately!
            print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{"stopReason":"end_turn"}}), flush=True)
            # Stray tool_call / usage update while cmd-1 is still running must NOT confirm B early.
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"usage_update","used":1000,"size":200000}}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"tool_call","toolCallId":"cmd-1","title":"run_command","kind":"execute","status":"in_progress"}}}), flush=True)
            c_msg = json.loads(sys.stdin.readline().strip())
            c_id = c_msg.get("id")
            # Second FinishSteer hands off from Prompt B to Prompt C while cmd-1 still runs!
            print(json.dumps({"jsonrpc":"2.0","id":b_id,"result":{"stopReason":"end_turn"}}), flush=True)
            time.sleep(0.1)
            # Now cmd-1 completes, then the model thinks and replies to B and C.
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"tool_call_update","toolCallId":"cmd-1","title":"run_command","kind":"execute","status":"completed"}}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking-bc"}}}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":sid,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"reply-bc"}}}}), flush=True)
            print(json.dumps({"jsonrpc":"2.0","id":c_id,"result":{"stopReason":"end_turn"}}), flush=True)
    elif method == "session/close":
        print(json.dumps({"jsonrpc":"2.0","id":mid,"result":{}}), flush=True)
`
	bin := writeFakeACPServer(t, handoffScript)
	conn, err := Dial(context.Background(), ConnConfig{
		Binary:       bin,
		WorkDir:      t.TempDir(),
		Reaper:       procutiltest.Reaper(),
		ProviderName: "agy",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	ev := newEventCollector()
	sess, err := conn.Open(context.Background(), "t-agy-handoff", SessionConfig{
		WorkDir:     t.TempDir(),
		RuntimeMode: provider.RuntimeFullAccess,
	}, ev.record)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if err := sess.Send(context.Background(), "PROMPT_A", provider.SendOptions{UserMessageUUID: "uuid-a"}); err != nil {
		t.Fatalf("Send PROMPT_A: %v", err)
	}
	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventToolStart && e.ItemID == "cmd-1"
	})

	if err := sess.Steer(context.Background(), "PROMPT_B", provider.SendOptions{UserMessageUUID: "uuid-b"}); err != nil {
		t.Fatalf("Steer PROMPT_B: %v", err)
	}
	// Steer C only after the reader has handled B's handoff: Prompt A's
	// response, the stray usage_update and the repeated cmd-1 tool_call.
	waitfor.Within(t, 10*time.Second, "the stray cmd-1 tool_call after B's handoff", func() bool {
		starts := 0
		for _, e := range ev.all() {
			if e.Kind == provider.EventToolStart && e.ItemID == "cmd-1" {
				starts++
			}
		}
		return starts >= 2
	})
	if err := sess.Steer(context.Background(), "PROMPT_C", provider.SendOptions{UserMessageUUID: "uuid-c"}); err != nil {
		t.Fatalf("Steer PROMPT_C: %v", err)
	}

	ev.waitFor(t, 5*time.Second, func(e provider.ProviderEvent) bool {
		return e.Kind == provider.EventTurnComplete
	})

	all := ev.all()
	cmdCompleteIdx, uuidBIdx, uuidCIdx, thinkIdx := -1, -1, -1, -1
	for i, e := range all {
		if e.Kind == provider.EventToolComplete && e.ItemID == "cmd-1" && cmdCompleteIdx < 0 {
			cmdCompleteIdx = i
		}
		if e.Kind == provider.EventUserText && strings.Contains(string(e.Meta), "uuid-b") && uuidBIdx < 0 {
			uuidBIdx = i
		}
		if e.Kind == provider.EventUserText && strings.Contains(string(e.Meta), "uuid-c") && uuidCIdx < 0 {
			uuidCIdx = i
		}
		if e.Kind == provider.EventThinking && strings.Contains(e.Content, "thinking-bc") && thinkIdx < 0 {
			thinkIdx = i
		}
	}
	if cmdCompleteIdx < 0 || uuidBIdx < 0 || uuidCIdx < 0 || thinkIdx < 0 {
		t.Fatalf("missing expected events: cmdComplete=%d uuidB=%d uuidC=%d think=%d; all=%+v", cmdCompleteIdx, uuidBIdx, uuidCIdx, thinkIdx, all)
	}
	if cmdCompleteIdx >= uuidBIdx || uuidBIdx >= uuidCIdx || uuidCIdx >= thinkIdx {
		t.Fatalf("steered prompts confirmed out of order: want cmdComplete (%d) < uuidB (%d) < uuidC (%d) < think (%d)", cmdCompleteIdx, uuidBIdx, uuidCIdx, thinkIdx)
	}
}

func TestACPAgySteerHandoffPromotesWhenToolBackgroundsAndCancelsAllStaged(t *testing.T) {
	t.Parallel()
	// 1. Steer staged while a foreground Bash command runs must promote once
	//    the command is backgrounded (model can now react to the steer while
	//    the background command continues running).
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, DefaultFlavor{Kind: provider.Agy}, &events, &mu)
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.startedTools["cmd-1"] = NormalizedToolStart{ToolName: "Bash", ItemType: "command_execution"}

	c0 := &pendingPromptConfirm{uuid: "u0", content: "first"}
	c0.confirmed.Store(true)
	c1 := &pendingPromptConfirm{uuid: "u1", content: "steered-bg"}
	s.wireInFlightPrompts = 2
	s.inFlightConfirms = []*pendingPromptConfirm{c0, c1}

	settle0 := s.makeWirePromptSettler(c0)
	settle0([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
	if len(s.armedConfirms) != 0 || len(s.stagedSteerConfirms) != 1 || s.stagedSteerConfirms[0] != c1 {
		t.Fatalf("after FinishSteer with foreground tool, armed=%v staged=%v, want armed=[] staged=[c1]", s.armedConfirms, s.stagedSteerConfirms)
	}

	s.promoteBackgroundCommand("cmd-1", "", "turn-1", BackgroundCommandInfo{TaskID: "task-1", OutputFile: "/tmp/task-1.log"})
	if len(s.stagedSteerConfirms) != 0 || len(s.armedConfirms) != 1 || s.armedConfirms[0] != c1 {
		t.Fatalf("after background promotion, armed=%v staged=%v, want armed=[c1] staged=[]", s.armedConfirms, s.stagedSteerConfirms)
	}
	s.confirmArmedPrompt()
	mu.Lock()
	var sawU1 bool
	for _, ev := range events {
		if ev.Kind == provider.EventUserText && strings.Contains(string(ev.Meta), "u1") {
			sawU1 = true
		}
	}
	mu.Unlock()
	if !sawU1 {
		t.Fatalf("expected EventUserText for u1 after background promotion, got %+v", events)
	}

	// 2. When two steers are staged during a foreground tool and a permission
	//    cancel aborts the turn, BOTH staged steers must receive
	//    EventCommandLifecycle(cancelled) so neither strands above the composer.
	var mu2 sync.Mutex
	var events2 []provider.ProviderEvent
	s2 := newUnitSession(t, DefaultFlavor{Kind: provider.Agy}, &events2, &mu2)
	s2.sessionID = "sess-2"
	s2.turnOpen = true
	s2.activeTurnID = "turn-2"
	s2.startedTools["cmd-2"] = NormalizedToolStart{ToolName: "Bash", ItemType: "command_execution"}

	p0 := &pendingPromptConfirm{uuid: "p0", content: "first"}
	p0.confirmed.Store(true)
	p1 := &pendingPromptConfirm{uuid: "p1", content: "steer-1"}
	p2 := &pendingPromptConfirm{uuid: "p2", content: "steer-2"}
	s2.inFlightPrompts = 3
	s2.activeFinishers = 3
	s2.wireInFlightPrompts = 3
	s2.inFlightConfirms = []*pendingPromptConfirm{p0, p1, p2}

	settleP0 := s2.makeWirePromptSettler(p0)
	settleP1 := s2.makeWirePromptSettler(p1)
	settleP2 := s2.makeWirePromptSettler(p2)

	settleP0([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
	s2.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil, p0)
	settleP1([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}`))
	s2.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil, p1)
	settleP2([]byte(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"cancelled"}}`))
	s2.finishPrompt(json.RawMessage(`{"stopReason":"cancelled"}`), nil, nil, p2)

	mu2.Lock()
	defer mu2.Unlock()
	cancelled := map[string]bool{}
	for _, ev := range events2 {
		if ev.Kind == provider.EventCommandLifecycle {
			var meta provider.CommandLifecycleMeta
			if json.Unmarshal(ev.Meta, &meta) == nil && meta.State == provider.CommandCancelled {
				cancelled[meta.CommandUUID] = true
			}
		}
	}
	if !cancelled["p1"] || !cancelled["p2"] {
		t.Fatalf("expected CommandCancelled for both p1 and p2, got %v (events=%+v)", cancelled, events2)
	}
}

type stepAnchorFlavor struct {
	DefaultFlavor
	gotSessionID string
	gotContent   string
	gotBefore    any
	anchor       string
}

func (f *stepAnchorFlavor) ResolvePromptStepAnchor(_ context.Context, sessionID, content string, beforeToken any) string {
	f.gotSessionID = sessionID
	f.gotContent = content
	f.gotBefore = beforeToken
	return f.anchor
}

func TestEmitPromptConfirmationAttachesResolvedStepAnchor(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	fl := &stepAnchorFlavor{
		DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
		anchor:        "agy-step:8428:8873ac7c582f494d9896cf0e640961ab",
	}
	s := newUnitSession(t, fl, &events, &mu)
	s.sessionID = "sess-anchor"
	c := &pendingPromptConfirm{
		uuid:        "u-anchor-1",
		content:     "Ok now go",
		beforeToken: 8427,
	}
	s.emitPromptConfirmation(c)

	if fl.gotSessionID != "sess-anchor" || fl.gotContent != "Ok now go" || fl.gotBefore != 8427 {
		t.Fatalf("ResolvePromptStepAnchor args = (%q, %q, %v), want (sess-anchor, Ok now go, 8427)", fl.gotSessionID, fl.gotContent, fl.gotBefore)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 || events[0].Kind != provider.EventUserText {
		t.Fatalf("expected 1 EventUserText, got %+v", events)
	}
	var meta map[string]any
	if err := json.Unmarshal(events[0].Meta, &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if meta["provider_item_id"] != "u-anchor-1" || meta["parent_uuid"] != "agy-step:8428:8873ac7c582f494d9896cf0e640961ab" {
		t.Fatalf("unexpected EventUserText meta: %+v", meta)
	}
}

func TestFailedSteeredPromptIsNeverArmedOrConfirmed(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	s := newUnitSession(t, DefaultFlavor{Kind: provider.Agy}, &events, &mu)
	s.sessionID = "sess-steer-err"
	s.turnOpen = true
	s.activeTurnID = "turn-1"
	s.startedTools["fg-1"] = NormalizedToolStart{ToolName: "Bash", ItemType: "command_execution"}

	p1 := &pendingPromptConfirm{uuid: "u-p1", content: "first"}
	p1.confirmed.Store(true)
	p2 := &pendingPromptConfirm{uuid: "u-p2", content: "bad steer"}
	s.inFlightPrompts = 2
	s.activeFinishers = 2
	s.wireInFlightPrompts = 2
	s.inFlightConfirms = []*pendingPromptConfirm{p1, p2}

	settleP2 := s.makeWirePromptSettler(p2)
	settleP2([]byte(`{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"steer rejected"}}`))
	s.finishPrompt(nil, errors.New("steer rejected"), nil, p2)

	if len(s.armedConfirms) != 0 || len(s.stagedSteerConfirms) != 0 {
		t.Fatalf("errored steered prompt remained armed=%v staged=%v, want empty", s.armedConfirms, s.stagedSteerConfirms)
	}

	// Completing P1 (with an orphaned foreground tool) must scrub fg-1 and never confirm P2.
	settleP1 := s.makeWirePromptSettler(p1)
	settleP1([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
	s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil, p1)

	if s.hasForegroundStartedToolsLocked() {
		t.Fatal("expected orphaned foreground tool fg-1 to be scrubbed on turn completion")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, ev := range events {
		if ev.Kind == provider.EventUserText && strings.Contains(string(ev.Meta), "u-p2") {
			t.Fatalf("errored steered prompt u-p2 was falsely confirmed as EventUserText: %+v", ev)
		}
	}
}

type gatedStepAnchorFlavor struct {
	DefaultFlavor
	mu         sync.Mutex
	canVerify  bool
	anchorByID map[string]string
	calls      int
}

func (f *gatedStepAnchorFlavor) BeforePrompt(_ context.Context, _ string) any {
	return 1
}

func (f *gatedStepAnchorFlavor) CanVerifyPromptStep(sessionID string, beforeToken any) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := beforeToken.(int)
	return f.canVerify && sessionID != "" && ok
}

func (f *gatedStepAnchorFlavor) ResolvePromptStepAnchor(_ context.Context, _ string, content string, _ any) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.anchorByID[content]
}

func TestSteerConfirmationWaitsForProviderStepAnchor(t *testing.T) {
	t.Parallel()

	t.Run("spontaneous wake pre-steer thinking and tools precede steered user message", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		fl := &gatedStepAnchorFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			canVerify:     true,
			anchorByID:    map[string]string{},
		}
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-steer-order"

		// 1. Spontaneous background wake opens and starts streaming pre-steer thinking.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_thought_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"pre-steer thought 1 "}`),
		})

		// 2. User steers while the spontaneous wake is already active (before agy writes step_type=14).
		steer := &pendingPromptConfirm{
			uuid:              "u-steer-1",
			content:           "Go deeper on optimizations",
			beforeToken:       2364,
			requireStepAnchor: true,
		}
		s.mu.Lock()
		s.spontaneousTurnOpen = false
		s.inFlightPrompts = 1
		s.wireInFlightPrompts = 1
		s.inFlightConfirms = []*pendingPromptConfirm{steer}
		s.armedConfirms = []*pendingPromptConfirm{steer}
		s.mu.Unlock()

		// 3. Pre-steer LLM call finishes thinking and runs read_file + run_command
		// before agy injects step_type=14 into its conversation DB.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_thought_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"pre-steer thought 2"}`),
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "read-1",
			Title:         "read_file",
			Kind:          "read",
			Status:        "in_progress",
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "read-1",
			Status:        "completed",
		})
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "tool_call",
			ToolCallID:    "bash-1",
			Title:         "run_command",
			Kind:          "execute",
			Status:        "in_progress",
		})

		mu.Lock()
		for _, ev := range events {
			if ev.Kind == provider.EventUserText {
				mu.Unlock()
				t.Fatalf("steered prompt confirmed prematurely before step_type=14 landed: %+v", events)
			}
		}
		mu.Unlock()

		// 4. agy now writes step_type=14 (idx=2367) and starts the post-steer thinking block.
		fl.mu.Lock()
		fl.anchorByID["Go deeper on optimizations"] = "agy-step:2367:hash2367"
		callsBeforePostSteer := fl.calls
		fl.mu.Unlock()

		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_thought_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"post-steer thought"}`),
		})
		s.chunks.CloseBlock()

		// Verify ResolvePromptStepAnchor was called exactly once for the ready step
		// (pre-resolved anchor reused by emitPromptConfirmationWithAnchor).
		fl.mu.Lock()
		deltaCalls := fl.calls - callsBeforePostSteer
		fl.mu.Unlock()
		if deltaCalls != 1 {
			t.Fatalf("expected 1 ResolvePromptStepAnchor call on ready chunk, got %d", deltaCalls)
		}

		mu.Lock()
		defer mu.Unlock()
		idxBashStart := -1
		idxUserText := -1
		idxPostThought := -1
		var userMeta map[string]any
		for i, ev := range events {
			switch {
			case ev.Kind == provider.EventToolStart && ev.ItemID == "bash-1":
				idxBashStart = i
			case ev.Kind == provider.EventUserText && ev.Content == "Go deeper on optimizations":
				idxUserText = i
				_ = json.Unmarshal(ev.Meta, &userMeta)
			case ev.Kind == provider.EventThinking && strings.Contains(ev.Content, "post-steer thought"):
				idxPostThought = i
			}
		}
		if idxBashStart < 0 || idxUserText < 0 || idxPostThought < 0 {
			t.Fatalf("missing expected events (bash=%d user=%d postThought=%d): %+v", idxBashStart, idxUserText, idxPostThought, events)
		}
		if idxBashStart >= idxUserText || idxUserText >= idxPostThought {
			t.Fatalf("wrong event order: bash=%d user=%d postThought=%d; want bash < user < postThought", idxBashStart, idxUserText, idxPostThought)
		}
		if userMeta["parent_uuid"] != "agy-step:2367:hash2367" {
			t.Fatalf("steered EventUserText parent_uuid = %v, want agy-step:2367:hash2367", userMeta["parent_uuid"])
		}
	})

	t.Run("mid-turn FinishSteer does not split Prompt 1 block before step anchor lands", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		fl := &gatedStepAnchorFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			canVerify:     true,
			anchorByID:    map[string]string{},
		}
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-steer-split"
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		p1 := &pendingPromptConfirm{uuid: "u-p1", content: "first"}
		p1.confirmed.Store(true)
		p2 := &pendingPromptConfirm{
			uuid:              "u-p2",
			content:           "second steer",
			beforeToken:       99,
			requireStepAnchor: true,
		}
		s.inFlightPrompts = 2
		s.activeFinishers = 2
		s.wireInFlightPrompts = 2
		s.inFlightConfirms = []*pendingPromptConfirm{p1, p2}

		// Prompt 1 begins streaming text.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"Part 1 "}`),
		})

		// FinishSteer settles Prompt 1's wire RPC while Prompt 1 is still streaming
		// and before agy writes Prompt 2's step_type=14.
		settleP1 := s.makeWirePromptSettler(p1)
		settleP1([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))

		// Prompt 1's remaining text streams while step_type=14 is still absent.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"Part 2."}`),
		})

		mu.Lock()
		for _, ev := range events {
			if ev.Kind == provider.EventContentBlockStop || ev.Kind == provider.EventUserText {
				mu.Unlock()
				t.Fatalf("FinishSteer prematurely closed block or confirmed steer before step anchor: %+v", events)
			}
		}
		mu.Unlock()

		// Now agy persists step_type=14 and starts streaming Prompt 2's reply.
		fl.mu.Lock()
		fl.anchorByID["second steer"] = "agy-step:100:hash100"
		fl.mu.Unlock()

		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"Reply to steer"}`),
		})
		s.chunks.CloseBlock()

		mu.Lock()
		defer mu.Unlock()
		idxP1Text := -1
		idxStop := -1
		idxUser := -1
		idxP2Text := -1
		for i, ev := range events {
			switch {
			case ev.Kind == provider.EventTextDelta && strings.Contains(ev.Content, "Part 1 Part 2."):
				idxP1Text = i
			case ev.Kind == provider.EventContentBlockStop && idxStop < 0:
				idxStop = i
			case ev.Kind == provider.EventUserText && ev.Content == "second steer":
				idxUser = i
			case ev.Kind == provider.EventTextDelta && strings.Contains(ev.Content, "Reply to steer"):
				idxP2Text = i
			}
		}
		if idxP1Text < 0 || idxP1Text >= idxStop || idxStop >= idxUser || idxUser >= idxP2Text {
			t.Fatalf("unexpected sequence (p1=%d stop=%d user=%d p2=%d): %+v", idxP1Text, idxStop, idxUser, idxP2Text, events)
		}
	})

	t.Run("clean turn end fallback still confirms if step anchor never appears", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		fl := &gatedStepAnchorFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			canVerify:     true,
			anchorByID:    map[string]string{},
		}
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-steer-fallback"
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		p2 := &pendingPromptConfirm{
			uuid:              "u-fallback",
			content:           "empty reply steer",
			beforeToken:       50,
			requireStepAnchor: true,
		}
		s.inFlightPrompts = 1
		s.activeFinishers = 1
		s.wireInFlightPrompts = 1
		s.inFlightConfirms = []*pendingPromptConfirm{p2}
		s.armedConfirms = []*pendingPromptConfirm{p2}

		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 50, p2)

		mu.Lock()
		defer mu.Unlock()
		var confirmed bool
		for _, ev := range events {
			if ev.Kind == provider.EventUserText && ev.Content == "empty reply steer" {
				confirmed = true
			}
		}
		if !confirmed {
			t.Fatalf("expected fallback EventUserText on clean turn end, got %+v", events)
		}
	})

	t.Run("dispatchPrompt sets requireStepAnchor only on mid-turn and spontaneous-wake steers", func(t *testing.T) {
		t.Parallel()
		serverPath := writeFakeACPServer(t, `#!/usr/bin/env python3
import json, sys, threading

write_lock = threading.Lock()
def send(obj):
    with write_lock:
        sys.stdout.write(json.dumps(obj) + "\n")
        sys.stdout.flush()

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    mid = msg.get("id")
    method = msg.get("method", "")
    params = msg.get("params") or {}
    if method == "initialize":
        send({"jsonrpc": "2.0", "id": mid, "result": {"protocolVersion": 1, "agentCapabilities": {"loadSession": True}}})
    elif method == "session/new":
        send({"jsonrpc": "2.0", "id": mid, "result": {"sessionId": "sess-dispatch-gate"}})
    elif method in ("session/set_mode", "session/set_config_option", "session/close"):
        send({"jsonrpc": "2.0", "id": mid, "result": {}})
    elif method == "session/prompt":
        sid = params.get("sessionId", "")
        text = " ".join(b.get("text", "") for b in params.get("prompt", []) if b.get("type") == "text")
        if text == "TURN1":
            send({"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": sid, "update": {"sessionUpdate": "agent_message_chunk", "content": {"type": "text", "text": "turn1-reply"}}}})
            send({"jsonrpc": "2.0", "id": mid, "result": {"stopReason": "end_turn"}})
        else:
            # Leave steered prompt open until session closes so test controls updates deterministically.
            pass
`)
		fl := &gatedStepAnchorFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			canVerify:     true,
			anchorByID:    map[string]string{},
		}
		var mu sync.Mutex
		var events []provider.ProviderEvent
		conn, err := Dial(context.Background(), ConnConfig{
			Binary:       serverPath,
			WorkDir:      t.TempDir(),
			Reaper:       procutiltest.Reaper(),
			ProviderName: "acp",
		})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		s, err := conn.OpenPooled(context.Background(), "thr-dispatch-gate", SessionConfig{
			WorkDir: t.TempDir(),
			Flavor:  fl,
		}, func(ev provider.ProviderEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}, nil)
		if err != nil {
			t.Fatalf("OpenPooled: %v", err)
		}
		defer func() { _ = s.Close() }()

		// 1. Fresh Turn 1 must NOT require step anchor (confirms even when ResolvePromptStepAnchor returns "").
		if err := s.Send(context.Background(), "TURN1", provider.SendOptions{UserMessageUUID: "u-t1"}); err != nil {
			t.Fatalf("Send TURN1: %v", err)
		}
		waitfor.Within(t, 10*time.Second, "fresh Turn 1 to complete", func() bool {
			mu.Lock()
			done := false
			for _, ev := range events {
				if ev.Kind == provider.EventTurnComplete {
					done = true
					break
				}
			}
			mu.Unlock()
			return done
		})
		mu.Lock()
		sawT1User := false
		for _, ev := range events {
			if ev.Kind == provider.EventUserText && ev.Content == "TURN1" {
				sawT1User = true
			}
		}
		mu.Unlock()
		if !sawT1User {
			t.Fatalf("fresh Turn 1 failed to confirm without step anchor: %+v", events)
		}

		// 2. Open spontaneous wake, then call real Send -> dispatchPrompt must set requireStepAnchor = true.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_thought_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"wake-thinking"}`),
		})
		if err := s.Send(context.Background(), "STEER_WAKE", provider.SendOptions{UserMessageUUID: "u-wake-steer"}); err != nil {
			t.Fatalf("Send STEER_WAKE: %v", err)
		}
		s.mu.Lock()
		if len(s.armedConfirms) != 1 || !s.armedConfirms[0].requireStepAnchor {
			got := s.armedConfirms
			s.mu.Unlock()
			t.Fatalf("expected spontaneous-wake steer to be armed with requireStepAnchor=true, got %+v", got)
		}
		s.mu.Unlock()

		// 3. Second mid-turn steer while wireInFlightPrompts > 0 must ALSO set requireStepAnchor = true.
		if err := s.Send(context.Background(), "STEER_ACTIVE", provider.SendOptions{UserMessageUUID: "u-active-steer"}); err != nil {
			t.Fatalf("Send STEER_ACTIVE: %v", err)
		}
		s.mu.Lock()
		if len(s.inFlightConfirms) < 2 || !s.inFlightConfirms[1].requireStepAnchor {
			got := s.inFlightConfirms
			s.mu.Unlock()
			t.Fatalf("expected active-turn steer to have requireStepAnchor=true, got %+v", got)
		}
		s.mu.Unlock()
	})
}

func TestACPSteeredHeadPromptRetainedAcrossBackToBackFinishSteer(t *testing.T) {
	t.Parallel()

	t.Run("step-anchored back-to-back steers confirm in FIFO order with native anchors", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		fl := &gatedStepAnchorFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			canVerify:     true,
			anchorByID:    map[string]string{},
		}
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-back-to-back"
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		c0 := &pendingPromptConfirm{uuid: "u0", content: "initial"}
		c0.confirmed.Store(true)
		c1 := &pendingPromptConfirm{uuid: "u1", content: "fable reply", beforeToken: 10283, requireStepAnchor: true}
		c2 := &pendingPromptConfirm{uuid: "u2", content: "sol reply", beforeToken: 10284, requireStepAnchor: true}
		s.inFlightPrompts = 2
		s.activeFinishers = 2
		s.wireInFlightPrompts = 2
		s.inFlightConfirms = []*pendingPromptConfirm{c0, c1}

		settle0 := s.makeWirePromptSettler(c0)
		settle1 := s.makeWirePromptSettler(c1)
		settle2 := s.makeWirePromptSettler(c2)

		// FinishSteer settles c0 and arms c1 before c1 produces any stream chunks.
		settle0([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 10280, c0)

		// Second steer c2 arrives before c1 streams its first chunk; FinishSteer settles c1 as head.
		s.mu.Lock()
		s.inFlightPrompts++
		s.activeFinishers++
		s.wireInFlightPrompts++
		s.inFlightConfirms = append(s.inFlightConfirms, c2)
		s.mu.Unlock()

		settle1([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}`))
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 10283, c1)

		s.mu.Lock()
		if len(s.armedConfirms) != 2 || s.armedConfirms[0] != c1 || s.armedConfirms[1] != c2 {
			got := append([]*pendingPromptConfirm(nil), s.armedConfirms...)
			s.mu.Unlock()
			t.Fatalf("armedConfirms after c1 FinishSteer = %v, want [c1 c2]", got)
		}
		s.mu.Unlock()

		// c1's USER_INPUT step lands before c2's; first thinking chunk confirms only c1.
		fl.mu.Lock()
		fl.anchorByID["fable reply"] = "agy-step:10284:hash1"
		fl.mu.Unlock()
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_thought_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"thinking on fable"}`),
		})

		// c2's USER_INPUT step lands; next thinking chunk confirms c2.
		fl.mu.Lock()
		fl.anchorByID["sol reply"] = "agy-step:10287:hash2"
		fl.mu.Unlock()
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_thought_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"thinking on sol"}`),
		})

		settle2([]byte(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`))
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 10284, c2)

		mu.Lock()
		defer mu.Unlock()
		var idxU1, idxT1, idxU2, idxT2 = -1, -1, -1, -1
		userCount := map[string]int{}
		anchors := map[string]string{}
		for i, ev := range events {
			if ev.Kind == provider.EventUserText {
				var meta map[string]any
				_ = json.Unmarshal(ev.Meta, &meta)
				pid, _ := meta["provider_item_id"].(string)
				anchor, _ := meta["parent_uuid"].(string)
				userCount[pid]++
				anchors[pid] = anchor
				if pid == "u1" {
					idxU1 = i
				} else if pid == "u2" {
					idxU2 = i
				}
			} else if ev.Kind == provider.EventThinking {
				if strings.Contains(ev.Content, "thinking on fable") {
					idxT1 = i
				}
				if strings.Contains(ev.Content, "thinking on sol") {
					idxT2 = i
				}
			}
		}
		if userCount["u1"] != 1 || userCount["u2"] != 1 {
			t.Fatalf("unexpected EventUserText counts: %v (events=%+v)", userCount, events)
		}
		if anchors["u1"] != "agy-step:10284:hash1" || anchors["u2"] != "agy-step:10287:hash2" {
			t.Fatalf("unexpected step anchors: %v", anchors)
		}
		if idxU1 < 0 || idxU1 >= idxT1 || idxT1 >= idxU2 || idxU2 >= idxT2 {
			t.Fatalf("wrong event order u1=%d t1=%d u2=%d t2=%d", idxU1, idxT1, idxU2, idxT2)
		}
	})

	t.Run("unanchored initial head prompt settled before first chunk stays armed ahead of steer", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		fl := &gatedStepAnchorFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			canVerify:     true,
			anchorByID:    map[string]string{},
		}
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-init-head"
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		c0 := &pendingPromptConfirm{uuid: "u0", content: "initial unconfirmed", beforeToken: 10}
		c1 := &pendingPromptConfirm{uuid: "u1", content: "steered second", beforeToken: 10, requireStepAnchor: true}
		s.inFlightPrompts = 2
		s.activeFinishers = 2
		s.wireInFlightPrompts = 2
		s.inFlightConfirms = []*pendingPromptConfirm{c0, c1}
		s.armedConfirms = []*pendingPromptConfirm{c0}

		settle0 := s.makeWirePromptSettler(c0)
		settle1 := s.makeWirePromptSettler(c1)

		settle0([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 10, c0)

		// First chunk confirms c0 immediately while holding c1 until its step anchor lands.
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"reply to c0"}`),
		})
		mu.Lock()
		var sawU0, sawU1 bool
		for _, ev := range events {
			if ev.Kind == provider.EventUserText {
				if ev.Content == "initial unconfirmed" {
					sawU0 = true
				}
				if ev.Content == "steered second" {
					sawU1 = true
				}
			}
		}
		mu.Unlock()
		if !sawU0 || sawU1 {
			t.Fatalf("after first chunk sawU0=%v sawU1=%v, want true false", sawU0, sawU1)
		}

		settle1([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}`))
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 10, c1)

		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.Kind == provider.EventUserText && ev.Content == "steered second" {
				sawU1 = true
			}
		}
		if !sawU1 {
			t.Fatalf("expected fallback EventUserText for c1 on clean turn end, got %+v", events)
		}
	})

	t.Run("out-of-order finishPrompt confirms last unconfirmed wire prompt", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		fl := &gatedStepAnchorFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			canVerify:     true,
			anchorByID:    map[string]string{},
		}
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-ooo-finish"
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		c0 := &pendingPromptConfirm{uuid: "u0", content: "first"}
		c0.confirmed.Store(true)
		c1 := &pendingPromptConfirm{uuid: "u1", content: "second", beforeToken: 40, requireStepAnchor: true}
		s.inFlightPrompts = 2
		s.activeFinishers = 2
		s.wireInFlightPrompts = 2
		s.inFlightConfirms = []*pendingPromptConfirm{c0, c1}

		settle0 := s.makeWirePromptSettler(c0)
		settle1 := s.makeWirePromptSettler(c1)

		// Both wire RPCs settle cleanly in order (wireInFlightPrompts drops to 0).
		settle0([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
		settle1([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}`))

		// c1's finishPrompt beats c0's to s.mu (remaining=1), then c0 finishes last (remaining=0).
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 40, c1)
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 39, c0)

		mu.Lock()
		defer mu.Unlock()
		idxU1, idxComplete := -1, -1
		for i, ev := range events {
			if ev.Kind == provider.EventUserText && ev.Content == "second" {
				idxU1 = i
			}
			if ev.Kind == provider.EventTurnComplete {
				idxComplete = i
			}
		}
		if idxU1 < 0 || idxComplete < 0 || idxU1 >= idxComplete {
			t.Fatalf("expected EventUserText for u1 before EventTurnComplete (u1=%d complete=%d), events=%+v", idxU1, idxComplete, events)
		}
	})
}

func TestACPUnconfirmedSiblingResolvedOnErrorOrCancel(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		canVerify    bool
		c1Anchor     string
		wantUserText bool
		wantCancelC1 bool
	}{
		{name: "rpc error confirms sibling persisted in DB", canVerify: true, c1Anchor: "agy-step:200:h200", wantUserText: true},
		{name: "rpc error cancels sibling absent from DB", canVerify: true, c1Anchor: "", wantCancelC1: true},
		{name: "rpc error cancels sibling when flavor cannot verify steps", canVerify: false, c1Anchor: "ignored", wantCancelC1: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var events []provider.ProviderEvent
			anchors := map[string]string{}
			if tc.c1Anchor != "" {
				anchors["msg-1"] = tc.c1Anchor
			}
			fl := &gatedStepAnchorFlavor{
				DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
				canVerify:     tc.canVerify,
				anchorByID:    anchors,
			}
			s := newUnitSession(t, fl, &events, &mu)
			s.sessionID = "sess-err-sibling"
			s.turnOpen = true
			s.activeTurnID = "turn-1"

			c1 := &pendingPromptConfirm{uuid: "u1", content: "msg-1", beforeToken: 199, requireStepAnchor: tc.canVerify}
			c2 := &pendingPromptConfirm{uuid: "u2", content: "msg-2", beforeToken: 199, requireStepAnchor: tc.canVerify}
			s.inFlightPrompts = 2
			s.activeFinishers = 2
			s.wireInFlightPrompts = 2
			s.inFlightConfirms = []*pendingPromptConfirm{c1, c2}
			s.armedConfirms = []*pendingPromptConfirm{c1}

			settle1 := s.makeWirePromptSettler(c1)
			settle2 := s.makeWirePromptSettler(c2)

			settle1([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
			s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 199, c1)

			settle2([]byte(`{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"upstream failed"}}`))
			s.finishPrompt(nil, errors.New("upstream failed"), 199, c2)

			mu.Lock()
			defer mu.Unlock()
			idxC1, idxErr, idxComplete := -1, -1, -1
			var gotUserText, gotCancelC1 bool
			var gotAnchor, gotFailedID string
			for i, ev := range events {
				if ev.Kind == provider.EventUserText {
					if ev.Content == "msg-1" {
						gotUserText = true
						idxC1 = i
						var meta map[string]any
						_ = json.Unmarshal(ev.Meta, &meta)
						gotAnchor, _ = meta["parent_uuid"].(string)
					}
				} else if ev.Kind == provider.EventCommandLifecycle {
					var meta provider.CommandLifecycleMeta
					if json.Unmarshal(ev.Meta, &meta) == nil && meta.CommandUUID == "u1" && meta.State == provider.CommandCancelled {
						gotCancelC1 = true
						idxC1 = i
					}
				} else if ev.Kind == provider.EventError {
					idxErr = i
					var meta map[string]any
					_ = json.Unmarshal(ev.Meta, &meta)
					gotFailedID, _ = meta["failed_provider_item_id"].(string)
				} else if ev.Kind == provider.EventTurnComplete {
					idxComplete = i
				}
			}
			if gotUserText != tc.wantUserText || gotCancelC1 != tc.wantCancelC1 {
				t.Fatalf("gotUserText=%v want=%v, gotCancelC1=%v want=%v (events=%+v)", gotUserText, tc.wantUserText, gotCancelC1, tc.wantCancelC1, events)
			}
			if tc.wantUserText && gotAnchor != tc.c1Anchor {
				t.Fatalf("parent_uuid = %q, want %q", gotAnchor, tc.c1Anchor)
			}
			if gotFailedID != "u2" {
				t.Fatalf("failed_provider_item_id = %q, want u2", gotFailedID)
			}
			if idxC1 < 0 || idxErr <= idxC1 || idxComplete <= idxErr {
				t.Fatalf("expected c1 outcome before EventError and EventTurnComplete (c1=%d err=%d complete=%d)", idxC1, idxErr, idxComplete)
			}
		})
	}

	t.Run("non-interrupt cancel verifies armed step-anchored sibling instead of wiping it", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		fl := &gatedStepAnchorFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			canVerify:     true,
			anchorByID:    map[string]string{"persisted-a": "agy-step:300:h300"},
		}
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-cancel-sibling"
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		c1 := &pendingPromptConfirm{uuid: "u1", content: "persisted-a", beforeToken: 299, requireStepAnchor: true}
		c2 := &pendingPromptConfirm{uuid: "u2", content: "unwritten-b", beforeToken: 299, requireStepAnchor: true}
		s.inFlightPrompts = 2
		s.activeFinishers = 2
		s.wireInFlightPrompts = 2
		s.inFlightConfirms = []*pendingPromptConfirm{c1, c2}
		s.armedConfirms = []*pendingPromptConfirm{c1}

		settle1 := s.makeWirePromptSettler(c1)
		settle2 := s.makeWirePromptSettler(c2)

		settle1([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 299, c1)

		settle2([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"cancelled"}}`))
		if len(s.armedConfirms) != 0 {
			t.Fatalf("expected armedConfirms to be empty after cancelled response, got %v", s.armedConfirms)
		}
		s.finishPrompt(json.RawMessage(`{"stopReason":"cancelled"}`), nil, 299, c2)

		mu.Lock()
		defer mu.Unlock()
		var confirmedU1, cancelledU1, cancelledU2 bool
		var anchorU1 string
		for _, ev := range events {
			if ev.Kind == provider.EventUserText {
				var meta map[string]any
				_ = json.Unmarshal(ev.Meta, &meta)
				if meta["provider_item_id"] == "u1" {
					confirmedU1 = true
					anchorU1, _ = meta["parent_uuid"].(string)
				}
			} else if ev.Kind == provider.EventCommandLifecycle {
				var meta provider.CommandLifecycleMeta
				if json.Unmarshal(ev.Meta, &meta) == nil && meta.State == provider.CommandCancelled {
					if meta.CommandUUID == "u1" {
						cancelledU1 = true
					}
					if meta.CommandUUID == "u2" {
						cancelledU2 = true
					}
				}
			}
		}
		if !confirmedU1 || cancelledU1 || anchorU1 != "agy-step:300:h300" || !cancelledU2 {
			t.Fatalf("unexpected outcomes confirmedU1=%v cancelledU1=%v anchorU1=%q cancelledU2=%v events=%+v", confirmedU1, cancelledU1, anchorU1, cancelledU2, events)
		}
	})

	t.Run("pre-wire settleWire(nil) preserves earlier unconfirmed prompt and rearms successor", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		s := newUnitSession(t, DefaultFlavor{Kind: provider.Agy}, &events, &mu)
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		c0 := &pendingPromptConfirm{uuid: "u0", content: "settled-earlier", requireStepAnchor: true}
		c1 := &pendingPromptConfirm{uuid: "u1", content: "failed-write", requireStepAnchor: true}
		c2 := &pendingPromptConfirm{uuid: "u2", content: "next-steer", requireStepAnchor: true}
		s.wireInFlightPrompts = 2
		s.inFlightConfirms = []*pendingPromptConfirm{c1, c2}
		s.armedConfirms = []*pendingPromptConfirm{c0, c1}

		settle1 := s.makeWirePromptSettler(c1)
		settle2 := s.makeWirePromptSettler(c2)
		settle1(nil)

		if len(s.armedConfirms) != 2 || s.armedConfirms[0] != c0 || s.armedConfirms[1] != c2 {
			t.Fatalf("armedConfirms after settleWire(nil) = %v, want [c0 c2]", s.armedConfirms)
		}
		// Settling c2 delivers terminal EventUserText for both c0 and c2 before EventTurnComplete.
		s.inFlightPrompts = 1
		s.activeFinishers = 1
		settle2([]byte(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`))
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil, c2)
		mu.Lock()
		defer mu.Unlock()
		var sawU0, sawU2, sawComplete bool
		for _, ev := range events {
			if ev.Kind == provider.EventUserText {
				if ev.Content == "settled-earlier" {
					sawU0 = !sawComplete
				}
				if ev.Content == "next-steer" {
					sawU2 = !sawComplete
				}
			} else if ev.Kind == provider.EventTurnComplete {
				sawComplete = true
			}
		}
		if !sawU0 || !sawU2 || !sawComplete {
			t.Fatalf("expected u0 and u2 confirmed before turn complete: u0=%v u2=%v complete=%v", sawU0, sawU2, sawComplete)
		}
	})

	t.Run("RespondToUserInput follow-up prompt preserves and settles armed confirm", func(t *testing.T) {
		t.Parallel()
		serverPath := writeFakeACPServer(t, `#!/usr/bin/env python3
import json, sys, threading
write_lock = threading.Lock()
def send(obj):
    with write_lock:
        sys.stdout.write(json.dumps(obj) + "\n")
        sys.stdout.flush()
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    mid = msg.get("id")
    method = msg.get("method", "")
    if method == "initialize":
        send({"jsonrpc": "2.0", "id": mid, "result": {"protocolVersion": 1, "agentCapabilities": {"loadSession": True}}})
    elif method == "session/new":
        send({"jsonrpc": "2.0", "id": mid, "result": {"sessionId": "sess-q-keep"}})
    elif method in ("session/set_mode", "session/set_config_option", "session/close"):
        send({"jsonrpc": "2.0", "id": mid, "result": {}})
    elif method == "session/prompt":
        send({"jsonrpc": "2.0", "id": mid, "result": {"stopReason": "end_turn"}})
`)
		evLog := newEventCollector()
		conn, err := Dial(context.Background(), ConnConfig{
			Binary:       serverPath,
			WorkDir:      t.TempDir(),
			Reaper:       procutiltest.Reaper(),
			ProviderName: "acp",
		})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		s, err := conn.OpenPooled(context.Background(), "thr-q-keep", SessionConfig{
			WorkDir: t.TempDir(),
			Flavor:  DefaultFlavor{Kind: provider.Agy},
		}, evLog.record, nil)
		if err != nil {
			t.Fatalf("OpenPooled: %v", err)
		}
		defer func() { _ = s.Close() }()

		prior := &pendingPromptConfirm{seq: 1, uuid: "u-prior", content: "concurrent steer", requireStepAnchor: true}
		q := []provider.UserInputQuestion{{ID: "q1", Question: "Proceed?"}}
		s.approvals.Track("req-1", provider.EventUserInputResolved, q)
		s.mu.Lock()
		s.confirmSeq = 1
		s.turnOpen = true
		s.activeTurnID = "turn-1"
		s.armedConfirms = []*pendingPromptConfirm{prior}
		s.pendingToolQuestions["req-1"] = pendingToolQuestion{toolCallID: "tool-q1", questions: q}
		s.mu.Unlock()

		if err := s.RespondToUserInput(context.Background(), provider.UserInputResponse{
			RequestID: "req-1",
			Decision:  "accept",
			Answers:   map[string]provider.UserInputAnswer{"q1": {"yes"}},
		}); err != nil {
			t.Fatalf("RespondToUserInput: %v", err)
		}
		evLog.waitFor(t, 3*time.Second, func(e provider.ProviderEvent) bool { return e.Kind == provider.EventTurnComplete })

		evLog.mu.Lock()
		idxPrior, idxDone := -1, -1
		for i, ev := range evLog.events {
			if ev.Kind == provider.EventUserText && ev.Content == "concurrent steer" {
				idxPrior = i
			} else if ev.Kind == provider.EventTurnComplete && idxDone < 0 {
				idxDone = i
			}
		}
		evLog.mu.Unlock()
		if idxPrior < 0 || idxDone < 0 || idxPrior >= idxDone {
			t.Fatalf("expected concurrent steer confirmed before turn complete (prior=%d done=%d)", idxPrior, idxDone)
		}

		// Empty-uuid prompt sent with priorWireInFlight==0 also preserves and settles an armed confirm.
		prior2 := &pendingPromptConfirm{seq: 2, uuid: "u-prior-2", content: "earlier settled steer", requireStepAnchor: true}
		s.mu.Lock()
		s.confirmSeq = 2
		s.turnOpen = true
		s.activeTurnID = "turn-2"
		s.armedConfirms = []*pendingPromptConfirm{prior2}
		s.mu.Unlock()

		if err := s.Send(context.Background(), "synthetic", provider.SendOptions{}); err != nil {
			t.Fatalf("Send empty-uuid prompt: %v", err)
		}
		evLog.waitFor(t, 3*time.Second, func(e provider.ProviderEvent) bool {
			return e.Kind == provider.EventTurnComplete && e.TurnID == "turn-2"
		})
		evLog.mu.Lock()
		defer evLog.mu.Unlock()
		idxPrior2, idxDone2 := -1, -1
		for i, ev := range evLog.events {
			if ev.Kind == provider.EventUserText && ev.Content == "earlier settled steer" {
				idxPrior2 = i
			} else if ev.Kind == provider.EventTurnComplete && ev.TurnID == "turn-2" {
				idxDone2 = i
			}
		}
		if idxPrior2 < 0 || idxDone2 < 0 || idxPrior2 >= idxDone2 {
			t.Fatalf("expected earlier settled steer confirmed before turn-2 complete (prior2=%d done2=%d)", idxPrior2, idxDone2)
		}
	})

	t.Run("mixed out-of-order finishPrompt waiters match in-order cancel and error outcomes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			secondErr  bool
			bPersisted bool
			reverse    bool
			wantStop   string
			wantAUser  bool
			wantACanc  bool
			wantBUser  bool
			wantBCanc  bool
			wantBErrID string
		}{
			{name: "cancel in-order with persisted B", bPersisted: true, wantStop: "cancelled", wantACanc: true, wantBUser: true},
			{name: "cancel reverse-order with persisted B", bPersisted: true, reverse: true, wantStop: "cancelled", wantACanc: true, wantBUser: true},
			{name: "cancel reverse-order with unpersisted B", reverse: true, wantStop: "cancelled", wantACanc: true, wantBCanc: true},
			{name: "error in-order verifies unpersisted A", secondErr: true, wantStop: "error", wantACanc: true, wantBErrID: "uB"},
			{name: "error reverse-order verifies unpersisted A", secondErr: true, reverse: true, wantStop: "error", wantACanc: true, wantBErrID: "uB"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var mu sync.Mutex
				var events []provider.ProviderEvent
				anchors := map[string]string{}
				if tc.bPersisted {
					anchors["prompt-B"] = "agy-step:502:h502"
				}
				fl := &gatedStepAnchorFlavor{
					DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
					canVerify:     true,
					anchorByID:    anchors,
				}
				s := newUnitSession(t, fl, &events, &mu)
				s.sessionID = "sess-mixed-ooo"
				s.turnOpen = true
				s.activeTurnID = "turn-1"

				cA := &pendingPromptConfirm{seq: 1, uuid: "uA", content: "prompt-A", beforeToken: 500, requireStepAnchor: true}
				cB := &pendingPromptConfirm{seq: 2, uuid: "uB", content: "prompt-B", beforeToken: 500, requireStepAnchor: true}
				s.confirmSeq = 2
				s.inFlightPrompts = 2
				s.activeFinishers = 2
				s.wireInFlightPrompts = 2
				s.inFlightConfirms = []*pendingPromptConfirm{cA, cB}
				s.armedConfirms = []*pendingPromptConfirm{cA}

				settleA := s.makeWirePromptSettler(cA)
				settleB := s.makeWirePromptSettler(cB)
				settleA([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
				if tc.secondErr {
					settleB([]byte(`{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"boom"}}`))
				} else {
					settleB([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"cancelled"}}`))
				}

				finishA := func() { s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 500, cA) }
				finishB := func() {
					if tc.secondErr {
						s.finishPrompt(nil, errors.New("boom"), 500, cB)
					} else {
						s.finishPrompt(json.RawMessage(`{"stopReason":"cancelled"}`), nil, 500, cB)
					}
				}
				if tc.reverse {
					finishB()
					finishA()
				} else {
					finishA()
					finishB()
				}

				mu.Lock()
				defer mu.Unlock()
				var aUser, aCanc, bUser, bCanc bool
				var bErrID, stopReason, errMsg string
				idxComplete := -1
				idxLastConfirm := -1
				for i, ev := range events {
					if ev.Kind == provider.EventUserText {
						idxLastConfirm = i
						if ev.Content == "prompt-A" {
							aUser = true
						}
						if ev.Content == "prompt-B" {
							bUser = true
						}
					} else if ev.Kind == provider.EventCommandLifecycle {
						idxLastConfirm = i
						var meta provider.CommandLifecycleMeta
						if json.Unmarshal(ev.Meta, &meta) == nil && meta.State == provider.CommandCancelled {
							if meta.CommandUUID == "uA" {
								aCanc = true
							}
							if meta.CommandUUID == "uB" {
								bCanc = true
							}
						}
					} else if ev.Kind == provider.EventError {
						var meta map[string]any
						_ = json.Unmarshal(ev.Meta, &meta)
						bErrID, _ = meta["failed_provider_item_id"].(string)
					} else if ev.Kind == provider.EventTurnComplete {
						idxComplete = i
						if wc, ok := ev.TurnComplete.(*provider.WireTurnCompleteMeta); ok {
							stopReason = wc.StopReason
							errMsg = wc.ErrorMessage
						}
					}
				}
				if aUser != tc.wantAUser || aCanc != tc.wantACanc || bUser != tc.wantBUser || bCanc != tc.wantBCanc || bErrID != tc.wantBErrID {
					t.Fatalf("got aUser=%v aCanc=%v bUser=%v bCanc=%v bErrID=%q; want %v %v %v %v %q",
						aUser, aCanc, bUser, bCanc, bErrID, tc.wantAUser, tc.wantACanc, tc.wantBUser, tc.wantBCanc, tc.wantBErrID)
				}
				if stopReason != tc.wantStop {
					t.Fatalf("StopReason = %q, want %q", stopReason, tc.wantStop)
				}
				if tc.secondErr && errMsg != "boom" {
					t.Fatalf("ErrorMessage = %q, want boom", errMsg)
				}
				if idxComplete < 0 || idxLastConfirm >= idxComplete {
					t.Fatalf("expected all confirm/cancel events before EventTurnComplete (last=%d complete=%d)", idxLastConfirm, idxComplete)
				}
			})
		}
	})

	t.Run("monotonic step cursor resolves unanchored predecessor before step-gated steer", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			textA       string
			textB       string
			steps       []monotonicStep
			wantAnchorA string
			wantAnchorB string
			wantBArmed  bool
		}{
			{
				name:  "distinct texts both persisted",
				textA: "alpha",
				textB: "beta",
				steps: []monotonicStep{
					{idx: 10, text: "alpha", anchor: "agy-step:10:ha"},
					{idx: 12, text: "beta", anchor: "agy-step:12:hb"},
				},
				wantAnchorA: "agy-step:10:ha",
				wantAnchorB: "agy-step:12:hb",
			},
			{
				name:  "identical texts both persisted keep distinct ordered anchors",
				textA: "go",
				textB: "go",
				steps: []monotonicStep{
					{idx: 10, text: "go", anchor: "agy-step:10:h1"},
					{idx: 12, text: "go", anchor: "agy-step:12:h2"},
				},
				wantAnchorA: "agy-step:10:h1",
				wantAnchorB: "agy-step:12:h2",
			},
			{
				name:  "identical texts with only first step persisted holds steer B",
				textA: "go",
				textB: "go",
				steps: []monotonicStep{
					{idx: 10, text: "go", anchor: "agy-step:10:h1"},
				},
				wantAnchorA: "agy-step:10:h1",
				wantBArmed:  true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var mu sync.Mutex
				var events []provider.ProviderEvent
				fl := &monotonicStepAnchorFlavor{
					DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
					steps:         tc.steps,
				}
				s := newUnitSession(t, fl, &events, &mu)
				s.sessionID = "sess-mono"
				s.turnOpen = true
				s.activeTurnID = "turn-1"

				cA := &pendingPromptConfirm{seq: 1, uuid: "uA", content: tc.textA, beforeToken: 9}
				cB := &pendingPromptConfirm{seq: 2, uuid: "uB", content: tc.textB, beforeToken: 9, requireStepAnchor: true}
				s.confirmSeq = 2
				s.inFlightPrompts = 2
				s.activeFinishers = 2
				s.wireInFlightPrompts = 2
				s.inFlightConfirms = []*pendingPromptConfirm{cA, cB}
				s.armedConfirms = []*pendingPromptConfirm{cA}

				settleA := s.makeWirePromptSettler(cA)
				settleA([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
				s.handleUpdate(SessionUpdate{
					SessionUpdate: "agent_thought_chunk",
					Content:       json.RawMessage(`{"type":"text","text":"thinking"}`),
				})

				mu.Lock()
				gotAnchors := map[string]string{}
				var order []string
				for _, ev := range events {
					if ev.Kind == provider.EventUserText {
						var meta map[string]any
						_ = json.Unmarshal(ev.Meta, &meta)
						pid, _ := meta["provider_item_id"].(string)
						anc, _ := meta["parent_uuid"].(string)
						gotAnchors[pid] = anc
						order = append(order, pid)
					}
				}
				mu.Unlock()
				if gotAnchors["uA"] != tc.wantAnchorA {
					t.Fatalf("uA anchor = %q, want %q", gotAnchors["uA"], tc.wantAnchorA)
				}
				if tc.wantBArmed {
					if _, exists := gotAnchors["uB"]; exists {
						t.Fatalf("uB confirmed prematurely with anchor %q", gotAnchors["uB"])
					}
					if len(s.armedConfirms) != 1 || s.armedConfirms[0] != cB {
						t.Fatalf("expected cB to remain armed, got %v", s.armedConfirms)
					}
				} else {
					if gotAnchors["uB"] != tc.wantAnchorB {
						t.Fatalf("uB anchor = %q, want %q", gotAnchors["uB"], tc.wantAnchorB)
					}
					if len(order) != 2 || order[0] != "uA" || order[1] != "uB" {
						t.Fatalf("confirmation order = %v, want [uA uB]", order)
					}
				}
			})
		}
	})

	t.Run("non-head early clean settle stays ordered behind earlier waiting steer", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		fl := &monotonicStepAnchorFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			steps: []monotonicStep{
				{idx: 20, text: "steer-B", anchor: "agy-step:20:hb"},
				{idx: 21, text: "steer-C", anchor: "agy-step:21:hc"},
			},
		}
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-nonhead-order"
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		cA := &pendingPromptConfirm{seq: 1, uuid: "uA", content: "first"}
		cA.confirmed.Store(true)
		cB := &pendingPromptConfirm{seq: 2, uuid: "uB", content: "steer-B", beforeToken: 19, requireStepAnchor: true}
		cC := &pendingPromptConfirm{seq: 3, uuid: "uC", content: "steer-C", beforeToken: 19, requireStepAnchor: true}
		s.confirmSeq = 3
		s.inFlightPrompts = 3
		s.activeFinishers = 3
		s.wireInFlightPrompts = 3
		s.inFlightConfirms = []*pendingPromptConfirm{cA, cB, cC}

		settleA := s.makeWirePromptSettler(cA)
		settleC := s.makeWirePromptSettler(cC)

		// C settles early while B is still waiting behind A.
		settleC([]byte(`{"jsonrpc":"2.0","id":3,"result":{"stopReason":"end_turn"}}`))
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_thought_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"still on A"}`),
		})
		mu.Lock()
		for _, ev := range events {
			if ev.Kind == provider.EventUserText {
				mu.Unlock()
				t.Fatalf("steer-C confirmed ahead of still-in-flight steer-B: %+v", ev)
			}
		}
		mu.Unlock()

		// A settles next -> B inserts ahead of C in dispatch order.
		settleA([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
		if len(s.armedConfirms) != 2 || s.armedConfirms[0] != cB || s.armedConfirms[1] != cC {
			t.Fatalf("armedConfirms = %v, want [cB cC]", s.armedConfirms)
		}

		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_thought_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"reacting"}`),
		})
		mu.Lock()
		defer mu.Unlock()
		var order []string
		anchors := map[string]string{}
		for _, ev := range events {
			if ev.Kind == provider.EventUserText {
				var meta map[string]any
				_ = json.Unmarshal(ev.Meta, &meta)
				pid, _ := meta["provider_item_id"].(string)
				anc, _ := meta["parent_uuid"].(string)
				order = append(order, pid)
				anchors[pid] = anc
			}
		}
		if len(order) != 2 || order[0] != "uB" || order[1] != "uC" {
			t.Fatalf("order = %v, want [uB uC]", order)
		}
		if anchors["uB"] != "agy-step:20:hb" || anchors["uC"] != "agy-step:21:hc" {
			t.Fatalf("anchors = %v, want uB=20 uC=21", anchors)
		}
	})

	t.Run("timed-out Interrupt preserves retained unconfirmed sibling for later completion", func(t *testing.T) {
		t.Parallel()
		serverPath := writeFakeACPServer(t, `#!/usr/bin/env python3
import json, sys, threading
write_lock = threading.Lock()
def send(obj):
    with write_lock:
        sys.stdout.write(json.dumps(obj) + "\n")
        sys.stdout.flush()
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    mid = msg.get("id")
    method = msg.get("method", "")
    if method == "initialize":
        send({"jsonrpc": "2.0", "id": mid, "result": {"protocolVersion": 1, "agentCapabilities": {"loadSession": True}}})
    elif method == "session/new":
        send({"jsonrpc": "2.0", "id": mid, "result": {"sessionId": "sess-int-timeout"}})
    elif method in ("session/set_mode", "session/set_config_option", "session/close"):
        send({"jsonrpc": "2.0", "id": mid, "result": {}})
    elif method == "session/cancel":
        # Intentionally ignore cancel so Interrupt hits its deadline.
        pass
`)
		var mu sync.Mutex
		var events []provider.ProviderEvent
		conn, err := Dial(context.Background(), ConnConfig{
			Binary:       serverPath,
			WorkDir:      t.TempDir(),
			Reaper:       procutiltest.Reaper(),
			ProviderName: "acp",
		})
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer func() { _ = conn.Close() }()
		s, err := conn.OpenPooled(context.Background(), "thr-int-timeout", SessionConfig{
			WorkDir: t.TempDir(),
			Flavor:  DefaultFlavor{Kind: provider.Agy},
		}, func(ev provider.ProviderEvent) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}, nil)
		if err != nil {
			t.Fatalf("OpenPooled: %v", err)
		}
		defer func() { _ = s.Close() }()

		cA := &pendingPromptConfirm{seq: 1, uuid: "uA", content: "settled-before-interrupt", requireStepAnchor: true}
		cB := &pendingPromptConfirm{seq: 2, uuid: "uB", content: "still-in-flight", requireStepAnchor: true}
		s.mu.Lock()
		s.confirmSeq = 2
		s.turnOpen = true
		s.activeTurnID = "turn-1"
		s.inFlightPrompts = 1
		s.activeFinishers = 1
		s.wireInFlightPrompts = 1
		s.inFlightConfirms = []*pendingPromptConfirm{cB}
		s.armedConfirms = []*pendingPromptConfirm{cA, cB}
		s.mu.Unlock()

		intCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		if err := s.Interrupt(intCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Interrupt err = %v, want context.DeadlineExceeded", err)
		}

		// B later completes cleanly after the failed Interrupt; both A and B must confirm.
		settleB := s.makeWirePromptSettler(cB)
		settleB([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}`))
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil, cB)

		mu.Lock()
		defer mu.Unlock()
		var sawA, sawB, sawComplete bool
		for _, ev := range events {
			if ev.Kind == provider.EventUserText {
				if ev.Content == "settled-before-interrupt" {
					sawA = !sawComplete
				}
				if ev.Content == "still-in-flight" {
					sawB = !sawComplete
				}
			} else if ev.Kind == provider.EventTurnComplete {
				sawComplete = true
			}
		}
		if !sawA || !sawB || !sawComplete {
			t.Fatalf("expected A and B confirmed after timed-out Interrupt: A=%v B=%v complete=%v", sawA, sawB, sawComplete)
		}
	})

	t.Run("older errored waiter does not overwrite newer clean wire response", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		fl := &gatedStepAnchorFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			canVerify:     true,
			anchorByID:    map[string]string{},
		}
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-older-err"
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		cA := &pendingPromptConfirm{seq: 1, uuid: "uA", content: "bad-A", beforeToken: 1}
		cB := &pendingPromptConfirm{seq: 2, uuid: "uB", content: "good-B", beforeToken: 1, requireStepAnchor: true}
		s.confirmSeq = 2
		s.inFlightPrompts = 2
		s.activeFinishers = 2
		s.wireInFlightPrompts = 2
		s.inFlightConfirms = []*pendingPromptConfirm{cA, cB}
		s.armedConfirms = []*pendingPromptConfirm{cA}

		settleA := s.makeWirePromptSettler(cA)
		settleB := s.makeWirePromptSettler(cB)
		// A errors first on the wire, then B ends cleanly before either waiter runs.
		settleA([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"bad A"}}`))
		settleB([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}`))

		s.finishPrompt(nil, errors.New("bad A"), 1, cA)
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, 1, cB)

		mu.Lock()
		defer mu.Unlock()
		var sawBUser, sawBCancel bool
		var stopReason string
		for _, ev := range events {
			if ev.Kind == provider.EventUserText && ev.Content == "good-B" {
				sawBUser = true
			} else if ev.Kind == provider.EventCommandLifecycle {
				var meta provider.CommandLifecycleMeta
				if json.Unmarshal(ev.Meta, &meta) == nil && meta.CommandUUID == "uB" {
					sawBCancel = true
				}
			} else if ev.Kind == provider.EventTurnComplete {
				if wc, ok := ev.TurnComplete.(*provider.WireTurnCompleteMeta); ok {
					stopReason = wc.StopReason
				}
			}
		}
		if !sawBUser || sawBCancel || stopReason != "end_turn" {
			t.Fatalf("got sawBUser=%v sawBCancel=%v stopReason=%q, want true false end_turn", sawBUser, sawBCancel, stopReason)
		}
	})

	t.Run("reverse waiter preserves final refusal stop reason", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		s := newUnitSession(t, DefaultFlavor{Kind: provider.Agy}, &events, &mu)
		s.sessionID = "sess-refusal-ooo"
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		cA := &pendingPromptConfirm{seq: 1, uuid: "uA", content: "first"}
		cA.confirmed.Store(true)
		cB := &pendingPromptConfirm{seq: 2, uuid: "uB", content: "refused-B"}
		s.confirmSeq = 2
		s.inFlightPrompts = 2
		s.activeFinishers = 2
		s.wireInFlightPrompts = 2
		s.inFlightConfirms = []*pendingPromptConfirm{cA, cB}

		settleA := s.makeWirePromptSettler(cA)
		settleB := s.makeWirePromptSettler(cB)
		settleA([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
		settleB([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"refusal"}}`))

		s.finishPrompt(json.RawMessage(`{"stopReason":"refusal"}`), nil, nil, cB)
		s.finishPrompt(json.RawMessage(`{"stopReason":"end_turn"}`), nil, nil, cA)

		mu.Lock()
		defer mu.Unlock()
		var sawErr bool
		var stopReason string
		for _, ev := range events {
			if ev.Kind == provider.EventError && strings.Contains(ev.Content, "refused") {
				sawErr = true
			} else if ev.Kind == provider.EventTurnComplete {
				if wc, ok := ev.TurnComplete.(*provider.WireTurnCompleteMeta); ok {
					stopReason = wc.StopReason
				}
			}
		}
		if !sawErr || stopReason != "refusal" {
			t.Fatalf("got sawErr=%v stopReason=%q, want true refusal", sawErr, stopReason)
		}
	})

	t.Run("early-settled staged predecessor is not overtaken when head settles and closes block", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		fl := &monotonicStepAnchorFlavor{
			DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
			steps: []monotonicStep{
				{idx: 30, text: "staged-B", anchor: "agy-step:30:hb"},
				{idx: 31, text: "armed-C", anchor: "agy-step:31:hc"},
			},
		}
		s := newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-staged-fifo"
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		cA := &pendingPromptConfirm{seq: 1, uuid: "uA", content: "first"}
		cA.confirmed.Store(true)
		cB := &pendingPromptConfirm{seq: 2, uuid: "uB", content: "staged-B", beforeToken: 29}
		cC := &pendingPromptConfirm{seq: 3, uuid: "uC", content: "armed-C", beforeToken: 29, requireStepAnchor: true}
		s.confirmSeq = 3
		s.inFlightPrompts = 3
		s.activeFinishers = 3
		s.wireInFlightPrompts = 3
		s.inFlightConfirms = []*pendingPromptConfirm{cA, cB, cC}

		// A has an open streaming block when B settles early -> B goes to stagedSteerConfirms.
		s.chunks.Buffer(provider.EventTextDelta, "stream A")
		settleA := s.makeWirePromptSettler(cA)
		settleB := s.makeWirePromptSettler(cB)
		settleB([]byte(`{"jsonrpc":"2.0","id":2,"result":{"stopReason":"end_turn"}}`))
		if len(s.stagedSteerConfirms) != 1 || s.stagedSteerConfirms[0] != cB {
			t.Fatalf("expected cB staged while A block open, got staged=%v", s.stagedSteerConfirms)
		}

		// A settles while block stays deferred because C requires step anchor -> C must wait behind staged B.
		settleA([]byte(`{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}`))
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":" tail A"}`),
		})
		mu.Lock()
		for _, ev := range events {
			if ev.Kind == provider.EventUserText {
				mu.Unlock()
				t.Fatalf("cC overtook staged cB: %+v", ev)
			}
		}
		mu.Unlock()

		// Once A's block closes and B promotes, both confirm in strict dispatch order with exact anchors.
		s.chunks.CloseBlock()
		s.mu.Lock()
		s.promoteStagedSteersLocked()
		s.mu.Unlock()
		s.handleUpdate(SessionUpdate{
			SessionUpdate: "agent_message_chunk",
			Content:       json.RawMessage(`{"type":"text","text":"after"}`),
		})
		mu.Lock()
		defer mu.Unlock()
		var order []string
		anchors := map[string]string{}
		for _, ev := range events {
			if ev.Kind == provider.EventUserText {
				var meta map[string]any
				_ = json.Unmarshal(ev.Meta, &meta)
				pid, _ := meta["provider_item_id"].(string)
				anc, _ := meta["parent_uuid"].(string)
				order = append(order, pid)
				anchors[pid] = anc
			}
		}
		if len(order) != 2 || order[0] != "uB" || order[1] != "uC" {
			t.Fatalf("order = %v, want [uB uC]", order)
		}
		if anchors["uB"] != "agy-step:30:hb" || anchors["uC"] != "agy-step:31:hc" {
			t.Fatalf("anchors = %v, want uB=30 uC=31", anchors)
		}
	})

	t.Run("cached step anchor survives Interrupt parking after cursor advances", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var events []provider.ProviderEvent
		var s *Session
		fl := &hookedMonotonicFlavor{
			monotonicStepAnchorFlavor: monotonicStepAnchorFlavor{
				DefaultFlavor: DefaultFlavor{Kind: provider.Agy},
				steps:         []monotonicStep{{idx: 42, text: "parked-prompt", anchor: "agy-step:42:h42"}},
			},
			onResolved: func() {
				// Simulate Interrupt parking armedConfirms right after AGY's cursor advanced.
				s.mu.Lock()
				s.cancelling = true
				s.parkArmedConfirmsLocked()
				s.mu.Unlock()
			},
		}
		s = newUnitSession(t, fl, &events, &mu)
		s.sessionID = "sess-cached-anchor"
		s.turnOpen = true
		s.activeTurnID = "turn-1"

		cA := &pendingPromptConfirm{seq: 1, uuid: "uA", content: "parked-prompt", beforeToken: 41, requireStepAnchor: true}
		s.confirmSeq = 1
		s.inFlightPrompts = 1
		s.activeFinishers = 1
		s.wireInFlightPrompts = 1
		s.inFlightConfirms = []*pendingPromptConfirm{cA}
		s.armedConfirms = []*pendingPromptConfirm{cA}

		// Lookup resolves step 42 and advances cursor to 42, then hook parks cA so this call skips emission.
		s.confirmArmedPrompt()
		mu.Lock()
		if len(events) != 0 {
			mu.Unlock()
			t.Fatalf("expected parked prompt not to emit during interrupt, got %+v", events)
		}
		mu.Unlock()

		// Interrupt times out and restores cA; even though cursor is now 42, cancel verification retains anchor 42.
		s.mu.Lock()
		s.restoreConfirmsAfterInterruptAbortLocked()
		s.mu.Unlock()
		s.finishPrompt(json.RawMessage(`{"stopReason":"cancelled"}`), nil, 41, cA)

		mu.Lock()
		defer mu.Unlock()
		var gotAnchor string
		var sawCancel bool
		for _, ev := range events {
			if ev.Kind == provider.EventUserText && ev.Content == "parked-prompt" {
				var meta map[string]any
				_ = json.Unmarshal(ev.Meta, &meta)
				gotAnchor, _ = meta["parent_uuid"].(string)
			} else if ev.Kind == provider.EventCommandLifecycle {
				sawCancel = true
			}
		}
		if gotAnchor != "agy-step:42:h42" || sawCancel {
			t.Fatalf("gotAnchor=%q sawCancel=%v, want agy-step:42:h42 false", gotAnchor, sawCancel)
		}
	})
}

type hookedMonotonicFlavor struct {
	monotonicStepAnchorFlavor
	onResolved func()
}

func (f *hookedMonotonicFlavor) ResolvePromptStepAnchor(ctx context.Context, sessionID, content string, beforeToken any) string {
	anc := f.monotonicStepAnchorFlavor.ResolvePromptStepAnchor(ctx, sessionID, content, beforeToken)
	if anc != "" && f.onResolved != nil {
		fn := f.onResolved
		f.onResolved = nil
		fn()
	}
	return anc
}

type monotonicStep struct {
	idx    int
	text   string
	anchor string
}

type monotonicStepAnchorFlavor struct {
	DefaultFlavor
	mu      sync.Mutex
	steps   []monotonicStep
	lastIdx int
}

func (f *monotonicStepAnchorFlavor) CanVerifyPromptStep(sessionID string, beforeToken any) bool {
	_, ok := beforeToken.(int)
	return sessionID != "" && ok
}

func (f *monotonicStepAnchorFlavor) ResolvePromptStepAnchor(_ context.Context, _ string, content string, beforeToken any) string {
	sinceIdx, ok := beforeToken.(int)
	if !ok {
		return ""
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lastIdx > sinceIdx {
		sinceIdx = f.lastIdx
	}
	for _, st := range f.steps {
		if st.idx > sinceIdx && st.text == content {
			f.lastIdx = st.idx
			return st.anchor
		}
	}
	return ""
}

func TestSessionModeUpdatesViaConfigOptionAndStaleEchoReset(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var events []provider.ProviderEvent
	conn := newTestConn(t, nil)
	s := conn.newSession("thr-mode", DefaultFlavor{Kind: provider.Agy}, func(ev provider.ProviderEvent) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}, nil)
	s.runtimeMode = provider.RuntimeFullAccess
	s.interactionMode = provider.ModeChat
	s.currentModeID = "ask"
	s.availableModes = []SessionMode{
		{ID: "ask", Name: "Ask"},
		{ID: "auto", Name: "Auto"},
		{ID: "plan", Name: "Plan"},
	}

	if !s.SupportsInteractionMode(provider.ModePlan) {
		t.Fatal("SupportsInteractionMode(plan) = false, want true when plan mode is advertised")
	}
	noPlan := conn.newSession("thr-no-plan", DefaultFlavor{Kind: provider.Agy}, nil, nil)
	noPlan.runtimeMode = provider.RuntimeFullAccess
	noPlan.availableModes = []SessionMode{{ID: "ask", Name: "Ask"}, {ID: "auto", Name: "Auto"}}
	if noPlan.SupportsInteractionMode(provider.ModePlan) {
		t.Fatal("SupportsInteractionMode(plan) = true, want false when plan mode is not advertised")
	}

	// Model-only config_option_update with unchanged mode must not emit EventPermissionModeChanged.
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "config_option_update",
		ConfigOptions: []ConfigOption{
			{ID: "model", Category: "model", CurrentValue: "gemini-4-neon"},
			{ID: "mode", Category: "mode", CurrentValue: "ask"},
		},
	})
	mu.Lock()
	if len(events) != 0 {
		mu.Unlock()
		t.Fatalf("unchanged mode config_option_update emitted %+v, want none", events)
	}
	mu.Unlock()

	// Mode change carried via config_option_update updates interactionMode and emits EventPermissionModeChanged.
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "config_option_update",
		ConfigOptions: []ConfigOption{
			{ID: "model", Category: "model", CurrentValue: "gemini-4-neon"},
			{ID: "mode", Category: "mode", CurrentValue: "plan"},
		},
	})
	if _, im := s.Modes(); im != provider.ModePlan {
		t.Fatalf("Modes() interaction = %q, want plan", im)
	}
	mu.Lock()
	if len(events) != 1 || events[0].Kind != provider.EventPermissionModeChanged {
		mu.Unlock()
		t.Fatalf("config_option_update mode=plan events = %+v, want 1 EventPermissionModeChanged", events)
	}
	events = nil
	mu.Unlock()

	// Stale un-echoed lastRequestedModeID must be cleared when a different mode arrives so a
	// later spontaneous switch back to that mode is not dropped as an echo.
	s.mu.Lock()
	s.lastRequestedModeID = "plan"
	s.mu.Unlock()
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "current_mode_update",
		CurrentModeID: "auto",
	})
	if _, im := s.Modes(); im != provider.ModeChat {
		t.Fatalf("Modes() after auto = %q, want chat", im)
	}
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "current_mode_update",
		CurrentModeID: "plan",
	})
	if _, im := s.Modes(); im != provider.ModePlan {
		t.Fatalf("Modes() after spontaneous return to plan = %q, want plan", im)
	}
	mu.Lock()
	if len(events) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 EventPermissionModeChanged events (auto, then spontaneous plan), got %+v", events)
	}
	events = nil
	mu.Unlock()

	// If a server echoes a client-requested mode via config_option_update first and
	// then via current_mode_update, neither frame should emit EventPermissionModeChanged.
	s.mu.Lock()
	s.lastRequestedModeID = "ask"
	s.mu.Unlock()
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "config_option_update",
		ConfigOptions: []ConfigOption{
			{ID: "mode", Category: "mode", CurrentValue: "ask"},
		},
	})
	s.handleUpdate(SessionUpdate{
		SessionUpdate: "current_mode_update",
		CurrentModeID: "ask",
	})
	mu.Lock()
	if len(events) != 0 {
		mu.Unlock()
		t.Fatalf("echo pair (config_option_update then current_mode_update) emitted %+v, want none", events)
	}
	mu.Unlock()
}

func TestFailedOrCancelledToolCompleteDropsDiffAndPlan(t *testing.T) {
	t.Parallel()
	df := DefaultFlavor{}
	started := NormalizedToolStart{
		ToolName: "Edit",
		ItemType: "file_change",
	}

	for _, tc := range []struct {
		name       string
		status     string
		wantError  bool
		wantStatus string
	}{
		{name: "failed", status: "failed", wantError: true, wantStatus: "failed"},
		{name: "cancelled", status: "cancelled", wantError: false, wantStatus: "killed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comp := df.NormalizeToolComplete(&ToolCallUpdate{
				ToolCallID: "call-1",
				Name:       "edit_file",
				Kind:       "edit",
				Status:     tc.status,
				Content: []ToolContentItem{
					{Type: "diff", Path: "/repo/a.go", OldText: "old\n", NewText: "new\n"},
					{Type: "content", Content: &ContentBlock{Type: "text", Text: "target not found"}},
				},
			}, started)
			if comp.IsError != tc.wantError || comp.ItemStatus != tc.wantStatus {
				t.Fatalf("status=%q: got IsError=%v ItemStatus=%q, want IsError=%v ItemStatus=%q",
					tc.status, comp.IsError, comp.ItemStatus, tc.wantError, tc.wantStatus)
			}
			if comp.DiffPatch != "" || comp.DiffFilePath != "" || len(comp.DiffChanges) != 0 {
				t.Fatalf("status=%q: expected no diff fields, got patch=%q path=%q changes=%+v",
					tc.status, comp.DiffPatch, comp.DiffFilePath, comp.DiffChanges)
			}
			if comp.Content != "target not found" {
				t.Fatalf("status=%q: content = %q, want %q", tc.status, comp.Content, "target not found")
			}
		})
	}

	// BuildToolCompleteEvents must also refuse to emit EventDiff, EventProposedPlan,
	// or meta.item.changes when norm.DidNotApply() is true, even if a flavor populated them.
	for _, norm := range []NormalizedToolComplete{
		{
			ToolName:     "Edit",
			ItemType:     "file_change",
			IsError:      true,
			ItemStatus:   "failed",
			DiffPatch:    "--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n",
			DiffFilePath: "/repo/a.go",
			DiffChanges:  []FileDiffChange{{Path: "/repo/a.go", Kind: "update", Diff: "@@ -1 +1 @@\n-old\n+new"}},
			ProposedPlan: "# Plan",
		},
		{
			ToolName:     "Write",
			ItemType:     "file_change",
			ItemStatus:   "killed",
			DiffPatch:    "--- /dev/null\n+++ b/a.go\n@@ -0,0 +1 @@\n+new\n",
			DiffFilePath: "/repo/a.go",
			DiffChanges:  []FileDiffChange{{Path: "/repo/a.go", Kind: "add", Diff: "new\n"}},
			ProposedPlan: "# Plan",
		},
		{
			ToolName:     "Edit",
			ItemType:     "file_change",
			ItemStatus:   "declined",
			DiffPatch:    "--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n",
			DiffFilePath: "/repo/a.go",
			DiffChanges:  []FileDiffChange{{Path: "/repo/a.go", Kind: "update", Diff: "@@ -1 +1 @@\n-old\n+new"}},
		},
		// Standalone EventDiff path (DiffPatch without DiffChanges).
		{
			ToolName:     "Edit",
			ItemType:     "file_change",
			IsError:      true,
			ItemStatus:   "failed",
			DiffPatch:    "--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n",
			DiffFilePath: "/repo/a.go",
		},
	} {
		evts := BuildToolCompleteEvents("t1", "turn-1", "call-guard", norm, time.Now())
		if len(evts) != 1 || evts[0].Kind != provider.EventToolComplete {
			t.Fatalf("ItemStatus=%q IsError=%v: got events %+v, want single EventToolComplete", norm.ItemStatus, norm.IsError, evts)
		}
		var meta map[string]any
		if err := json.Unmarshal(evts[0].Meta, &meta); err != nil {
			t.Fatalf("unmarshal meta: %v", err)
		}
		if _, hasItem := meta["item"]; hasItem {
			t.Fatalf("ItemStatus=%q IsError=%v: unexpected meta.item on failed/cancelled completion: %s", norm.ItemStatus, norm.IsError, string(evts[0].Meta))
		}
	}

	// Control: completed DiffPatch-only completion still emits standalone EventDiff.
	okDiffEvts := BuildToolCompleteEvents("t1", "turn-1", "call-diff-ok", NormalizedToolComplete{
		ToolName:     "Edit",
		ItemType:     "file_change",
		ItemStatus:   "completed",
		DiffPatch:    "--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n",
		DiffFilePath: "/repo/a.go",
	}, time.Now())
	if len(okDiffEvts) != 2 || okDiffEvts[0].Kind != provider.EventDiff || okDiffEvts[1].Kind != provider.EventToolComplete {
		t.Fatalf("completed DiffPatch-only events = %+v, want [EventDiff, EventToolComplete]", okDiffEvts)
	}

	// Replay path: inline failed tool_call AND two-frame tool_call + tool_call_update (failed/declined)
	// must not emit EventDiff or item.changes.
	replayContent, err := json.Marshal([]ToolContentItem{
		{Type: "diff", Path: "/repo/a.go", OldText: "old\n", NewText: "new\n"},
		{Type: "content", Content: &ContentBlock{Type: "text", Text: "edit failed"}},
	})
	if err != nil {
		t.Fatalf("marshal replay content: %v", err)
	}
	replayed := ReplayUpdatesToEvents([]SessionUpdate{
		{
			SessionUpdate: "tool_call",
			ToolCallID:    "call-replay-fail",
			Name:          "edit_file",
			Kind:          "edit",
			Status:        "failed",
			Content:       replayContent,
		},
		{
			SessionUpdate: "tool_call",
			ToolCallID:    "call-replay-declined",
			Name:          "edit_file",
			Kind:          "edit",
			Status:        "in_progress",
		},
		{
			SessionUpdate: "tool_call_update",
			ToolCallID:    "call-replay-declined",
			Name:          "edit_file",
			Kind:          "edit",
			Status:        "declined",
			Content:       replayContent,
		},
	}, df)
	completedIDs := map[string]bool{}
	for _, evt := range replayed {
		if evt.Kind == provider.EventDiff || evt.Kind == provider.EventProposedPlan {
			t.Fatalf("replay emitted unexpected %s for failed/declined edit: %+v", evt.Kind, evt)
		}
		if evt.Kind == provider.EventToolComplete {
			completedIDs[evt.ItemID] = true
			var meta map[string]any
			if err := json.Unmarshal(evt.Meta, &meta); err != nil {
				t.Fatalf("unmarshal replay meta: %v", err)
			}
			if _, hasItem := meta["item"]; hasItem {
				t.Fatalf("replay meta for %s unexpectedly carried item.changes: %s", evt.ItemID, string(evt.Meta))
			}
		}
	}
	if !completedIDs["call-replay-fail"] || !completedIDs["call-replay-declined"] {
		t.Fatalf("replay missing completions: got %+v", completedIDs)
	}

	// Live handleUpdate path: inline terminal tool_call (failed) and tool_call_update (declined)
	// must complete cleanly without emitting EventDiff or item.changes.
	var liveMu sync.Mutex
	var liveEvents []provider.ProviderEvent
	liveSession := newTestConn(t, nil).newSession("t-live", df, func(ev provider.ProviderEvent) {
		liveMu.Lock()
		liveEvents = append(liveEvents, ev)
		liveMu.Unlock()
	}, nil)
	liveSession.activeTurnID = "turn-1"
	liveSession.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    "live-inline-fail",
		Name:          "edit_file",
		Kind:          "edit",
		Status:        "failed",
		Content:       replayContent,
	})
	liveSession.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call",
		ToolCallID:    "live-declined",
		Name:          "edit_file",
		Kind:          "edit",
		Status:        "in_progress",
	})
	liveSession.handleUpdate(SessionUpdate{
		SessionUpdate: "tool_call_update",
		ToolCallID:    "live-declined",
		Name:          "edit_file",
		Kind:          "edit",
		Status:        "declined",
		Content:       replayContent,
	})
	liveMu.Lock()
	capturedLive := append([]provider.ProviderEvent(nil), liveEvents...)
	liveMu.Unlock()
	liveCompleted := map[string]bool{}
	for _, evt := range capturedLive {
		if evt.Kind == provider.EventDiff || evt.Kind == provider.EventProposedPlan {
			t.Fatalf("live handleUpdate emitted unexpected %s: %+v", evt.Kind, evt)
		}
		if evt.Kind == provider.EventToolComplete {
			liveCompleted[evt.ItemID] = true
			var meta map[string]any
			if err := json.Unmarshal(evt.Meta, &meta); err != nil {
				t.Fatalf("unmarshal live meta: %v", err)
			}
			if _, hasItem := meta["item"]; hasItem {
				t.Fatalf("live meta for %s unexpectedly carried item.changes: %s", evt.ItemID, string(evt.Meta))
			}
		}
	}
	if !liveCompleted["live-inline-fail"] || !liveCompleted["live-declined"] {
		t.Fatalf("live handleUpdate missing completions: got %+v", liveCompleted)
	}
}

func TestReplayLoadRejectsMalformedOpenResult(t *testing.T) {
	t.Parallel()
	script := strings.Replace(standardFakeACPServer,
		`send({"jsonrpc": "2.0", "id": rpc_id, "result": {"sessionId": sid}})`,
		`send({"jsonrpc": "2.0", "id": rpc_id, "result": {"sessionId": 7}})`, 1)
	bin := writeFakeACPServer(t, script)
	conn, err := Dial(context.Background(), ConnConfig{Binary: bin, WorkDir: t.TempDir(), Reaper: procutiltest.Reaper(), ProviderName: "acp"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close connection: %v", err)
		}
	}()
	_, err = conn.ReplayLoad(context.Background(), SessionLoadParams{SessionID: "s1", CWD: t.TempDir()}, 100)
	if err == nil || !strings.Contains(err.Error(), "decode session/load result") {
		t.Fatalf("ReplayLoad error = %v", err)
	}
}
