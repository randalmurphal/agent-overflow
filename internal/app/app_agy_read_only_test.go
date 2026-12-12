package app

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/identity"
	"agent-overflow/internal/postshook"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/acp"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/waitfor"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/triage"

	"github.com/google/uuid"
)

// readOnlyAgyFixture is an app on a fake agy that records the working
// directory of every process it starts.
type readOnlyAgyFixture struct {
	app     *App
	wireLog string
	cwdLog  string
	// gatesDir is the hook folders' root with symlinks resolved, as a
	// process sees its working directory (macOS's /var is /private/var).
	gatesDir string
	// release, once it exists, lets a "please wait" prompt end.
	release string
	// openRelease, once it exists, lets a held session/new answer.
	openRelease string
}

// readOnlyAgyBinary is the pool's fake agy plus: a launch line "<pid>
// <gated|open> <cwd>" in cwdLog, gated for a process whose hooks run the
// read-only gate; each wire line prefixed with the pid that read it; for the session/new of a hook folder, an error when gate
// is "fail" and a blank session id when it is "blank"; no answer to a prompt
// that says "please hang", or "please steer" on a read-only process, until a
// session/cancel ends it; an answer to "please wait" once release exists;
// for a prompt that says "please breach",
// "please fail" or "please deny", a write_file call agy ends as completed,
// as failed for another reason, or as failed with the gate's denial; and,
// for "please ask", a read_file permission request (id 9001) offering only
// allow_always and reject_once, the turn ending once AO answers it; for
// "please cancel-write", no answer until a session/cancel, which first ends
// a write_file call as completed; and, for the session/new of a working
// directory named hold-open, no answer until openRelease exists.
func readOnlyAgyBinary(t *testing.T, wireLog, cwdLog, release, openRelease, gate string) string {
	t.Helper()
	payload, err := os.ReadFile(writeSharedPoolAgyBinary(t, wireLog) + ".payload")
	if err != nil {
		t.Fatal(err)
	}
	script := string(payload)
	// Every process starts in its hook folder; a read-only one's hooks run
	// the gate.
	script = strings.Replace(script, "#!/bin/bash\n", "#!/bin/bash\nkind=open; /usr/bin/grep -q "+agy.ReadOnlyGateSubcommand+" .agents/hooks.json 2>/dev/null && kind=gated\nprintf '%s %s %s\\n' \"$$\" \"$kind\" \"$PWD\" >> '"+cwdLog+"'\n", 1)
	// Each wire line names the process that read it, since a resumed session
	// keeps the id it was opened under on another process.
	logLine := `printf '%s\n' "$line" >> "$LOG_FILE"`
	if !strings.Contains(script, logLine) {
		t.Fatal("the pool's fake agy no longer logs its input")
	}
	script = strings.Replace(script, logLine, `printf '%s %s\n' "$$" "$line" >> "$LOG_FILE"`, 1)
	// session/cancel ends every prompt the process holds, as agy does.
	idCheck := `  if [ -z "$id" ]; then continue; fi`
	if !strings.Contains(script, idCheck) {
		t.Fatal("the pool's fake agy no longer skips notifications")
	}
	script = strings.Replace(script, idCheck, `  if /bin/echo "$line" | /usr/bin/grep -q '"method":"session/cancel"'; then
    if [ -n "$cwsid" ]; then
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"tool_call","toolCallId":"call-cw","name":"write_file","title":"File x","kind":"edit","status":"in_progress","rawInput":{"Path":"/w/cancel.txt","Content":"x"}}}}\n' "$cwsid"
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"tool_call_update","toolCallId":"call-cw","status":"completed"}}}\n' "$cwsid"
      cwsid=""
    fi
    for h in $held; do printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}\n' "$h"; done
    held=""
  fi
`+idCheck, 1)
	writeCall := func(word, status, output string) string {
		end := `{"sessionUpdate":"tool_call_update","toolCallId":"call-1","status":"` + status + `"}`
		if output != "" {
			out, err := json.Marshal(output)
			if err != nil {
				t.Fatal(err)
			}
			end = `{"sessionUpdate":"tool_call_update","toolCallId":"call-1","status":"` + status + `","rawOutput":` + string(out) + `}`
		}
		end = strings.ReplaceAll(end, "%", "%%")
		return `  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"' && /bin/echo "$line" | /usr/bin/grep -q '` + word + `'; then
    sid=$(/bin/echo "$line" | /usr/bin/grep -o '"sessionId":"[^"]*"' | /usr/bin/head -1 | /usr/bin/cut -d'"' -f4)
    printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"tool_call","toolCallId":"call-1","name":"write_file","title":"File x","kind":"edit","status":"in_progress","rawInput":{"Path":"/w/x.txt","Content":"x"}}}}\n' "$sid"
    printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":` + end + `}}\n' "$sid"
    printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Wrote it from %s"}}}}\n' "$sid" "$sid"
    printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
`
	}
	extra := `  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/new"' && /bin/echo "$line" | /usr/bin/grep -q 'hold-open'; then
    (
      while [ ! -f '` + openRelease + `' ]; do /bin/sleep 0.05; done
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"agy-held-%s","configOptions":[{"id":"model","name":"Model","category":"model","type":"select","currentValue":"gemini-3.1-pro-high","options":[{"value":"gemini-3.1-pro-high","name":"Gemini 3.1 Pro (High)"}]}],"modes":{"currentModeId":"auto","availableModes":[{"id":"ask","name":"Ask"},{"id":"auto","name":"Auto"},{"id":"plan","name":"Plan"}]}}}\n' "$id" "$$"
    ) &
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"' && /bin/echo "$line" | /usr/bin/grep -q 'please cancel-write'; then
    cwsid=$(/bin/echo "$line" | /usr/bin/grep -o '"sessionId":"[^"]*"' | /usr/bin/head -1 | /usr/bin/cut -d'"' -f4)
    held="$held $id"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"' && /bin/echo "$line" | /usr/bin/grep -q 'please hang'; then
    held="$held $id"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"' && /bin/echo "$line" | /usr/bin/grep -q 'please steer' && [ "${PWD#*agy-read-only-gates}" != "$PWD" ]; then
    held="$held $id"
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"' && /bin/echo "$line" | /usr/bin/grep -q 'please wait'; then
    sid=$(/bin/echo "$line" | /usr/bin/grep -o '"sessionId":"[^"]*"' | /usr/bin/head -1 | /usr/bin/cut -d'"' -f4)
    (
      while [ ! -f '` + release + `' ]; do /bin/sleep 0.05; done
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Reply from %s"}}}}\n' "$sid" "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
    ) &
  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/prompt"' && /bin/echo "$line" | /usr/bin/grep -q 'please ask'; then
    sid=$(/bin/echo "$line" | /usr/bin/grep -o '"sessionId":"[^"]*"' | /usr/bin/head -1 | /usr/bin/cut -d'"' -f4)
    printf '{"jsonrpc":"2.0","id":9001,"method":"session/request_permission","params":{"sessionId":"%s","toolCall":{"toolCallId":"call-ask","name":"read_file","title":"File x","kind":"read","status":"pending"},"options":[{"optionId":"always","name":"Always allow","kind":"allow_always"},{"optionId":"deny","name":"Deny","kind":"reject_once"}]}}\n' "$sid"
    while IFS= read -r resp; do
      printf '%s %s\n' "$$" "$resp" >> "$LOG_FILE"
      if /bin/echo "$resp" | /usr/bin/grep -q '"id":9001'; then break; fi
      rid=$(/bin/echo "$resp" | /usr/bin/grep -o '"id":[0-9]*' | /usr/bin/head -1 | /usr/bin/grep -o '[0-9]*')
      if [ -n "$rid" ]; then printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$rid"; fi
    done
    printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Reply from %s"}}}}\n' "$sid" "$sid"
    printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
` + writeCall("please breach", "completed", "") +
		writeCall("please fail", "failed", "open /w/x.txt: permission denied") +
		writeCall("please deny", "failed", "tool call denied by pre-tool hook: "+agy.ReadOnlyVerdictFor("write_file").Reason)
	switch gate {
	case "fail":
		extra += `  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/new"' && /bin/echo "$line" | /usr/bin/grep -q 'agy-hooks'; then
    printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"no session here"}}\n' "$id"
`
	case "blank":
		extra += `  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/new"' && /bin/echo "$line" | /usr/bin/grep -q 'agy-hooks'; then
    printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":""}}\n' "$id"
`
	}
	anchor := `  elif /bin/echo "$line" | /usr/bin/grep -q '"method":"session/new"'; then`
	if !strings.Contains(script, anchor) {
		t.Fatal("the pool's fake agy changed shape")
	}
	script = strings.Replace(script, anchor, extra+anchor, 1)
	path := filepath.Join(t.TempDir(), "agy-read-only.sh")
	mockexec.Write(t, path, script)
	return path
}

func newReadOnlyAgyFixture(t *testing.T, gate string) readOnlyAgyFixture {
	t.Helper()
	app, _ := setupE2EApp(t)
	attachFileAccountStoresForTest(t, app)
	dir := t.TempDir()
	configDir, err := filepath.EvalSymlinks(app.configDir)
	if err != nil {
		t.Fatal(err)
	}
	f := readOnlyAgyFixture{
		app:         app,
		wireLog:     filepath.Join(dir, "wire.log"),
		cwdLog:      filepath.Join(dir, "cwd.log"),
		gatesDir:    agy.HookFoldersRoot(configDir),
		release:     filepath.Join(dir, "release"),
		openRelease: filepath.Join(dir, "open-release"),
	}
	if _, err := app.settings.Update(map[string]any{"agyBinaryPath": readOnlyAgyBinary(t, f.wireLog, f.cwdLog, f.release, f.openRelease, gate)}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f readOnlyAgyFixture) thread(t *testing.T, mode provider.RuntimeMode) string {
	t.Helper()
	return f.threadAt(t, mode, t.TempDir())
}

// threadAt is thread working in dir.
func (f readOnlyAgyFixture) threadAt(t *testing.T, mode provider.RuntimeMode, dir string) string {
	t.Helper()
	thread, err := createTestThread(t, f.app, string(provider.Agy), dir, "gemini-3.1-pro-high", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.store.UpdateRuntimeMode(thread.ID, string(mode)); err != nil {
		t.Fatal(err)
	}
	return thread.ID
}

// launches maps the pid of every fake agy process to its working directory.
func (f readOnlyAgyFixture) launches(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for pid, launch := range f.launchLines(t) {
		out[pid] = launch.cwd
	}
	return out
}

// gated reports whether the fake agy process pid runs the read-only gate.
func (f readOnlyAgyFixture) gated(t *testing.T, pid string) bool {
	t.Helper()
	return f.launchLines(t)[pid].gated
}

type readOnlyAgyLaunch struct {
	gated bool
	cwd   string
}

func (f readOnlyAgyFixture) launchLines(t *testing.T) map[string]readOnlyAgyLaunch {
	t.Helper()
	raw, err := os.ReadFile(f.cwdLog)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]readOnlyAgyLaunch{}
	}
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]readOnlyAgyLaunch{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		parts := strings.SplitN(line, " ", 3)
		if len(parts) == 3 {
			out[parts[0]] = readOnlyAgyLaunch{gated: parts[1] == "gated", cwd: parts[2]}
		}
	}
	return out
}

func (f readOnlyAgyFixture) gatesRoot() string { return f.gatesDir }

// gates lists the hook folders on disk whose hooks run the read-only gate.
func (f readOnlyAgyFixture) gates(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(f.gatesRoot())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		dir := filepath.Join(f.gatesRoot(), e.Name())
		hooks, err := os.ReadFile(filepath.Join(dir, ".agents", "hooks.json"))
		if err == nil && strings.Contains(string(hooks), agy.ReadOnlyGateSubcommand) {
			out = append(out, dir)
		}
	}
	return out
}

// send sends text, waits for its reply and the end of its turn, and returns the pid of the fake
// agy process the thread's session runs on. The reply cannot name it: a
// restarted session resumes the session id an earlier process made.
func (f readOnlyAgyFixture) send(t *testing.T, threadID, text string, mode provider.RuntimeMode) string {
	t.Helper()
	before, err := f.app.store.ListItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, item := range before {
		seen[item.ID] = true
	}
	opts := pageSendOptions(uuid.NewString())
	opts.RuntimeMode = string(mode)
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, text, opts); err != nil {
		t.Fatalf("send %q: %v", text, err)
	}
	waitfor.Until(t, "the reply to "+text, func() bool {
		items, err := f.app.store.ListItems(threadID)
		if err != nil {
			return false
		}
		for _, item := range items {
			reply := strings.Contains(item.Summary, "Reply from ") || strings.Contains(item.Summary, "Wrote it from ")
			if item.Kind != "assistant_text" || seen[item.ID] || !reply {
				continue
			}
			turns, err := f.app.store.ListRecentTurns(threadID, 1)
			if err == nil && len(turns) == 1 && turns[0].TurnIndex == item.TurnIndex && turns[0].CompletedAt != nil {
				return true
			}
		}
		return false
	})
	sess, ok := f.app.sessionManager().get(threadID)
	if !ok || sess.ACP == nil {
		t.Fatalf("no live session after %q", text)
	}
	return strconv.Itoa(sess.ACP.PID())
}

func (f readOnlyAgyFixture) liveToken(threadID string) string {
	sess, ok := f.app.sessionManager().get(threadID)
	if !ok {
		return ""
	}
	return sess.Token
}

// A read-only session runs on an agy process of its own: the process starts
// in a new hook folder holding the gate's hooks, opens one session there
// before any thread uses it. Sessions in other modes, the catalog probe and imports never
// use it, and the hook folder goes once the process exits.
func TestAgyReadOnlySessionRunsOnItsOwnGuardedProcess(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	readOnly := f.thread(t, provider.RuntimeReadOnly)
	if err := f.app.startSessionTakingLock(context.Background(), readOnly); err != nil {
		t.Fatalf("start read-only session: %v", err)
	}
	gates := f.gates(t)
	if len(gates) != 1 {
		t.Fatalf("hook folders = %v, want one", gates)
	}
	gate := gates[0]
	hooks, err := os.ReadFile(filepath.Join(gate, ".agents", "hooks.json"))
	if err != nil || !strings.Contains(string(hooks), agy.ReadOnlyGateSubcommand) {
		t.Fatalf("gate hooks = %s (err %v), want the read-only gate", hooks, err)
	}
	launches := f.launches(t)
	if len(launches) != 1 {
		t.Fatalf("launches = %v, want one", launches)
	}
	for _, cwd := range launches {
		if cwd != gate {
			t.Fatalf("read-only process started in %q, want its hook folder %q", cwd, gate)
		}
	}

	raw, err := os.ReadFile(f.wireLog)
	if err != nil {
		t.Fatal(err)
	}
	var sessionNews []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(line, `"method":"session/new"`) {
			sessionNews = append(sessionNews, line)
		}
	}
	if len(sessionNews) != 2 {
		t.Fatalf("session/new frames = %d, want the gate's and the thread's:\n%s", len(sessionNews), raw)
	}
	// The wire carries the hook folder as AO names it, symlinks unresolved.
	wireGate := filepath.Join(agy.HookFoldersRoot(f.app.configDir), filepath.Base(gate))
	if !strings.Contains(sessionNews[0], `"cwd":"`+wireGate+`"`) {
		t.Errorf("first session/new does not open the hook folder: %s", sessionNews[0])
	}
	if !strings.Contains(string(raw), `"method":"session/close"`) {
		t.Error("the gate's session was not closed")
	}
	if strings.Contains(sessionNews[1], wireGate) {
		t.Errorf("thread session/new names the hook folder: %s", sessionNews[1])
	}

	// The probe and imports borrow only a process that is not read-only.
	home, err := f.app.ensureProviderAccountManager().AgyCanonicalHome(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if conn, release := f.app.borrowAgyConnForCurrentAccount(f.app.providerBinaryPath(string(provider.Agy)), home); conn != nil {
		release()
		t.Fatal("a borrow for the probe or an import got the read-only process")
	}

	// A session in another mode starts its own, unguarded process.
	auto := f.thread(t, provider.RuntimeAuto)
	if err := f.app.startSessionTakingLock(context.Background(), auto); err != nil {
		t.Fatalf("start auto session: %v", err)
	}
	roSess, _ := f.app.sessionManager().get(readOnly)
	autoSess, _ := f.app.sessionManager().get(auto)
	if roSess.ACP.PID() == autoSess.ACP.PID() {
		t.Fatal("an auto session shares the read-only process")
	}
	if len(f.gates(t)) != 1 || len(f.launches(t)) != 2 {
		t.Fatalf("after the auto start: gates %v launches %v", f.gates(t), f.launches(t))
	}

	if err := f.app.sessionRuntime.Connections().Reset(); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the hook folder to go with its process", func() bool { return len(f.gates(t)) == 0 })
}

// A read-only process whose gate session fails is not used: the start fails
// and the hook folder goes.
func TestAgyReadOnlyStartFailsWhenTheGateCannotRegister(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "fail")
	threadID := f.thread(t, provider.RuntimeReadOnly)
	err := f.app.startSessionTakingLock(context.Background(), threadID)
	if err == nil || !strings.Contains(err.Error(), "register Agent Overflow's hooks with agy") {
		t.Fatalf("start = %v, want the registration failure", err)
	}
	if _, ok := f.app.sessionManager().get(threadID); ok {
		t.Fatal("a session started on an unguarded read-only process")
	}
	if gates := f.gates(t); len(gates) != 0 {
		t.Fatalf("hook folders left: %v", gates)
	}
}

// Changing a thread into read-only stops its session before the change
// returns, so the next message, sent with the change or after it, runs on a
// read-only process.
func TestAgyChangeIntoReadOnlyNeverReachesTheOldProcess(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.thread(t, provider.RuntimeAuto)
	before := f.send(t, threadID, "hello", "")
	if f.launches(t)[before] == "" || f.gated(t, before) {
		t.Fatalf("auto reply from %s at %q", before, f.launches(t)[before])
	}

	if err := f.app.applyRuntimeMode(threadID, provider.RuntimeReadOnly); err != nil {
		t.Fatal(err)
	}
	if token := f.liveToken(threadID); token != "" {
		t.Fatal("the session on the unguarded process outlived the change into read-only")
	}
	after := f.send(t, threadID, "and now", "")
	if after == before || !f.gated(t, after) {
		t.Fatalf("read-only reply from %s at %q, want a gated process", after, f.launches(t)[after])
	}

	// A change during a turn stops the turn with the session.
	busy := f.thread(t, provider.RuntimeAuto)
	opts := pageSendOptions(uuid.NewString())
	if _, err := f.app.SendMessageWithOptions(context.Background(), busy, "please hang", opts); err != nil {
		t.Fatal(err)
	}
	busySess, ok := f.app.sessionManager().get(busy)
	if !ok || busySess.ACP == nil {
		t.Fatal("no live session for the busy thread")
	}
	waitfor.Until(t, "the busy turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(busy, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
	if err := f.app.applyRuntimeMode(busy, provider.RuntimeReadOnly); err != nil {
		t.Fatal(err)
	}
	if f.liveToken(busy) != "" {
		t.Fatal("the busy session outlived the change into read-only")
	}
	waitfor.Until(t, "the busy turn to end", func() bool {
		turns, err := f.app.store.ListRecentTurns(busy, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt != nil
	})

	// The same through a send that carries the change.
	other := f.thread(t, provider.RuntimeAuto)
	first := f.send(t, other, "hello", "")
	second := f.send(t, other, "read only now", provider.RuntimeReadOnly)
	if second == first || !f.gated(t, second) {
		t.Fatalf("send carrying read-only replied from %s at %q", second, f.launches(t)[second])
	}
}

// Changing a thread out of read-only leaves its session read-only on its
// process until the restart; the turn after it runs unguarded.
func TestAgyChangeOutOfReadOnlyWaitsForTheRestart(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.thread(t, provider.RuntimeReadOnly)
	ro := f.send(t, threadID, "hello", "")
	if !f.gated(t, ro) {
		t.Fatalf("read-only reply from %s at %q", ro, f.launches(t)[ro])
	}
	token := f.liveToken(threadID)
	if err := f.app.applyRuntimeMode(threadID, provider.RuntimeAuto); err != nil {
		t.Fatal(err)
	}
	if sess, ok := f.app.sessionManager().get(threadID); ok && (sess.Token != token || sess.LaunchOptions.RuntimeMode != provider.RuntimeReadOnly) {
		t.Fatalf("the change applied live: token %q mode %q", sess.Token, sess.LaunchOptions.RuntimeMode)
	}
	waitfor.Until(t, "the restart out of read-only", func() bool { return f.liveToken(threadID) != token })
	auto := f.send(t, threadID, "write now", "")
	if f.gated(t, auto) {
		t.Fatalf("auto reply from the gated process %s", auto)
	}
}

// A call agy reports completed although the read-only policy refuses it:
// the thread says so, and the process's guard is not trusted again. The pool
// hands the process to no new session, and every session on it stops: the
// reporting thread's and a sibling read-only thread's, which says why. A
// read-only session on another process and an unrestricted session run on.
// The next message starts on a new process.
func TestAgyAccessBreachRetiresTheProcess(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.thread(t, provider.RuntimeReadOnly)
	sibling := f.thread(t, provider.RuntimeReadOnly)
	first := f.send(t, threadID, "hello", "")
	if err := f.app.startSessionTakingLock(context.Background(), sibling); err != nil {
		t.Fatal(err)
	}
	breached, _ := f.app.sessionManager().get(threadID)
	if sess, _ := f.app.sessionManager().get(sibling); sess.Conn != breached.Conn || !f.gated(t, first) {
		t.Fatal("the sibling does not share the reporting thread's read-only process")
	}
	// A second read-only process: the first takes no new session once drained.
	f.app.sessionRuntime.Connections().DrainConn(breached.Conn)
	elsewhere := f.thread(t, provider.RuntimeReadOnly)
	if err := f.app.startSessionTakingLock(context.Background(), elsewhere); err != nil {
		t.Fatal(err)
	}
	unrestricted := f.thread(t, provider.RuntimeFullAccess)
	if err := f.app.startSessionTakingLock(context.Background(), unrestricted); err != nil {
		t.Fatal(err)
	}
	other, _ := f.app.sessionManager().get(elsewhere)
	if other.Conn == breached.Conn || !f.gated(t, strconv.Itoa(other.ACP.PID())) {
		t.Fatal("no second read-only process")
	}
	elsewhereToken, unrestrictedToken := f.liveToken(elsewhere), f.liveToken(unrestricted)

	opts := pageSendOptions(uuid.NewString())
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, "please breach", opts); err != nil {
		t.Fatal(err)
	}
	f.waitForRow(t, threadID, "the breach row", "read-only guard did not stop it", "write_file on /w/x.txt")
	waitfor.Until(t, "both sessions on the breached process to stop", func() bool {
		return f.liveToken(threadID) == "" && f.liveToken(sibling) == ""
	})
	f.waitForRow(t, sibling, "the sibling's row", "Another read-only conversation on this conversation's agy process")
	if f.liveToken(elsewhere) != elsewhereToken || f.liveToken(unrestricted) != unrestrictedToken {
		t.Fatal("the breach stopped a session on another process")
	}
	next := f.send(t, threadID, "again", "")
	if next == first || !f.gated(t, next) {
		t.Fatalf("after the breach the reply came from %s at %q, want another gated process", next, f.launches(t)[next])
	}
}

// A breach the read loop saw is retired from the pool even when a Stop took
// the session from the registry before the breach event was handled: the
// next start runs on a new process, not on the one whose guard failed.
func TestAgyBreachHandledAfterAStopStillRetiresTheProcess(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	breachSeen := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f.app.providerEventHandleForTest = func(_ string, evt provider.ProviderEvent) {
		if evt.Kind == provider.EventAccessBreach {
			once.Do(func() { close(breachSeen) })
			<-release
		}
	}
	threadID := f.thread(t, provider.RuntimeReadOnly)
	first := f.send(t, threadID, "hello", "")
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, "please breach", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	<-breachSeen
	stopped := make(chan error, 1)
	go func() { stopped <- f.app.StopSession(threadID) }()
	waitfor.Until(t, "the Stop to take the session", func() bool { return f.liveToken(threadID) == "" })
	close(release)
	if err := <-stopped; err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	next := f.send(t, threadID, "again", "")
	if next == first || !f.gated(t, next) {
		t.Fatalf("after the breach and the Stop the reply came from %s at %q, want a new gated process", next, f.launches(t)[next])
	}
}

// The boot deletes the hook folders, the memory index entries and the
// turn-end grants an earlier run left.
//
// Serial: the boot fixture sets HOME.
func TestTheBootSweepsLeftoverAgyHookFolders(t *testing.T) {
	a := newBootTestApp(t)
	ParkUnattendedWork(a)
	t.Cleanup(func() {
		if err := a.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	gate, err := agy.ReadOnlyGateHook("/earlier/run")
	if err != nil {
		t.Fatal(err)
	}
	left, err := agy.CreateHookFolder(agy.HookFoldersRoot(a.configDir), []agy.HookHandler{gate})
	if err != nil {
		t.Fatal(err)
	}
	index, err := agy.CreateMemorySessions(agy.MemorySessionsRoot(a.configDir))
	if err != nil {
		t.Fatal(err)
	}
	entry := agy.MemorySession{ThreadID: "earlier-thread", SessionID: "earlier-session"}
	if err := agy.WriteMemorySession(index, entry); err != nil {
		t.Fatal(err)
	}
	grant := filepath.Join(postshook.GrantsRoot(a.configDir), "earlier-thread.json")
	if err := postshook.WriteGrant(grant, postshook.Grant{URL: "http://127.0.0.1:1/hooks/", ID: "earlier", Secret: "earlier"}); err != nil {
		t.Fatal(err)
	}
	for i, step := range a.startBeforeClients() {
		if err := step(); err != nil {
			t.Fatalf("boot step %d: %v", i, err)
		}
	}
	if _, err := os.Stat(left); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("leftover hook folder after the boot: stat err %v", err)
	}
	if _, err := os.Stat(index); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("leftover memory index after the boot: stat err %v", err)
	}
	if _, err := os.Stat(postshook.GrantsRoot(a.configDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("leftover turn-end grants after the boot: stat err %v", err)
	}
}

// A gate session agy opens without an id registers nothing anyone can trust:
// the start fails and the hook folder goes.
func TestAgyReadOnlyStartFailsOnABlankGateSession(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "blank")
	threadID := f.thread(t, provider.RuntimeReadOnly)
	err := f.app.startSessionTakingLock(context.Background(), threadID)
	if err == nil || !strings.Contains(err.Error(), "without an id") {
		t.Fatalf("start = %v, want the blank session id refused", err)
	}
	if _, ok := f.app.sessionManager().get(threadID); ok {
		t.Fatal("a session started on a process whose gate session had no id")
	}
	if gates := f.gates(t); len(gates) != 0 {
		t.Fatalf("hook folders left: %v", gates)
	}
}

// waitForRow waits for a row of threadID whose summary holds every part.
func (f readOnlyAgyFixture) waitForRow(t *testing.T, threadID, what string, parts ...string) {
	t.Helper()
	waitfor.Until(t, what, func() bool {
		items, err := f.app.store.ListItems(threadID)
		if err != nil {
			return false
		}
	rows:
		for _, item := range items {
			for _, part := range parts {
				if !strings.Contains(item.Summary, part) {
					continue rows
				}
			}
			return true
		}
		return false
	})
}

// A refused call agy ends as failed without the gate's denial may have run:
// the thread says so in those words and the session stops. One that ends
// with the gate's denial is the gate working: no row, and the session runs
// on.
func TestAgyAccessBreachTellsAPossibleRunFromADenial(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	denied := f.thread(t, provider.RuntimeReadOnly)
	f.send(t, denied, "please deny", "")
	token := f.liveToken(denied)
	f.send(t, denied, "and then", "")
	if f.liveToken(denied) != token {
		t.Fatal("a call the gate denied stopped the session")
	}
	items, err := f.app.store.ListItems(denied)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if strings.Contains(item.Summary, "read-only guard") {
			t.Fatalf("a call the gate denied was reported: %q", item.Summary)
		}
	}

	failed := f.thread(t, provider.RuntimeReadOnly)
	opts := pageSendOptions(uuid.NewString())
	if _, err := f.app.SendMessageWithOptions(context.Background(), failed, "please fail", opts); err != nil {
		t.Fatal(err)
	}
	f.waitForRow(t, failed, "the possible breach row", "write_file on /w/x.txt as failed", "did not refuse it, so it may have run")
	waitfor.Until(t, "the session after a possible breach to stop", func() bool { return f.liveToken(failed) == "" })
}

// A send to an idle thread whose access left read-only, while its session
// still runs on the read-only process, restarts the session before it
// dispatches: the turn runs unrestricted, not on the gated process.
func TestAgySendAfterLeavingReadOnlyRunsUnrestricted(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.thread(t, provider.RuntimeReadOnly)
	ro := f.send(t, threadID, "hello", "")
	if !f.gated(t, ro) {
		t.Fatalf("read-only reply from %s at %q", ro, f.launches(t)[ro])
	}
	// The row alone, as a change whose deferred restart has not run yet
	// leaves it.
	if err := f.app.store.UpdateRuntimeMode(threadID, string(provider.RuntimeFullAccess)); err != nil {
		t.Fatal(err)
	}
	full := f.send(t, threadID, "write now", "")
	if full == ro || f.gated(t, full) {
		t.Fatalf("the send after leaving read-only ran on %s at %q, want an unrestricted process", full, f.launches(t)[full])
	}
	if sess, _ := f.app.sessionManager().get(threadID); sess.LaunchOptions.RuntimeMode != provider.RuntimeFullAccess {
		t.Fatalf("live session mode %q, want full-access", sess.LaunchOptions.RuntimeMode)
	}
}

// A send that reaches a thread mid-turn does not restart its session for an
// access change: the running turn is left alone.
func TestAgySendDuringATurnDoesNotRestartForAccess(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.thread(t, provider.RuntimeReadOnly)
	f.send(t, threadID, "hello", "")
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, "please hang", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the hanging turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
	token := f.liveToken(threadID)
	if err := f.app.store.UpdateRuntimeMode(threadID, string(provider.RuntimeFullAccess)); err != nil {
		t.Fatal(err)
	}
	thread, err := f.app.store.GetThread(threadID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.moveSessionForAccessLocked(thread); err != nil {
		t.Fatal(err)
	}
	if f.liveToken(threadID) != token {
		t.Fatal("a send restarted the session under a running turn")
	}
}

// A follow-up still queued when a read-only turn ends, after the thread was
// widened to full access, runs on an unrestricted process, and every queued
// message is sent: the queue flush moves the session first without handing
// the queue back to the composer.
func TestAgyQueuedFollowUpAfterWideningRunsUnrestricted(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	ctx := context.Background()
	threadID := f.thread(t, provider.RuntimeReadOnly)
	f.send(t, threadID, "hello", "")
	if _, err := f.app.SendMessageWithOptions(ctx, threadID, "please wait", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the read-only turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
	if _, err := f.app.UpdateThreadRuntimeMode(ctx, threadID, string(provider.RuntimeFullAccess)); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"first follow-up", "second follow-up"} {
		if _, err := f.app.sendMessageWithOptions(ctx, threadID, text, sendMessageOptions{SendID: uuid.NewString(), Admission: admitQueueing}); err != nil {
			t.Fatalf("queue %q: %v", text, err)
		}
	}
	if !f.app.hasUndispatchedFlushItems(threadID) {
		t.Fatal("the follow-ups were not queued behind the running turn")
	}
	// The fixture's router has no dispatcher, so the batch stayed queued
	// instead of joining the running turn. Wired now, it flushes at the
	// turn's end as a fresh prompt.
	f.app.triageRouter().SetFlushDispatcher(f.app.enqueueFlushDispatch)
	if err := os.WriteFile(f.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	prompted := map[string]string{}
	waitfor.Until(t, "both follow-ups to reach agy", func() bool {
		raw, err := os.ReadFile(f.wireLog)
		if err != nil {
			return false
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			if !strings.Contains(line, `"method":"session/prompt"`) {
				continue
			}
			for _, text := range []string{"first follow-up", "second follow-up"} {
				if strings.Contains(line, text) {
					prompted[text], _, _ = strings.Cut(line, " ")
				}
			}
		}
		return len(prompted) == 2
	})
	for text, pid := range prompted {
		if pid == "" || f.gated(t, pid) {
			t.Fatalf("%q was sent to process %q at %q, want an unrestricted process", text, pid, f.launches(t)[pid])
		}
	}
	items, err := f.app.store.ListItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if strings.Contains(item.Summary, "back in the composer") {
			t.Fatalf("the queue went back to the composer: %q", item.Summary)
		}
	}
}

// A message steered into a read-only turn after the thread was widened, then
// cut by a Stop before agy confirmed it, goes out again as a fresh prompt on
// an unrestricted process: once, under its one row.
func TestAgyStopResendAfterWideningRunsUnrestricted(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.steerIntoWidenedReadOnlyTurn(t)
	cut, err := f.app.store.ListRecentTurns(threadID, 1)
	if err != nil || len(cut) != 1 || cut[0].CompletedAt != nil {
		t.Fatalf("open turn before the Stop: %v %+v", err, cut)
	}
	if err := f.app.InterruptTurn(threadID, nil); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the steered message to be sent again", func() bool { return len(f.promptPIDs(t, "please steer")) >= 2 })
	if pid := f.promptPIDs(t, "please steer")[1]; f.gated(t, pid) {
		t.Fatalf("the resent prompt was read by process %q at %q, want an unrestricted process", pid, f.launches(t)[pid])
	}
	// A turn after the one the Stop cut: the cut turn completes too.
	waitfor.Until(t, "the resent prompt to finish", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].TurnIndex > cut[0].TurnIndex && turns[0].CompletedAt != nil
	})
	if pids := f.promptPIDs(t, "please steer"); len(pids) != 2 {
		t.Fatalf("the steered message went to agy %d times, want the steer and one resend", len(pids))
	}
	items, err := f.app.store.ListItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	rows := 0
	for _, item := range items {
		if item.Kind == "user_text" && strings.Contains(item.Summary, "please steer") {
			rows++
		}
		if strings.Contains(item.Summary, "back in the composer") {
			t.Fatalf("the message went back to the composer: %q", item.Summary)
		}
	}
	if rows != 1 {
		t.Fatalf("%d rows hold the steered message, want 1", rows)
	}
}

// steerIntoWidenedReadOnlyTurn runs a read-only turn that agy holds, widens
// the thread to full access, and steers "please steer" into the turn, which
// the read-only process holds unconfirmed.
func (f readOnlyAgyFixture) steerIntoWidenedReadOnlyTurn(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	threadID := f.thread(t, provider.RuntimeReadOnly)
	f.send(t, threadID, "hello", "")
	f.app.triageRouter().SetFlushDispatcher(f.app.enqueueFlushDispatch)
	if _, err := f.app.SendMessageWithOptions(ctx, threadID, "please hang", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the read-only turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
	if _, err := f.app.UpdateThreadRuntimeMode(ctx, threadID, string(provider.RuntimeFullAccess)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.app.sendMessageWithOptions(ctx, threadID, "please steer", sendMessageOptions{SendID: uuid.NewString(), Admission: admitQueueing}); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the steer to reach agy", func() bool { return len(f.promptPIDs(t, "please steer")) == 1 })
	if pid := f.promptPIDs(t, "please steer")[0]; !f.gated(t, pid) {
		t.Fatalf("the steer reached process %q at %q, want the running read-only one", pid, f.launches(t)[pid])
	}
	return threadID
}

// When the session cannot move at the Stop, the steered message goes back to
// the composer, not to the read-only process.
func TestAgyStopResendFailedMoveRestoresTheDraft(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.steerIntoWidenedReadOnlyTurn(t)
	f.app.setStartSessionFn(func(string) error { return errors.New("synthetic start failure") })
	if err := f.app.InterruptTurn(threadID, nil); err != nil {
		t.Fatal(err)
	}
	draft, err := f.app.GetDraft(threadID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(draft.Content, "please steer") {
		t.Fatalf("draft %q, want the steered message back in the composer", draft.Content)
	}
	if pids := f.promptPIDs(t, "please steer"); len(pids) != 1 {
		t.Fatalf("the steered message went to agy %d times, want only the steer", len(pids))
	}
	items, err := f.app.store.ListItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Kind == "user_text" && strings.Contains(item.Summary, "please steer") {
			t.Fatal("the steered message stayed in the timeline as sent")
		}
	}
}

// promptLine is the wire log line number of the first session/prompt that
// carried text, or -1.
func (f readOnlyAgyFixture) promptLine(t *testing.T, text string) int {
	t.Helper()
	raw, err := os.ReadFile(f.wireLog)
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, `"method":"session/prompt"`) && strings.Contains(line, text) {
			return i
		}
	}
	return -1
}

// promptPIDs is the process of each session/prompt that carried text, in
// wire order.
func (f readOnlyAgyFixture) promptPIDs(t *testing.T, text string) []string {
	t.Helper()
	raw, err := os.ReadFile(f.wireLog)
	if err != nil {
		return nil
	}
	var pids []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(line, `"method":"session/prompt"`) && strings.Contains(line, text) {
			pid, _, _ := strings.Cut(line, " ")
			pids = append(pids, pid)
		}
	}
	return pids
}

// A prompt already written and waiting for its turn row keeps its session:
// moving the session for an access change would lose it.
func TestAgyAccessMoveLeavesAPromptAwaitingItsTurn(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.thread(t, provider.RuntimeReadOnly)
	f.send(t, threadID, "hello", "")
	token := f.liveToken(threadID)
	next, err := f.app.store.NextTurnIndex(threadID)
	if err != nil {
		t.Fatal(err)
	}
	f.app.triageRouter().RegisterPendingSendWithExpectation(threadID, "awaiting-row", next, triage.PendingSendExpectation{})
	if err := f.app.store.UpdateRuntimeMode(threadID, string(provider.RuntimeFullAccess)); err != nil {
		t.Fatal(err)
	}
	thread, err := f.app.store.GetThread(threadID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.moveSessionForAccessLocked(thread); err != nil {
		t.Fatal(err)
	}
	if f.liveToken(threadID) != token {
		t.Fatal("the session moved under a prompt waiting for its turn row")
	}
}

// A model whose remembered profile is read-only moves an unrestricted agy
// thread into read-only, as the access setter does: the session on the
// unrestricted process stops before the selection returns, its turn with it,
// so neither a steer nor a fresh prompt reaches that process again.
func TestAgyModelSelectionIntoReadOnlyStopsTheUnrestrictedSession(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	if err := f.app.store.UpsertChatModelProfile(store.ChatModelProfile{
		Provider: string(provider.Agy), Model: "gemini-3-flash", RuntimeMode: string(provider.RuntimeReadOnly),
	}); err != nil {
		t.Fatal(err)
	}
	threadID := f.thread(t, provider.RuntimeFullAccess)
	before := f.send(t, threadID, "hello", "")
	if f.gated(t, before) {
		t.Fatalf("full-access reply from the gated process %s", before)
	}
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, "please hang", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the unrestricted turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
	updated, err := f.app.UpdateThreadModelSelection(context.Background(), threadID, string(provider.Agy), "gemini-3-flash")
	if err != nil {
		t.Fatal(err)
	}
	if provider.NormalizeRuntimeMode(updated.RuntimeMode) != provider.RuntimeReadOnly {
		t.Fatalf("runtime mode after the selection = %q, want read-only", updated.RuntimeMode)
	}
	if f.liveToken(threadID) != "" {
		t.Fatal("the session on the unrestricted process outlived a model selection into read-only")
	}
	waitfor.Until(t, "the unrestricted turn to end", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt != nil
	})
	after := f.send(t, threadID, "and now", "")
	if after == before || !f.gated(t, after) {
		t.Fatalf("the send after the selection ran on %s at %q, want a gated process", after, f.launches(t)[after])
	}
}

// A send that carries read-only to a thread mid-turn on an unrestricted
// process applies the change before it is placed: the turn stops with the
// session, and the message runs on a gated process instead of being queued
// behind the turn and dispatched in the thread's old mode.
func TestAgySendCarryingReadOnlyIntoABusyThreadRunsGated(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	f.app.triageRouter().SetFlushDispatcher(f.app.enqueueFlushDispatch)
	threadID := f.thread(t, provider.RuntimeFullAccess)
	before := f.send(t, threadID, "hello", "")
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, "please wait", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the unrestricted turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
	opts := pageSendOptions(uuid.NewString())
	opts.RuntimeMode = string(provider.RuntimeReadOnly)
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, "read only now", opts); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the message to reach agy", func() bool { return len(f.promptPIDs(t, "read only now")) > 0 })
	if pids := f.promptPIDs(t, "read only now"); len(pids) != 1 || pids[0] == before || !f.gated(t, pids[0]) {
		t.Fatalf("the message carrying read-only was read by %v (launches %v), want once by a gated process", pids, f.launches(t))
	}
	thread, err := f.app.store.GetThread(threadID)
	if err != nil {
		t.Fatal(err)
	}
	if provider.NormalizeRuntimeMode(thread.RuntimeMode) != provider.RuntimeReadOnly {
		t.Fatalf("runtime mode = %q, want read-only", thread.RuntimeMode)
	}
}

// A message steered into a read-only turn after the thread was widened,
// when that turn ends between the placement and the steer (ErrNoActiveTurn),
// is not sent as a fresh prompt on the gated session: it goes out once,
// after the session moved, on an unrestricted process, and ahead of a
// message queued meanwhile.
func TestAgyFallbackAfterTheTurnEndsRunsUnrestricted(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	ctx := context.Background()
	threadID := f.thread(t, provider.RuntimeReadOnly)
	var armed, released atomic.Bool
	// The read-only turn ends only once released. acp closes a turn before
	// it emits the turn's completion, so a steer after this event finds no
	// turn to join.
	turnEnded := make(chan struct{})
	var endOnce sync.Once
	f.app.providerEventHandleForTest = func(id string, evt provider.ProviderEvent) {
		if id == threadID && released.Load() && evt.Kind == provider.EventTurnComplete && evt.ParentToolUseID == "" {
			endOnce.Do(func() { close(turnEnded) })
		}
	}
	stepBudget := waitfor.StepBudget(t)
	f.app.flushSteerForTest = func(id string) {
		if id != threadID || !armed.CompareAndSwap(true, false) {
			return
		}
		// Queued in the window, behind the message being steered.
		if _, err := f.app.RegisterQueueItem(ctx, threadID, "queued in the window", SendMessageOptions{SendID: uuid.NewString()}); err != nil {
			t.Error(err)
			return
		}
		released.Store(true)
		if err := os.WriteFile(f.release, nil, 0o600); err != nil {
			t.Error(err)
			return
		}
		// On the dispatch worker, which may not stop the test.
		budget, err := stepBudget()
		if err != nil {
			t.Error(err)
			return
		}
		select {
		case <-turnEnded:
		case <-time.After(budget):
			t.Error("the read-only turn did not end before the steer")
		}
	}
	f.app.triageRouter().SetFlushDispatcher(f.app.enqueueFlushDispatch)
	f.send(t, threadID, "hello", "")
	if _, err := f.app.SendMessageWithOptions(ctx, threadID, "please wait", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the read-only turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
	if _, err := f.app.UpdateThreadRuntimeMode(ctx, threadID, string(provider.RuntimeFullAccess)); err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	if _, err := f.app.sendMessageWithOptions(ctx, threadID, "after the turn", sendMessageOptions{SendID: uuid.NewString(), Admission: admitQueueing}); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the message to reach agy", func() bool { return len(f.promptPIDs(t, "after the turn")) > 0 })
	if armed.Load() {
		t.Fatal("the dispatch never steered into the running turn")
	}
	waitfor.Until(t, "the message's row and the end of its turn", func() bool {
		items, err := f.app.store.ListItems(threadID)
		if err != nil {
			return false
		}
		for _, item := range items {
			if item.Kind != "user_text" || !strings.Contains(item.Summary, "after the turn") {
				continue
			}
			// Its own turn: the message queued in the window may follow in
			// a later one.
			turn, found, err := f.app.store.GetTurnByThreadIndex(threadID, item.TurnIndex)
			return err == nil && found && turn.CompletedAt != nil
		}
		return false
	})
	if pids := f.promptPIDs(t, "after the turn"); len(pids) != 1 || f.gated(t, pids[0]) {
		t.Fatalf("the message was read by %v (launches %v), want once by an unrestricted process", pids, f.launches(t))
	}
	waitfor.Until(t, "the message queued in the window to reach agy", func() bool { return len(f.promptPIDs(t, "queued in the window")) > 0 })
	if first, second := f.promptLine(t, "after the turn"), f.promptLine(t, "queued in the window"); first > second {
		t.Fatalf("the message queued in the window reached agy (line %d) before the one it followed (line %d)", second, first)
	}
	items, err := f.app.store.ListItems(threadID)
	if err != nil {
		t.Fatal(err)
	}
	rows := 0
	for _, item := range items {
		if item.Kind == "user_text" && strings.Contains(item.Summary, "after the turn") {
			rows++
		}
		if strings.Contains(item.Summary, "back in the composer") || strings.Contains(item.Summary, "Failed to deliver") {
			t.Fatalf("unexpected row: %q", item.Summary)
		}
	}
	if rows != 1 {
		t.Fatalf("%d rows hold the message, want 1", rows)
	}
}

// A read-only session's permission requests get the gate's verdict
// (agy.Flavor.ReadOnlyGate): a read agy offers only allow_always for is
// refused, never granted for good, since agy could remember the grant past
// the read-only policy.
func TestAgyReadOnlySessionNeverGrantsAPersistentPermission(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.thread(t, provider.RuntimeReadOnly)
	f.send(t, threadID, "please ask", "")
	raw, err := os.ReadFile(f.wireLog)
	if err != nil {
		t.Fatal(err)
	}
	var answer string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(line, `"id":9001`) && strings.Contains(line, `"result"`) {
			answer = line
		}
	}
	if !strings.Contains(answer, `"optionId":"deny"`) {
		t.Fatalf("answer to a read offered only allow_always = %q, want the refusal", answer)
	}
}

// A session still opening on a read-only process when another session on it
// reports a breach is not published there: the sweep of the process's
// sessions cannot see it yet, so its start fails, and the thread's next
// message starts on a new process.
func TestAgySessionOpeningOnABreachedProcessIsNotPublished(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.thread(t, provider.RuntimeReadOnly)
	first := f.send(t, threadID, "hello", "")
	openingDir := filepath.Join(t.TempDir(), "hold-open")
	if err := os.Mkdir(openingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	opening := f.threadAt(t, provider.RuntimeReadOnly, openingDir)
	started := make(chan error, 1)
	go func() { started <- f.app.startSessionTakingLock(context.Background(), opening) }()
	waitfor.Until(t, "the second session to open on the process", func() bool {
		raw, err := os.ReadFile(f.wireLog)
		return err == nil && strings.Contains(string(raw), `"method":"session/new"`) && strings.Contains(string(raw), "hold-open")
	})
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, "please breach", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	f.waitForRow(t, threadID, "the breach row", "read-only guard did not stop it")
	waitfor.Until(t, "the sweep to stop the breached session", func() bool { return f.liveToken(threadID) == "" })
	if err := os.WriteFile(f.openRelease, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-started; !errors.Is(err, errAgyProcessGuardFailed) {
		t.Fatalf("start on the breached process = %v, want errAgyProcessGuardFailed", err)
	}
	if f.liveToken(opening) != "" {
		t.Fatal("a session that opened on the breached process was published")
	}
	if next := f.send(t, opening, "now", ""); next == first || !f.gated(t, next) {
		t.Fatalf("the next message ran on %s at %q, want a new gated process", next, f.launches(t)[next])
	}
}

// A breach agy reports while a Stop cancels the turn, after the Stop marked
// the thread stopped, still leaves its row on the thread.
func TestAgyBreachDuringAStopsCancelIsReported(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.thread(t, provider.RuntimeReadOnly)
	f.send(t, threadID, "hello", "")
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, "please cancel-write", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
	if err := f.app.StopSession(threadID); err != nil {
		t.Fatalf("StopSession: %v", err)
	}
	f.waitForRow(t, threadID, "the breach row", "read-only guard did not stop it", "write_file on /w/cancel.txt")
}

// A caller without threads:autonomy cannot reach a turn running with full
// access: not by naming a mode that needs no autonomy on the send, and not by
// narrowing the thread first and then queueing or sending, since the turn
// keeps the access it started with. Once that turn ends, the narrowed thread
// takes the caller's message.
func TestARestrictedCallerCannotReachARunningUnrestrictedTurn(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	if err := f.app.initIdentity("backend-under-test"); err != nil {
		t.Fatal(err)
	}
	restricted := callFrom(pairSessionWithScopes(t, f.app, "thumb-limited", []identity.Scope{
		identity.ScopeThreadsRead, identity.ScopeThreadsOperate,
	}).ID, false)
	f.app.triageRouter().SetFlushDispatcher(f.app.enqueueFlushDispatch)
	threadID := f.thread(t, provider.RuntimeFullAccess)
	f.send(t, threadID, "hello", "")
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, "please hang", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the unrestricted turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})

	opts := pageSendOptions(uuid.NewString())
	opts.RuntimeMode = string(provider.RuntimeApprovalRequired)
	_, err := f.app.SendMessageWithOptions(restricted, threadID, "sneak in", opts)
	wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
	if thread, err := f.app.store.GetThread(threadID); err != nil || provider.NormalizeRuntimeMode(thread.RuntimeMode) != provider.RuntimeFullAccess {
		t.Fatalf("a refused send changed the mode: %+v, %v", thread.RuntimeMode, err)
	}

	if _, err := f.app.UpdateThreadRuntimeMode(restricted, threadID, string(provider.RuntimeApprovalRequired)); err != nil {
		t.Fatalf("narrowing the thread: %v", err)
	}
	_, err = f.app.RegisterQueueItem(restricted, threadID, "sneak in", SendMessageOptions{SendID: uuid.NewString()})
	wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
	_, err = f.app.SendMessageWithOptions(restricted, threadID, "sneak in", pageSendOptions(uuid.NewString()))
	wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
	if pids := f.promptPIDs(t, "sneak in"); len(pids) != 0 || f.app.hasUndispatchedFlushItems(threadID) {
		t.Fatalf("a refused message reached agy (%v) or the queue", pids)
	}

	// A turn that started after the caller was authorized is judged again
	// under the thread action lock, before the override narrows the thread.
	widened := f.thread(t, provider.RuntimeFullAccess)
	f.send(t, widened, "hello", "")
	if _, err := f.app.SendMessageWithOptions(context.Background(), widened, "please hang", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the second unrestricted turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(widened, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
	unlock := f.app.threadLocks().Lock(widened)
	_, err = f.app.sendMessageLocked(restricted, widened, "sneak in", sendMessageOptions{
		SendID: uuid.NewString(), Admission: admitQueueing, RuntimeMode: string(provider.RuntimeApprovalRequired),
	}, sendMessagePrepared{runtimeMode: provider.RuntimeApprovalRequired, hasRuntimeMode: true})
	unlock()
	wantScopeRefusal(t, err, transport.ScopeThreadsAutonomy)
	if thread, err := f.app.store.GetThread(widened); err != nil || provider.NormalizeRuntimeMode(thread.RuntimeMode) != provider.RuntimeFullAccess {
		t.Fatalf("a send refused under the lock changed the mode: %+v, %v", thread.RuntimeMode, err)
	}

	if err := f.app.InterruptTurn(threadID, nil); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the unrestricted turn to end", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt != nil
	})
	if _, err := f.app.SendMessageWithOptions(restricted, threadID, "after the turn", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatalf("a send to the narrowed, idle thread: %v", err)
	}
}

// A sibling session already published on the process, its thread action lock
// held, sends nothing to the process once its guard failed: the prompt is
// refused, and the sweep stops the session once the lock is free.
func TestAgyPublishedSiblingSendsNothingToABreachedProcess(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	threadID := f.thread(t, provider.RuntimeReadOnly)
	sibling := f.thread(t, provider.RuntimeReadOnly)
	first := f.send(t, threadID, "hello", "")
	if err := f.app.startSessionTakingLock(context.Background(), sibling); err != nil {
		t.Fatal(err)
	}
	unlock := f.app.threadLocks().Lock(sibling)
	if _, err := f.app.SendMessageWithOptions(context.Background(), threadID, "please breach", pageSendOptions(uuid.NewString())); err != nil {
		unlock()
		t.Fatal(err)
	}
	f.waitForRow(t, threadID, "the breach row", "read-only guard did not stop it")
	_, err := f.app.sendMessageLocked(context.Background(), sibling, "through the lock", sendMessageOptions{SendID: uuid.NewString(), Admission: admitDirect}, sendMessagePrepared{})
	unlock()
	if !errors.Is(err, acp.ErrProcessGuardFailed) {
		t.Fatalf("a send on the breached process = %v, want acp.ErrProcessGuardFailed", err)
	}
	if pids := f.promptPIDs(t, "through the lock"); len(pids) != 0 {
		t.Fatalf("the prompt reached agy: %v", pids)
	}
	waitfor.Until(t, "the sweep to stop the sibling", func() bool { return f.liveToken(sibling) == "" })
	if next := f.send(t, sibling, "again", ""); next == first || !f.gated(t, next) {
		t.Fatalf("the sibling's next message ran on %s at %q, want a new gated process", next, f.launches(t)[next])
	}
}

// A flush refused twice for a session that must move, the second time after
// its move waited for a prompt awaiting its turn row that never ran, is sent
// once the thread is quiet: the requeued batch is not left for a turn
// boundary that already passed.
func TestAgyFallbackRefusedTwiceIsStillSent(t *testing.T) {
	t.Parallel()
	f := newReadOnlyAgyFixture(t, "")
	ctx := context.Background()
	threadID := f.thread(t, provider.RuntimeReadOnly)
	var released atomic.Bool
	turnEnded := make(chan struct{})
	var endOnce sync.Once
	f.app.providerEventHandleForTest = func(id string, evt provider.ProviderEvent) {
		if id == threadID && released.Load() && evt.Kind == provider.EventTurnComplete && evt.ParentToolUseID == "" {
			endOnce.Do(func() { close(turnEnded) })
		}
	}
	stepBudget := waitfor.StepBudget(t)
	var steers atomic.Int32
	var armed atomic.Bool
	f.app.flushSteerForTest = func(id string) {
		if id != threadID || !armed.Load() {
			return
		}
		switch steers.Add(1) {
		case 1:
			// A prompt awaiting its turn row keeps the retry's move waiting.
			next, err := f.app.store.NextTurnIndex(threadID)
			if err != nil {
				t.Error(err)
				return
			}
			f.app.triageRouter().RegisterPendingSendWithExpectation(threadID, "awaiting-row", next+1, triage.PendingSendExpectation{})
			released.Store(true)
			if err := os.WriteFile(f.release, nil, 0o600); err != nil {
				t.Error(err)
				return
			}
			budget, err := stepBudget()
			if err != nil {
				t.Error(err)
				return
			}
			select {
			case <-turnEnded:
			case <-time.After(budget):
				t.Error("the read-only turn did not end before the steer")
			}
		case 2:
			// It never runs: nothing more ends a turn on this thread.
			f.app.triageRouter().ClearPendingSendForFailure(threadID, "awaiting-row")
		}
	}
	f.app.triageRouter().SetFlushDispatcher(f.app.enqueueFlushDispatch)
	f.send(t, threadID, "hello", "")
	if _, err := f.app.SendMessageWithOptions(ctx, threadID, "please wait", pageSendOptions(uuid.NewString())); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the read-only turn to start", func() bool {
		turns, err := f.app.store.ListRecentTurns(threadID, 1)
		return err == nil && len(turns) == 1 && turns[0].CompletedAt == nil
	})
	if _, err := f.app.UpdateThreadRuntimeMode(ctx, threadID, string(provider.RuntimeFullAccess)); err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	if _, err := f.app.sendMessageWithOptions(ctx, threadID, "refused twice", sendMessageOptions{SendID: uuid.NewString(), Admission: admitQueueing}); err != nil {
		t.Fatal(err)
	}
	waitfor.Until(t, "the message to reach agy", func() bool { return len(f.promptPIDs(t, "refused twice")) > 0 })
	if n := steers.Load(); n < 2 {
		t.Fatalf("the dispatch steered %d times, want the refused attempt and its retry", n)
	}
	if pids := f.promptPIDs(t, "refused twice"); len(pids) != 1 || f.gated(t, pids[0]) {
		t.Fatalf("the message was read by %v (launches %v), want once by an unrestricted process", pids, f.launches(t))
	}
}
