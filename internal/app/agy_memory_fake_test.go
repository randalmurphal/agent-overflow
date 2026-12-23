package app

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil/mockexec"
)

// fakeAgyMemorySubcommand routes this test binary to runFakeAgyMemory, an
// agy that runs the PreInvocation hooks of the hooks.json files its
// sessions register before each reply, as agy 1.5.28 does
// (docs/references/agy-wire.md, "Memory"):
//
//   - hooks.json comes from every folder a session opened in, reread at
//     each call; a file of the wrong shape is skipped whole;
//   - each handler runs through /bin/sh in its folder with the call's input,
//     in hook-name order; a run that fails or prints anything but a strict
//     PreInvocation payload adds nothing;
//   - the history is a steps table in <appData>/conversations/<id>.db
//     beside the artifact folder <appData>/brain/<id>; each injected system
//     message is a type 101 step at the call's initialNumSteps on.
//
// A prompt holding "please compact" stores a checkpoint step instead of a
// call; "please drop" makes the call but stores none of its system
// messages; "please subagent" also runs the hooks for a subagent's
// conversation and for one nobody indexed; "please die" ends the process
// before the call; "please hide" names an artifact folder the hook cannot
// find the history from. Every call is a line in
// <state>/calls.jsonl, every session open a line in <state>/opens.jsonl.
// After each reply, before the prompt's response, it runs the Stop
// handlers as agy 1.5.29 does (agy-wire.md, "Stop hook") and records what
// they printed as a line in <state>/stops.jsonl; it does not act on a
// block. A prompt holding "please launch a subagent" or "please launch a
// daemon" first starts that background work as agy 1.5.32 does, waits for
// the test to write the FIFO <state>/gate, and ends with a Stop whose
// fullyIdle is false; the reply
// is then the wake within the same prompt, as agy 1.5.32 runs it. A
// prompt holding "skip the last check" ends with no Stop after its reply. A
// prompt holding "end quietly" gets a reply that ends with the quiet tag and
// no newline, sent in the same moment as the Stop.
const fakeAgyMemorySubcommand = "__fake-agy-memory"

// fakeAgyCall is one hook call the fake made.
type fakeAgyCall struct {
	Conversation string   `json:"conversation"`
	Session      string   `json:"session"`
	Prompt       string   `json:"prompt"`
	Messages     []string `json:"messages"`
	Failures     []string `json:"failures,omitempty"`
	// Hooks are the commands of the handlers the call ran.
	Hooks []string `json:"hooks,omitempty"`
}

// fakeAgyOpen is one session the fake opened.
type fakeAgyOpen struct {
	Method  string `json:"method"`
	Session string `json:"session"`
	CWD     string `json:"cwd"`
	Append  string `json:"append"`
}

// writeFakeAgyMemoryBinary is an agy binary path that runs the fake with its
// state in a new folder, which it returns too.
func writeFakeAgyMemoryBinary(t *testing.T) (binary, state string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	state = t.TempDir()
	binary = filepath.Join(t.TempDir(), "agy")
	mockexec.Write(t, binary, "#!/bin/sh\nexec "+stringsx.ShellQuote(self)+" "+fakeAgyMemorySubcommand+" "+stringsx.ShellQuote(state)+` "$@"`+"\n")
	return binary, state
}

// readFakeAgyLines decodes every line of the fake's log name, read once the
// fake has finished writing it: a line without its newline fails the test.
func readFakeAgyLines[T any](t *testing.T, state, name string) []T {
	t.Helper()
	lines, partial := decodeFakeAgyLines[T](t, state, name)
	if partial != "" {
		t.Fatalf("%s ends in a line without its newline: %q", name, partial)
	}
	return lines
}

// pollFakeAgyLines decodes the lines the fake has finished writing to its
// log name, for a poll that runs while the fake may be writing the next
// one. The fake writes each line with its newline in one write, so a line
// without its newline is still being written.
func pollFakeAgyLines[T any](t *testing.T, state, name string) []T {
	t.Helper()
	lines, _ := decodeFakeAgyLines[T](t, state, name)
	return lines
}

// decodeFakeAgyLines decodes each newline-terminated line of the fake's log
// name and returns the text after the last newline as partial.
func decodeFakeAgyLines[T any](t *testing.T, state, name string) (lines []T, partial string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(state, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ""
	}
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	end := strings.LastIndexByte(text, '\n')
	if end < 0 {
		return nil, text
	}
	for line := range strings.SplitSeq(text[:end], "\n") {
		var v T
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatalf("%s line %q: %v", name, line, err)
		}
		lines = append(lines, v)
	}
	return lines, text[end+1:]
}

type fakeAgy struct {
	state   string
	out     *json.Encoder
	pid     int
	n       int
	folders []string
	dbs     map[string]*sql.DB
	logMu   sync.Mutex
}

// runFakeAgyMemory is the fake's entry point: args are the state folder and
// agy's own arguments.
func runFakeAgyMemory(args []string) int {
	if len(args) < 2 || args[1] != "acp" {
		return 0
	}
	f := &fakeAgy{state: args[0], out: json.NewEncoder(os.Stdout), pid: os.Getpid(), dbs: map[string]*sql.DB{}}
	defer func() {
		for _, db := range f.dbs {
			_ = db.Close()
		}
	}()
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1<<20), 64<<20)
	for scanner.Scan() {
		if err := f.handle(scanner.Bytes()); err != nil {
			fmt.Fprintf(os.Stderr, "fake agy: %v\n", err)
			return 1
		}
	}
	return 0
}

func (f *fakeAgy) result(id json.RawMessage, result any) error {
	return f.out.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

// log appends v to the log name as one line. The line and its newline go
// in one write, and the newline is what pollFakeAgyLines reads as the line
// being complete.
func (f *fakeAgy) log(name string, v any) error {
	f.logMu.Lock()
	defer f.logMu.Unlock()
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(f.state, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(data, '\n'))
	return errors.Join(err, file.Close())
}

func fakeAgyConfigOptions() []map[string]any {
	return []map[string]any{
		{"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": "gemini-3.1-pro-high",
			"options": []map[string]any{{"value": "gemini-3.1-pro-high", "name": "Gemini 3.1 Pro (High)"}}},
		{"id": "thought_level", "name": "Thought Level", "category": "thought_level", "type": "select", "currentValue": "high",
			"options": []map[string]any{{"value": "high", "name": "High"}}},
	}
}

func (f *fakeAgy) handle(line []byte) error {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
			CWD       string `json:"cwd"`
			Prompt    []struct {
				Text string `json:"text"`
			} `json:"prompt"`
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append string `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal(line, &msg); err != nil {
		return err
	}
	if len(msg.ID) == 0 || msg.Method == "" {
		return nil
	}
	p := msg.Params
	switch msg.Method {
	case "initialize":
		return f.result(msg.ID, map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "antigravity-mock", "version": "1.5.28"},
			"agentCapabilities": map[string]any{"loadSession": true, "sessionCapabilities": map[string]any{"list": map[string]any{}, "resume": map[string]any{}, "close": map[string]any{}}}})
	case "session/new", "session/resume":
		id := p.SessionID
		if msg.Method == "session/new" {
			f.n++
			id = fmt.Sprintf("agy-memory-%d-%d", f.pid, f.n)
		}
		if _, err := os.Stat(filepath.Join(p.CWD, ".agents", "hooks.json")); err == nil {
			f.folders = append(f.folders, p.CWD)
		}
		if err := f.log("opens.jsonl", fakeAgyOpen{Method: msg.Method, Session: id, CWD: p.CWD, Append: p.Meta.Antigravity.SystemPrompt.Append}); err != nil {
			return err
		}
		return f.result(msg.ID, map[string]any{"sessionId": id, "configOptions": fakeAgyConfigOptions(),
			"modes": map[string]any{"currentModeId": "auto", "availableModes": []map[string]any{{"id": "auto", "name": "Auto"}}}})
	case "session/set_config_option":
		return f.result(msg.ID, map[string]any{"configOptions": fakeAgyConfigOptions()})
	case "session/prompt":
		var text []string
		for _, block := range p.Prompt {
			text = append(text, block.Text)
		}
		if err := f.prompt(p.SessionID, strings.Join(text, "\n")); err != nil {
			return err
		}
		if err := f.launch(p.SessionID, strings.Join(text, "\n")); err != nil {
			return err
		}
		reply := "Reply from " + p.SessionID
		if strings.Contains(strings.Join(text, "\n"), "end quietly") {
			reply += "\n<ao:quiet/>"
		}
		if err := f.out.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": p.SessionID,
			"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": reply}}}}); err != nil {
			return err
		}
		if !strings.Contains(strings.Join(text, "\n"), "skip the last check") {
			if err := f.stop(p.SessionID, strings.Join(text, "\n"), true); err != nil {
				return err
			}
		}
		return f.result(msg.ID, map[string]any{"stopReason": "end_turn"})
	default:
		return f.result(msg.ID, map[string]any{})
	}
}

// history is session's conversation database, made on first use.
func (f *fakeAgy) history(session string) (*sql.DB, error) {
	if db := f.dbs[session]; db != nil {
		return db, nil
	}
	appData := filepath.Join(f.state, "appData")
	for _, dir := range []string{filepath.Join(appData, "brain", session), filepath.Join(appData, "conversations")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(appData, "conversations", session+".db"))
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS steps (idx INTEGER PRIMARY KEY, step_type INTEGER, error_details BLOB, step_payload BLOB)`); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	f.dbs[session] = db
	return db, nil
}

func fakeAgyNext(db *sql.DB) (int, error) {
	var n int
	err := db.QueryRow(`SELECT COUNT(*) FROM steps`).Scan(&n)
	return n, err
}

func fakeAgyAdd(db *sql.DB, stepType int, payload string) error {
	n, err := fakeAgyNext(db)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`, n, stepType, []byte(payload))
	return err
}

// prompt is one prompt of session: its user step, then a checkpoint or one
// model call with the hooks run before it.
func (f *fakeAgy) prompt(session, text string) error {
	db, err := f.history(session)
	if err != nil {
		return err
	}
	if err := fakeAgyAdd(db, 14, text); err != nil {
		return err
	}
	if strings.Contains(text, "please compact") {
		return fakeAgyAdd(db, 23, "summary")
	}
	if strings.Contains(text, "please die") {
		os.Exit(3)
	}
	if strings.Contains(text, "please subagent") {
		for _, conversation := range []string{session + "-subagent", "agy-memory-unknown"} {
			sub, err := f.history(conversation)
			if err != nil {
				return err
			}
			if _, err := f.invoke(conversation, session, sub, text); err != nil {
				return err
			}
		}
	}
	messages, err := f.invoke(session, session, db, text)
	if err != nil {
		return err
	}
	if !strings.Contains(text, "please drop") {
		for _, message := range messages {
			if err := fakeAgyAdd(db, 101, message); err != nil {
				return err
			}
		}
	}
	return fakeAgyAdd(db, 15, "response")
}

// fakeAgyHandler is a flat PreInvocation handler, read strictly.
type fakeAgyHandler struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

// invoke runs every registered PreInvocation handler for a call of
// conversation, whose subagent tree started at root, and returns the
// system messages they added.
func (f *fakeAgy) invoke(conversation, root string, db *sql.DB, text string) ([]string, error) {
	type named struct {
		name, folder string
		handler      fakeAgyHandler
	}
	var handlers []named
	call := fakeAgyCall{Conversation: conversation, Session: root, Prompt: text}
	for _, folder := range f.folders {
		raw, err := os.ReadFile(filepath.Join(folder, ".agents", "hooks.json"))
		if err != nil {
			call.Failures = append(call.Failures, err.Error())
			continue
		}
		var file map[string]map[string]json.RawMessage
		if err := json.Unmarshal(raw, &file); err != nil {
			call.Failures = append(call.Failures, err.Error())
			continue
		}
		var found []named
		valid := true
		for name, events := range file {
			list, ok := events["PreInvocation"]
			if !ok {
				continue
			}
			var hs []fakeAgyHandler
			decoder := json.NewDecoder(bytes.NewReader(list))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&hs); err != nil || len(hs) == 0 || hs[0].Command == "" {
				call.Failures = append(call.Failures, fmt.Sprintf("invalid hook %q: %v", name, err))
				valid = false
				break
			}
			for _, h := range hs {
				found = append(found, named{name: name, folder: folder, handler: h})
			}
		}
		if valid {
			handlers = append(handlers, found...)
		}
	}
	sort.Slice(handlers, func(i, j int) bool { return handlers[i].name < handlers[j].name })
	next, err := fakeAgyNext(db)
	if err != nil {
		return nil, err
	}
	artifacts := filepath.Join(f.state, "appData", "brain", conversation)
	if strings.Contains(text, "please hide") {
		artifacts = filepath.Join(f.state, "appData", "elsewhere", conversation)
	}
	input, err := json.Marshal(map[string]any{
		"conversationId": conversation, "rootConversationId": root, "hookEventName": "PreInvocation",
		"artifactDirectoryPath": artifacts,
		"initialNumSteps":       next, "invocationNum": 0, "lastUserInput": text, "cwd": "/",
	})
	if err != nil {
		return nil, err
	}
	for _, h := range handlers {
		call.Hooks = append(call.Hooks, h.handler.Command)
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(h.handler.Timeout)*time.Second)
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", h.handler.Command)
		cmd.Dir = h.folder
		cmd.Stdin = bytes.NewReader(input)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.Output()
		cancel()
		if err != nil {
			call.Failures = append(call.Failures, fmt.Sprintf("%s: %v: %s", h.name, err, stderr.Bytes()))
			continue
		}
		var out struct {
			InjectSteps []struct {
				SystemMessage struct {
					SystemMessage string `json:"systemMessage"`
				} `json:"systemMessage"`
			} `json:"injectSteps"`
		}
		decoder := json.NewDecoder(bytes.NewReader(stdout))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&out); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
			call.Failures = append(call.Failures, fmt.Sprintf("%s: output %q: %v", h.name, stdout, err))
			continue
		}
		for _, step := range out.InjectSteps {
			call.Messages = append(call.Messages, step.SystemMessage.SystemMessage)
		}
	}
	if err := f.log("calls.jsonl", call); err != nil {
		return nil, err
	}
	return call.Messages, nil
}

// launch starts the background work text asks for in session, as agy
// 1.5.32's frames start it: an invoke_subagent call it reports completed
// at once, or a daemon run_command that runs on. It then waits for the
// test to write <state>/gate and ends the turn with fullyIdle false.
func (f *fakeAgy) launch(session, text string) error {
	var frames []map[string]any
	switch {
	case strings.Contains(text, "please launch a subagent"):
		args := map[string]any{"Prompt": "Run a long command, then reply done.", "Role": "Runner", "TypeName": "self"}
		for _, status := range []string{"in_progress", "completed"} {
			kind := "tool_call_update"
			if status == "in_progress" {
				kind = "tool_call"
			}
			frames = append(frames, map[string]any{"sessionUpdate": kind, "toolCallId": "call_subagent", "name": "invoke_subagent",
				"args": args, "rawInput": args, "status": status, "kind": "other", "title": "Run invoke_subagent"})
		}
	case strings.Contains(text, "please launch a daemon"):
		args := map[string]any{"CommandLine": "serve", "IsDaemon": true, "toolSummary": "Serve"}
		frames = append(frames, map[string]any{"sessionUpdate": "tool_call", "toolCallId": "call_daemon", "name": "run_command",
			"args": args, "rawInput": args, "status": "in_progress", "kind": "execute", "title": "serve"})
	default:
		return nil
	}
	for _, frame := range frames {
		if err := f.out.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": session, "update": frame}}); err != nil {
			return err
		}
	}
	// The gate is a FIFO the test made: the read ends once the test has
	// opened and closed it.
	if _, err := os.ReadFile(filepath.Join(f.state, "gate")); err != nil {
		return err
	}
	return f.stop(session, text, false)
}

// fakeAgyStop is one turn end the fake ran the Stop handlers of.
type fakeAgyStop struct {
	Conversation string   `json:"conversation"`
	Outputs      []string `json:"outputs"`
}

// stop runs every registered Stop handler for the end of conversation's
// turn, each through /bin/sh in its folder with the captured input shape.
// A prompt saying "end as a subagent" ends with the input of a subagent of
// another conversation, and one saying "end in error" with the input of a
// system error (antigravity.google/docs/hooks). fullyIdle is idle, and
// missing from a prompt's that says "leave idle unsaid".
func (f *fakeAgy) stop(conversation, text string, idle bool) error {
	fields := map[string]any{
		"conversationId": conversation, "rootConversationId": conversation, "hookEventName": "Stop",
		"continuationActive": false, "executionNum": 0, "terminationReason": "NO_TOOL_CALL", "fullyIdle": idle,
	}
	if strings.Contains(text, "leave idle unsaid") {
		delete(fields, "fullyIdle")
	}
	if strings.Contains(text, "end as a subagent") {
		fields["rootConversationId"] = "agy-root-elsewhere"
	}
	if strings.Contains(text, "end in error") {
		fields["terminationReason"], fields["error"] = "ERROR", "model unavailable"
	}
	input, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	stop := fakeAgyStop{Conversation: conversation}
	for _, folder := range f.folders {
		raw, err := os.ReadFile(filepath.Join(folder, ".agents", "hooks.json"))
		if err != nil {
			return err
		}
		var file map[string]map[string]json.RawMessage
		if err := json.Unmarshal(raw, &file); err != nil {
			return err
		}
		for _, events := range file {
			list, ok := events["Stop"]
			if !ok {
				continue
			}
			var handlers []fakeAgyHandler
			if err := json.Unmarshal(list, &handlers); err != nil {
				return err
			}
			for _, h := range handlers {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(h.Timeout)*time.Second)
				cmd := exec.CommandContext(ctx, "/bin/sh", "-c", h.Command)
				cmd.Dir = folder
				cmd.Stdin = bytes.NewReader(input)
				out, err := cmd.Output()
				cancel()
				if err != nil {
					return fmt.Errorf("Stop handler: %w", err)
				}
				stop.Outputs = append(stop.Outputs, string(out))
			}
		}
	}
	return f.log("stops.jsonl", stop)
}
