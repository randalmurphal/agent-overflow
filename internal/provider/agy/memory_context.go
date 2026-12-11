package agy

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"runtime/debug"
	"time"
	"unicode/utf8"

	"agent-overflow/internal/memory"
	"agent-overflow/internal/stringsx"
)

// The memory hook delivers a thread's memory to its agy session. agy runs
// it before every model call of every session on the process
// (PreInvocation), and adds each system message it prints to the
// conversation before the call. Each run delivers what the session's
// records say it lacks, as the Claude and Codex hook does at a prompt
// (memory.DeliverToSession): every part whole the first time, then only
// what changed, nothing when nothing did. agy parses the output strictly
// and runs the call without it when the hook fails, so every run prints a
// payload agy takes, or fails.

// MemoryContextSubcommand is the argv[1] sentinel that routes this binary
// to RunMemoryContext, the PreInvocation hook command of an agy process.
const MemoryContextSubcommand = "__agy-memory-context"

// memoryContextHookName names the memory hook in hooks.json.
const memoryContextHookName = "agent-overflow-memory"

// memoryContextTimeoutSeconds bounds one run of the memory hook, as the
// Claude memory hook's is bounded; agy makes the call without it when the
// hook does not answer in time.
const memoryContextTimeoutSeconds = 60

// maxPreInvocationInput bounds the hook input the memory hook reads. The
// input carries the user's last prompt, so the bound is generous.
const maxPreInvocationInput = 8 << 20

// noInjection is the output that adds nothing to the conversation.
const noInjection = "{}\n"

// MemoryContextHook is the memory hook's handler in an agy process's
// hooks.json: a PreInvocation hook that runs exe's memory hook with the
// app's config directory. configDir must be absolute and valid UTF-8, as
// exe must be (HookCommand).
func MemoryContextHook(exe, configDir string) (HookHandler, error) {
	if !filepath.IsAbs(configDir) || !utf8.ValidString(configDir) {
		return HookHandler{}, fmt.Errorf("the config directory %q is not an absolute UTF-8 path", configDir)
	}
	command, err := HookCommand(exe, MemoryContextSubcommand)
	if err != nil {
		return HookHandler{}, err
	}
	return HookHandler{
		Name:    memoryContextHookName,
		Event:   "PreInvocation",
		Command: command + " " + stringsx.ShellQuote(configDir),
		Timeout: memoryContextTimeoutSeconds,
	}, nil
}

// preInvocationInput is what the memory hook reads of agy's PreInvocation
// input: the conversation the call is for, the conversation its subagent
// tree started from, the conversation's artifact folder, from which its
// history's database is found, and the history position the call's first
// new step takes.
type preInvocationInput struct {
	ConversationID        string `json:"conversationId"`
	RootConversationID    string `json:"rootConversationId"`
	ArtifactDirectoryPath string `json:"artifactDirectoryPath"`
	InitialNumSteps       *int   `json:"initialNumSteps"`
}

// preInvocationOutput is the PreInvocation output agy 1.5.28 reads: steps
// it adds to the conversation before the call.
type preInvocationOutput struct {
	InjectSteps []injectStep `json:"injectSteps"`
}

type injectStep struct {
	SystemMessage systemMessage `json:"systemMessage"`
}

type systemMessage struct {
	SystemMessage string `json:"systemMessage"`
}

// RunMemoryContext is the entry point of MemoryContextSubcommand. Its one
// argument is the app's config directory. It finds the thread of the
// input's conversation in the memory sessions index and prints one system
// message per part of the thread's memory that has something to send
// (memoryBaseline says which go whole), then records what it printed. A
// conversation the index does not hold, a subagent's, or an input that
// names none prints {}. A refused argument, a plan that cannot be read, a
// report stderr refuses or a panic exits 1 with nothing on stdout, which
// agy takes as a hook that did not answer.
func RunMemoryContext(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runMemoryContextAt(args, stdin, stdout, stderr, time.Now())
}

// runMemoryContextAt is RunMemoryContext at the time now.
func runMemoryContextAt(args []string, stdin io.Reader, stdout, stderr io.Writer, now time.Time) (code int) {
	report := memory.NewHookReport(stderr, MemoryContextSubcommand)
	defer func() {
		if recovered := recover(); recovered != nil {
			report.Printf("%v\n%s", recovered, debug.Stack())
			code = 1
		}
		if report.Err() != nil {
			code = 1
		}
	}()
	data, inputErr := io.ReadAll(io.LimitReader(stdin, maxPreInvocationInput))
	if _, err := io.Copy(io.Discard, stdin); err != nil && inputErr == nil {
		inputErr = err
	}
	if len(args) != 1 || !filepath.IsAbs(args[0]) {
		report.Printf("want the absolute config directory, got %q\n", args)
		return 1
	}
	configDir := args[0]
	none := func() int {
		if _, err := io.WriteString(stdout, noInjection); err != nil {
			report.Printf("write the output: %v\n", err)
			return 1
		}
		return 0
	}
	if inputErr != nil {
		report.Printf("read the hook input: %v\n", inputErr)
		return none()
	}
	var input preInvocationInput
	if err := json.Unmarshal(data, &input); err != nil {
		report.Printf("the hook input names no conversation: %v\n", err)
		return none()
	}
	// A subagent's conversation never received the thread's memory, and
	// the index holds only the thread's own session.
	if input.ConversationID == "" || (input.RootConversationID != "" && input.RootConversationID != input.ConversationID) {
		return none()
	}
	entry, ok, err := ReadMemorySession(MemorySessionsRoot(configDir), input.ConversationID)
	if err != nil {
		report.Printf("%v\n", err)
		return none()
	}
	if !ok {
		return none()
	}
	planFile, err := memory.PlanFile(configDir, entry.ThreadID)
	if err != nil {
		report.Printf("%v\n", err)
		return none()
	}
	session, err := memory.OpenSession(planFile, entry.SessionID, report)
	if err != nil {
		report.Printf("%v\n", err)
		return 1
	}
	whole, step := memoryBaseline(session, input, report)
	delivery := session.Deliver(now, memory.DeliveryOptions{Whole: whole, MaxBytes: maxMemoryMessageBytes})
	if report.Err() != nil {
		return 1
	}
	next := memoryDeliveryState{CheckedThrough: step}
	if len(delivery.Parts) > 0 {
		next.Pending = &pendingDelivery{Step: step, Stamp: delivery.Stamp}
	}
	var out preInvocationOutput
	for _, part := range delivery.Parts {
		out.InjectSteps = append(out.InjectSteps, injectStep{SystemMessage: systemMessage{SystemMessage: part.Text}})
		next.Pending.Parts = append(next.Pending.Parts, part.Part)
	}
	encoded := []byte(noInjection)
	if len(out.InjectSteps) > 0 {
		if encoded, err = json.Marshal(out); err != nil {
			report.Printf("encode the output: %v\n", err)
			return 1
		}
		encoded = append(encoded, '\n')
	}
	if _, err := stdout.Write(encoded); err != nil {
		report.Printf("write the output: %v\n", err)
		return 1
	}
	delivery.Record()
	writeMemoryDeliveryState(session, next, step >= 0, report)
	return 0
}
