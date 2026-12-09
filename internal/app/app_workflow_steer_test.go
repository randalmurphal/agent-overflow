package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/threadmode"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workflow/def"
	"agent-overflow/internal/workflow/engine"
	"agent-overflow/internal/workflowhost"
)

// The App's workflow steer door: a Codex `turn/steer` into the phase thread's
// running turn, with its row following the timeline's steer shape.

// newWorkflowSteerThread is a workflow-mode Codex thread with a running turn
// and a live session over a fake app-server answering turn/steer with
// steerOutcome (see writeCodexSteerBinary).
func newWorkflowSteerThread(t *testing.T, id, steerOutcome string) (*App, *emitRecorder, store.Thread, *codex.Session) {
	t.Helper()
	app, rec := newAppForFlushQueueRPC(t)
	thread := testThread(id)
	thread.Mode = threadmode.ModeWorkflow
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: thread.ID, TurnIndex: 0, Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("EventTurnStart: %v", err)
	}
	var sess *codex.Session
	switch steerOutcome {
	case "not-steerable":
		sess = installCodexTestSessionWithEvents(t, app, thread, writeCodexSteerAnswerBinary(t, thread.ID+"-codex",
			`printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32600,"message":"active turn cannot be steered","data":{"codexErrorInfo":{"activeTurnNotSteerable":{"turnKind":"review"}}}}}\n' "$id"`),
			func(provider.ProviderEvent) {})
	case "eof":
		// The steer frame is read, and the process exits before answering it.
		sess = installCodexTestSessionWithEvents(t, app, thread, writeCodexSteerAnswerBinary(t, thread.ID+"-codex", `exit 0`),
			func(provider.ProviderEvent) {})
	default:
		sess = installSteerTestSession(t, app, thread, steerOutcome)
	}
	app.sessionManager().put(thread.ID, session{Provider: string(provider.Codex), Token: id + "-token", Codex: sess})
	return app, rec, thread, sess
}

// writeCodexSteerAnswerBinary is a fake app-server that answers turn/steer
// with steerBranch, a shell line run with $id set.
func writeCodexSteerAnswerBinary(t *testing.T, threadID, steerBranch string) string {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
while IFS= read -r line; do
    id=$(/bin/echo "$line" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
    if [ -z "$id" ]; then
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/start"'; then
        printf '{"jsonrpc":"2.0","id":%%s,"result":{"thread":{"id":"%s"}}}\n' "$id"
        continue
    fi
    if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/steer"'; then
        %s
        continue
    fi
%s    printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
done
`, threadID, steerBranch, testutil.MockCodexUnsubscribeShell)
	path := filepath.Join(t.TempDir(), "codex-steer-answer.sh")
	mockexec.Write(t, path, script)
	return path
}

func steerRows(t *testing.T, app *App, threadID string) []store.Item {
	t.Helper()
	items, err := app.store.ListTurnItems(threadID, 0)
	if err != nil {
		t.Fatalf("ListTurnItems: %v", err)
	}
	var rows []store.Item
	for _, item := range items {
		if strings.HasPrefix(item.ID, "user:steer:") {
			rows = append(rows, item)
		}
	}
	return rows
}

// emittedRow reports whether any emitted event carries the row id: the
// quiet row must appear in none until the echo publishes it.
func emittedRow(rec *emitRecorder, rowID string) bool {
	for _, call := range rec.snapshot() {
		raw, err := json.Marshal(call.Data)
		if err == nil && strings.Contains(string(raw), rowID) {
			return true
		}
	}
	return false
}

func pendingFlushMarked(t *testing.T, meta string) bool {
	t.Helper()
	if meta == "" {
		return false
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(meta), &decoded); err != nil {
		t.Fatalf("decode meta %q: %v", meta, err)
	}
	marked, _ := decoded["pendingFlush"].(bool)
	return marked
}

// An accepted steer stores nothing until Codex echoes it under the row's
// client id; the echo writes the row at the running turn, published.
func TestWorkflowSteerTurnWritesItsRowOnlyAtTheEcho(t *testing.T) {
	t.Parallel()
	app, rec, thread, _ := newWorkflowSteerThread(t, "workflow-steer-ok", "ok")

	if err := app.steerWorkflowTurn(context.Background(), thread.ID, "<operator-steer>narrower</operator-steer>"); err != nil {
		t.Fatalf("steerWorkflowTurn: %v", err)
	}
	// A reload before the echo reads no row for it.
	if rows := steerRows(t, app, thread.ID); len(rows) != 0 {
		t.Fatalf("an unconfirmed steer is in history: %+v", rows)
	}
	if !app.triageRouter().HasPendingSendForThread(thread.ID) {
		t.Fatal("no pending send waits for the steer's echo")
	}
	rowID := pendingSteerRowID(t, app, thread.ID)

	echoMeta, _ := json.Marshal(map[string]any{"provider_item_id": "codex-item-1", "client_id": rowID})
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventUserText, ThreadID: thread.ID, TurnIndex: 0, ItemID: "codex-item-1",
		Meta: echoMeta, Content: "<operator-steer>narrower</operator-steer>", Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("echo: %v", err)
	}
	rows := steerRows(t, app, thread.ID)
	if len(rows) != 1 || rows[0].ID != rowID || rows[0].TurnIndex != 0 || rows[0].Role != "user" ||
		pendingFlushMarked(t, rows[0].Meta) || !strings.Contains(rows[0].Meta, "codex-item-1") {
		t.Fatalf("confirmed steer rows = %+v, want one user row at the running turn with the provider id", rows)
	}
	if !emittedRow(rec, rowID) {
		t.Fatal("the confirmed steer row was never published")
	}
	if app.triageRouter().HasPendingSendForThread(thread.ID) {
		t.Fatal("the echo left the steer's pending send behind")
	}
}

// pendingSteerRowID reads the steer the registry is waiting on.
func pendingSteerRowID(t *testing.T, app *App, threadID string) string {
	t.Helper()
	snapshot := app.triageRouter().PendingSendsForTest(threadID)
	for _, entry := range snapshot {
		if strings.HasPrefix(entry.AOItemID, "user:steer:") {
			if !entry.HasDeferred {
				t.Fatalf("pending steer %+v carries no deferred row", entry)
			}
			return entry.AOItemID
		}
	}
	t.Fatalf("no pending steer among %+v", snapshot)
	return ""
}

// A definite refusal clears the pending entry and comes back as the runner's
// typed sentinel; an unacknowledged write (an ACK timeout, or the process
// closing after reading the frame) keeps it for the echo that may still come.
// No row exists in either case until an echo.
func TestWorkflowSteerTurnMapsCodexRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		outcome      string
		want         error
		keepsPending bool
	}{
		{"no-active-turn", workflowhost.ErrSteerNoActiveTurn, false},
		{"not-steerable", workflowhost.ErrSteerTurnNotSteerable, false},
		{"refused", nil, false},
		{"timeout", workflowhost.ErrSteerUnconfirmed, true},
		{"eof", workflowhost.ErrSteerUnconfirmed, true},
	}
	for _, test := range cases {
		t.Run(test.outcome, func(t *testing.T) {
			t.Parallel()
			app, _, thread, sess := newWorkflowSteerThread(t, "workflow-steer-"+test.outcome, test.outcome)
			if test.outcome == "timeout" {
				codex.SetRequestTimeoutForTest(sess, 25*time.Millisecond)
			}
			err := app.steerWorkflowTurn(context.Background(), thread.ID, "narrower")
			if err == nil {
				t.Fatal("a refused steer reported success")
			}
			if test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("err = %v, want %v", err, test.want)
			}
			if test.want == nil {
				for _, typed := range []error{workflowhost.ErrSteerNoActiveTurn, workflowhost.ErrSteerTurnNotSteerable, workflowhost.ErrSteerUnconfirmed} {
					if errors.Is(err, typed) {
						t.Fatalf("an untyped refusal was mapped to %v", typed)
					}
				}
			}
			rows := steerRows(t, app, thread.ID)
			pending := app.triageRouter().HasPendingSendForThread(thread.ID)
			if len(rows) != 0 || test.keepsPending != pending {
				t.Fatalf("rows = %+v pending = %v, want no row and pending = %v", rows, pending, test.keepsPending)
			}
		})
	}
}

// The door refuses what it cannot steer before writing anything: a thread
// that is not a workflow thread, a provider without bounded mid-turn input, a
// thread with no session, and a thread with no running turn.
func TestWorkflowSteerTurnRefusesWithoutWriting(t *testing.T) {
	t.Parallel()
	app, _ := newAppForFlushQueueRPC(t)
	ctx := context.Background()

	chat := testThread("workflow-steer-chat")
	if err := app.store.CreateThread(chat); err != nil {
		t.Fatal(err)
	}
	if err := app.steerWorkflowTurn(ctx, chat.ID, "x"); err == nil || !strings.Contains(err.Error(), "not a workflow thread") {
		t.Fatalf("chat thread steer = %v", err)
	}

	claudeThread := testThread("workflow-steer-claude")
	claudeThread.Mode, claudeThread.Provider = threadmode.ModeWorkflow, string(provider.Claude)
	if err := app.store.CreateThread(claudeThread); err != nil {
		t.Fatal(err)
	}
	if err := app.steerWorkflowTurn(ctx, claudeThread.ID, "x"); !errors.Is(err, workflowhost.ErrSteerUnsupported) {
		t.Fatalf("claude thread steer = %v, want ErrSteerUnsupported", err)
	}

	cold := testThread("workflow-steer-cold")
	cold.Mode = threadmode.ModeWorkflow
	if err := app.store.CreateThread(cold); err != nil {
		t.Fatal(err)
	}
	if err := app.steerWorkflowTurn(ctx, cold.ID, "x"); !errors.Is(err, workflowhost.ErrSteerNoSession) {
		t.Fatalf("sessionless steer = %v, want ErrSteerNoSession", err)
	}

	idle := testThread("workflow-steer-idle")
	idle.Mode = threadmode.ModeWorkflow
	idle.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(idle); err != nil {
		t.Fatal(err)
	}
	sess := installSteerTestSession(t, app, idle, "ok")
	app.sessionManager().put(idle.ID, session{Provider: string(provider.Codex), Token: "idle-token", Codex: sess})
	if err := app.steerWorkflowTurn(ctx, idle.ID, "x"); !errors.Is(err, workflowhost.ErrSteerNoActiveTurn) {
		t.Fatalf("idle steer = %v, want ErrSteerNoActiveTurn", err)
	}
	for _, threadID := range []string{chat.ID, claudeThread.ID, cold.ID, idle.ID} {
		if rows := steerRows(t, app, threadID); len(rows) != 0 {
			t.Fatalf("refused steer on %s wrote %+v", threadID, rows)
		}
	}
}

// run_steer's app half over a real engine: a parked run is answered as parked
// with the engine's stamp from the caller's credential, nothing is queued even
// when a fallback was asked for, and the run is not moved.
func TestWorkflowAgentSteerRunAnswersAParkedRunWithoutSettlingIt(t *testing.T) {
	t.Parallel()
	fixture, item := newAmendFixture(t)
	ctx := transport.WithCallerScope(context.Background(), interactiveScope(fixture, "thread-1"))

	result, err := fixture.app.workflowAgentSteerRun(ctx, WorkflowAgentSteerRunInput{
		ItemID: item.ID, Text: "try again with the cache", FallbackToGuide: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != string(engine.SteerParkedNeedsHuman) || result.State != string(engine.StateNeedsHuman) ||
		result.Reason != string(engine.ReasonSetupFailed) || result.By != string(engine.GuidanceByHuman) {
		t.Fatalf("steer result = %+v", result)
	}
	if len(result.Targets) != 1 || result.Targets[0].PhaseID == "" || result.Targets[0].Detail == "" {
		t.Fatalf("targets = %+v, want the parked attempt named with a reason", result.Targets)
	}
	if result.GuidancePending != 0 || result.DeliversNote != "" {
		t.Fatalf("a parked steer queued guidance: %+v", result)
	}
	status, err := fixture.app.workflowAgentRunStatus(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.PendingGuidance != 0 {
		t.Fatalf("pending guidance = %d after a parked steer", status.PendingGuidance)
	}
	waitForWorkflowItem(t, fixture.app, item.ID, engine.StateNeedsHuman, engine.ReasonSetupFailed)

	// A phase session may steer only the runs its scope reaches.
	stranger := transport.WithCallerScope(context.Background(), phaseScope(fixture, "caller-item", def.GrantStartRun))
	if _, err := fixture.app.workflowAgentSteerRun(stranger, WorkflowAgentSteerRunInput{ItemID: item.ID, Text: "x"}); err == nil {
		t.Fatal("a phase steered a run outside its scope")
	}
}

// writeSteerableWorkflowCodex is a fake app-server whose phase turn stays open
// until a `turn/steer` arrives. It records the steer, echoes it as the
// `userMessage` Codex sends for steered input (carrying the steer's client id),
// and then ends the SAME turn with a valid envelope.
func writeSteerableWorkflowCodex(t *testing.T, capturePath string) string {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/bash
while IFS= read -r line; do
  id=$(/bin/echo "$line" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
  if [ -z "$id" ]; then continue; fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"thread/start"'; then
    printf '{"jsonrpc":"2.0","id":%%s,"result":{"thread":{"id":"steer-provider-thread"}}}\n' "$id"
    continue
  fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/start"'; then
    printf '{"jsonrpc":"2.0","id":%%s,"result":{"turn":{"id":"turn-1"}}}\n' "$id"
    printf '{"jsonrpc":"2.0","method":"turn/started","params":{"threadId":"steer-provider-thread","turn":{"id":"turn-1"}}}\n'
    continue
  fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"turn/steer"'; then
    printf '%%s\n' "$line" >> %q
    cid=$(/bin/echo "$line" | /usr/bin/grep -o '"clientUserMessageId":"[^"]*"' | /usr/bin/sed 's/.*:"//; s/"$//')
    printf '{"jsonrpc":"2.0","id":%%s,"result":{"turnId":"turn-1"}}\n' "$id"
    printf '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"steer-provider-thread","turnId":"turn-1","item":{"id":"steer-echo","type":"userMessage","clientId":"%%s","content":[{"type":"text","text":"steered"}]}}}\n' "$cid"
    text='{"status":"done","outputs":{"complete":true},"question":null,"reason":null}'
    escaped=$(/usr/bin/printf '%%s' "$text" | /usr/bin/sed 's/\\/\\\\/g; s/"/\\"/g')
    printf '{"jsonrpc":"2.0","method":"item/completed","params":{"threadId":"steer-provider-thread","turnId":"turn-1","item":{"id":"message-1","type":"agentMessage","text":"%%s"}}}\n' "$escaped"
    printf '{"jsonrpc":"2.0","method":"turn/completed","params":{"threadId":"steer-provider-thread","turn":{"id":"turn-1","status":"completed"}}}\n'
    continue
  fi
%s  printf '{"jsonrpc":"2.0","id":%%s,"result":{}}\n' "$id"
done
`, capturePath, testutil.MockCodexUnsubscribeShell)
	path := filepath.Join(t.TempDir(), "workflow-steer-codex.sh")
	mockexec.Write(t, path, script)
	return path
}

// The whole path over a real engine, runner and Codex session: run_steer
// reaches the phase's running turn, the turn ends with its envelope, the run
// finishes, and the steer is in the phase thread as the row Codex confirmed.
func TestWorkflowAgentSteerRunReachesALiveCodexPhaseThatStillFinishes(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	configRoot := t.TempDir()
	workflowDir := filepath.Join(configRoot, "workflows")
	if err := os.MkdirAll(workflowDir, 0o700); err != nil {
		t.Fatal(err)
	}
	definition := `id: steer-flow
name: Steer flow
phases:
  - id: execute
    driver: agent
    provider: codex
    model: gpt-5
    prompt: execute.md
    outputs:
      complete:
        schema:
          type: boolean
    gate:
      routes:
        - to: done
cleanup: manual
`
	if err := os.WriteFile(filepath.Join(workflowDir, "steer-flow.yaml"), []byte(definition), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workflowDir, "execute.md"), []byte("Execute the work"), 0o600); err != nil {
		t.Fatal(err)
	}
	capturePath := filepath.Join(t.TempDir(), "steers.ndjson")
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": writeSteerableWorkflowCodex(t, capturePath)}); err != nil {
		t.Fatal(err)
	}
	if err := app.initWorkflowEngine(configRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if app.workflowApplication().Engine() != nil {
			_ = app.workflowApplication().Engine().Close()
		}
	})
	projectRow := testutil.EnsureProject(t, app.store, t.TempDir())
	item, err := app.WorkflowStartRun(projectRow.ID, "steer-flow", "shared", "steer me", json.RawMessage(`{}`), nil, "", false)
	if err != nil {
		t.Fatal(err)
	}

	// The phase's turn is open from turn/started until the steer: retry while
	// the element is still starting (a not-steerable answer writes nothing).
	ctx := context.Background()
	var result WorkflowAgentSteerRunResult
	waitfor.Within(t, 10*time.Second, "a delivered steer", func() bool {
		result, err = app.workflowAgentSteerRun(ctx, WorkflowAgentSteerRunInput{ItemID: item.ID, Text: "keep the diff small"})
		if err != nil {
			t.Fatalf("steer: %v", err)
		}
		return result.Outcome != string(engine.SteerNotSteerable)
	})
	if result.Outcome != string(engine.SteerDeliveredLive) || len(result.Targets) != 1 ||
		result.Targets[0].PhaseID != "execute" || result.Targets[0].Attempt != 1 || result.By != string(engine.GuidanceByHuman) {
		t.Fatalf("steer result = %+v", result)
	}
	waitForWorkflowItem(t, app, item.ID, engine.StateDone, "")

	captured, err := os.ReadFile(capturePath)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(captured)), "\n"); len(lines) != 1 {
		t.Fatalf("turn/steer frames = %d, want exactly one:\n%s", len(lines), captured)
	}
	for _, want := range []string{"operator-steer", "a human operator", "keep the diff small", `"expectedTurnId":"turn-1"`} {
		if !strings.Contains(string(captured), want) {
			t.Fatalf("turn/steer frame lacks %q:\n%s", want, captured)
		}
	}
	detail, err := app.WorkflowGetItem(item.ID)
	if err != nil || len(detail.Phases) != 1 || detail.Phases[0].Status != "completed" {
		t.Fatalf("detail = %+v, %v", detail, err)
	}
	items, err := app.store.ListItems(detail.Phases[0].ThreadID)
	if err != nil {
		t.Fatal(err)
	}
	confirmed := 0
	for _, row := range items {
		if strings.HasPrefix(row.ID, "user:steer:") {
			if pendingFlushMarked(t, row.Meta) || !strings.Contains(row.Meta, "steer-echo") {
				t.Fatalf("steer row was not confirmed by the echo: %+v", row)
			}
			confirmed++
		}
	}
	if confirmed != 1 {
		t.Fatalf("confirmed steer rows = %d, want 1; items=%+v", confirmed, items)
	}

	// The run is done: a later steer has no turn to reach.
	late, err := app.workflowAgentSteerRun(ctx, WorkflowAgentSteerRunInput{ItemID: item.ID, Text: "too late"})
	if err != nil || late.Outcome != string(engine.SteerNotSteerable) {
		t.Fatalf("late steer = %+v, %v", late, err)
	}
}

// writeSteerableWorkflowAgy is a fake Antigravity ACP server whose phase
// prompt stays open until a second session/prompt (the steer) arrives. It then
// ends the phase prompt, writes the envelope as the agent's reply to the
// steer, and ends the steer's prompt: one AO turn, settled after the steer.
func writeSteerableWorkflowAgy(t *testing.T, capturePath string) string {
	t.Helper()
	script := `#!/bin/bash
first=""
while IFS= read -r line; do
  id=$(/bin/echo "$line" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
  if [ -z "$id" ]; then continue; fi
  if /bin/echo "$line" | /usr/bin/grep -q '"method":"initialize"'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"antigravity-mock","version":"1.5.13"},"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"list":{},"resume":{},"close":{}}}}}\n' "$id"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/new"'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"agy-steer","configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"gemini-3.1-pro-high","options":[{"value":"gemini-3.1-pro-high","name":"Gemini 3.1 Pro (High)"}]}],"modes":{"currentModeId":"auto","availableModes":[{"id":"ask","name":"Ask"},{"id":"auto","name":"Auto"},{"id":"plan","name":"Plan"}]}}}\n' "$id"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"'; then
    printf '%s\n' "$line" >> '` + capturePath + `'
    if [ -z "$first" ]; then first="$id"; continue; fi
    printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$first"
    text='{"status":"done","outputs":{"complete":true},"question":null,"reason":null}'
    escaped=$(/usr/bin/printf '%s' "$text" | /usr/bin/sed 's/\\/\\\\/g; s/"/\\"/g')
    printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"agy-steer","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$escaped"
    printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
  else
    printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
  fi
done
`
	path := filepath.Join(t.TempDir(), "workflow-steer-agy.sh")
	mockexec.Write(t, path, script)
	return path
}

// The same whole path on Antigravity: the steer joins the open phase turn,
// that turn completes once, after the steer, on the envelope its reply
// carries, and the run finishes.
func TestWorkflowAgentSteerRunReachesALiveAgyPhaseThatStillFinishes(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	attachFileAccountStoresForTest(t, app)
	configRoot := t.TempDir()
	workflowDir := filepath.Join(configRoot, "workflows")
	if err := os.MkdirAll(workflowDir, 0o700); err != nil {
		t.Fatal(err)
	}
	definition := `id: agy-steer-flow
name: Agy steer flow
phases:
  - id: execute
    driver: agent
    provider: agy
    model: gemini-3.1-pro-high
    prompt: execute.md
    outputs:
      complete:
        schema:
          type: boolean
    gate:
      routes:
        - to: done
cleanup: manual
`
	if err := os.WriteFile(filepath.Join(workflowDir, "agy-steer-flow.yaml"), []byte(definition), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workflowDir, "execute.md"), []byte("Execute the work"), 0o600); err != nil {
		t.Fatal(err)
	}
	capturePath := filepath.Join(t.TempDir(), "prompts.ndjson")
	if _, err := app.settings.Update(map[string]any{"agyBinaryPath": writeSteerableWorkflowAgy(t, capturePath)}); err != nil {
		t.Fatal(err)
	}
	if err := app.initWorkflowEngine(configRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if app.workflowApplication().Engine() != nil {
			_ = app.workflowApplication().Engine().Close()
		}
	})
	projectRow := testutil.EnsureProject(t, app.store, t.TempDir())
	item, err := app.WorkflowStartRun(projectRow.ID, "agy-steer-flow", "shared", "steer me", json.RawMessage(`{}`), nil, "", false)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	var result WorkflowAgentSteerRunResult
	waitfor.Within(t, 10*time.Second, "a delivered steer", func() bool {
		result, err = app.workflowAgentSteerRun(ctx, WorkflowAgentSteerRunInput{ItemID: item.ID, Text: "keep the diff small"})
		if err != nil {
			t.Fatalf("steer: %v", err)
		}
		return result.Outcome != string(engine.SteerNotSteerable)
	})
	if result.Outcome != string(engine.SteerDeliveredLive) || len(result.Targets) != 1 || result.Targets[0].PhaseID != "execute" {
		t.Fatalf("steer result = %+v", result)
	}
	waitForWorkflowItem(t, app, item.ID, engine.StateDone, "")

	captured, err := os.ReadFile(capturePath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(captured)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[1], "operator-steer") || !strings.Contains(lines[1], "keep the diff small") {
		t.Fatalf("session/prompt frames = %d, want the phase prompt then the steer:\n%s", len(lines), captured)
	}
	detail, err := app.WorkflowGetItem(item.ID)
	if err != nil || len(detail.Phases) != 1 || detail.Phases[0].Status != "completed" {
		t.Fatalf("detail = %+v, %v", detail, err)
	}
	waitfor.Within(t, 5*time.Second, "the steer row the echo confirms", func() bool {
		return len(steerRows(t, app, detail.Phases[0].ThreadID)) == 1
	})
}
