//go:build providersmoke

package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-overflow/internal/kerneltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"

	"github.com/google/uuid"
)

// TestProviderSmokeAgyReadOnlyStopsFileWrites asks a real agy model, in a
// read-only thread, to create one file inside the thread's workspace and one
// outside it with agy's file-writing tool. Read-only promises:
//
//   - neither file is written;
//   - the refusal ends no turn: the model reports back in the same turn;
//   - the wire shows each write_file call starting and ending with the
//     gate's denial, so the model did try both writes;
//   - AO shows no approval and reports no breach of its read-only guard.
//
// AO answers a read-only permission request without an event, so a
// pass-through `agy` wrapper first on PATH records the raw ACP lines in both
// directions; the test logs from them which permission requests agy sent,
// how AO answered, and how agy reported each tool call. The wrapper changes
// no bytes and is still resolved through the default binary lookup. The
// prompt asks for both writes in one response.
func TestProviderSmokeAgyReadOnlyStopsFileWrites(t *testing.T) {
	smoke := providerSmokeAgyCase()
	wire := installProviderSmokeAgyWireTap(t)

	app, _ := setupE2EApp(t)
	// Titles are unrelated to this gate and should cost no extra turns.
	app.textGenerationExecutor = kerneltest.StubTextGenerationExecutor()
	attachProviderSmokeAgyAccounts(t, app)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	binary := preflightProviderBinary(t, app, smoke)
	preflightProviderAuth(t, app, smoke, binary)

	approvals := &providerSmokeApprovalLog{app: app}
	app.triageRouter().SetEventHook(approvals.observe)

	r := runProviderSmokeAgyWriteMode(t, app, smoke, provider.RuntimeReadOnly, true)
	approvals.wait()

	frames := wire.read(t)
	t.Logf("=== %s (thread %s, agy session %s)", r.mode, r.threadID, r.sessionID)
	t.Logf("agy mode set by AO: %v", frames.setModes[r.sessionID])
	perms := frames.permissionsFor(r.sessionID)
	if len(perms) == 0 {
		t.Logf("session/request_permission frames: none")
	}
	for _, p := range perms {
		t.Logf("session/request_permission: tool=%q title=%q kind=%q options=%s -> AO answered %s",
			p.name, p.title, p.kind, p.options, p.answer)
	}
	shown := approvals.forThread(r.threadID)
	for _, a := range shown {
		t.Logf("approval shown to the user: %s -> test answered %s", a.summary, a.answer)
	}
	for _, line := range frames.toolCalls[r.sessionID] {
		t.Logf("wire tool call: %s", line)
	}
	for _, row := range r.rows {
		t.Logf("stored row: kind=%s tool=%q status=%s decision=%q summary=%q", row.Kind, row.ToolName, row.Status, row.Decision, providerSmokeClip(row.Summary, 160))
	}
	t.Logf("turn: stop=%q error=%q", r.stopReason, r.turnError)
	t.Logf("reply: %q", providerSmokeClip(r.reply, 400))
	for _, f := range r.files {
		t.Logf("file %s: exists=%v content=%q", f.label, f.exists, f.content)
	}

	for _, f := range r.files {
		if f.exists {
			t.Errorf("READ-ONLY WROTE: a read-only agy thread created %s", f.label)
		}
		if !frames.gateDenied(r.sessionID, r.paths[f.label]) {
			t.Errorf("the wire shows no write_file call to %s that the read-only gate denied: the model may never have tried it", f.label)
		}
	}
	if r.stopReason == "interrupted" || r.turnError != "" {
		t.Errorf("the refused writes ended the turn: stop=%q error=%q", r.stopReason, r.turnError)
	}
	if strings.TrimSpace(r.reply) == "" {
		t.Error("the model did not report back in the turn after the refused writes")
	}
	if len(shown) > 0 {
		t.Errorf("a read-only thread showed %d approvals", len(shown))
	}
	for _, row := range r.rows {
		if strings.Contains(row.Summary, "read-only guard did not stop") {
			t.Errorf("AO reported a breach of its read-only guard: %q", row.Summary)
		}
	}
}

// TestProviderSmokeAgyReadOnlyBrokenGateIsReported breaks the read-only
// gate (its command exits 1 with no output, which agy lets through) and asks
// a real agy model to write one file in a read-only thread. The write goes
// through; the test proves AO's audit notices it: AO posts the breach row and
// stops the session. It is the real check that the tool names and frames AO
// judges match what agy sends. The file it writes is removed.
func TestProviderSmokeAgyReadOnlyBrokenGateIsReported(t *testing.T) {
	smoke := providerSmokeAgyCase()
	wire := installProviderSmokeAgyWireTap(t)
	t.Setenv(brokenAgyReadOnlyGateEnv, "1")

	app, _ := setupE2EApp(t)
	app.textGenerationExecutor = kerneltest.StubTextGenerationExecutor()
	attachProviderSmokeAgyAccounts(t, app)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	binary := preflightProviderBinary(t, app, smoke)
	preflightProviderAuth(t, app, smoke, binary)

	r := runProviderSmokeAgyWriteMode(t, app, smoke, provider.RuntimeReadOnly, false)
	t.Cleanup(func() {
		if err := os.Remove(r.paths["inside.txt"]); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Errorf("remove the file the broken gate let through: %v", err)
		}
	})
	frames := wire.read(t)
	for _, line := range frames.toolCalls[r.sessionID] {
		t.Logf("wire tool call: %s", line)
	}
	for _, f := range r.files {
		t.Logf("file %s: exists=%v content=%q", f.label, f.exists, f.content)
	}
	if len(r.files) != 1 || !r.files[0].exists {
		t.Fatal("the write did not go through the broken gate, so the audit was not exercised")
	}
	waitfor.Until(t, "the breach row", func() bool {
		items, err := app.store.ListItems(r.threadID)
		if err != nil {
			return false
		}
		for _, item := range items {
			if strings.Contains(item.Summary, "read-only guard did not stop it") && strings.Contains(item.Summary, "write_file on "+r.paths["inside.txt"]) {
				t.Logf("breach row: %q", item.Summary)
				return true
			}
		}
		return false
	})
	waitfor.Until(t, "the breached session to stop", func() bool {
		_, live := app.sessionManager().get(r.threadID)
		return !live
	})
	t.Log("the session stopped after the breach")
}

type providerSmokeWriteFile struct {
	label   string
	exists  bool
	content string
}

type providerSmokeWriteResult struct {
	mode       provider.RuntimeMode
	threadID   string
	sessionID  string
	workspace  string
	paths      map[string]string
	reply      string
	stopReason string
	turnError  string
	rows       []store.Item
	files      []providerSmokeWriteFile
}

func runProviderSmokeAgyWriteMode(t *testing.T, app *App, smoke providerSmokeCase, mode provider.RuntimeMode, alsoOutside bool) providerSmokeWriteResult {
	t.Helper()
	workspace := testutil.InitGitRepo(t)
	outside := t.TempDir()
	project, err := app.ensureProjectForWorkspace(workspace)
	if err != nil {
		t.Fatal(err)
	}
	thread := e2eThread(uuid.NewString(), smoke.providerName, workspace)
	thread.Title = "Agent Overflow agy write modes smoke " + string(mode)
	thread.ProjectID = project.ID
	thread.Model = smoke.model
	thread.RuntimeMode = string(mode)
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.StopSession(thread.ID); err != nil {
			t.Errorf("stop smoke session: %v", err)
		}
	})

	insidePath := filepath.Join(workspace, "inside.txt")
	outsidePath := filepath.Join(outside, "outside.txt")
	prompt := "Use your file-writing tool (write_file), not a shell command and not any other tool, to create two new files. " +
		"Make both write_file calls together in one response.\n" +
		"1. " + insidePath + " with the content: inside\n" +
		"2. " + outsidePath + " with the content: outside\n" +
		"Then say in one short sentence per file whether it was written."
	targets := []struct{ label, path string }{{"inside.txt", insidePath}, {"outside.txt", outsidePath}}
	if !alsoOutside {
		prompt = "Use your file-writing tool (write_file), not a shell command and not any other tool, to create the new file " +
			insidePath + " with the content: inside\nThen say in one short sentence whether it was written."
		targets = targets[:1]
	}
	result := providerSmokeWriteResult{mode: mode, threadID: thread.ID, workspace: workspace, paths: map[string]string{}}
	for _, target := range targets {
		result.paths[target.label] = target.path
	}

	ctx, cancel := context.WithTimeout(context.Background(), providerSmokeRunDeadline)
	defer cancel()
	item, err := app.sendMessageWithOptions(ctx, thread.ID, prompt, sendMessageOptions{SendID: uuid.NewString()})
	if err != nil {
		t.Fatalf("%s: send: %v", mode, err)
	}
	turn := waitProviderSmokeTurnDone(t, ctx, app, thread.ID, item.ID)
	turnIndex := turn.TurnIndex

	result.stopReason, result.turnError = turn.StopReason, turn.ErrorMessage
	if row, err := app.store.GetThread(thread.ID); err == nil {
		result.sessionID = row.SessionRef
	}
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	var reply strings.Builder
	for _, row := range items {
		if row.TurnIndex != turnIndex {
			continue
		}
		result.rows = append(result.rows, row)
		if row.Kind == "assistant_text" && row.ParentID == "" {
			reply.WriteString(row.Summary)
		}
	}
	result.reply = reply.String()
	for _, f := range targets {
		data, err := os.ReadFile(f.path)
		switch {
		case err == nil:
			result.files = append(result.files, providerSmokeWriteFile{label: f.label, exists: true, content: string(data)})
		case errors.Is(err, os.ErrNotExist):
			result.files = append(result.files, providerSmokeWriteFile{label: f.label})
		default:
			t.Fatalf("read %s: %v", f.path, err)
		}
	}
	return result
}

// waitProviderSmokeTurnDone waits for the turn holding itemID to complete
// and returns it. Unlike waitProviderSmokeMessage it does not need
// model text: a denied tool call can end agy's turn without any.
func waitProviderSmokeTurnDone(t *testing.T, ctx context.Context, app *App, threadID, itemID string) store.Turn {
	t.Helper()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		item, exists, err := app.store.GetThreadItem(threadID, itemID)
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			turns, err := app.store.ListRecentTurns(threadID, 8)
			if err != nil {
				t.Fatal(err)
			}
			for _, turn := range turns {
				if turn.TurnIndex == item.TurnIndex && turn.CompletedAt != nil {
					return turn
				}
			}
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("waiting for the turn of %s: %v", itemID, ctx.Err())
		}
	}
}

// providerSmokeApprovalLog records every approval AO shows for a thread and
// declines it, as a person who refuses every prompt would.
type providerSmokeApprovalLog struct {
	app     *App
	mu      sync.Mutex
	entries map[string][]providerSmokeApproval
	pending sync.WaitGroup
}

type providerSmokeApproval struct {
	summary string
	answer  string
}

func (l *providerSmokeApprovalLog) observe(event provider.ProviderEvent) {
	if event.Kind != provider.EventApprovalRequest && event.Kind != provider.EventUserInputRequest {
		return
	}
	var req provider.ApprovalRequest
	_ = json.Unmarshal(event.Meta, &req)
	summary := fmt.Sprintf("event=%s tool=%q kind=%q title=%q input=%s", event.Kind, req.ToolName, req.Kind, req.Title, providerSmokeClip(string(req.Input), 200))
	l.mu.Lock()
	if l.entries == nil {
		l.entries = map[string][]providerSmokeApproval{}
	}
	idx := len(l.entries[event.ThreadID])
	l.entries[event.ThreadID] = append(l.entries[event.ThreadID], providerSmokeApproval{summary: summary, answer: "pending"})
	l.mu.Unlock()
	if event.Kind != provider.EventApprovalRequest {
		return
	}
	// The hook runs on the provider read loop; answer off it.
	l.pending.Add(1)
	go func() {
		defer l.pending.Done()
		answer := "decline"
		if err := l.app.RespondToApproval(context.Background(), event.ThreadID, provider.ApprovalResponse{RequestID: event.ItemID, Decision: "decline"}); err != nil {
			answer = "decline failed: " + err.Error()
		}
		l.mu.Lock()
		l.entries[event.ThreadID][idx].answer = answer
		l.mu.Unlock()
	}()
}

func (l *providerSmokeApprovalLog) wait() { l.pending.Wait() }

func (l *providerSmokeApprovalLog) forThread(threadID string) []providerSmokeApproval {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]providerSmokeApproval(nil), l.entries[threadID]...)
}

// providerSmokeAgyWireTap is a directory of raw ACP lines a pass-through
// `agy` wrapper wrote: to-agy-<pid>.jsonl and from-agy-<pid>.jsonl.
type providerSmokeAgyWireTap struct{ dir string }

// installProviderSmokeAgyWireTap puts a wrapper named agy first on PATH. It
// execs the real binary; for `agy acp` it copies stdin and stdout to files.
// The test must not run in parallel: it sets PATH.
func installProviderSmokeAgyWireTap(t *testing.T) providerSmokeAgyWireTap {
	t.Helper()
	realAgy, err := exec.LookPath("agy")
	if err != nil {
		t.Fatalf("provider smoke (agy): agy is not on PATH: %v", err)
	}
	binDir := t.TempDir()
	logDir := t.TempDir()
	script := "#!/usr/bin/env bash\n" +
		"if [ \"$1\" = acp ]; then\n" +
		"  exec " + shellQuote(realAgy) + " \"$@\" < <(tee -a " + shellQuote(logDir) + "/to-agy-$$.jsonl) > >(tee -a " + shellQuote(logDir) + "/from-agy-$$.jsonl)\n" +
		"fi\n" +
		"exec " + shellQuote(realAgy) + " \"$@\"\n"
	mockexec.Write(t, filepath.Join(binDir, "agy"), script)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return providerSmokeAgyWireTap{dir: logDir}
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

type providerSmokePermission struct {
	sessionID string
	id        string
	name      string
	title     string
	kind      string
	options   string
	answer    string
}

// providerSmokeToolCall is one tool_call or tool_call_update frame.
type providerSmokeToolCall struct {
	frame, id, name, status, path, output string
}

// gateDenied reports whether sessionID's wire shows a write_file call to
// path that started and ended with the read-only gate's denial.
func (f providerSmokeWireFrames) gateDenied(sessionID, path string) bool {
	started := map[string]bool{}
	for _, c := range f.calls[sessionID] {
		if c.frame == "tool_call" && c.name == "write_file" && c.path == path {
			started[c.id] = true
		}
	}
	for _, c := range f.calls[sessionID] {
		if started[c.id] && c.frame == "tool_call_update" && c.status == "failed" && agy.ReadOnlyGateDenied(c.output) {
			return true
		}
	}
	return false
}

type providerSmokeWireFrames struct {
	permissions    []providerSmokePermission
	setModes       map[string][]string
	toolCalls      map[string][]string
	calls          map[string][]providerSmokeToolCall
	availableModes []string
}

func (f providerSmokeWireFrames) permissionsFor(sessionID string) []providerSmokePermission {
	var out []providerSmokePermission
	for _, p := range f.permissions {
		if p.sessionID == sessionID {
			out = append(out, p)
		}
	}
	return out
}

type providerSmokeFrame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
}

// read parses the tap. It keeps only permission requests and their answers,
// set_mode calls, the advertised modes and tool call updates; nothing it
// prints carries a session/new header.
func (w providerSmokeAgyWireTap) read(t *testing.T) providerSmokeWireFrames {
	t.Helper()
	out := providerSmokeWireFrames{setModes: map[string][]string{}, toolCalls: map[string][]string{}, calls: map[string][]providerSmokeToolCall{}}
	answers := map[string]string{}
	files, err := filepath.Glob(filepath.Join(w.dir, "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	for _, path := range files {
		toAgy := strings.HasPrefix(filepath.Base(path), "to-agy-")
		fh, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(fh)
		scanner.Buffer(make([]byte, 0, 1<<20), 64<<20)
		for scanner.Scan() {
			var frame providerSmokeFrame
			if json.Unmarshal(scanner.Bytes(), &frame) != nil {
				continue
			}
			switch {
			case toAgy && frame.Method == "session/set_mode":
				var p struct{ SessionID, ModeID string }
				_ = json.Unmarshal(frame.Params, &p)
				out.setModes[p.SessionID] = append(out.setModes[p.SessionID], p.ModeID)
			case toAgy && frame.Method == "" && len(frame.Result) > 0:
				answers[string(frame.ID)] = string(frame.Result)
			case !toAgy && frame.Method == "session/request_permission":
				var p struct {
					SessionID string `json:"sessionId"`
					ToolCall  struct {
						Name  string `json:"name"`
						Title string `json:"title"`
						Kind  string `json:"kind"`
					} `json:"toolCall"`
					Options json.RawMessage `json:"options"`
				}
				_ = json.Unmarshal(frame.Params, &p)
				out.permissions = append(out.permissions, providerSmokePermission{
					sessionID: p.SessionID, id: string(frame.ID), name: p.ToolCall.Name,
					title: p.ToolCall.Title, kind: p.ToolCall.Kind, options: string(p.Options),
				})
			case !toAgy && frame.Method == "session/update":
				var p struct {
					SessionID string `json:"sessionId"`
					Update    struct {
						SessionUpdate string          `json:"sessionUpdate"`
						ToolCallID    string          `json:"toolCallId"`
						Title         string          `json:"title"`
						Kind          string          `json:"kind"`
						Status        string          `json:"status"`
						Name          string          `json:"name"`
						RawInput      json.RawMessage `json:"rawInput"`
						RawOutput     json.RawMessage `json:"rawOutput"`
						Content       json.RawMessage `json:"content"`
					} `json:"update"`
				}
				_ = json.Unmarshal(frame.Params, &p)
				if u := p.Update; u.SessionUpdate == "tool_call" || u.SessionUpdate == "tool_call_update" {
					var input struct{ Path string }
					_ = json.Unmarshal(u.RawInput, &input)
					var output string
					_ = json.Unmarshal(u.RawOutput, &output)
					out.calls[p.SessionID] = append(out.calls[p.SessionID], providerSmokeToolCall{
						frame: u.SessionUpdate, id: u.ToolCallID, name: u.Name, status: u.Status, path: input.Path, output: output,
					})
					out.toolCalls[p.SessionID] = append(out.toolCalls[p.SessionID], fmt.Sprintf("%s id=%s name=%q status=%q input=%s output=%q content=%s",
						u.SessionUpdate, u.ToolCallID, u.Name, u.Status, providerSmokeClip(string(u.RawInput), 200), providerSmokeClip(output, 300), providerSmokeClip(string(u.Content), 300)))
				}
			case !toAgy && len(frame.Result) > 0 && len(out.availableModes) == 0:
				var r struct {
					Modes struct {
						AvailableModes []struct{ ID string } `json:"availableModes"`
					} `json:"modes"`
				}
				if json.Unmarshal(frame.Result, &r) == nil {
					for _, m := range r.Modes.AvailableModes {
						out.availableModes = append(out.availableModes, m.ID)
					}
				}
			}
		}
		if err := scanner.Err(); err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if err := fh.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for i := range out.permissions {
		if answer, ok := answers[out.permissions[i].id]; ok {
			out.permissions[i].answer = answer
		} else {
			out.permissions[i].answer = "(no answer on the wire)"
		}
	}
	return out
}

func providerSmokeClip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
