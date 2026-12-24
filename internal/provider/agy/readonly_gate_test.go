package agy

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestReadOnlyVerdictAllowsOnlyKnownReads pins the read-only classifier: the
// reading native tools and the reading tools of AO's own servers are
// allowed; every native tool that writes, runs a command, delegates or asks,
// every other MCP tool, and every name it does not know are refused.
func TestReadOnlyVerdictAllowsOnlyKnownReads(t *testing.T) {
	t.Parallel()
	allowed := []string{
		"read_file",
		"search_web",
		"update_steps",
		"list_resources",
		"read_resource",
		"READ_FILE",
		"mcp_ao-thread-tools-ro_thread_reply",
		"mcp_ao-thread-tools-lpa-ro-2_thread_reply",
		"mcp_ao_thread_tools_ro_thread_show",
		"mcp__ao-thread-tools-ro__thread_send",
		"mcp_ao-workflow-tools-ro_run_status",
		"mcp_ao-workflow-tools-ro-3_memory_list",
		"mcp_ao-readonly-tools_grep",
		"mcp_ao-readonly-tools_git_read",
	}
	for _, tool := range allowed {
		if v := ReadOnlyVerdictFor(tool); !v.Allow {
			t.Errorf("%s refused: %s", tool, v.Reason)
		}
	}
	refused := []string{
		"write_file",
		"Edit_File",
		"run_command",
		"invoke_subagent",
		"define_subagent",
		"manage_subagents",
		"send_message",
		"ask_question",
		"call_mcp_tool",
		"schedule",
		"run_workflow",
		"manage_task",
		"generate_image",
		"swarm_manage",
		"swarm_post_message",
		"swarm_read_board",
		"swarm_wait",
		"view_file",
		"list_dir",
		"",
		"mcp_ao-workflow-tools-ro_memory_add",
		"mcp_ao-workflow-tools-ro_run_start",
		"mcp_ao-workflow-tools-ro_workflow_new",
		"mcp_ao-workflow-tools-ro_not_a_tool",
		"mcp_ao-thread-tools-ro_not_a_tool",
		"mcp_ao-browser-tools-ro_browser_open",
		"mcp_ao-remote-tools-ro_remote_run",
		// Not a name AO gives a server on a read-only process.
		"mcp_ao-thread-tools_thread_reply",
		"mcp_ao-thread-tools-2_thread_reply",
		"mcp_ao-thread-tools-x-ro_thread_reply",
		"mcp_ao-thread-tools-ro-1_thread_reply",
		"mcp_ao-thread-tools-ro_997288b7_thread_reply",
		"mcp_ao-readonly-tools-ro_grep",
		"mcp_github_create_issue",
		"mcp_",
	}
	for _, tool := range refused {
		v := ReadOnlyVerdictFor(tool)
		if v.Allow {
			t.Errorf("%q allowed", tool)
			continue
		}
		if !strings.HasPrefix(v.Reason, readOnlyRefusal) {
			t.Errorf("%q refused without the read-only reason: %q", tool, v.Reason)
		}
	}
}

// TestReadOnlyVerdictPointsShellAtTheReadOnlyTools pins the shell refusal's
// pointer to the tools that replace it.
func TestReadOnlyVerdictPointsShellAtTheReadOnlyTools(t *testing.T) {
	t.Parallel()
	if reason := ReadOnlyVerdictFor("run_command").Reason; !strings.Contains(reason, "ao-readonly-tools") {
		t.Fatalf("shell refusal %q does not name ao-readonly-tools", reason)
	}
}

func runGate(t *testing.T, args []string, input string) readOnlyGateOutput {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := RunReadOnlyGate(args, strings.NewReader(input), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	var out readOnlyGateOutput
	decoder := json.NewDecoder(&stdout)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil {
		t.Fatalf("output %q is not a PreToolUse decision: %v", stdout.String(), err)
	}
	return out
}

// TestRunReadOnlyGateAnswersEveryInput pins the hook command: it prints a
// valid decision for every input, and denies what it cannot read, parse or
// bound, since agy runs a call whose hook gave no valid answer.
func TestRunReadOnlyGateAnswersEveryInput(t *testing.T) {
	t.Parallel()
	write := `{"conversationId":"c","hookEventName":"PreToolUse","toolCall":{"id":"t","name":"write_file","args":{"Path":"/tmp/x","Content":"x"}}}`
	if out := runGate(t, nil, write); out.Decision != "deny" || out.Reason == "" {
		t.Fatalf("write_file: %+v", out)
	}
	read := `{"toolCall":{"name":"read_file","args":{"Path":"/tmp/x"}}}`
	if out := runGate(t, nil, read); out.Decision != "allow" || out.Reason != "" {
		t.Fatalf("read_file: %+v", out)
	}
	huge := `{"toolCall":{"name":"read_file","args":{"Content":"` + strings.Repeat("x", maxReadOnlyGateInput) + `"}}}`
	if out := runGate(t, nil, huge); out.Decision != "deny" {
		t.Fatalf("oversized input: %+v", out)
	}
	for _, bad := range []string{"", "not json", `{"toolCall":{}}`, `[]`} {
		if out := runGate(t, nil, bad); out.Decision != "deny" {
			t.Fatalf("input %q: %+v", bad, out)
		}
	}
	if out := runGate(t, []string{"extra"}, read); out.Decision != "deny" {
		t.Fatalf("unexpected arguments: %+v", out)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

// TestRunReadOnlyGateFailsWhenItCannotAnswer pins exit 1 for a decision
// that could not be written.
func TestRunReadOnlyGateFailsWhenItCannotAnswer(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	if code := RunReadOnlyGate(nil, strings.NewReader(`{"toolCall":{"name":"read_file"}}`), failingWriter{}, &stderr); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
}

// TestReadOnlyGateHookRegistersOneFirstPreToolUseHook pins the gate's
// hooks.json: one PreToolUse hook over every tool running the gate, named to
// sort before ordinary hook names, and an executable that must be absolute.
func TestReadOnlyGateHookRegistersOneFirstPreToolUseHook(t *testing.T) {
	t.Parallel()
	exe := filepath.Join(t.TempDir(), "agent overflow")
	data := readOnlyGateHooksFile(t, exe)
	var doc map[string]struct {
		PreToolUse []struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	gate, ok := doc[readOnlyGateHookName]
	if len(doc) != 1 || !ok || len(gate.PreToolUse) != 1 || len(gate.PreToolUse[0].Hooks) != 1 {
		t.Fatalf("hooks.json = %s", data)
	}
	group := gate.PreToolUse[0]
	handler := group.Hooks[0]
	if group.Matcher != ".*" || handler.Type != "command" || handler.Timeout != readOnlyGateTimeoutSeconds ||
		handler.Command != "'"+exe+"' "+ReadOnlyGateSubcommand {
		t.Fatalf("hooks.json = %s", data)
	}
	if readOnlyGateHookName >= "0" || readOnlyGateHookName >= "A" || readOnlyGateHookName >= "a" {
		t.Fatalf("hook name %q does not sort before ordinary names", readOnlyGateHookName)
	}
	if _, err := ReadOnlyGateHook("relative/exe"); err == nil {
		t.Fatal("a relative executable was accepted")
	}
}

// TestReadOnlyGateHookCommandRunsTheGateThroughAShell runs the command
// string from hooks.json through /bin/sh, as agy runs a command hook, with
// this test binary as the gate executable at a path holding a space and a
// single quote. The shell must reach the gate, and the gate must deny
// write_file and allow read_file on stdout.
func TestReadOnlyGateHookCommandRunsTheGateThroughAShell(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "it's agent overflow")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "agent overflow")
	if err := os.Symlink(self, exe); err != nil {
		t.Fatal(err)
	}
	data := readOnlyGateHooksFile(t, exe)
	var doc map[string]struct {
		PreToolUse []struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	command := doc[readOnlyGateHookName].PreToolUse[0].Hooks[0].Command
	for _, tc := range []struct {
		tool, decision, reason string
	}{
		{"write_file", "deny", ReadOnlyVerdictFor("write_file").Reason},
		{"read_file", "allow", ""},
	} {
		input := `{"conversationId":"c","hookEventName":"PreToolUse","toolCall":{"id":"t","name":"` + tc.tool + `","args":{"Path":"/tmp/x"}}}`
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", command)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(input)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: sh -c %q: %v: %s", tc.tool, command, err, stderr.Bytes())
		}
		var out readOnlyGateOutput
		if err := json.Unmarshal(stdout, &out); err != nil {
			t.Fatalf("%s: stdout %q: %v", tc.tool, stdout, err)
		}
		if out.Decision != tc.decision || out.Reason != tc.reason {
			t.Fatalf("%s: got %+v, want decision %q reason %q", tc.tool, out, tc.decision, tc.reason)
		}
	}
}

// readOnlyGateHooksFile is the hooks.json of a process whose only handler
// is exe's gate.
func readOnlyGateHooksFile(t *testing.T, exe string) []byte {
	t.Helper()
	gate, err := ReadOnlyGateHook(exe)
	if err != nil {
		t.Fatal(err)
	}
	data, err := HooksFile([]HookHandler{gate})
	if err != nil {
		t.Fatal(err)
	}
	return data
}
