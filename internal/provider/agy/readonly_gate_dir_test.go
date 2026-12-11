package agy

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agent-overflow/internal/provider/acp"
)

// A read-only session answers every permission request itself: an allowed
// native read with allow_once only, every other request with a refusal,
// structured questions included, so nothing reaches the person and no grant
// outlives the call.
func TestReadOnlyPermissionAnswersWithoutAsking(t *testing.T) {
	t.Parallel()
	f := aoSessionFlavor("")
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
	if cls := classify("mcp_ao-thread-tools_thread_reply", opts); cls.Action != acp.PermissionAutoAllow || cls.OptionID != "once" {
		t.Errorf("thread_reply: action=%v option=%q, want AutoAllow/once", cls.Action, cls.OptionID)
	}
	for _, name := range []string{
		"write_file", "edit_file", "run_command", "ask_question", "interaction_ask",
		"call_mcp_tool", "mcp_github_create_issue", "mcp_ao-workflow-tools_memory_add",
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

// A gate folder holds the gate's hooks, read-only on disk; removing it, or a
// sweep of the root, deletes it whole.
func TestReadOnlyGateFolderLifecycle(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "gates")
	exe := filepath.Join(t.TempDir(), "agent overflow")
	first, err := CreateReadOnlyGate(root, exe)
	if err != nil {
		t.Fatal(err)
	}
	second, err := CreateReadOnlyGate(root, exe)
	if err != nil {
		t.Fatal(err)
	}
	if first == second || filepath.Dir(first) != root || filepath.Dir(second) != root {
		t.Fatalf("gate folders %q and %q, want two under %q", first, second, root)
	}
	hooksPath := filepath.Join(first, ".agents", "hooks.json")
	hooks, err := os.ReadFile(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	want, err := ReadOnlyGateHooks(exe)
	if err != nil {
		t.Fatal(err)
	}
	if string(hooks) != string(want) || !strings.Contains(string(hooks), ReadOnlyGateSubcommand) {
		t.Fatalf("hooks.json = %s, want %s", hooks, want)
	}
	info, err := os.Stat(hooksPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o222 != 0 {
		t.Errorf("hooks.json mode %v is writable", info.Mode().Perm())
	}

	if err := RemoveReadOnlyGate(first); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(first); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("removed gate folder: stat err %v", err)
	}
	if err := RemoveReadOnlyGate(first); err != nil {
		t.Fatalf("removing a gone gate folder: %v", err)
	}
	if err := SweepReadOnlyGates(root); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("after the sweep: entries %v err %v", entries, err)
	}
	if err := SweepReadOnlyGates(filepath.Join(t.TempDir(), "never-made")); err != nil {
		t.Fatalf("sweeping a missing root: %v", err)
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

// A gate folder whose hooks cannot be written is removed.
func TestCreateReadOnlyGateLeavesNothingWhenItFails(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "gates")
	failing := func(string, []byte) error { return errors.New("disk full") }
	if dir, err := createReadOnlyGate(root, "/opt/ao/agent-overflow", failing); err == nil || dir != "" {
		t.Fatalf("createReadOnlyGate = %q, %v; want a failure", dir, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("after the failure: entries %v err %v", entries, err)
	}
}
