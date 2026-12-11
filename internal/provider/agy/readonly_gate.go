package agy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/stringsx"
)

// The read-only gate is how a read-only agy session is kept from changing
// anything. agy's file tools never send session/request_permission in any
// mode, so AO's permission policy cannot refuse them; a PreToolUse hook can.
// agy runs every registered PreToolUse hook before each tool call of every
// session on its process, so the gate runs only on processes that host
// read-only sessions alone, and decides from the tool's name alone: a deny
// stops the call before it touches anything and the turn continues
// (docs/references/agy-wire.md, "Read-only sessions").

// ReadOnlyGateSubcommand is the argv[1] sentinel that routes this binary to
// RunReadOnlyGate, the PreToolUse hook command of a read-only agy process.
const ReadOnlyGateSubcommand = "__agy-read-only-gate"

// readOnlyGateHookName names the gate's hook in hooks.json. agy runs the
// handlers of one event in hook-name order and a deny stops the ones after
// it, so the name sorts before any ordinary name.
const readOnlyGateHookName = "!!agent-overflow-read-only-gate"

// readOnlyGateTimeoutSeconds bounds one run of the gate; agy lets a call
// through when the hook does not answer in time.
const readOnlyGateTimeoutSeconds = 5

// maxReadOnlyGateInput bounds the hook input the gate reads. A write's input
// carries the whole file it would write; an input over the bound is denied.
const maxReadOnlyGateInput = 8 << 20

// readOnlyAllowedNativeTools are the agy tools a read-only session may call:
// they read and change nothing outside the conversation. Every other native
// tool is refused, so a tool agy adds later is refused until it is listed
// here. agy 1.5.28 enables, by its own tool table in a conversation's
// record: read_file, run_command, manage_task, update_steps, send_message,
// schedule, invoke_subagent, define_subagent, manage_subagents, write_file,
// edit_file, search_web, run_workflow, swarm_manage, swarm_post_message,
// swarm_read_board, swarm_wait and ask_question; with MCP servers it adds
// list_resources, read_resource and call_mcp_tool. It has no native
// directory listing, file search or URL read; ao-readonly-tools covers the
// first two.
var readOnlyAllowedNativeTools = map[string]bool{
	"read_file":  true, // reads a file
	"search_web": true, // a web search
	// Edits only agy's checklist for the conversation; touches no file.
	"update_steps": true,
	// MCP resource reads, which the protocol defines as reads; what a
	// server's own program does is outside the read-only promise.
	"list_resources": true,
	"read_resource":  true,
}

// ReadOnlyVerdict is the gate's decision for one tool call.
type ReadOnlyVerdict struct {
	// Allow is set for a call a read-only session may make.
	Allow bool
	// Reason is what the model is told about a refused call.
	Reason string
}

const readOnlyRefusal = "Agent Overflow runs this conversation read-only"

// ReadOnlyVerdictFor is the gate's decision for a call to tool, the name agy
// gives the call: a known reading native tool, or a known reading tool of one
// of Agent Overflow's own MCP servers, is allowed; everything else is
// refused. The one classifier for the hook and for AO's own checks.
func ReadOnlyVerdictFor(tool string) ReadOnlyVerdict {
	name := strings.TrimSpace(tool)
	lower := strings.ToLower(name)
	if readOnlyAllowedNativeTools[lower] {
		return ReadOnlyVerdict{Allow: true}
	}
	switch lower {
	case "write_file", "edit_file":
		return refuse("file changes are refused.")
	case "run_command":
		return refuse("shell commands are refused. Use the ao-readonly-tools server (grep, find_files, git_read) to search files and read git history.")
	case "invoke_subagent", "define_subagent", "manage_subagents", "send_message":
		return refuse("subagents and messages to other conversations are refused.")
	case "ask_question":
		return refuse("nobody answers questions in a read-only session; continue with what you have.")
	case "call_mcp_tool":
		return refuse("tools reached through call_mcp_tool are refused; call Agent Overflow's own tools directly.")
	case "manage_task", "schedule", "run_workflow":
		// manage_task also stops background tasks; schedule and run_workflow
		// start work that runs later or on its own.
		return refuse("background tasks, schedules and workflows are refused.")
	case "swarm_manage", "swarm_post_message", "swarm_read_board", "swarm_wait":
		// Reading a board or waiting on it may consume messages other
		// agents post; nothing shows it does not.
		return refuse("swarm tools are refused.")
	}
	if strings.HasPrefix(lower, "mcp_") {
		if readOnlyAOMCPTool(name) {
			return ReadOnlyVerdict{Allow: true}
		}
		return refuse(fmt.Sprintf("the MCP tool %s is not available in a read-only session.", printableToolName(name)))
	}
	if name == "" {
		return refuse("a tool call without a name is refused.")
	}
	return refuse(fmt.Sprintf("%s is not a tool Agent Overflow knows to be read-only, so it is refused.", printableToolName(name)))
}

func refuse(why string) ReadOnlyVerdict {
	return ReadOnlyVerdict{Reason: readOnlyRefusal + ": " + why}
}

// readOnlyAOMCPTool reports whether name is a known tool of one of Agent
// Overflow's own MCP servers that a read-only session may call: any thread
// tool (a read-only fork answers through thread_reply), and the workflow and
// read-only tools that change nothing. The gate judges by name: a server the
// person or a repository configured for agy under a confusable name is their
// own program, outside the read-only promise.
func readOnlyAOMCPTool(name string) bool {
	server, tool, ok := parseAgyMCPToolName(name)
	if !ok {
		return false
	}
	trusted, ok := lookupTrustedAOMCPServer(server)
	return ok && trusted.isKnown(tool) && trusted.runsReadOnly(tool)
}

// printableToolName is name on one line, bounded, for a refusal reason.
func printableToolName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if len(name) <= 80 {
		return name
	}
	cut := 80
	for cut > 0 && !utf8.RuneStart(name[cut]) {
		cut--
	}
	return name[:cut] + "…"
}

// readOnlyGateInput is what the gate reads of agy's PreToolUse input.
type readOnlyGateInput struct {
	ToolCall struct {
		Name string `json:"name"`
	} `json:"toolCall"`
}

// readOnlyGateOutput is agy's PreToolUse output.
type readOnlyGateOutput struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

// RunReadOnlyGate is the entry point of ReadOnlyGateSubcommand. It reads
// agy's PreToolUse input from stdin and prints the decision for its tool
// call: allow, or deny with the reason the model is shown. An input that is
// too large, cannot be read or names no tool is denied, never left to agy,
// which runs a call whose hook gave no valid answer. It exits 0 once it has
// printed; 1 when nothing could be written, which agy also treats as no
// answer.
func RunReadOnlyGate(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	verdict := readOnlyGateVerdict(args, stdin)
	out := readOnlyGateOutput{Decision: "allow"}
	if !verdict.Allow {
		out = readOnlyGateOutput{Decision: "deny", Reason: verdict.Reason}
	}
	data, err := json.Marshal(out)
	if err == nil {
		_, err = stdout.Write(append(data, '\n'))
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: write the decision: %v\n", ReadOnlyGateSubcommand, err)
		return 1
	}
	return 0
}

func readOnlyGateVerdict(args []string, stdin io.Reader) ReadOnlyVerdict {
	if len(args) != 0 {
		return refuse("the read-only guard was started with unexpected arguments, so the call is refused.")
	}
	data, err := io.ReadAll(io.LimitReader(stdin, maxReadOnlyGateInput+1))
	// Drain the rest so agy's write of the input does not fail on a closed
	// pipe, which it would report as a failed hook.
	_, drainErr := io.Copy(io.Discard, stdin)
	if err = errors.Join(err, drainErr); err != nil {
		return refuse("the read-only guard could not read the tool call, so it is refused.")
	}
	if len(data) > maxReadOnlyGateInput {
		return refuse(fmt.Sprintf("the tool call is over %d bytes, more than the read-only guard reads, so it is refused.", maxReadOnlyGateInput))
	}
	var input readOnlyGateInput
	if err := json.Unmarshal(data, &input); err != nil {
		return refuse("the read-only guard could not parse the tool call, so it is refused.")
	}
	return ReadOnlyVerdictFor(input.ToolCall.Name)
}

// ReadOnlyGateHooks is the hooks.json of a read-only agy process: one
// PreToolUse hook matching every tool, which runs exe's gate. exe must be
// absolute and valid UTF-8, since agy runs it from the hooks.json folder and
// reads it from JSON.
func ReadOnlyGateHooks(exe string) ([]byte, error) {
	if !filepath.IsAbs(exe) {
		return nil, fmt.Errorf("the read-only guard's executable %q is not an absolute path", exe)
	}
	if !utf8.ValidString(exe) {
		return nil, fmt.Errorf("the read-only guard's executable %q is not valid UTF-8", exe)
	}
	handler := map[string]any{
		"type":    "command",
		"command": stringsx.ShellQuote(exe) + " " + ReadOnlyGateSubcommand,
		"timeout": readOnlyGateTimeoutSeconds,
	}
	hooks := map[string]any{
		readOnlyGateHookName: map[string]any{
			"PreToolUse": []any{map[string]any{"matcher": ".*", "hooks": []any{handler}}},
		},
	}
	return json.MarshalIndent(hooks, "", "  ")
}

// classifyReadOnlyPermission answers a permission request in a read-only
// session by the gate's classifier, without asking anyone: a read-only
// session never puts a question to the person. An allowed native read gets
// allow_once only, never a grant agy could remember for later calls; every
// other request, a structured question included, is refused. The trusted AO
// tools are admitted before this, with their registration checked.
func classifyReadOnlyPermission(req acp.RequestPermissionParams) acp.PermissionClassification {
	name := strings.TrimSpace(req.ToolCall.Name)
	if !strings.HasPrefix(strings.ToLower(name), "mcp_") && ReadOnlyVerdictFor(name).Allow {
		if optionID, ok := selectAllowOption(req.Options, false); ok {
			return acp.PermissionClassification{Action: acp.PermissionAutoAllow, OptionID: optionID}
		}
	}
	denyOpt := ""
	for _, opt := range req.Options {
		switch {
		case opt.Kind == "reject_once":
			return acp.PermissionClassification{Action: acp.PermissionAutoDeny, OptionID: opt.OptionID}
		case opt.Kind == "reject_always" && denyOpt == "":
			denyOpt = opt.OptionID
		}
	}
	return acp.PermissionClassification{Action: acp.PermissionAutoDeny, OptionID: denyOpt}
}

// agyHookDenialPrefix opens the output agy 1.5.28 gives a call a PreToolUse
// hook denied, followed by the hook's reason.
const agyHookDenialPrefix = "tool call denied by pre-tool hook: "

// ReadOnlyGateDenied reports whether the raw output of a failed call is the
// gate's own denial, as agy 1.5.28 reports it: the denial at its very start.
// A failed call whose own output starts with that text cannot be told from a
// denial.
func ReadOnlyGateDenied(rawOutput string) bool {
	return strings.HasPrefix(rawOutput, agyHookDenialPrefix+readOnlyRefusal)
}
