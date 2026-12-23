package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/agenthome"
	"agent-overflow/internal/memory"
	"agent-overflow/internal/postshook"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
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
	return f.sendThen(t, thread, text, func() {})
}

// sendThen is send that runs between, while the reply may still be
// coming, once the send was accepted.
func (f agyMemoryFixture) sendThen(t *testing.T, thread store.Thread, text string, between func()) string {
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
	between()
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

// indexed is the thread the memory index of any live process routes
// session to, "" for none.
func (f agyMemoryFixture) indexed(t *testing.T, session string) string {
	t.Helper()
	thread := ""
	for _, dir := range f.indexes(t) {
		entry, ok, err := agy.ReadMemorySession(dir, session)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			thread = entry.ThreadID
		}
	}
	return thread
}

// indexes are the index folders of the live agy processes.
func (f agyMemoryFixture) indexes(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(agy.MemorySessionsRoot(f.app.configDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var dirs []string
	for _, entry := range entries {
		dirs = append(dirs, filepath.Join(agy.MemorySessionsRoot(f.app.configDir), entry.Name()))
	}
	return dirs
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

// A read-only thread's process runs its hooks: its memory arrives through
// the memory hook, the gate still denies a write, and the turn-end check
// every agy process runs is beside them.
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
	var memoryHook, turnEnd bool
	for _, events := range hooks {
		for _, handlers := range events {
			for _, handler := range handlers {
				if command, _ := handler["command"].(string); strings.Contains(command, postshook.Subcommand) {
					turnEnd = true
				}
			}
		}
		if groups := events["PreToolUse"]; len(groups) == 1 {
			if inner, ok := groups[0]["hooks"].([]any); ok && len(inner) == 1 {
				gate, _ = inner[0].(map[string]any)["command"].(string)
			}
		}
		if handlers := events["PreInvocation"]; len(handlers) == 1 && strings.Contains(handlers[0]["command"].(string), agy.MemoryContextSubcommand) {
			memoryHook = true
		}
	}
	if len(hooks) != 3 || !memoryHook || !turnEnd || !strings.Contains(gate, agy.ReadOnlyGateSubcommand) {
		t.Fatalf("the read-only process's hooks.json = %s, want the memory hook, the gate and the turn-end check", raw)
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

// An assistant's agy session is told who it is and how it works by the hook,
// not by its system prompt, which agy keeps from the conversation's opening:
// first and whole, again after a checkpoint and after the assistant's name
// changed, and never while nothing did. When the thread is no longer the
// assistant's, the conversation is told so once.
func TestAgyAssistantInstructionsStayCurrent(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	thread := f.thread(t, provider.RuntimeAuto)
	testAssistant(t, f.app, thread.ID)
	const heading = "## Agent Overflow assistant instructions\n"
	prompt := func(text string) (block string, others int) {
		t.Helper()
		messages := f.lastCall(t, f.send(t, thread, text)).Messages
		for i, message := range messages {
			if !strings.HasPrefix(message, heading) {
				others++
				continue
			}
			if i != 0 || block != "" {
				t.Fatalf("%q got %q, want the instructions once and first", text, messages)
			}
			block = message
		}
		return block, others
	}
	first, others := prompt("hello")
	if !strings.Contains(first, agenthome.BaseInstructions) || !strings.Contains(first, "supersede every earlier copy") || others == 0 {
		t.Fatalf("the first prompt got %q and %d parts of memory", first, others)
	}
	for _, open := range readFakeAgyLines[fakeAgyOpen](t, f.state, "opens.jsonl") {
		if strings.Contains(open.Append, "<ao:post>") {
			t.Fatalf("session %s's system prompt carries the instructions:\n%s", open.Session, open.Append)
		}
	}
	if again, others := prompt("again"); again != "" || others != 0 {
		t.Fatalf("an unchanged prompt got %q and %d parts of memory", again, others)
	}
	f.send(t, thread, "please compact")
	if whole, _ := prompt("after the checkpoint"); !strings.Contains(whole, agenthome.BaseInstructions) {
		t.Fatalf("the prompt after a checkpoint got %q", whole)
	}

	restart := func() {
		t.Helper()
		if err := f.app.StopSession(thread.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.app.store.UpdateTitle(thread.ID, "Renamed Lead"); err != nil {
		t.Fatal(err)
	}
	restart()
	if renamed, _ := prompt("after the rename"); !strings.Contains(renamed, `standing agent "Renamed Lead"`) || !strings.Contains(renamed, agenthome.BaseInstructions) {
		t.Fatalf("the prompt after a rename got %q", renamed)
	}

	successor := f.thread(t, provider.RuntimeAuto)
	placeInAssistantHome(t, f.app, successor.ID, thread.ID)
	if _, err := f.app.store.HandOffAssistant(thread.ID, successor.ID, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	restart()
	if ended, _ := prompt("after the hand-off"); !strings.Contains(ended, "no longer this assistant") || strings.Contains(ended, agenthome.BaseInstructions) {
		t.Fatalf("the past thread's prompt got %q", ended)
	}
	if again, _ := prompt("and again"); again != "" {
		t.Fatalf("the past thread was told again: %q", again)
	}
}

// A thread that is no longer the assistant's is told once that its
// instructions ended, whether or not it still receives memory (shared memory
// on or off). A session whose hook could not be set up says so, and the
// next one still tells it, with the whole memory again. A notice the
// conversation lost is sent again, by a new process too. Once the
// conversation holds it no session tells it again.
func TestAPastAgyAssistantIsTold(t *testing.T) {
	t.Parallel()
	for name, shared := range map[string]bool{"shared memory on": true, "shared memory off": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAgyMemoryFixture(t)
			writeUserFact(t, f.app, "alpha.md", "Canary fact alpha.")
			thread := f.thread(t, provider.RuntimeAuto)
			testAssistant(t, f.app, thread.ID)
			if _, err := f.app.settings.Update(map[string]any{"sharedMemoryEnabled": shared}); err != nil {
				t.Fatal(err)
			}
			messages := func(text string) string {
				t.Helper()
				return strings.Join(f.lastCall(t, f.send(t, thread, text)).Messages, "\n")
			}
			if first := messages("hello"); !strings.Contains(first, agenthome.BaseInstructions) || !strings.Contains(first, "Canary fact alpha.") {
				t.Fatalf("the assistant's first prompt got %q", first)
			}
			messages("again")
			successor := f.thread(t, provider.RuntimeAuto)
			placeInAssistantHome(t, f.app, successor.ID, thread.ID)
			if _, err := f.app.store.HandOffAssistant(thread.ID, successor.ID, time.Now().UnixMilli()); err != nil {
				t.Fatal(err)
			}
			restart := func() {
				t.Helper()
				if err := f.app.StopSession(thread.ID); err != nil {
					t.Fatal(err)
				}
			}
			told := func(text string) {
				t.Helper()
				got := messages(text)
				if strings.Count(got, "no longer this assistant") != 1 || strings.Contains(got, agenthome.BaseInstructions) || strings.Contains(got, "Canary fact alpha.") != shared {
					t.Fatalf("%q got %q, want that the instructions ended, and the memory: %v", text, got, shared)
				}
			}

			restart()
			past, err := f.app.store.GetThread(thread.ID)
			if err != nil {
				t.Fatal(err)
			}
			planFile, err := memory.PlanFile(f.app.configDir, thread.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(planFile); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(planFile, 0o700); err != nil {
				t.Fatal(err)
			}
			mem, err := f.app.readSessionMemory(past, standingAgentSession{}, true, false)
			if err != nil || mem.Hook != nil || len(mem.Problems) != 1 || mem.Problems[0].cost != assistantNotEnded {
				t.Fatalf("memory with no plan file = %+v (%v)", mem, err)
			}
			if err := os.Remove(planFile); err != nil {
				t.Fatal(err)
			}

			told("please drop")
			restart()
			told("after the hand-off")
			if again := messages("and again"); again != "" {
				t.Fatalf("the past thread was told again: %q", again)
			}
			restart()
			session := f.send(t, thread, "after a restart")
			if routed := f.indexed(t, session); (routed != "") != shared {
				t.Fatalf("the session with nothing left to be told is routed to %q", routed)
			}
			if routed := f.indexed(t, session); routed != "" {
				if got := f.lastCall(t, session).Messages; len(got) != 0 {
					t.Fatalf("a session with nothing new got %q", got)
				}
			}
		})
	}
}

// memoryRoutes counts the index entries of session in every live
// process's index.
func (f agyMemoryFixture) memoryRoutes(t *testing.T, session string) int {
	t.Helper()
	n := 0
	for _, dir := range f.indexes(t) {
		if _, ok, err := agy.ReadMemorySession(dir, session); err != nil {
			t.Fatal(err)
		} else if ok {
			n++
		}
	}
	return n
}

// routes reports whether the index folder index routes session.
func (f agyMemoryFixture) routes(t *testing.T, index, session string) bool {
	t.Helper()
	_, ok, err := agy.ReadMemorySession(index, session)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// soleIndex is the one live process's index folder, which must route
// session.
func (f agyMemoryFixture) soleIndex(t *testing.T, session string) string {
	t.Helper()
	indexes := f.indexes(t)
	if len(indexes) != 1 || !f.routes(t, indexes[0], session) {
		t.Fatalf("indexes %q, want one that routes %s", indexes, session)
	}
	return indexes[0]
}

// otherIndex is the one index folder besides index.
func (f agyMemoryFixture) otherIndex(t *testing.T, index string) string {
	t.Helper()
	others := slices.DeleteFunc(f.indexes(t), func(dir string) bool { return dir == index })
	if len(others) != 1 {
		t.Fatalf("indexes besides %s: %q, want one", index, others)
	}
	return others[0]
}

// exitWatchDone reports whether the exit watch of conn's process, which
// deletes the process's index, has finished (trackAgyProcess).
func (f agyMemoryFixture) exitWatchDone(t *testing.T, conn provider.Connection) bool {
	t.Helper()
	c, ok := conn.(*acp.Conn)
	if !ok {
		t.Fatalf("connection %T, want an agy one", conn)
	}
	p := &f.app.agyProcesses
	p.mu.Lock()
	defer p.mu.Unlock()
	_, live := p.processes[c]
	return !live
}

// requireMemoryHookOn fails t unless call ran exactly one memory hook, the
// one that reads index.
func (f agyMemoryFixture) requireMemoryHookOn(t *testing.T, call fakeAgyCall, index string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := agy.MemoryContextHook(exe, f.app.configDir, index)
	if err != nil {
		t.Fatal(err)
	}
	memoryHooks := slices.DeleteFunc(slices.Clone(call.Hooks), func(command string) bool {
		return !strings.Contains(command, agy.MemoryContextSubcommand)
	})
	if len(memoryHooks) != 1 || memoryHooks[0] != want.Command {
		t.Fatalf("the prompt ran memory hooks %q, want only %q", memoryHooks, want.Command)
	}
}

// holdAgyIndex makes nothing removable from index, so neither a session's
// release nor its process's exit deletes an entry from it, until the
// returned function or the test's end. A user who may unlink from a
// read-only folder, as root may, cannot hold it, so the test is skipped.
func holdAgyIndex(t *testing.T, index string) (letGo func()) {
	t.Helper()
	probe := t.TempDir()
	entry := filepath.Join(probe, "entry")
	if err := os.WriteFile(entry, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(probe, 0o500); err != nil {
		t.Fatal(err)
	}
	removeErr := os.Remove(entry)
	if err := os.Chmod(probe, 0o700); err != nil {
		t.Fatal(err)
	}
	if removeErr == nil {
		t.Skip("this user may remove a file from a read-only folder, so the test cannot keep the dead process's index")
	}
	if !errors.Is(removeErr, os.ErrPermission) {
		t.Fatal(removeErr)
	}
	if err := os.Chmod(index, 0o500); err != nil {
		t.Fatal(err)
	}
	restore := sync.OnceValue(func() error { return os.Chmod(index, 0o700) })
	t.Cleanup(func() {
		if err := restore(); err != nil {
			t.Errorf("let %s be removed: %v", index, err)
		}
	})
	return func() {
		t.Helper()
		if err := restore(); err != nil {
			t.Fatal(err)
		}
	}
}

// A session that resumes a dead process's conversation with memory off
// gets nothing, even while the dead process's index still routes the
// session to the thread's memory: the replacement process's hook reads only
// its own index, which is empty. The dead session started with memory on,
// so its process's index holds its entry.
func TestAgyMemoryOffReplacementGetsNoMemory(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	thread := f.thread(t, provider.RuntimeAuto)
	writeUserFact(t, f.app, "alpha.md", "Canary fact alpha.")
	session := f.send(t, thread, "hello")
	dead, ok := f.app.sessionManager().get(thread.ID)
	if !ok {
		t.Fatal("no live session after the first prompt")
	}
	old := f.soleIndex(t, session)
	holdAgyIndex(t, old)
	// Memory goes off while the first session runs with it on. The app may
	// start the replacement on its own as soon as the process dies, and a
	// session reads the setting when it starts, so it is off before the death.
	if _, err := f.app.settings.Update(map[string]any{"sharedMemoryEnabled": false}); err != nil {
		t.Fatal(err)
	}
	// The process dies under the prompt, so the send may fail with it.
	if _, err := f.app.SendMessageWithOptions(context.Background(), thread.ID, "please die", pageSendOptions(uuid.NewString())); err != nil {
		t.Logf("send \"please die\": %v", err)
	}
	waitfor.Until(t, "the dead session to leave the thread", func() bool {
		live, ok := f.app.sessionManager().get(thread.ID)
		return !ok || live.Token != dead.Token
	})
	writeUserFact(t, f.app, "beta.md", "Canary fact beta.")
	if resumed := f.send(t, thread, "after the death"); resumed != session {
		t.Fatalf("the restart opened %s, want a resume of %s", resumed, session)
	}
	if !f.routes(t, old, session) {
		t.Fatal("the dead process's index lost its entry, so the replacement ran without it")
	}
	replacement := f.otherIndex(t, old)
	if f.routes(t, replacement, session) {
		t.Fatalf("the memory-off replacement's index %s routes %s", replacement, session)
	}
	call := f.lastCall(t, session)
	f.requireMemoryHookOn(t, call, replacement)
	if len(call.Messages) != 0 {
		t.Fatalf("the memory-off replacement got %q", call.Messages)
	}
}

// A history the hook cannot read tells the thread once, at the end of a
// turn, that memory reaches agy without confirmation.
func TestAgyUnconfirmedMemoryWarnsTheThreadOnce(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	thread := f.thread(t, provider.RuntimeAuto)
	writeUserFact(t, f.app, "alpha.md", "Canary fact alpha.")
	session := f.send(t, thread, "please hide")
	if got := f.lastCall(t, session).Messages; len(got) != 2 {
		t.Fatalf("the first hidden prompt got %q, want the memory whole", got)
	}
	warnings := func() int {
		items, err := f.app.store.ListItems(thread.ID)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, item := range items {
			if strings.Contains(item.Summary, memoryUnconfirmed) && strings.Contains(item.Summary, "artifact folder") {
				n++
			}
		}
		return n
	}
	waitfor.Until(t, "the warning row", func() bool { return warnings() == 1 })
	if got := f.lastCall(t, f.send(t, thread, "please hide again")).Messages; len(got) != 0 {
		t.Fatalf("the second hidden prompt got %q, want nothing", got)
	}
	f.send(t, thread, "visible")
	f.app.memoryReports.wg.Wait()
	if n := warnings(); n != 1 {
		t.Fatalf("warning rows = %d, want one", n)
	}
}

// The release of a session whose process died runs after agy's
// "disconnected", which starts the resume of the same conversation; a
// release that lands after the resumed session published its route
// removes only its own, so the resumed session keeps its memory. The dead
// process's index is held until its exit watch is done, so only the late
// release can remove the dead session's entry.
func TestAgyLateReleaseKeepsTheResumedSessionsRoute(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	thread := f.thread(t, provider.RuntimeAuto)
	writeUserFact(t, f.app, "alpha.md", "Canary fact alpha.")
	held, letGo := make(chan struct{}), make(chan struct{})
	// Every way out of the test lets a held release go, so a release that
	// arrives after a failed wait does not block forever.
	release := sync.OnceFunc(func() { close(letGo) })
	defer release()
	var armed atomic.Bool
	var session string
	f.app.agyMemoryRouteRemovalForTest = func(id string) {
		if id == session && armed.CompareAndSwap(true, false) {
			close(held)
			<-letGo
		}
	}
	session = f.send(t, thread, "hello")
	dead, ok := f.app.sessionManager().get(thread.ID)
	if !ok {
		t.Fatal("no live session after the first prompt")
	}
	old := f.soleIndex(t, session)
	unhold := holdAgyIndex(t, old)
	armed.Store(true)
	opts := pageSendOptions(uuid.NewString())
	// The process dies under the prompt, so the send may fail with it.
	if _, err := f.app.SendMessageWithOptions(context.Background(), thread.ID, "please die", opts); err != nil {
		t.Logf("send \"please die\": %v", err)
	}
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the dead session's release did not reach its route")
	}
	waitfor.Until(t, "the dead session to leave the thread", func() bool {
		live, ok := f.app.sessionManager().get(thread.ID)
		return !ok || live.Token != dead.Token
	})
	writeUserFact(t, f.app, "beta.md", "Canary fact beta.")
	if resumed := f.send(t, thread, "after the death"); resumed != session {
		t.Fatalf("the restart opened %s, want a resume of %s", resumed, session)
	}
	if got := f.lastCall(t, session).Messages; len(got) != 1 || !strings.Contains(got[0], "Canary fact beta.") {
		t.Fatalf("the resumed session got %q, want the change", got)
	}
	replacement := f.otherIndex(t, old)
	if !f.routes(t, old, session) || !f.routes(t, replacement, session) {
		t.Fatalf("after the resume, the dead index routes %s: %t, the replacement's: %t; want both",
			session, f.routes(t, old, session), f.routes(t, replacement, session))
	}
	waitfor.Until(t, "the dead process's exit watch to finish", func() bool { return f.exitWatchDone(t, dead.Conn) })
	unhold()
	release()
	waitfor.Until(t, "the late release to remove the dead session's entry", func() bool { return !f.routes(t, old, session) })
	if !f.routes(t, replacement, session) {
		t.Fatal("the late release removed the resumed session's route")
	}
	writeUserFact(t, f.app, "gamma.md", "Canary fact gamma.")
	if got := f.lastCall(t, f.send(t, thread, "after the release")).Messages; len(got) != 1 || !strings.Contains(got[0], "Canary fact gamma.") {
		t.Fatalf("the resumed session got %q after the late release, want the change", got)
	}
}

// A release that runs before its session's route is published leaves no
// route: a closed route never publishes.
func TestAgyMemoryRouteClosedBeforePublicationStaysClosed(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	index, err := agy.CreateMemorySessions(agy.MemorySessionsRoot(f.app.configDir))
	if err != nil {
		t.Fatal(err)
	}
	conn := &acp.Conn{}
	f.app.agyProcesses.mu.Lock()
	f.app.agyProcesses.processes = map[*acp.Conn]agyProcess{conn: {index: index}}
	f.app.agyProcesses.mu.Unlock()
	route := &agyMemoryRoute{app: f.app}
	route.close()
	plan := memory.Plan{}
	mem := sessionMemory{Plan: &plan, Hook: &provider.SessionStartHook{}}
	if err := route.publish(conn, "thread-1", "agy-closed-1", mem); err != nil {
		t.Fatal(err)
	}
	if n := f.memoryRoutes(t, "agy-closed-1"); n != 0 {
		t.Fatalf("a closed route published %d entries", n)
	}
}

// A process whose memory hook cannot be set up still starts: a thread with
// memory runs without it and says so, a thread without memory says
// nothing, and a read-only thread, which needs its gate, does not start.
func TestAgyMemorySetupFailureDoesNotStopTheStart(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	if err := os.WriteFile(agy.HookFoldersRoot(f.app.configDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	warned := func(thread store.Thread) bool {
		items, err := f.app.store.ListItems(thread.ID)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(items, func(item store.Item) bool { return strings.Contains(item.Summary, memoryUndelivered) })
	}
	withMemory := f.thread(t, provider.RuntimeAuto)
	writeUserFact(t, f.app, "alpha.md", "Canary fact alpha.")
	session := f.send(t, withMemory, "hello")
	if got := f.indexed(t, session); got != "" {
		t.Fatalf("a session on a process without the memory hook is routed to %q", got)
	}
	waitfor.Until(t, "the warning row", func() bool { return warned(withMemory) })
	opens := readFakeAgyLines[fakeAgyOpen](t, f.state, "opens.jsonl")
	if len(opens) != 1 || opens[0].Session != session {
		t.Fatalf("opens = %+v, want only the thread's session, with no hooks' session", opens)
	}

	if _, err := f.app.settings.Update(map[string]any{"sharedMemoryEnabled": false}); err != nil {
		t.Fatal(err)
	}
	without := f.thread(t, provider.RuntimeAuto)
	f.send(t, without, "hello")
	if warned(without) {
		t.Fatal("a thread without memory was warned that its memory is missing")
	}

	readOnly := f.thread(t, provider.RuntimeReadOnly)
	if err := f.app.startSessionTakingLock(context.Background(), readOnly.ID); err == nil || !strings.Contains(err.Error(), "agy-hooks") {
		t.Fatalf("read-only start = %v, want the hook folder refused", err)
	}
	if _, ok := f.app.sessionManager().get(readOnly.ID); ok {
		t.Fatal("a read-only thread started without its gate")
	}
}

// A process whose index folder cannot be made starts without the memory
// hook, and a thread with memory on it says so.
func TestAgyMemoryIndexFailureIsAWarning(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	thread := f.thread(t, provider.RuntimeAuto)
	if err := os.WriteFile(agy.MemorySessionsRoot(f.app.configDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.send(t, thread, "hello")
	waitfor.Until(t, "the warning row", func() bool {
		items, err := f.app.store.ListItems(thread.ID)
		if err != nil {
			return false
		}
		for _, item := range items {
			if strings.Contains(item.Summary, memoryUndelivered) && strings.Contains(item.Summary, "create the agy memory sessions index") {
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
