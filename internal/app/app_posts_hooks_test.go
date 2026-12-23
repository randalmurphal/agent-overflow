package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"agent-overflow/internal/codexmodels"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/waitfor"

	"agent-overflow/internal/postshook"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/threadmcp"
	"agent-overflow/internal/threadtools"
	"agent-overflow/internal/triage"

	"github.com/google/uuid"
)

// mockClaudeHoldingTheTurnWithArgs makes the fixture's Claude a mock that
// answers a thread's first message and holds its turn open, and records
// the argv each process starts with in the returned file.
func (f *requestFixture) mockClaudeHoldingTheTurnWithArgs(t *testing.T) (argv string) {
	t.Helper()
	argv = filepath.Join(t.TempDir(), "argv")
	answer := []string{
		mockClaudeInitLine,
		`{"type":"assistant","message":{"id":"msg-hold","role":"assistant","content":[{"type":"text","text":"working"}]}}`,
	}
	var script strings.Builder
	script.WriteString("#!/bin/sh\nset -u\nprintf '%s\\n' \"$@\" > " + stringsx.ShellQuote(argv) + "\nanswered=0\nwhile IFS= read -r line; do\n")
	script.WriteString("  case \"$line\" in\n    *'\"type\":\"user\"'*)\n")
	script.WriteString("      [ \"$answered\" = 1 ] && continue\n      answered=1\n")
	for _, wire := range answer {
		script.WriteString("      printf '%s\\n' " + stringsx.ShellQuote(wire) + "\n")
	}
	script.WriteString("      ;;\n  esac\ndone\n")
	binary := filepath.Join(t.TempDir(), "claude-holding.sh")
	mockexec.Write(t, binary, script.String())
	if _, err := f.app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatalf("set claude binary: %v", err)
	}
	return argv
}

// startHeldTurn sends thread a message and waits until the mock holds the
// turn it opened; it returns the inline settings the process started
// with.
func startHeldTurn(t *testing.T, a *App, thread store.Thread, argv string) map[string]any {
	t.Helper()
	if err := os.Remove(argv); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := a.SendMessageWithOptions(context.Background(), thread.ID, "hi", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("send: %v", err)
	}
	postsMarks(t, a, thread.ID)
	raw, err := os.ReadFile(argv)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	for i, arg := range args {
		if arg == "--settings" && i+1 < len(args) {
			var settings map[string]any
			if err := json.Unmarshal([]byte(args[i+1]), &settings); err != nil {
				t.Fatalf("settings %q: %v", args[i+1], err)
			}
			return settings
		}
	}
	t.Fatalf("no --settings in %q", args)
	return nil
}

// stopCommand is the command of the settings' one Stop handler, "" for
// none.
func stopCommand(t *testing.T, settings map[string]any) string {
	t.Helper()
	hooks, _ := settings["hooks"].(map[string]any)
	groups, _ := hooks["Stop"].([]any)
	if len(groups) == 0 {
		return ""
	}
	if len(groups) != 1 {
		t.Fatalf("Stop groups %v", groups)
	}
	handlers := groups[0].(map[string]any)["hooks"].([]any)
	if len(handlers) != 1 {
		t.Fatalf("Stop handlers %v", handlers)
	}
	return handlers[0].(map[string]any)["command"].(string)
}

// claudeStopInput is the main agent's Stop hook input as Claude sends it
// (claude-wire.md, Stop hook), in the session mockClaudeInitLine names.
const claudeStopInput = `{"session_id":"sess-request","transcript_path":"/t.jsonl","cwd":"/tmp","prompt_id":"p-1","permission_mode":"default","hook_event_name":"Stop","stop_hook_active":false,"last_assistant_message":"working"}`

// runHook runs a Stop hook command as the provider does, through a shell
// with its input on stdin, and returns what it printed.
func runHook(t *testing.T, command, input string) string {
	t.Helper()
	out, err := hookOutput(command, input)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// hookOutput is runHook for a goroutine other than the test's: it returns
// the hook's failure instead of failing the test.
func hookOutput(command, input string) (string, error) {
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Stdin = strings.NewReader(input)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("hook %q: %w", command, err)
	}
	return out.String(), nil
}

// eventQueueHasWaiter reports whether a drain waits on threadID's provider
// event queue: only a drain waits on it while it has room.
func eventQueueHasWaiter(a *App, threadID string) bool {
	q := a.providerEvents.lookup(threadID)
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.changed != nil
}

// postTurnEnd sends a check to the endpoint as the hook does, under id with
// secret, and returns the status and body.
func postTurnEnd(t *testing.T, url, id, secret, input string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+id, strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(postshook.SecretHeader, secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body bytes.Buffer
	if _, err := body.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body.String()
}

func readGrantFile(t *testing.T, path string) postshook.Grant {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var grant postshook.Grant
	if err := json.Unmarshal(raw, &grant); err != nil {
		t.Fatal(err)
	}
	return grant
}

// A posts session's Claude runs the turn-end check, which reaches the app
// through the hook this executable is: the open posts turn is reminded
// once in Claude's block output, and every other check lets the turn end.
// A Stop accepted for the turn lets it end even with no request open on
// the thread, and the Stop's release takes that back. A check under a wrong secret, an
// unknown grant, or an agy conversation the grant does not route is
// refused. A thread that is not a posts session runs no check.
func TestAPostsTurnIsRemindedOnceThroughItsHook(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)

	if command := stopCommand(t, startHeldTurn(t, f.app, f.caller, argv)); command != "" {
		t.Fatalf("a thread that is not a posts session runs the check %q", command)
	}

	if access, _ := f.app.threadMCPServer().Access(f.caller.ID); access.Posts {
		t.Fatal("a thread that is not a posts session has the posts tools")
	}

	target, _ := f.assistantTarget(t, "Reviewer.")
	command := stopCommand(t, startHeldTurn(t, f.app, target, argv))
	requirePostsRegistration(t, f.app, target.ID, `{"claudecode/toolUseId":"toolu_x"}`, provider.ToolCaller{ToolUse: "toolu_x"})
	grantPath := grantOf(t, f.app, target.ID, command).path
	const input = claudeStopInput

	live, _ := f.app.sessionManager().get(target.ID)
	accepted := f.app.acceptStop(target.ID, live.Token, f.app.triageRouter().SampleInterrupt(target.ID).Turn)
	if out := runHook(t, command, input); out != "" {
		t.Fatalf("a stopped turn was answered %q", out)
	}
	accepted.Release()

	grant := readGrantFile(t, grantPath)
	if status, _ := postTurnEnd(t, grant.URL, grant.ID, grant.Secret+"x", input); status != http.StatusForbidden {
		t.Fatalf("a wrong secret answered %d", status)
	}
	if status, _ := postTurnEnd(t, grant.URL, "unknown", grant.Secret, input); status != http.StatusNotFound {
		t.Fatalf("an unknown grant answered %d", status)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	agyGrant, _, err := f.app.agyTurnEndGrant(exe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.app.revokeAgyTurnEnd(agyGrant) })
	if status, _ := postTurnEnd(t, grant.URL, agyGrant.id, agyGrant.secret, `{"conversationId":"conv-1"}`); status != http.StatusNotFound {
		t.Fatalf("a conversation the agy grant does not route answered %d", status)
	}

	if out := runHook(t, command, input); out != `{"decision":"block","reason":"`+postsReminder+`"}` {
		t.Fatalf("the posts turn was answered %q", out)
	}
	if out := runHook(t, command, input); out != "" {
		t.Fatalf("the reminded turn was answered %q", out)
	}
}

// A posts session whose turn-end check cannot be set up starts without it,
// and its thread gets the one warning, which names the setup failure.
func TestAPostsSessionWithoutItsCheckIsWarnedWhy(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)
	// A file where the grants folder goes: no grant can be written.
	root := postshook.GrantsRoot(f.app.configDir)
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	target, _ := f.assistantTarget(t, "Reviewer.")
	if command := stopCommand(t, startHeldTurn(t, f.app, target, argv)); command != "" {
		t.Fatalf("a session whose check could not be set up runs %q", command)
	}
	if warnings := turnEndCheckWarnings(t, f.app, target.ID); len(warnings) != 1 || !strings.HasPrefix(warnings[0], "Agent Overflow did not receive the turn-end check in this session (setting it up failed: create the turn-end grant folder: ") {
		t.Fatalf("warnings %q", warnings)
	}
}

// turnEndCheckWarnings is the turn-end check warnings in threadID's
// timeline.
func turnEndCheckWarnings(t *testing.T, a *App, threadID string) []string {
	t.Helper()
	rows, err := a.store.ListItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	var warnings []string
	for _, row := range rows {
		if row.Kind == "notification" && row.ToolName == store.TurnEndCheckNotificationKind {
			warnings = append(warnings, row.Summary)
		}
	}
	return warnings
}

// An agy posts session's turn ends are answered under its process's grant
// once the session's conversation is routed, in agy's block output.
func TestAnAgyConversationIsRemindedInAgysOutput(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)
	target, _ := f.assistantTarget(t, "Reviewer.")
	startHeldTurn(t, f.app, target, argv)
	live, ok := f.app.sessionManager().get(target.ID)
	if !ok {
		t.Fatal("no session")
	}
	token := live.Token
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	grant, handler, err := f.app.agyTurnEndGrant(exe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.app.revokeAgyTurnEnd(grant) })
	// The check is the main agent's when its conversation is the one the
	// session's init named, as an agy session's own is.
	stored, err := f.app.store.GetThread(target.ID)
	if err != nil || stored.SessionRef == "" {
		t.Fatalf("the session's init named no conversation: %q, %v", stored.SessionRef, err)
	}
	conversation := stored.SessionRef
	f.app.routeAgyTurnEnd(grant, conversation, turnEndSession{threadID: target.ID, token: token})
	input := `{"conversationId":"` + conversation + `","rootConversationId":"` + conversation + `","hookEventName":"Stop","continuationActive":false}`
	if out := runHook(t, handler.Command, input); out != `{"decision":"continue","reason":"`+postsReminder+`"}` {
		t.Fatalf("the agy posts turn was answered %q", out)
	}
	f.app.revokeTurnEnd(target.ID, token)
	if status, _ := postTurnEnd(t, readGrantFile(t, grant.path).URL, grant.id, grant.secret, input); status != http.StatusNotFound {
		t.Fatalf("a revoked session's conversation answered %d", status)
	}
}

// grantOf is the one grant serving a registration of threadID, and checks
// that command reads its file, which is named by its id.
func grantOf(t *testing.T, a *App, threadID, command string) *turnEndGrant {
	t.Helper()
	a.postsHooks.mu.Lock()
	defer a.postsHooks.mu.Unlock()
	var found *turnEndGrant
	for _, grant := range a.postsHooks.grants {
		if grant.session.threadID == threadID {
			if found != nil {
				t.Fatalf("%s has two grants", threadID)
			}
			found = grant
		}
	}
	if found == nil {
		t.Fatalf("%s has no grant", threadID)
	}
	if want := filepath.Join(postshook.GrantsRoot(a.configDir), found.id+".json"); found.path != want {
		t.Fatalf("grant file %s, want %s", found.path, want)
	}
	if !strings.HasSuffix(command, " "+postshook.Subcommand+" "+stringsx.ShellQuote(found.path)) {
		t.Fatalf("Stop command %q does not read %s", command, found.path)
	}
	return found
}

// Each grant has its own file, which goes with the grant: a registration's
// revocation removes its file and leaves another's of the same thread, and
// the thread's deletion removes the rest. A revoked grant is refused.
func TestAGrantsFileGoesWithIt(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	issue := func(token string) *provider.TurnEndHook {
		hook, err := app.sessionTurnEndHook("t1", token, agy.TurnEndReminder, claude.TurnEndCaller)
		if err != nil {
			t.Fatal(err)
		}
		return hook
	}
	first := issue("first")
	firstGrant := grantOf(t, app, "t1", first.Command)
	second := issue("second")
	app.revokeSessionMCP("t1", "first")
	secondGrant := grantOf(t, app, "t1", second.Command)
	if _, err := os.Stat(firstGrant.path); !os.IsNotExist(err) {
		t.Fatalf("a revoked grant's file stayed: %v", err)
	}
	stored := readGrantFile(t, secondGrant.path)
	if stored.ID != secondGrant.id || stored.Secret != secondGrant.secret {
		t.Fatalf("the second grant's file holds %+v", stored)
	}
	if status, _ := postTurnEnd(t, stored.URL, firstGrant.id, firstGrant.secret, "{}"); status != http.StatusNotFound {
		t.Fatalf("a revoked grant answered %d", status)
	}

	app.forgetThreadMCP("t1")
	if _, err := os.Stat(secondGrant.path); !os.IsNotExist(err) {
		t.Fatalf("a grant file outlived its thread: %v", err)
	}
	app.postsHooks.mu.Lock()
	defer app.postsHooks.mu.Unlock()
	if len(app.postsHooks.grants) != 0 {
		t.Fatalf("grants left %v", app.postsHooks.grants)
	}
}

// The hook command of a retired registration cannot answer for the
// thread's live one: it finds no grant, so the live posts turn keeps its
// one reminder for its own check.
func TestARetiredRegistrationsCheckCannotSpendItsSuccessorsReminder(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)
	target, _ := f.assistantTarget(t, "Reviewer.")
	retired, err := f.app.sessionTurnEndHook(target.ID, "retired", claude.TurnEndReminder, claude.TurnEndCaller)
	if err != nil {
		t.Fatal(err)
	}
	f.app.revokeTurnEnd(target.ID, "retired")

	live := stopCommand(t, startHeldTurn(t, f.app, target, argv))
	grantOf(t, f.app, target.ID, live)
	const input = claudeStopInput
	if out := runHook(t, retired.Command, input); out != "" {
		t.Fatalf("the retired registration's check was answered %q", out)
	}
	if out := runHook(t, live, input); out != `{"decision":"block","reason":"`+postsReminder+`"}` {
		t.Fatalf("the live posts turn was answered %q", out)
	}
}

// A check whose hook gave up before the app decided it counts nothing:
// the posts turn keeps its one reminder for the next check.
func TestACheckItsHookGaveUpOnDecidesNothing(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)
	target, _ := f.assistantTarget(t, "Reviewer.")
	command := stopCommand(t, startHeldTurn(t, f.app, target, argv))
	grant := grantOf(t, f.app, target.ID, command)
	const input = claudeStopInput

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, threadmcp.HooksPath+grant.id, strings.NewReader(input))
	req.Header.Set(postshook.SecretHeader, grant.secret)
	rec := httptest.NewRecorder()
	f.app.serveTurnEnd(rec, req)
	if rec.Body.Len() != 0 {
		t.Fatalf("an abandoned check was answered %q", rec.Body.String())
	}
	if out := runHook(t, command, input); out != `{"decision":"block","reason":"`+postsReminder+`"}` {
		t.Fatalf("the posts turn was answered %q after an abandoned check", out)
	}
}

// A check is decided after the thread's events the app received before
// it: with the provider's end of one turn and start of the next still
// queued, the check waits for them and reminds the new turn, not the one
// that ended.
func TestACheckIsDecidedAfterTheEventsQueuedBeforeIt(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)
	target, _ := f.assistantTarget(t, "Reviewer.")
	command := stopCommand(t, startHeldTurn(t, f.app, target, argv))
	live, ok := f.app.sessionManager().get(target.ID)
	if !ok {
		t.Fatal("no session")
	}
	router := f.app.triageRouter()
	ended := router.SampleInterrupt(target.ID).Turn

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	handle := func(evt provider.ProviderEvent) {
		if err := router.Handle(evt); err != nil {
			t.Errorf("handle %s: %v", evt.Kind, err)
		}
	}
	f.app.providerEvents.enqueue(target.ID, provider.ProviderEvent{}, func(provider.ProviderEvent) { <-release })
	f.app.providerEvents.enqueue(target.ID, provider.ProviderEvent{
		Kind: provider.EventTurnComplete, ThreadID: target.ID, SessionToken: live.Token, Timestamp: time.Now(),
		TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn", OrdinaryModelEnd: true},
	}, handle)
	f.app.providerEvents.enqueue(target.ID, provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: target.ID, SessionToken: live.Token, TurnIndex: ended + 1, Timestamp: time.Now(),
	}, handle)

	type answer struct {
		out string
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		out, err := hookOutput(command, claudeStopInput)
		answered <- answer{out, err}
	}()
	waitfor.Until(t, "the check to wait for the queued events", func() bool {
		select {
		case got := <-answered:
			t.Fatalf("the check was answered %q (%v) before the queued events were handled", got.out, got.err)
		default:
		}
		return eventQueueHasWaiter(f.app, target.ID)
	})
	unblock()
	if got := <-answered; got.err != nil || got.out != `{"decision":"block","reason":"`+postsReminder+`"}` {
		t.Fatalf("the new turn was answered %q (%v)", got.out, got.err)
	}
	if router.DecideTurnEnd(target.ID, live.Token, nil, triage.NoPause) {
		t.Fatal("the check spent its reminder on the turn that had ended")
	}
}

// An agy process's grant routes each of its posts sessions' conversations
// to its own registration: retiring one leaves the other routed.
func TestAnAgyGrantRoutesEachConversationToItsRegistration(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	grant, _, err := app.agyTurnEndGrant(exe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.revokeAgyTurnEnd(grant) })
	first := turnEndSession{threadID: "t1", token: "first"}
	second := turnEndSession{threadID: "t2", token: "second"}
	app.routeAgyTurnEnd(grant, "conv-1", first)
	app.routeAgyTurnEnd(grant, "conv-2", second)
	for conversation, want := range map[string]turnEndSession{"conv-1": first, "conv-2": second} {
		if got, _, err := app.turnEndSessionOf(grant, []byte(`{"conversationId":"`+conversation+`"}`)); err != nil || got != want {
			t.Fatalf("%s routes to %+v (%v), want %+v", conversation, got, err, want)
		}
	}
	app.revokeTurnEnd("t1", "first")
	if _, _, err := app.turnEndSessionOf(grant, []byte(`{"conversationId":"conv-1"}`)); err == nil {
		t.Fatal("a retired registration's conversation is still routed")
	}
	if got, _, err := app.turnEndSessionOf(grant, []byte(`{"conversationId":"conv-2"}`)); err != nil || got != second {
		t.Fatalf("the live conversation routes to %+v (%v), want %+v", got, err, second)
	}
}

// dialedHooksFile dials a new agy process for app with a dial that fails
// after reading the hooks.json it was given; it returns that file, the
// process's index folder, and the grant files present while it dialed.
func dialedHooksFile(t *testing.T, app *App, readOnly bool) (hooks []byte, index string, grants []string) {
	t.Helper()
	dialErr := errors.New("stop at the dial")
	_, err := app.dialAgyProcess(t.Context(), readOnly, t.TempDir(), func(dir string) (*acp.Conn, error) {
		var err error
		if hooks, err = os.ReadFile(filepath.Join(dir, ".agents", "hooks.json")); err != nil {
			t.Fatal(err)
		}
		indexes, err := filepath.Glob(filepath.Join(agy.MemorySessionsRoot(app.configDir), "process-*"))
		if err != nil || len(indexes) != 1 {
			t.Fatalf("index folders %v: %v", indexes, err)
		}
		index = indexes[0]
		grants, err = filepath.Glob(filepath.Join(postshook.GrantsRoot(app.configDir), "*"))
		if err != nil {
			t.Fatal(err)
		}
		return nil, dialErr
	})
	if !errors.Is(err, dialErr) {
		t.Fatalf("dial: %v", err)
	}
	return hooks, index, grants
}

// Every agy process runs the turn-end check: its hooks.json is the memory
// hook, the read-only gate on a read-only process, and the check reading
// the process's grant, which a process that did not start does not keep.
func TestEveryAgyProcessRunsTheTurnEndCheck(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, readOnly := range []bool{false, true} {
		app, _ := setupE2EApp(t)
		todays := func(index string) []agy.HookHandler {
			memoryHook, err := agy.MemoryContextHook(exe, app.configDir, index)
			if err != nil {
				t.Fatal(err)
			}
			handlers := []agy.HookHandler{memoryHook}
			if readOnly {
				gate, err := agy.ReadOnlyGateHook(exe)
				if err != nil {
					t.Fatal(err)
				}
				handlers = append(handlers, gate)
			}
			return handlers
		}

		hooks, index, grants := dialedHooksFile(t, app, readOnly)
		if len(grants) != 1 {
			t.Fatalf("read-only %v: grants while dialing %v, want one", readOnly, grants)
		}
		command, err := postshook.Command(exe, grants[0])
		if err != nil {
			t.Fatal(err)
		}
		want, err := agy.HooksFile(append(todays(index), agy.TurnEndHook(provider.TurnEndHook{Command: command, TimeoutSeconds: postshook.TimeoutSeconds})))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(hooks, want) {
			t.Fatalf("read-only %v: hooks.json =\n%s\nwant\n%s", readOnly, hooks, want)
		}
		if _, err := os.Stat(grants[0]); !os.IsNotExist(err) {
			t.Fatalf("read-only %v: the grant outlived a process that did not start: %v", readOnly, err)
		}
		app.postsHooks.mu.Lock()
		left := len(app.postsHooks.grants)
		app.postsHooks.mu.Unlock()
		if left != 0 {
			t.Fatalf("read-only %v: %d grants left", readOnly, left)
		}
	}
}

// A posts session on an agy process that runs no turn-end check says why
// it has none.
func TestAnAgyProcessWithoutTheCheckSaysWhy(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	conn := &acp.Conn{}
	session := turnEndSession{threadID: "t1", token: "token"}
	if err := app.routeAgyTurnEndOf(conn, "conv-1", session); err == nil {
		t.Fatal("a process with no record routed the conversation")
	}
	setupErr := errors.New("hooks.json refused")
	app.agyProcesses.mu.Lock()
	app.agyProcesses.processes = map[*acp.Conn]agyProcess{conn: {turnEndErr: setupErr}}
	app.agyProcesses.mu.Unlock()
	if err := app.routeAgyTurnEndOf(conn, "conv-1", session); !errors.Is(err, setupErr) {
		t.Fatalf("route error = %v, want %v", err, setupErr)
	}
}

// startCodexPostsSession starts a Codex posts session on a mock app
// server whose thread is codex-posts and whose first turn is turn-1, and
// returns its thread and the grant its Stop hook reads.
func startCodexPostsSession(t *testing.T) (*requestFixture, string, *turnEndGrant) {
	t.Helper()
	f := newRequestFixture(t)
	requests := filepath.Join(t.TempDir(), "codex.jsonl")
	inner := testutil.WriteMockCodexSession(t, t.TempDir(), map[string]string{
		`"method":"initialize"`:   `{"jsonrpc":"2.0","id":%s,"result":{}}`,
		`"method":"thread/start"`: `{"jsonrpc":"2.0","id":%s,"result":{"thread":{"id":"codex-posts"}}}`,
		`"method":"config/read"`:  `{"jsonrpc":"2.0","id":%s,"result":{"config":{},"origins":{}}}`,
		`"method":"turn/start"`:   `{"jsonrpc":"2.0","id":%s,"result":{"turn":{"id":"turn-1","status":"inProgress","items":[]}}}`,
		"":                        `{"jsonrpc":"2.0","id":%s,"result":{}}`,
	})
	binary := mockexec.Write(t, filepath.Join(t.TempDir(), "codex.sh"),
		"#!/bin/bash\nif [ \"$1\" = --version ]; then echo 'codex-cli 0.160.0'; exit 0; fi\ntee -a '"+requests+"' | '"+inner+"'\n")
	f.app.providerDiscoveryCaches.CodexModels = codexmodels.NewWith(time.Minute, func(context.Context, string, procutil.Reaper) ([]provider.ModelInfo, error) {
		return provider.CodexModels, nil
	}, time.Now)
	if _, err := f.app.settings.Update(map[string]any{"codexBinaryPath": binary}); err != nil {
		t.Fatal(err)
	}
	target, err := createTestThread(t, f.app, string(provider.Codex), t.TempDir(), "gpt-5.6-sol", "chat")
	if err != nil {
		t.Fatal(err)
	}
	testAssistant(t, f.app, target.ID)
	if _, err := f.app.SendMessageWithOptions(context.Background(), target.ID, "hi", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("send: %v", err)
	}
	var stop []any
	waitfor.Until(t, "thread/start", func() bool {
		file, err := os.Open(requests)
		if err != nil {
			return false
		}
		defer func() { _ = file.Close() }()
		scanner := bufio.NewScanner(file)
		scanner.Buffer(nil, 1<<24)
		for scanner.Scan() {
			var req struct {
				Method string `json:"method"`
				Params struct {
					Config struct {
						Hooks map[string]any `json:"hooks"`
					} `json:"config"`
				} `json:"params"`
			}
			if json.Unmarshal(scanner.Bytes(), &req) == nil && req.Method == "thread/start" {
				stop, _ = req.Params.Config.Hooks["Stop"].([]any)
				return true
			}
		}
		return false
	})
	if len(stop) != 1 {
		t.Fatalf("Stop groups %v", stop)
	}
	command := stop[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)["command"].(string)
	return f, target.ID, grantOf(t, f.app, target.ID, command)
}

// A posts session's Codex registers the turn-end check in its thread's
// session-flags hooks, reading the thread's grant.
func TestACodexPostsSessionRegistersTheTurnEndCheck(t *testing.T) {
	t.Parallel()
	f, threadID, grant := startCodexPostsSession(t)
	if file := readGrantFile(t, grant.path); file.ID == "" {
		t.Fatalf("grant %+v", file)
	}
	requirePostsRegistration(t, f.app, threadID, `{"callId":"call-1","threadId":"codex-posts"}`, provider.ToolCaller{Conversation: "codex-posts", ToolUse: "call-1"})
}

// An agy posts session's process runs the turn-end check, and the
// session's conversation is routed to its registration when it opens: the
// check run at its turn's end is answered with agy's block output.
func TestAnAgyPostsSessionIsRemindedThroughItsProcessesCheck(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	thread := f.thread(t, provider.RuntimeAuto)
	testAssistant(t, f.app, thread.ID)
	session := f.send(t, thread, "hello")
	requirePostsRegistration(t, f.app, thread.ID, `{"antigravity.google/conversation_id":"conv"}`, provider.ToolCaller{Conversation: "conv"})
	live, ok := f.app.sessionManager().get(thread.ID)
	if !ok || live.TurnEndUnavailable != nil {
		t.Fatalf("session %v, turn-end check unavailable: %v", ok, live.TurnEndUnavailable)
	}
	stops := readFakeAgyLines[fakeAgyStop](t, f.state, "stops.jsonl")
	if len(stops) != 1 || stops[0].Conversation != session {
		t.Fatalf("Stop runs %+v, want one for %s", stops, session)
	}
	if want := `{"decision":"continue","reason":"` + postsReminder + `"}`; len(stops[0].Outputs) != 1 || stops[0].Outputs[0] != want {
		t.Fatalf("the check printed %q, want %s", stops[0].Outputs, want)
	}
}

// A Codex check is decided against who ran it, as the Stop input the
// hook its session start installed says: a spawned child's check, or one naming
// another turn or no turn, lets the turn end and keeps the main agent's
// reminder; the main agent's is reminded.
func TestACodexCheckCountsOnlyTheMainAgents(t *testing.T) {
	t.Parallel()
	f, threadID, grant := startCodexPostsSession(t)
	// The mock app server sends no notifications: the turn its turn/start
	// answered starts here, as Codex's turn/started would start it.
	if err := f.app.triageRouter().Handle(provider.ProviderEvent{
		Kind: provider.EventTurnStart, ThreadID: threadID, SessionToken: grant.session.token,
		TurnIndex: 1, TurnID: "turn-1", Timestamp: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	check := func(input string) string {
		req := httptest.NewRequest(http.MethodPost, threadmcp.HooksPath+grant.id, strings.NewReader(input))
		req.Header.Set(postshook.SecretHeader, grant.secret)
		rec := httptest.NewRecorder()
		f.app.serveTurnEnd(rec, req)
		return rec.Body.String()
	}
	for name, input := range map[string]string{
		"a child":      `{"session_id":"codex-child","turn_id":"turn-c","hook_event_name":"Stop"}`,
		"another turn": `{"session_id":"codex-posts","turn_id":"turn-0","hook_event_name":"Stop"}`,
		"no thread":    `{"turn_id":"turn-1","hook_event_name":"Stop"}`,
		"no turn":      `{"session_id":"codex-posts","hook_event_name":"Stop"}`,
	} {
		if out := check(input); out != "" {
			t.Fatalf("%s's check was answered %q", name, out)
		}
	}
	if out := check(`{"session_id":"codex-posts","turn_id":"turn-1","hook_event_name":"Stop"}`); out != `{"decision":"block","reason":"`+postsReminder+`"}` {
		t.Fatalf("the main agent's check was answered %q", out)
	}
}

// An agy grant routes only the conversations of its posts sessions, so a
// subagent's check, which names the subagent's own conversation, is
// refused and decides nothing; the main conversation's names its caller.
func TestAnAgySubagentsCheckIsNotRouted(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	grant, _, err := app.agyTurnEndGrant(exe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.revokeAgyTurnEnd(grant) })
	session := turnEndSession{threadID: "t1", token: "posts"}
	app.routeAgyTurnEnd(grant, "conv-main", session)
	if _, _, err := app.turnEndSessionOf(grant, []byte(`{"conversationId":"conv-sub","rootConversationId":"conv-main"}`)); err == nil {
		t.Fatal("a subagent's check was routed")
	}
	got, end, err := app.turnEndSessionOf(grant, []byte(`{"conversationId":"conv-main","rootConversationId":"conv-main"}`))
	if err != nil || got != session || end.Caller == nil || *end.Caller != (provider.ToolCaller{Conversation: "conv-main"}) {
		t.Fatalf("the main conversation routes to %+v, %+v (%v)", got, end, err)
	}
}

// requirePostsRegistration fails t unless threadID's session holds a posts
// registration of the thread tools and reads meta, a call's _meta as its
// provider writes it, as want.
func requirePostsRegistration(t *testing.T, a *App, threadID, meta string, want provider.ToolCaller) {
	t.Helper()
	if access, ok := a.threadMCPServer().Access(threadID); !ok || !access.Posts {
		t.Fatalf("registration %+v (%v), want a posts registration", access, ok)
	}
	live, ok := a.sessionManager().get(threadID)
	if !ok || live.ToolCaller == nil {
		t.Fatalf("session %v reads no tool caller", ok)
	}
	if got, err := live.ToolCaller(json.RawMessage(meta)); err != nil || got != want {
		t.Fatalf("caller %+v, %v; want %+v", got, err, want)
	}
}

// heldCheck is a Claude posts thread with an open turn and its turn-end
// grant, whose provider events a test holds.
//
// Its app's own workers run outside any synctest bubble, so a test that
// runs its checks in one keeps the store out of it, and takes the app's
// lifetimes from newLife.
type heldCheck struct {
	app    *App
	thread store.Thread
	token  string
	grant  *turnEndGrant
}

func newHeldCheck(t *testing.T) heldCheck {
	t.Helper()
	app, _, _ := newMCPTestApp(t)
	t.Cleanup(func() { _ = app.threadMCPServer().Close() })
	thread, token, _ := postsToolsThread(t, app)
	hook, err := app.sessionTurnEndHook(thread.ID, token, claude.TurnEndReminder, claude.TurnEndCaller)
	if err != nil {
		t.Fatal(err)
	}
	return heldCheck{app: app, thread: thread, token: token, grant: grantOf(t, app, thread.ID, hook.Command)}
}

// holdForAStop holds the thread's event worker (holdProviderEvent) and
// makes the stall bound short, for outlastAStopsDrain.
func (h heldCheck) holdForAStop(t *testing.T) (release func()) {
	t.Helper()
	h.app.providerEvents.drainStall = 20 * time.Millisecond
	release = holdProviderEvent(&h.app.providerEvents, h.thread.ID)
	t.Cleanup(release)
	return release
}

// outlastAStopsDrain returns once a call waits for the held event and two
// stops' drains, one after the other, have since given up on it.
func (h heldCheck) outlastAStopsDrain(t *testing.T) {
	t.Helper()
	waitfor.Until(t, "the call to wait for the held event", func() bool { return eventQueueHasWaiter(h.app, h.thread.ID) })
	for range 2 {
		if err := h.app.providerEvents.drain(h.thread.ID); err == nil {
			t.Fatal("a stop's drain waited out the held event")
		}
	}
}

// newLife is an app lifetime and what ends it. Its Done channel is made
// here, outside any bubble, since the app's own workers read it.
func newLife(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	life, end := context.WithCancel(t.Context())
	t.Cleanup(end)
	life.Done()
	return life, end
}

// check runs the main agent's check with the request context ctx, and
// returns its answer once the handler returns.
func (h heldCheck) check(ctx context.Context) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, threadmcp.HooksPath+h.grant.id, strings.NewReader(claudeStopInput))
	req.Header.Set(postshook.SecretHeader, h.grant.secret)
	rec := httptest.NewRecorder()
	h.app.serveTurnEnd(rec, req)
	return rec
}

// handle queues the frames of Claude's lines, handled by the router in
// order.
func (h heldCheck) handle(t *testing.T, lines ...string) {
	t.Helper()
	for _, evt := range claudeWireFrames(t, h.thread.ID, lines...) {
		evt.ThreadID, evt.SessionToken, evt.Timestamp = h.thread.ID, h.token, time.Now()
		h.app.providerEvents.enqueue(h.thread.ID, evt, func(evt provider.ProviderEvent) {
			if err := h.app.triageRouter().Handle(evt); err != nil {
				t.Errorf("handle %s: %v", evt.Kind, err)
			}
		})
	}
}

const (
	// ordinaryResultLine is the result of a turn the model ended itself: the
	// only end that warns of a missing check or flags an unposted turn.
	ordinaryResultLine = `{"type":"result","subtype":"success","is_error":false,"stop_reason":"end_turn"}`
	claudeReminder     = `{"decision":"block","reason":"` + postsReminder + `"}`
	// serverEnded is what a check the app gave up on answers.
	serverEnded = http.StatusServiceUnavailable
)

// One event that takes longer to handle than a stop would wait does not
// cost a turn its check: the check waits for it and is decided. A turn
// that posted ends with no warning that its check never arrived and no
// flag, though its result comes later; one that did not is reminded once.
func TestACheckWaitsOutOneSlowEvent(t *testing.T) {
	t.Parallel()
	for name, posted := range map[string]bool{"posted": true, "unposted": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHeldCheck(t)
			if posted {
				result, err := h.app.triageRouter().PublishPost(t.Context(), h.thread.ID, h.token,
					triage.Post{Caller: provider.ToolCaller{ToolUse: "toolu_main"}, Text: "Done."})
				if err != nil || result.Refusal != triage.PostTaken {
					t.Fatalf("post: %+v, %v", result, err)
				}
			}
			release := h.holdForAStop(t)
			h.handle(t, softCloseLine)
			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() { answered <- h.check(t.Context()) }()
			h.outlastAStopsDrain(t)
			select {
			case rec := <-answered:
				t.Fatalf("the check was answered %d %q while the event was held", rec.Code, rec.Body.String())
			default:
			}
			release()
			want := claudeReminder
			if posted {
				want = ""
			}
			if rec := <-answered; rec.Code != http.StatusOK || rec.Body.String() != want {
				t.Fatalf("the check was answered %d %q, want 200 %q", rec.Code, rec.Body.String(), want)
			}
			if !posted {
				if rec := h.check(t.Context()); rec.Code != http.StatusOK || rec.Body.Len() != 0 {
					t.Fatalf("the reminded turn was answered %d %q", rec.Code, rec.Body.String())
				}
			}
			h.handle(t, ordinaryResultLine)
			if err := h.app.providerEvents.drainContext(t.Context(), h.thread.ID); err != nil {
				t.Fatal(err)
			}
			if warnings := turnEndCheckWarnings(t, h.app, h.thread.ID); len(warnings) != 0 {
				t.Fatalf("a check that was decided was reported missing: %q", warnings)
			}
			thread, err := h.app.store.GetThread(h.thread.ID)
			if err != nil {
				t.Fatal(err)
			}
			if flagged := thread.Attention != nil; flagged == posted {
				t.Fatalf("flag %+v on a turn that posted %v", thread.Attention, posted)
			}
		})
	}
}

// A check still waiting when its hook leaves, at the hook's own limit, or
// at shutdown stops waiting while the event is still held and spends no
// reminder: the next check gets it. A hook that left is answered nothing.
func TestAHeldCheckThatEndsSpendsNoReminder(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		end  func(leave, shutDown context.CancelFunc)
		want int
		took time.Duration
	}{
		"the hook leaves": {end: func(leave, _ context.CancelFunc) { leave() }, want: http.StatusOK},
		"shutdown":        {end: func(_, shutDown context.CancelFunc) { shutDown() }, want: serverEnded},
		"the hook's limit": {end: func(_, _ context.CancelFunc) {}, want: serverEnded,
			took: postshook.RequestTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHeldCheck(t)
			life, shutDown := newLife(t)
			nextLife, endNextLife := newLife(t)
			h.app.setLifeCtx(life, shutDown)
			synctest.Test(t, func(t *testing.T) {
				request, leave := context.WithCancel(t.Context())
				defer leave()
				release := holdProviderEvent(&h.app.providerEvents, h.thread.ID)
				defer release()
				start := time.Now()
				answered := make(chan *httptest.ResponseRecorder, 1)
				go func() { answered <- h.check(request) }()
				synctest.Wait()
				tc.end(leave, shutDown)
				rec := <-answered
				if rec.Code != tc.want || strings.Contains(rec.Body.String(), "decision") {
					t.Fatalf("answered %d %q, want %d and no decision", rec.Code, rec.Body.String(), tc.want)
				}
				if tc.want == http.StatusOK && rec.Body.Len() != 0 {
					t.Fatalf("a hook that left was answered %q", rec.Body.String())
				}
				if took := time.Since(start); took != tc.took {
					t.Fatalf("the check waited %s, want %s", took, tc.took)
				}
				release()
				h.app.setLifeCtx(nextLife, endNextLife)
				if rec := h.check(t.Context()); rec.Code != http.StatusOK || rec.Body.String() != claudeReminder {
					t.Fatalf("the next check was answered %d %q, want the reminder", rec.Code, rec.Body.String())
				}
			})
		})
	}
}

// A check that ends while its thread's rows are read is not decided and
// spends no reminder: a hook that left is answered nothing, and a check at
// its limit or at shutdown is refused. A failed read is reported whatever
// ended meanwhile. Serial: it reads the process's log.
func TestACheckThatEndsDuringItsReadSpendsNoReminder(t *testing.T) {
	readErr := errors.New("the rows could not be read")
	for name, tc := range map[string]struct {
		leaves, shutDown bool
		limit            time.Duration
		readErr          error
		want             int
		logged           string
	}{
		"the hook left":                        {leaves: true, limit: time.Hour, want: http.StatusOK},
		"the limit":                            {limit: 0, want: serverEnded, logged: context.DeadlineExceeded.Error()},
		"shutdown":                             {shutDown: true, limit: time.Hour, want: serverEnded, logged: ErrShuttingDown.Error()},
		"a failed read whose hook left":        {leaves: true, limit: time.Hour, readErr: readErr, want: serverEnded, logged: readErr.Error()},
		"a failed read at the limit":           {limit: 0, readErr: readErr, want: serverEnded, logged: readErr.Error()},
		"a failed read at shutdown":            {shutDown: true, limit: time.Hour, readErr: readErr, want: serverEnded, logged: readErr.Error()},
		"a failed read with everything intact": {limit: time.Hour, readErr: readErr, want: serverEnded, logged: readErr.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHeldCheck(t)
			life, shutDown := newLife(t)
			h.app.setLifeCtx(life, shutDown)
			request, leave := context.WithCancel(t.Context())
			defer leave()
			if tc.leaves {
				leave()
			}
			if tc.shutDown {
				shutDown()
			}
			ctx, cancel := h.app.liveCallContext(request, tc.limit)
			defer cancel()
			logged := captureDefaultLog(t)
			rec := httptest.NewRecorder()
			h.app.answerTurnEnd(ctx, rec, httptest.NewRequestWithContext(request, http.MethodPost, threadmcp.HooksPath+h.grant.id, nil),
				h.grant, h.grant.session, nil, triage.NoPause, tc.readErr)
			if rec.Code != tc.want || (tc.want == http.StatusOK && rec.Body.Len() != 0) || strings.Contains(rec.Body.String(), "decision") {
				t.Fatalf("answered %d %q, want %d and no decision", rec.Code, rec.Body.String(), tc.want)
			}
			line := "posts: the turn-end check of " + h.thread.ID + ": "
			if got := logged(); strings.Contains(got, line) != (tc.logged != "") || !strings.Contains(got, tc.logged) {
				t.Fatalf("logged %q, want the cause %q", got, tc.logged)
			}
			h.app.setLifeCtx(newLife(t))
			if rec := h.check(t.Context()); rec.Code != http.StatusOK || rec.Body.String() != claudeReminder {
				t.Fatalf("the next check was answered %d %q, want the reminder", rec.Code, rec.Body.String())
			}
		})
	}
}

// A check or an output call that arrives after the shutdown began ends at
// once, though no event is queued and it would otherwise be decided.
func TestALiveCallAfterTheShutdownBeganEndsAtOnce(t *testing.T) {
	t.Parallel()
	h := newHeldCheck(t)
	life, shutDown := newLife(t)
	shutDown()
	h.app.setLifeCtx(life, shutDown)
	ctx, cancel := h.app.liveCallContext(t.Context(), time.Hour)
	defer cancel()
	if cause := context.Cause(ctx); !errors.Is(cause, ErrShuttingDown) {
		t.Fatalf("the context's cause is %v, want %v", cause, ErrShuttingDown)
	}
	if err := h.app.providerEvents.drainContext(ctx, h.thread.ID); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("the wait on an idle queue: %v, want %v", err, ErrShuttingDown)
	}
	for tool, call := range postsCalls(h.app, h.thread.ID, h.token, "toolu_main") {
		if err := call(t.Context()); !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("%s: %v, want %v", tool, err, ErrShuttingDown)
		}
	}
	if rec := h.check(t.Context()); rec.Code != serverEnded {
		t.Fatalf("the check was answered %d %q, want %d", rec.Code, rec.Body.String(), serverEnded)
	}
	if !h.app.triageRouter().DecideTurnEnd(h.thread.ID, h.token, nil, triage.NoPause) {
		t.Fatal("a call after the shutdown began resolved the turn's output or spent its reminder")
	}
}

// The person's Stop, through the app's interrupt, tells the posts turn it
// cuts that it was stopped, so its check lets it end; a Stop whose
// interrupt fails withdraws that, and the turn runs on to its reminder.
func TestAStopThroughTheInterruptDecidesThePostsTurnsCheck(t *testing.T) {
	t.Parallel()
	for name, fails := range map[string]bool{"delivered": false, "failed": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			argv := f.mockClaudeHoldingTheTurnWithArgs(t)
			target, _ := f.assistantTarget(t, "Reviewer.")
			startHeldTurn(t, f.app, target, argv)
			live, ok := f.app.sessionManager().get(target.ID)
			if !ok {
				t.Fatal("no live session")
			}
			// A CLI that acks the interrupt, wired to no router, so the
			// held turn stays open in the router for the check.
			acker, err := claude.NewSession(context.Background(), target.ID,
				claude.Config{Home: testHome(t, f.app), Reaper: procutiltest.Reaper(), Cleanup: claude.CleanupDays(0), Binary: writeClaudeInterruptRecorderBinary(t, filepath.Join(t.TempDir(), "interrupts.log")), WorkDir: t.TempDir()},
				func(provider.ProviderEvent) {})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			t.Cleanup(func() { closeSessionChecked(t, acker) })
			if fails {
				closeSessionChecked(t, acker)
			}
			held := live.Claude
			live.Claude = acker
			f.app.sessionManager().put(target.ID, live)
			t.Cleanup(func() { closeSessionChecked(t, held) })

			err = f.app.InterruptTurn(target.ID, nil)
			if (err != nil) != fails {
				t.Fatalf("InterruptTurn: %v", err)
			}
			if reminded := f.app.triageRouter().DecideTurnEnd(target.ID, live.Token, nil, triage.NoPause); reminded != fails {
				t.Fatalf("the check reminded %v, want %v", reminded, fails)
			}
		})
	}
}

// Only the main agent's Stop is a Claude posts turn's check: a subagent's
// SubagentStop, or a Stop that names the subagent or teammate it fired in,
// lets that end happen and leaves the turn its one reminder for the main
// agent's check.
func TestAClaudeCheckCountsOnlyTheMainAgentsStop(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)
	target, _ := f.assistantTarget(t, "Reviewer.")
	command := stopCommand(t, startHeldTurn(t, f.app, target, argv))
	for name, input := range map[string]string{
		"a subagent's end":  `{"session_id":"sess-request","hook_event_name":"SubagentStop","agent_id":"def456","agent_type":"Explore","agent_transcript_path":"/s.jsonl","stop_hook_active":false,"last_assistant_message":"found it"}`,
		"a teammate's Stop": `{"session_id":"sess-request","hook_event_name":"Stop","agent_id":"teammate-1","stop_hook_active":false}`,
	} {
		if out := runHook(t, command, input); out != "" {
			t.Fatalf("%s was answered %q", name, out)
		}
	}
	if out := runHook(t, command, claudeStopInput); out != `{"decision":"block","reason":"`+postsReminder+`"}` {
		t.Fatalf("the main agent's check was answered %q", out)
	}
}

// A child's check is not a broken one: a posts turn that ends ordinarily
// after only a child's check is warned that no check arrived, while one
// whose only check did not say who ran it is warned that the check could
// not be confirmed.
func TestAChildsCheckIsNotABrokenCheck(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ input, warning string }{
		"a child's check": {
			input:   `{"session_id":"codex-child","turn_id":"turn-c","hook_event_name":"Stop"}`,
			warning: "Agent Overflow did not receive the turn-end check in this session",
		},
		"a check naming no turn": {
			input:   `{"session_id":"codex-posts","hook_event_name":"Stop"}`,
			warning: "Agent Overflow could not confirm that the assistant ran the turn-end check in this session",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, threadID, grant := startCodexPostsSession(t)
			router := f.app.triageRouter()
			if err := router.Handle(provider.ProviderEvent{
				Kind: provider.EventTurnStart, ThreadID: threadID, SessionToken: grant.session.token,
				TurnIndex: 1, TurnID: "turn-1", Timestamp: time.Now(),
			}); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, threadmcp.HooksPath+grant.id, strings.NewReader(tc.input))
			req.Header.Set(postshook.SecretHeader, grant.secret)
			rec := httptest.NewRecorder()
			f.app.serveTurnEnd(rec, req)
			if rec.Body.Len() != 0 {
				t.Fatalf("the check was answered %q", rec.Body.String())
			}
			if err := router.Handle(provider.ProviderEvent{
				Kind: provider.EventTurnComplete, ThreadID: threadID, SessionToken: grant.session.token, Timestamp: time.Now(),
				TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn", OrdinaryModelEnd: true},
			}); err != nil {
				t.Fatal(err)
			}
			if warnings := turnEndCheckWarnings(t, f.app, threadID); len(warnings) != 1 || !strings.HasPrefix(warnings[0], tc.warning) {
				t.Fatalf("warnings %q, want one starting %q", warnings, tc.warning)
			}
		})
	}
}

// An agy posts turn's check is its main conversation's ordinary end: a
// Stop whose root is another conversation, a subagent's, or one a system
// error caused lets the turn end unreminded.
func TestAnAgyCheckCountsOnlyTheMainConversationsEnd(t *testing.T) {
	t.Parallel()
	f := newAgyMemoryFixture(t)
	thread := f.thread(t, provider.RuntimeAuto)
	testAssistant(t, f.app, thread.ID)
	for _, text := range []string{"hello, end as a subagent", "hello, end in error", "hello"} {
		f.send(t, thread, text)
	}
	stops := readFakeAgyLines[fakeAgyStop](t, f.state, "stops.jsonl")
	if len(stops) != 3 {
		t.Fatalf("Stop runs %+v, want three", stops)
	}
	for i, want := range []string{"", "", `{"decision":"continue","reason":"` + postsReminder + `"}`} {
		if len(stops[i].Outputs) != 1 || stops[i].Outputs[0] != want {
			t.Fatalf("Stop run %d printed %q, want %q", i, stops[i].Outputs, want)
		}
	}
}

// A Claude main agent's Stop that names a background subagent in flight
// lets the turn end and keeps its one reminder for the Stop after it; a
// shell task alone is no pause.
func TestAClaudeStopPausesForABackgroundSubagentOnly(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)
	target, _ := f.assistantTarget(t, "Reviewer.")
	command := stopCommand(t, startHeldTurn(t, f.app, target, argv))
	const stop = `{"session_id":"sess-request","hook_event_name":"Stop","stop_hook_active":false,"background_tasks":%s}`
	block := `{"decision":"block","reason":"` + postsReminder + `"}`
	for i, step := range []struct{ tasks, want string }{
		{`[{"id":"a1","type":"subagent","status":"running","description":"d","agent_type":"general-purpose"}]`, ""},
		{`[{"id":"b1","type":"shell","status":"running","description":"d","command":"sleep 9"}]`, block},
		{`[{"id":"a1","type":"subagent","status":"running","description":"d"}]`, ""},
		{`[]`, ""},
	} {
		if out := runHook(t, command, fmt.Sprintf(stop, step.tasks)); out != step.want {
			t.Fatalf("Stop %d was answered %q, want %q", i, out, step.want)
		}
	}
}

// ackInterrupts makes threadID's live Claude session send its interrupts to
// a CLI started from binary, wired to no router, so the turns the router
// holds open stay open for their checks. It returns the live session.
func ackInterrupts(t *testing.T, a *App, threadID, binary string) session {
	t.Helper()
	live, ok := a.sessionManager().get(threadID)
	if !ok {
		t.Fatal("no live session")
	}
	acker, err := claude.NewSession(context.Background(), threadID,
		claude.Config{Home: testHome(t, a), Reaper: procutiltest.Reaper(), Cleanup: claude.CleanupDays(0), Binary: binary, WorkDir: t.TempDir()},
		func(provider.ProviderEvent) {})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { closeSessionChecked(t, acker) })
	held := live.Claude
	live.Claude = acker
	a.sessionManager().put(threadID, live)
	t.Cleanup(func() { closeSessionChecked(t, held) })
	return live
}

// writeClaudeGatedInterruptBinary is writeClaudeInterruptRecorderBinary
// whose ack of each interrupt waits for a line on the FIFO gate.
func writeClaudeGatedInterruptBinary(t *testing.T, logPath, gate string) string {
	t.Helper()
	if out, err := exec.Command("mkfifo", gate).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %v: %s", err, out)
	}
	script := fmt.Sprintf(`#!/bin/sh
set -u
while IFS= read -r line; do
    case "$line" in
        *'"subtype":"interrupt"'*)
            printf '%%s\n' "$line" >> %s
            read -r _ < %s
            reqid=$(printf '%%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
            printf '{"type":"control_response","response":{"subtype":"success","request_id":"%%s","response":{}}}\n' "$reqid"
            ;;
    esac
done
`, stringsx.ShellQuote(logPath), stringsx.ShellQuote(gate))
	return mockexec.Write(t, filepath.Join(t.TempDir(), "claude-gated-interrupt.sh"), script)
}

// interruptAnswer waits for an InterruptTurn run on its own goroutine.
func interruptAnswer(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("InterruptTurn did not return")
		return nil
	}
}

// A Stop the app accepted while it waits for the thread's action lock lets
// the session's turn end unreminded at once, a turn that opened after the
// acceptance included. A Stop the check under the lock refuses leaves
// nothing behind: the turn keeps its reminder.
func TestAStopAcceptedBeforeTheLockLetsTheTurnEndUnreminded(t *testing.T) {
	t.Parallel()
	const input = claudeStopInput
	for name, refused := range map[string]bool{"sent": false, "refused under the lock": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			argv := f.mockClaudeHoldingTheTurnWithArgs(t)
			target, _ := f.assistantTarget(t, "Reviewer.")
			command := stopCommand(t, startHeldTurn(t, f.app, target, argv))
			live := ackInterrupts(t, f.app, target.ID, writeClaudeInterruptRecorderBinary(t, filepath.Join(t.TempDir(), "interrupts.log")))
			router := f.app.triageRouter()
			handle := func(evt provider.ProviderEvent, meta string) {
				t.Helper()
				evt.ThreadID, evt.SessionToken, evt.Timestamp = target.ID, live.Token, time.Now()
				if meta != "" {
					evt.Meta = json.RawMessage(meta)
				}
				if err := router.Handle(evt); err != nil {
					t.Fatalf("handle %s: %v", evt.Kind, err)
				}
			}
			// The Stop cancels this wait once it passed its first check,
			// before it waits for the lock.
			remoteWait, endRemote := f.app.beginRemoteWait(t.Context(), target.ID, "computer", "job")
			defer endRemote()

			var unlockOnce sync.Once
			unlockLock := f.app.threadLocks().Lock(target.ID)
			unlock := func() { unlockOnce.Do(unlockLock) }
			defer unlock()
			done := make(chan error, 1)
			go func() { done <- f.app.InterruptTurn(target.ID, nil) }()
			waitUntil(t, 5*time.Second, func() bool { return remoteWait.Err() != nil })

			if refused {
				handle(provider.ProviderEvent{Kind: provider.EventToolStart, ItemID: "late", ItemType: "Agent"},
					`{"toolName":"Agent","input":{"description":"Agent late","prompt":"do the thing"}}`)
				handle(provider.ProviderEvent{Kind: provider.EventToolStart, ItemID: "late"}, `{"task_id":"task-late","task_type":"local_agent"}`)
				handle(provider.ProviderEvent{Kind: provider.EventToolComplete, ItemID: "late", Content: "Async agent launched successfully."}, `{"is_background":true}`)
				unlock()
				requireRefusal(t, interruptAnswer(t, done))
				if out := runHook(t, command, input); out != `{"decision":"block","reason":"`+postsReminder+`"}` {
					t.Fatalf("the turn a refused Stop left running was answered %q", out)
				}
				return
			}
			ended := router.SampleInterrupt(target.ID).Turn
			handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}}, "")
			handle(provider.ProviderEvent{Kind: provider.EventTurnStart, TurnIndex: ended + 1}, "")
			if out := runHook(t, command, input); out != "" {
				t.Fatalf("a turn that opened after the Stop was accepted was answered %q", out)
			}
			unlock()
			if err := interruptAnswer(t, done); err != nil {
				t.Fatalf("InterruptTurn: %v", err)
			}
		})
	}
}

// A Stop of a send the provider holds, whose turn has not opened, lets
// that turn end unreminded when it opens while the interrupt waits for
// its ack.
func TestAStopOfAWaitingSendLetsItsTurnEndUnreminded(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)
	target, _ := f.assistantTarget(t, "Reviewer.")
	command := stopCommand(t, startHeldTurn(t, f.app, target, argv))
	router := f.app.triageRouter()
	live, _ := f.app.sessionManager().get(target.ID)
	if err := router.Handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: target.ID, SessionToken: live.Token, Timestamp: time.Now(),
		TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}}); err != nil {
		t.Fatal(err)
	}
	// The mock answers only the first message: this send reaches
	// the provider and its turn does not open.
	if _, err := f.app.SendMessageWithOptions(context.Background(), target.ID, "again", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("send: %v", err)
	}
	sample := router.SampleInterrupt(target.ID)
	if sample.Turn >= 0 || sample.CutTurn() < 0 {
		t.Fatalf("sample %+v, want a waiting send", sample)
	}
	interrupts, gate := filepath.Join(t.TempDir(), "interrupts.log"), filepath.Join(t.TempDir(), "gate")
	ackInterrupts(t, f.app, target.ID, writeClaudeGatedInterruptBinary(t, interrupts, gate))

	done := make(chan error, 1)
	go func() { done <- f.app.InterruptTurn(target.ID, nil) }()
	waitForFileText(t, interrupts, func(text string) bool { return text != "" })
	if err := router.Handle(provider.ProviderEvent{Kind: provider.EventTurnStart, ThreadID: target.ID, SessionToken: live.Token,
		TurnIndex: sample.CutTurn(), Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if out := runHook(t, command, claudeStopInput); out != "" {
		t.Fatalf("the stopped send's turn was answered %q", out)
	}
	if err := os.WriteFile(gate, []byte("ack\n"), 0); err != nil {
		t.Fatal(err)
	}
	if err := interruptAnswer(t, done); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
}

// Once a Stop knows the turn it cuts, it covers that turn alone: a turn
// that opens after the cut turn ended, while the interrupt waits for its
// ack, is reminded.
func TestAStopCoversOnlyTheTurnItCuts(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)
	target, _ := f.assistantTarget(t, "Reviewer.")
	command := stopCommand(t, startHeldTurn(t, f.app, target, argv))
	router := f.app.triageRouter()
	live, _ := f.app.sessionManager().get(target.ID)
	cut := router.SampleInterrupt(target.ID).Turn
	interrupts, gate := filepath.Join(t.TempDir(), "interrupts.log"), filepath.Join(t.TempDir(), "gate")
	ackInterrupts(t, f.app, target.ID, writeClaudeGatedInterruptBinary(t, interrupts, gate))

	done := make(chan error, 1)
	go func() { done <- f.app.InterruptTurn(target.ID, nil) }()
	waitForFileText(t, interrupts, func(text string) bool { return text != "" })
	for _, evt := range []provider.ProviderEvent{
		{Kind: provider.EventTurnComplete, TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn"}},
		{Kind: provider.EventTurnStart, TurnIndex: cut + 1},
	} {
		evt.ThreadID, evt.SessionToken, evt.Timestamp = target.ID, live.Token, time.Now()
		if err := router.Handle(evt); err != nil {
			t.Fatal(err)
		}
	}
	if out := runHook(t, command, claudeStopInput); out != `{"decision":"block","reason":"`+postsReminder+`"}` {
		t.Fatalf("a turn after the one the Stop cut was answered %q", out)
	}
	if err := os.WriteFile(gate, []byte("ack\n"), 0); err != nil {
		t.Fatal(err)
	}
	if err := interruptAnswer(t, done); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
}

// A stop that ends a posts session is accepted where it starts, before it
// settles the requests on the thread and takes the thread's action lock:
// a check that arrives in between lets the turn end unreminded. Both such
// stops: a Stop of the thread's row in its spawner's Agents tray, and
// turning assistants off. A stop that found the session still starting
// accepts it once the start is done, before it settles the requests.
func TestASessionEndingStopLetsTheTurnEndUnreminded(t *testing.T) {
	t.Parallel()
	const input = claudeStopInput
	type stopCase struct{ assistantsOff, starting bool }
	for name, tc := range map[string]stopCase{
		"a Stop from the Agents tray":                        {},
		"assistants turned off":                              {assistantsOff: true},
		"a Stop from the Agents tray during a session start": {starting: true},
		"assistants turned off during a session start":       {assistantsOff: true, starting: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			argv := f.mockClaudeHoldingTheTurnWithArgs(t)
			target, _ := f.assistantTarget(t, "Reviewer.")
			command := stopCommand(t, startHeldTurn(t, f.app, target, argv))
			live := ackInterrupts(t, f.app, target.ID, writeClaudeInterruptRecorderBinary(t, filepath.Join(t.TempDir(), "interrupts.log")))
			token := seedSpawn(t, f, target.ID, false)
			answers := make(chan string, 1)
			check := func(threadID string) {
				if threadID != target.ID {
					return
				}
				out, err := hookOutput(command, input)
				if err != nil {
					t.Error(err)
				}
				answers <- out
			}
			stop := func() error {
				if tc.assistantsOff {
					// The pause settles the open request before it ends the
					// session.
					f.app.cancelReadForTest = func(string) { check(target.ID) }
					if failures := f.app.pauseAssistantThread(target.ID); len(failures) != 0 {
						return fmt.Errorf("pause: %v", failures)
					}
					return nil
				}
				f.app.restSettledForTest = check
				stop, err := f.app.StopThreadAgentRow(t.Context(), f.caller.ID, token)
				if err != nil || stop.Outcome != threadAgentStopped || len(stop.Failures) != 0 {
					return fmt.Errorf("StopThreadAgentRow = %+v, %v", stop, err)
				}
				return nil
			}
			if !tc.starting {
				if err := stop(); err != nil {
					t.Fatal(err)
				}
			} else {
				// The session is still starting when the stop begins: the
				// start holds the thread's action lock and has not
				// registered the session yet. It registers it once the
				// stop closed the thread's admission.
				f.app.sessionManager().take(target.ID)
				unlock := f.app.threadLocks().Lock(target.ID)
				done := make(chan error, 1)
				go func() { done <- stop() }()
				waitUntil(t, 5*time.Second, func() bool {
					f.app.resting.mu.Lock()
					defer f.app.resting.mu.Unlock()
					return f.app.resting.closed[target.ID] > 0
				})
				f.app.sessionManager().put(target.ID, live)
				unlock()
				if err := interruptAnswer(t, done); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case out := <-answers:
				if out != "" {
					t.Fatalf("a check before the session ended was answered %q", out)
				}
			default:
				t.Fatal("no check ran before the session ended")
			}
		})
	}
}

// A Stop that entered while the thread had no session yet interrupts the
// session a start in progress made, and covers that session's turn while
// the interrupt waits for its ack.
func TestAStopOfASessionStillStartingCoversItsTurnThroughTheAck(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)
	target, _ := f.assistantTarget(t, "Reviewer.")
	command := stopCommand(t, startHeldTurn(t, f.app, target, argv))
	interrupts, gate := filepath.Join(t.TempDir(), "interrupts.log"), filepath.Join(t.TempDir(), "gate")
	live := ackInterrupts(t, f.app, target.ID, writeClaudeGatedInterruptBinary(t, interrupts, gate))
	// The start holds the thread's action lock and has not registered the
	// session yet.
	f.app.sessionManager().take(target.ID)
	unlock := f.app.threadLocks().Lock(target.ID)
	// The Stop cancels this wait once it found no session, before it
	// waits for the lock.
	remoteWait, endRemote := f.app.beginRemoteWait(t.Context(), target.ID, "computer", "job")
	defer endRemote()
	done := make(chan error, 1)
	go func() { done <- f.app.InterruptTurn(target.ID, nil) }()
	waitUntil(t, 5*time.Second, func() bool { return remoteWait.Err() != nil })
	f.app.sessionManager().put(target.ID, live)
	unlock()

	waitForFileText(t, interrupts, func(text string) bool { return text != "" })
	if out := runHook(t, command, claudeStopInput); out != "" {
		t.Fatalf("the turn the Stop was cutting was answered %q", out)
	}
	if err := os.WriteFile(gate, []byte("ack\n"), 0); err != nil {
		t.Fatal(err)
	}
	if err := interruptAnswer(t, done); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
}

// writeClaudeInterruptAckingBinary acks the first acks interrupts and
// answers every later one with an error.
func writeClaudeInterruptAckingBinary(t *testing.T, acks int) string {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
set -u
n=0
while IFS= read -r line; do
    case "$line" in
        *'"subtype":"interrupt"'*)
            n=$((n + 1))
            reqid=$(printf '%%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
            if [ "$n" -le %d ]; then
                printf '{"type":"control_response","response":{"subtype":"success","request_id":"%%s","response":{}}}\n' "$reqid"
            else
                printf '{"type":"control_response","response":{"subtype":"error","request_id":"%%s","error":"refused"}}\n' "$reqid"
            fi
            ;;
    esac
done
`, acks)
	return mockexec.Write(t, filepath.Join(t.TempDir(), "claude-interrupt-acking.sh"), script)
}

// A retry of a delivered Stop whose interrupt fails leaves the delivered
// Stop standing on the turn it cut, which still runs: the turn ends
// without a reminder or the unposted flag, and a request the turn answers
// still reads the person's Stop, not the retry's cause. A failed Stop
// alone leaves the turn its reminder and its flag.
func TestAFailedStopRetryKeepsTheDeliveredStop(t *testing.T) {
	t.Parallel()
	for name, delivered := range map[string]bool{"delivered, then a failed retry": true, "a failed stop alone": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRequestFixture(t)
			argv := f.mockClaudeHoldingTheTurnWithArgs(t)
			target, _ := f.assistantTarget(t, "Reviewer.")
			command := stopCommand(t, startHeldTurn(t, f.app, target, argv))
			acks := 0
			if delivered {
				acks = 1
			}
			live := ackInterrupts(t, f.app, target.ID, writeClaudeInterruptAckingBinary(t, acks))
			router := f.app.triageRouter()
			turn := router.SampleInterrupt(target.ID).Turn
			bindRunningReceipt(t, f.app, target.ID, "tok-stop", turn)

			if delivered {
				if sent, err := f.app.interruptTurnAtIndex(t.Context(), target.ID, turn, stopByUser(nil)); err != nil || !sent {
					t.Fatalf("the first Stop = %v, %v, want delivered", sent, err)
				}
			}
			if sent, err := f.app.interruptTurnAtIndex(t.Context(), target.ID, turn, stopByThread("Lead", "lead-id", "")); err == nil || sent {
				t.Fatalf("the failing Stop = %v, %v, want an error", sent, err)
			}
			wantCause, wantHook := turnStoppedUnknown, `{"decision":"block","reason":"`+postsReminder+`"}`
			if delivered {
				wantCause, wantHook = threadtools.Cause{Code: threadtools.CauseUserStop}, ""
			}
			if got := f.app.turnStopCause(target.ID, turn); got.Code != wantCause.Code {
				t.Fatalf("the turn's stop cause = %+v, want %+v", got, wantCause)
			}
			if out := runHook(t, command, claudeStopInput); out != wantHook {
				t.Fatalf("the turn's check was answered %q, want %q", out, wantHook)
			}
			if err := router.Handle(provider.ProviderEvent{Kind: provider.EventTurnComplete, ThreadID: target.ID, SessionToken: live.Token, Timestamp: time.Now(),
				TurnComplete: &provider.WireTurnCompleteMeta{StopReason: "end_turn", OrdinaryModelEnd: true}}); err != nil {
				t.Fatal(err)
			}
			thread, err := f.app.store.GetThread(target.ID)
			if err != nil {
				t.Fatal(err)
			}
			if flagged := thread.Attention != nil && thread.Attention.Reason == triage.UnpostedTurnReason; flagged == delivered {
				t.Fatalf("the turn's end flagged = %v, attention %+v", flagged, thread.Attention)
			}
		})
	}
}

// A Stop interrupts the session its first check accepted the Stop for: a
// session that replaced it before the Stop took the thread's action lock
// is not interrupted.
func TestAStopDoesNotInterruptASessionThatReplacedTheOneItChecked(t *testing.T) {
	t.Parallel()
	f := newRequestFixture(t)
	argv := f.mockClaudeHoldingTheTurnWithArgs(t)
	target, _ := f.assistantTarget(t, "Reviewer.")
	startHeldTurn(t, f.app, target, argv)
	interrupts := filepath.Join(t.TempDir(), "interrupts.log")
	binary := writeClaudeInterruptRecorderBinary(t, interrupts)
	f.app.stopAcceptedForTest = func(threadID string) {
		live := ackInterrupts(t, f.app, threadID, binary)
		live.Token = "replacement"
		f.app.sessionManager().put(threadID, live)
	}
	if err := f.app.InterruptTurn(target.ID, nil); err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	if data, err := os.ReadFile(interrupts); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the replacement session was interrupted: %q, %v", data, err)
	}
}
