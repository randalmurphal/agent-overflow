package agy

import (
	"testing"

	"agent-overflow/internal/provider/acp"
)

// A read-only session answers every permission request itself: an allowed
// native read with allow_once only, every other request with a refusal,
// structured questions included, so nothing reaches the person and no grant
// outlives the call.
func TestReadOnlyPermissionAnswersWithoutAsking(t *testing.T) {
	t.Parallel()
	f := flavorWithServers("", []MCPServerName{
		NewMCPServerName("ao-thread-tools", "", true), NewMCPServerName("ao-workflow-tools", "", true),
	})
	f.ReadOnlyGate = true
	opts := []acp.PermissionOption{
		{OptionID: "always", Name: "Always allow", Kind: "allow_always"},
		{OptionID: "once", Name: "Allow", Kind: "allow_once"},
		{OptionID: "never", Name: "Never", Kind: "reject_always"},
		{OptionID: "no", Name: "Deny", Kind: "reject_once"},
	}
	classify := func(name string, options []acp.PermissionOption) acp.PermissionClassification {
		return f.ClassifyPermission("t1", "turn1", "req1", acp.RequestPermissionParams{
			ToolCall: acp.ToolCallUpdate{ToolCallID: "c1", Name: name, Kind: "other"},
			Options:  options,
		}, acp.PolicyDenyMutating)
	}
	if cls := classify("read_file", opts); cls.Action != acp.PermissionAutoAllow || cls.OptionID != "once" {
		t.Errorf("read_file: action=%v option=%q, want AutoAllow/once", cls.Action, cls.OptionID)
	}
	if cls := classify("read_file", opts[:1]); cls.Action != acp.PermissionAutoDeny {
		t.Errorf("read_file offered only allow_always: action=%v option=%q, want AutoDeny", cls.Action, cls.OptionID)
	}
	if cls := classify("mcp_ao-thread-tools-ro_thread_reply", opts); cls.Action != acp.PermissionAutoAllow || cls.OptionID != "once" {
		t.Errorf("thread_reply: action=%v option=%q, want AutoAllow/once", cls.Action, cls.OptionID)
	}
	for _, name := range []string{
		"write_file", "edit_file", "run_command", "ask_question", "interaction_ask",
		"call_mcp_tool", "mcp_github_create_issue", "mcp_ao-workflow-tools-ro_memory_add",
		"mcp_ao-thread-tools-ro-2_thread_reply", "mcp_ao-readonly-tools_grep",
		"mcp_read_file", "", "something_new",
	} {
		if cls := classify(name, opts); cls.Action != acp.PermissionAutoDeny || cls.OptionID != "no" {
			t.Errorf("%q: action=%v option=%q, want AutoDeny/no", name, cls.Action, cls.OptionID)
		}
	}
	if cls := classify("write_file", opts[:3]); cls.Action != acp.PermissionAutoDeny || cls.OptionID != "never" {
		t.Errorf("write_file without reject_once: action=%v option=%q, want AutoDeny/never", cls.Action, cls.OptionID)
	}
}

// A read-only session without the gate answers permission requests as
// before the gate existed: by the default policy.
func TestReadOnlyPermissionWithoutTheGateKeepsTheDefaultPolicy(t *testing.T) {
	t.Parallel()
	f := aoSessionFlavor("")
	for _, req := range []acp.RequestPermissionParams{
		{ToolCall: acp.ToolCallUpdate{ToolCallID: "c1", Name: "read_file", Kind: "read"}, Options: []acp.PermissionOption{{OptionID: "always", Kind: "allow_always"}}},
		{ToolCall: acp.ToolCallUpdate{ToolCallID: "c2", Name: "something_new", Kind: "read"}, Options: []acp.PermissionOption{{OptionID: "once", Kind: "allow_once"}, {OptionID: "no", Kind: "reject_once"}}},
	} {
		got := f.ClassifyPermission("t1", "turn1", "req1", req, acp.PolicyDenyMutating)
		want := f.DefaultFlavor.ClassifyPermission("t1", "turn1", "req1", req, acp.PolicyDenyMutating)
		if got.Action != want.Action || got.OptionID != want.OptionID {
			t.Errorf("%s without the gate: action=%v option=%q, want the default %v/%q", req.ToolCall.Name, got.Action, got.OptionID, want.Action, want.OptionID)
		}
	}
}

// The gate's denial is recognized only at the start of the raw output agy
// gives a denied call, and nothing else passes for it.
func TestReadOnlyGateDeniedRecognizesOnlyTheGatesDenial(t *testing.T) {
	t.Parallel()
	denial := "tool call denied by pre-tool hook: " + ReadOnlyVerdictFor("write_file").Reason
	if !ReadOnlyGateDenied(denial) {
		t.Fatalf("the gate's denial %q was not recognized", denial)
	}
	for _, out := range []string{
		"",
		"exit status 1",
		"\n" + denial,
		"tool call denied by pre-tool hook: some other hook",
		ReadOnlyVerdictFor("write_file").Reason,
		"wrote it. tool call denied by pre-tool hook: " + ReadOnlyVerdictFor("write_file").Reason,
	} {
		if ReadOnlyGateDenied(out) {
			t.Errorf("%q passed for the gate's denial", out)
		}
	}
}
