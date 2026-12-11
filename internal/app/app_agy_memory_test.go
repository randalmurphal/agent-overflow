package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/agenthome"
	"agent-overflow/internal/memory"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"

	"github.com/google/uuid"
)

// agyMemoryFixture is an app whose agy is the fake that runs its hooks
// (runFakeAgyMemory), with shared memory on, so every thread receives
// memory.
type agyMemoryFixture struct {
	app   *App
	state string
}

func newAgyMemoryFixture(t *testing.T) agyMemoryFixture {
	t.Helper()
	app, _ := setupE2EApp(t)
	attachFileAccountStoresForTest(t, app)
	binary, state := writeFakeAgyMemoryBinary(t)
	if _, err := app.settings.Update(map[string]any{"agyBinaryPath": binary, "sharedMemoryEnabled": true}); err != nil {
		t.Fatal(err)
	}
	return agyMemoryFixture{app: app, state: state}
}

func (f agyMemoryFixture) thread(t *testing.T, mode provider.RuntimeMode) store.Thread {
	t.Helper()
	thread, err := createTestThread(t, f.app, string(provider.Agy), t.TempDir(), "gemini-3.1-pro-high", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.store.UpdateRuntimeMode(thread.ID, string(mode)); err != nil {
		t.Fatal(err)
	}
	thread.RuntimeMode = string(mode)
	return thread
}

// send sends text to thread and waits for its reply; it returns the agy
// session the reply came from.
func (f agyMemoryFixture) send(t *testing.T, thread store.Thread, text string) string {
	t.Helper()
	before, err := f.app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, item := range before {
		seen[item.ID] = true
	}
	opts := pageSendOptions(uuid.NewString())
	opts.RuntimeMode = thread.RuntimeMode
	if _, err := f.app.SendMessageWithOptions(context.Background(), thread.ID, text, opts); err != nil {
		t.Fatalf("send %q: %v", text, err)
	}
	session := ""
	waitfor.Until(t, "the reply to "+text, func() bool {
		items, err := f.app.store.ListItems(thread.ID)
		if err != nil {
			return false
		}
		for _, item := range items {
			if item.Kind != "assistant_text" || seen[item.ID] || !strings.HasPrefix(item.Summary, "Reply from ") {
				continue
			}
			turns, err := f.app.store.ListRecentTurns(thread.ID, 1)
			if err == nil && len(turns) == 1 && turns[0].TurnIndex == item.TurnIndex && turns[0].CompletedAt != nil {
				session = strings.TrimPrefix(item.Summary, "Reply from ")
				return true
			}
		}
		return false
	})
	return session
}

// lastCall is the fake's last hook call for conversation.
func (f agyMemoryFixture) lastCall(t *testing.T, conversation string) fakeAgyCall {
	t.Helper()
	calls := readFakeAgyLines[fakeAgyCall](t, f.state, "calls.jsonl")
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].Conversation == conversation {
			if len(calls[i].Failures) > 0 {
				t.Fatalf("the hook call for %s failed: %q", conversation, calls[i].Failures)
			}
			return calls[i]
		}
	}
	t.Fatalf("no hook call for %s", conversation)
	return fakeAgyCall{}
}

// indexed is the thread the memory index routes session to, "" for none.
func (f agyMemoryFixture) indexed(t *testing.T, session string) string {
	t.Helper()
	entry, ok, err := agy.ReadMemorySession(agy.MemorySessionsRoot(f.app.configDir), session)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return ""
	}
	return entry.ThreadID
}

func writeUserFact(t *testing.T, app *App, name, description string) {
	t.Helper()
	dir := memory.UserDir(app.configDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(homeFact(description)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An agy thread receives its memory from the memory hook before each model
// call, not in its system prompt: whole at the first prompt, nothing while
// nothing changed, only a change after one, whole again after a checkpoint,
// the change again after a delivery the history lost, and only the changes
// after a resume.
// Only the thread's own session is routed: the session that registers the
// hooks, a subagent's conversation and an unknown one get nothing.
func TestAgyMemoryArrivesThroughTheHook(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	thread := f.thread(t, provider.RuntimeAuto)
	writeUserFact(t, f.app, "alpha.md", "Canary fact alpha.")

	session := f.send(t, thread, "hello")
	first := f.lastCall(t, session).Messages
	if len(first) != 2 || !strings.HasPrefix(first[1], memory.Heading) || !strings.Contains(first[1], "Canary fact alpha.") {
		t.Fatalf("the first prompt got %q, want the project and user parts whole", first)
	}
	if got := f.indexed(t, session); got != thread.ID {
		t.Fatalf("the index routes %s to %q, want %s", session, got, thread.ID)
	}
	opens := readFakeAgyLines[fakeAgyOpen](t, f.state, "opens.jsonl")
	for _, open := range opens {
		if open.Session != session && f.indexed(t, open.Session) != "" {
			t.Errorf("the index routes the hooks' session %s", open.Session)
		}
		if strings.Contains(open.Append, "Agent Overflow memory") || strings.Contains(open.Append, "Canary fact") {
			t.Errorf("session %s's system prompt carries memory:\n%s", open.Session, open.Append)
		}
	}

	if got := f.lastCall(t, f.send(t, thread, "again")).Messages; len(got) != 0 {
		t.Fatalf("an unchanged prompt got %q", got)
	}

	writeUserFact(t, f.app, "beta.md", "Canary fact beta.")
	changed := f.lastCall(t, f.send(t, thread, "after beta")).Messages
	if len(changed) != 1 || !strings.HasPrefix(changed[0], memory.ChangesHeading) || !strings.Contains(changed[0], "Canary fact beta.") ||
		strings.Contains(changed[0], "Canary fact alpha.") {
		t.Fatalf("the prompt after a change got %q, want only the change", changed)
	}

	f.send(t, thread, "please compact")
	whole := f.lastCall(t, f.send(t, thread, "after the checkpoint")).Messages
	if len(whole) != 2 || !strings.HasPrefix(whole[0], memory.Heading) || !strings.HasPrefix(whole[1], memory.Heading) {
		t.Fatalf("the prompt after a checkpoint got %q, want both parts whole", whole)
	}

	writeUserFact(t, f.app, "gamma.md", "Canary fact gamma.")
	if got := f.lastCall(t, f.send(t, thread, "please drop")).Messages; len(got) != 1 {
		t.Fatalf("the dropped prompt got %q, want the change", got)
	}
	resent := f.lastCall(t, f.send(t, thread, "after the drop")).Messages
	if len(resent) != 1 || !strings.HasPrefix(resent[0], memory.ChangesHeading) || !strings.Contains(resent[0], "Canary fact gamma.") {
		t.Fatalf("the prompt after a lost delivery got %q, want the change again", resent)
	}

	f.send(t, thread, "please subagent")
	for _, conversation := range []string{session + "-subagent", "agy-memory-unknown"} {
		if got := f.lastCall(t, conversation).Messages; len(got) != 0 {
			t.Errorf("conversation %s got %q", conversation, got)
		}
	}

	// A stop removes the entry; the resumed session is indexed again and
	// receives only what changed while it was stopped.
	if err := f.app.StopSession(thread.ID); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the stopped session's index entry to go", func() bool { return f.indexed(t, session) == "" })
	writeUserFact(t, f.app, "delta.md", "Canary fact delta.")
	resumed := f.send(t, thread, "after the resume")
	if resumed != session {
		t.Fatalf("the restart opened %s, want a resume of %s", resumed, session)
	}
	after := f.lastCall(t, resumed).Messages
	if len(after) != 1 || !strings.HasPrefix(after[0], memory.ChangesHeading) || !strings.Contains(after[0], "Canary fact delta.") ||
		strings.Contains(after[0], "Canary fact gamma.") {
		t.Fatalf("the resumed session got %q, want only the change", after)
	}
	if got := f.indexed(t, session); got != thread.ID {
		t.Fatalf("the resumed session is routed to %q", got)
	}
}

// A read-only thread's process runs both hooks: its memory arrives through
// the memory hook, and the gate still denies a write.
func TestAgyReadOnlyProcessRunsTheMemoryHookAndTheGate(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	thread := f.thread(t, provider.RuntimeReadOnly)
	writeUserFact(t, f.app, "alpha.md", "Canary fact alpha.")
	session := f.send(t, thread, "hello")
	if got := f.lastCall(t, session).Messages; len(got) != 2 || !strings.Contains(got[1], "Canary fact alpha.") {
		t.Fatalf("the read-only thread got %q", got)
	}

	folders, err := os.ReadDir(agy.HookFoldersRoot(f.app.configDir))
	if err != nil || len(folders) != 1 {
		t.Fatalf("hook folders = %v (%v), want the read-only process's", folders, err)
	}
	raw, err := os.ReadFile(filepath.Join(agy.HookFoldersRoot(f.app.configDir), folders[0].Name(), ".agents", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hooks map[string]map[string][]map[string]any
	if err := json.Unmarshal(raw, &hooks); err != nil {
		t.Fatal(err)
	}
	var gate string
	var memoryHook bool
	for _, events := range hooks {
		if groups := events["PreToolUse"]; len(groups) == 1 {
			if inner, ok := groups[0]["hooks"].([]any); ok && len(inner) == 1 {
				gate, _ = inner[0].(map[string]any)["command"].(string)
			}
		}
		if handlers := events["PreInvocation"]; len(handlers) == 1 && strings.Contains(handlers[0]["command"].(string), agy.MemoryContextSubcommand) {
			memoryHook = true
		}
	}
	if len(hooks) != 2 || !memoryHook || !strings.Contains(gate, agy.ReadOnlyGateSubcommand) {
		t.Fatalf("the read-only process's hooks.json = %s, want the memory hook and the gate", raw)
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", gate)
	cmd.Stdin = strings.NewReader(`{"conversationId":"c","hookEventName":"PreToolUse","toolCall":{"id":"t","name":"write_file","args":{"Path":"/tmp/x"}}}`)
	out, err := cmd.Output()
	if err != nil || !bytes.Contains(out, []byte(`"decision":"deny"`)) {
		t.Fatalf("the gate answered a write with %s (%v)", out, err)
	}
}

// An assistant's agy session receives its standing instructions and its own
// memory through the hook.
func TestAgyAssistantReceivesItsHomeFilesThroughTheHook(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	thread := f.thread(t, provider.RuntimeAuto)
	row := testAssistant(t, f.app, thread.ID)
	writeHomeFile(t, row.Home, agenthome.InstructionsFile, "Canary standing instruction.\n")
	writeHomeFile(t, row.Home, "memory/a.md", homeFact("Canary home fact."))
	session := f.send(t, thread, "hello")
	messages := f.lastCall(t, session).Messages
	instructions := slices.IndexFunc(messages, func(m string) bool { return strings.Contains(m, "### Your standing instructions") })
	home := slices.IndexFunc(messages, func(m string) bool { return strings.Contains(m, "### Your memory (") })
	if instructions < 0 || home < 0 || !strings.Contains(messages[instructions], "Canary standing instruction.") ||
		!strings.Contains(messages[home], "Canary home fact.") {
		t.Fatalf("the assistant's first prompt got %q", messages)
	}
}

// A session the app cannot index starts without its memory, and the thread
// says so.
func TestAgyMemoryIndexFailureIsAWarning(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	thread := f.thread(t, provider.RuntimeAuto)
	if err := os.WriteFile(agy.MemorySessionsRoot(f.app.configDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	session := f.send(t, thread, "hello")
	if got := f.lastCall(t, session).Messages; len(got) != 0 {
		t.Fatalf("an unindexed session got %q", got)
	}
	waitfor.Until(t, "the warning row", func() bool {
		items, err := f.app.store.ListItems(thread.ID)
		if err != nil {
			return false
		}
		for _, item := range items {
			if strings.Contains(item.Summary, memoryUndelivered) && strings.Contains(item.Summary, "index the agy session") {
				return true
			}
		}
		return false
	})
}

// A thread that receives no memory gets no index entry, so the hook sends
// its session nothing.
func TestAgyThreadWithoutMemoryIsNotIndexed(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	if _, err := f.app.settings.Update(map[string]any{"sharedMemoryEnabled": false}); err != nil {
		t.Fatal(err)
	}
	thread := f.thread(t, provider.RuntimeAuto)
	writeUserFact(t, f.app, "alpha.md", "Canary fact alpha.")
	session := f.send(t, thread, "hello")
	if got := f.indexed(t, session); got != "" {
		t.Fatalf("a thread without memory is routed to %q", got)
	}
	if got := f.lastCall(t, session).Messages; len(got) != 0 {
		t.Fatalf("a thread without memory got %q", got)
	}
}
