package agy

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/memory"
)

// memoryHookDay is the time the memory hook tests deliver at.
var memoryHookDay = time.Date(2026, 10, 21, 12, 0, 0, 0, time.Local)

// memoryHookFixture is a config directory holding one thread's memory plan
// and a process's index folder with an entry routing one agy session to it.
type memoryHookFixture struct {
	configDir  string
	indexDir   string
	threadID   string
	sessionID  string
	userDir    string
	projectDir string
	// appData holds the conversation's history as agy keeps it
	// (agyHistory).
	appData string
	plan    memory.Plan
}

// newMemoryHookFixture writes a plan for a thread, with a project when
// withProject is set, and indexes sessionID to it. configDir may be "" for
// a temporary one.
func newMemoryHookFixture(t *testing.T, configDir string, withProject bool) memoryHookFixture {
	t.Helper()
	if configDir == "" {
		configDir = t.TempDir()
	}
	f := memoryHookFixture{configDir: configDir, threadID: "thread-1", sessionID: "agy-session-1", userDir: memory.UserDir(configDir), appData: t.TempDir()}
	records, err := memory.RecordsDir(configDir, f.threadID)
	if err != nil {
		t.Fatal(err)
	}
	plan := memory.Plan{User: f.userDir, Records: records}
	if withProject {
		repo := filepath.Join(t.TempDir(), "repo")
		if err := os.Mkdir(repo, 0o700); err != nil {
			t.Fatal(err)
		}
		f.projectDir, err = memory.ProjectDir(configDir, t.TempDir(), repo)
		if err != nil {
			t.Fatal(err)
		}
		plan.Projects = []memory.Project{{Name: "repo", Path: repo, Dir: f.projectDir}}
	}
	if _, err := memory.Prepare(plan); err != nil {
		t.Fatal(err)
	}
	f.plan = plan
	f.writePlan(t, plan)
	if f.indexDir, err = CreateMemorySessions(MemorySessionsRoot(configDir)); err != nil {
		t.Fatal(err)
	}
	f.index(t, f.sessionID, MemorySession{ThreadID: f.threadID, SessionID: f.sessionID})
	return f
}

// writePlan replaces the thread's plan file with plan, as a start of the
// thread's session does.
func (f memoryHookFixture) writePlan(t *testing.T, plan memory.Plan) {
	t.Helper()
	planFile, err := memory.PlanFile(f.configDir, f.threadID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(planFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := memory.WritePlan(planFile, plan); err != nil {
		t.Fatal(err)
	}
}

// records is the thread's records folder.
func (f memoryHookFixture) records(t *testing.T) string {
	t.Helper()
	records, err := memory.RecordsDir(f.configDir, f.threadID)
	if err != nil {
		t.Fatal(err)
	}
	return records
}

// index writes entry as sessionID's entry in the index.
func (f memoryHookFixture) index(t *testing.T, sessionID string, entry MemorySession) {
	t.Helper()
	data, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.indexDir, memorySessionName(sessionID)), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// writeFact writes a synthetic fact named name into dir.
func writeFact(t *testing.T, dir, name, description string) {
	t.Helper()
	text := "---\ndescription: " + description + "\ntype: ruling\nsource: user: said so\nconfirmed: 2026-10-20\n---\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// preInvocation is a PreInvocation input for conversation, a subagent's
// when root differs, with no artifact folder or history position.
func preInvocation(conversation, root string) string {
	data, _ := json.Marshal(map[string]any{
		"conversationId": conversation, "rootConversationId": root, "hookEventName": "PreInvocation",
		"invocationNum": 0, "lastUserInput": "hello",
	})
	return string(data)
}

// run runs the memory hook on input with the fixture's config directory.
func (f memoryHookFixture) run(t *testing.T, input string) (code int, stdout, stderr string) {
	t.Helper()
	return f.runAt(t, input, memoryHookDay)
}

// runAt is run at the time now.
func (f memoryHookFixture) runAt(t *testing.T, input string, now time.Time) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = runMemoryContextAt(t.Context(), []string{f.configDir, f.indexDir}, strings.NewReader(input), &out, &errOut, now)
	return code, out.String(), errOut.String()
}

// agyHistory is the fixture session's history as agy 1.5.28 keeps it: a
// steps table in <appData>/conversations/<id>.db, beside the artifact
// folder <appData>/brain/<id> its hook input names.
type agyHistory struct {
	f  memoryHookFixture
	db *sql.DB
	// calls counts the model calls, so each runs a moment after the last.
	calls int
}

// newAgyHistory makes the fixture session's history, empty.
func newAgyHistory(t *testing.T, f memoryHookFixture) *agyHistory {
	t.Helper()
	for _, dir := range []string{filepath.Join(f.appData, "brain", f.sessionID), filepath.Join(f.appData, "conversations")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(f.appData, "conversations", f.sessionID+".db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, error_details BLOB, step_payload BLOB)`); err != nil {
		t.Fatal(err)
	}
	return &agyHistory{f: f, db: db}
}

// next is the position the next step takes.
func (h *agyHistory) next(t *testing.T) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM steps`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// add appends a step of stepType holding payload.
func (h *agyHistory) add(t *testing.T, stepType int, payload string) {
	t.Helper()
	if _, err := h.db.Exec(`INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`, h.next(t), stepType, []byte(payload)); err != nil {
		t.Fatal(err)
	}
}

// input is the PreInvocation input of the session's next call.
func (h *agyHistory) input(t *testing.T) string {
	t.Helper()
	data, _ := json.Marshal(map[string]any{
		"conversationId": h.f.sessionID, "rootConversationId": h.f.sessionID, "hookEventName": "PreInvocation",
		"artifactDirectoryPath": filepath.Join(h.f.appData, "brain", h.f.sessionID),
		"initialNumSteps":       h.next(t), "invocationNum": 0, "lastUserInput": "hello",
	})
	return string(data)
}

// call is one model call of a prompt as agy makes it: the hook runs, agy
// stores the first keep of its system messages (all when keep < 0) as
// steps, and the model's response follows. It returns the messages the
// hook printed.
func (h *agyHistory) call(t *testing.T, keep int) []string {
	t.Helper()
	h.calls++
	code, stdout, stderr := h.f.runAt(t, h.input(t), memoryHookDay.Add(time.Duration(h.calls)*time.Second))
	if code != 0 {
		t.Fatalf("call %d: exit %d: %s", h.calls, code, stderr)
	}
	messages := injectedMessages(t, stdout)
	for i, message := range messages {
		if keep >= 0 && i >= keep {
			break
		}
		h.add(t, cortexStepTypeSystemMessage, message)
	}
	h.add(t, cortexStepTypePlannerResponse, "response")
	return messages
}

// prompt is a prompt's user step and its one model call.
func (h *agyHistory) prompt(t *testing.T) []string {
	t.Helper()
	h.add(t, cortexStepTypeUserInput, "prompt")
	return h.call(t, -1)
}

// wholeParts are the messages that carry a whole part.
func wholeParts(messages []string) []string {
	var whole []string
	for _, m := range messages {
		if strings.HasPrefix(m, memory.Heading) {
			whole = append(whole, m)
		}
	}
	return whole
}

// injectedMessages decodes stdout as agy does, refusing any field agy does
// not know, and returns the system messages; none for {}.
func injectedMessages(t *testing.T, stdout string) []string {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(stdout))
	decoder.DisallowUnknownFields()
	var out struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := decoder.Decode(&out); err != nil {
		t.Fatalf("output %q is not a PreInvocation payload: %v", stdout, err)
	}
	if out.InjectSteps == nil && strings.TrimSpace(stdout) != "{}" {
		t.Fatalf("output %q sends nothing but is not {}", stdout)
	}
	messages := make([]string, 0, len(out.InjectSteps))
	for _, step := range out.InjectSteps {
		if step.SystemMessage.SystemMessage == "" {
			t.Fatalf("output %q has an empty system message", stdout)
		}
		messages = append(messages, step.SystemMessage.SystemMessage)
	}
	return messages
}

// The first call of a session gets each part whole, one system message per
// part; an unchanged call gets {}; a change reaches only the part it is in,
// as a delivery of changes that carries its stamp.
func TestRunMemoryContextDeliversWholeThenChangesThenNothing(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", true)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	writeFact(t, f.projectDir, "gamma.md", "Canary fact gamma.")
	h := newAgyHistory(t, f)

	first := h.prompt(t)
	if len(first) != 2 || !strings.Contains(first[0], "Canary fact gamma.") || !strings.Contains(first[1], "Canary fact alpha.") {
		t.Fatalf("first call messages = %q, want the project part then the user part", first)
	}
	for _, message := range first {
		if !strings.HasPrefix(message, memory.Heading) || !strings.Contains(message, memory.StampPrefix) {
			t.Fatalf("a first call's part is not a stamped whole part: %q", message)
		}
	}
	if got := h.call(t, -1); len(got) != 0 {
		t.Fatalf("an unchanged call in the same prompt got %q", got)
	}
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("an unchanged prompt got %q", got)
	}

	writeFact(t, f.userDir, "beta.md", "Canary fact beta.")
	changed := h.prompt(t)
	if len(changed) != 1 {
		t.Fatalf("changed call messages = %q, want one", changed)
	}
	if !strings.HasPrefix(changed[0], memory.ChangesHeading+"\n"+memory.StampPrefix) || !strings.Contains(changed[0], "Canary fact beta.") ||
		strings.Contains(changed[0], "Canary fact alpha.") {
		t.Fatalf("changed call message = %q, want only the change, stamped", changed[0])
	}
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("the call after the change got %q", got)
	}
}

// A checkpoint in the history since the last call sends every part whole
// again, since its summary only paraphrases what came before it; the call
// after that sends nothing.
func TestRunMemoryContextSendsWholeAfterACheckpoint(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", true)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	h := newAgyHistory(t, f)
	h.prompt(t)
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("an unchanged prompt got %q", got)
	}
	h.add(t, cortexStepTypeUserInput, "/compact")
	h.add(t, cortexStepTypeCheckpoint, "summary")
	whole := h.prompt(t)
	if len(whole) != 2 || len(wholeParts(whole)) != 2 || !strings.Contains(whole[1], "Canary fact alpha.") {
		t.Fatalf("the call after a checkpoint got %q, want both parts whole", whole)
	}
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("the call after the whole delivery got %q", got)
	}
}

// A message of the last delivery that the history does not hold at its
// place, or holds without the delivery's stamp, is not confirmed, so the
// next call works its part out from the part's confirmed baseline again:
// whole for a part never confirmed, the change again for a confirmed one.
func TestRunMemoryContextResendsAPartTheHistoryLacks(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", true)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	writeFact(t, f.projectDir, "gamma.md", "Canary fact gamma.")
	h := newAgyHistory(t, f)
	// agy stored the project part only.
	h.add(t, cortexStepTypeUserInput, "prompt")
	if got := h.call(t, 1); len(got) != 2 {
		t.Fatalf("first call messages = %q", got)
	}
	again := h.prompt(t)
	if len(again) != 1 || !strings.HasPrefix(again[0], memory.Heading) || !strings.Contains(again[0], "Canary fact alpha.") {
		t.Fatalf("the call after a lost user part got %q, want the user part whole", again)
	}
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("the call after the resend got %q", got)
	}

	// The step at the delivery's place is another delivery's.
	writeFact(t, f.userDir, "beta.md", "Canary fact beta.")
	h.add(t, cortexStepTypeUserInput, "prompt")
	h.calls++
	code, stdout, stderr := f.runAt(t, h.input(t), memoryHookDay.Add(time.Duration(h.calls)*time.Second))
	if code != 0 || len(injectedMessages(t, stdout)) != 1 {
		t.Fatalf("changed call: exit %d, %q (%s)", code, stdout, stderr)
	}
	h.add(t, cortexStepTypeSystemMessage, "an earlier copy "+memory.DeliveryStamp(memoryHookDay))
	h.add(t, cortexStepTypePlannerResponse, "response")
	resent := h.prompt(t)
	if len(resent) != 1 || !strings.HasPrefix(resent[0], memory.ChangesHeading) || !strings.Contains(resent[0], "Canary fact beta.") {
		t.Fatalf("the call after a stampless step got %q, want the change again", resent)
	}
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("the call after the confirmed change got %q", got)
	}
}

// The records alone are never trusted: without the state of the last run,
// or at a history position before the last run's, as after a rewind of the
// history, every part goes whole.
func TestRunMemoryContextSendsWholeWithoutItsBaseline(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", false)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	h := newAgyHistory(t, f)
	h.prompt(t)
	records, err := memory.RecordsDir(f.configDir, f.threadID)
	if err != nil {
		t.Fatal(err)
	}
	states, err := filepath.Glob(filepath.Join(records, "*-"+memoryStateName+".json"))
	if err != nil || len(states) != 1 {
		t.Fatalf("state files = %v (%v), want one", states, err)
	}
	if err := os.Remove(states[0]); err != nil {
		t.Fatal(err)
	}
	if got := h.prompt(t); len(wholeParts(got)) != 1 {
		t.Fatalf("a call without the last run's state got %q, want the memory whole", got)
	}
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("an unchanged prompt got %q", got)
	}
	if _, err := h.db.Exec(`DELETE FROM steps WHERE idx >= 2`); err != nil {
		t.Fatal(err)
	}
	if got := h.prompt(t); len(wholeParts(got)) != 1 {
		t.Fatalf("a call before the last run's position got %q, want the memory whole", got)
	}
}

// degradedCalls runs three calls whose input is made by input, as agy
// makes them, keeping every message: the whole memory goes once, nothing
// while it is unchanged, then a change as changes. The thread is told once.
func degradedCalls(t *testing.T, f memoryHookFixture, h *agyHistory, input func() string) {
	t.Helper()
	call := func(n int) []string {
		h.add(t, cortexStepTypeUserInput, "prompt")
		code, stdout, stderr := f.runAt(t, input(), memoryHookDay.Add(time.Duration(10+n)*time.Second))
		if code != 0 {
			t.Fatalf("call %d: exit %d: %s", n, code, stderr)
		}
		got := injectedMessages(t, stdout)
		for _, message := range got {
			h.add(t, cortexStepTypeSystemMessage, message)
		}
		h.add(t, cortexStepTypePlannerResponse, "response")
		return got
	}
	if got := call(1); len(wholeParts(got)) != 1 {
		t.Fatalf("call 1 got %q, want the whole memory", got)
	}
	if got := call(2); len(got) != 0 {
		t.Fatalf("unchanged call 2 got %q, want nothing", got)
	}
	writeFact(t, f.userDir, "beta.md", "Canary fact beta.")
	if got := call(3); len(got) != 1 || !strings.HasPrefix(got[0], memory.ChangesHeading) || !strings.Contains(got[0], "Canary fact beta.") {
		t.Fatalf("call 3 after a change got %q, want only the change", got)
	}
	if notes := unconfirmedNotes(t, f); len(notes) != 1 {
		t.Fatalf("notes = %q, want the thread told once", notes)
	}
}

// unconfirmedNotes takes the notes the hook left for the app.
func unconfirmedNotes(t *testing.T, f memoryHookFixture) []string {
	t.Helper()
	notes, err := memory.TakeNotes(f.records(t), MemoryUnconfirmedNote)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(notes))
	for i, note := range notes {
		out[i] = string(note)
	}
	return out
}

// A history the hook cannot read costs one whole delivery: the calls after
// it trust what they print and send only changes, and the thread is told
// once. Once the history can be read again, deliveries are confirmed
// again, and a checkpoint stored while it could not be read is found.
func TestRunMemoryContextDeliversWholeOnceWithAnUnreadableHistory(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", false)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	h := newAgyHistory(t, f)
	h.prompt(t)
	elsewhere := func() string {
		data, _ := json.Marshal(map[string]any{
			"conversationId": f.sessionID, "artifactDirectoryPath": filepath.Join(f.appData, "artifacts", f.sessionID), "initialNumSteps": h.next(t),
		})
		return string(data)
	}
	degradedCalls(t, f, h, elsewhere)

	h.add(t, cortexStepTypeUserInput, "/compact")
	h.add(t, cortexStepTypeCheckpoint, "summary")
	if got := h.prompt(t); len(wholeParts(got)) != 1 {
		t.Fatalf("the first readable call after a hidden checkpoint got %q, want the memory whole", got)
	}
	writeFact(t, f.userDir, "gamma.md", "Canary fact gamma.")
	h.add(t, cortexStepTypeUserInput, "prompt")
	if got := h.call(t, 0); len(got) != 1 {
		t.Fatalf("the change got %q", got)
	}
	if got := h.prompt(t); len(got) != 1 || !strings.Contains(got[0], "Canary fact gamma.") {
		t.Fatalf("a dropped change in confirmed mode got %q, want it sent again", got)
	}
	// The history becomes unreadable again: the thread was told already.
	h.add(t, cortexStepTypeUserInput, "prompt")
	if code, stdout, stderr := f.runAt(t, elsewhere(), memoryHookDay.Add(time.Hour)); code != 0 || len(wholeParts(injectedMessages(t, stdout))) != 1 {
		t.Fatalf("exit %d, %q (%s), want the memory whole once more", code, stdout, stderr)
	}
	if notes := unconfirmedNotes(t, f); len(notes) != 0 {
		t.Fatalf("the thread was told again: %q", notes)
	}
}

// An input that names no history position costs one whole delivery the
// same way, and a position named again returns to confirmed mode.
func TestRunMemoryContextDeliversWholeOnceWithoutAPosition(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", false)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	h := newAgyHistory(t, f)
	degradedCalls(t, f, h, func() string { return preInvocation(f.sessionID, f.sessionID) })
	writeFact(t, f.userDir, "gamma.md", "Canary fact gamma.")
	h.add(t, cortexStepTypeUserInput, "prompt")
	if got := h.call(t, 0); len(got) != 1 {
		t.Fatalf("the change got %q", got)
	}
	if got := h.prompt(t); len(got) != 1 || !strings.Contains(got[0], "Canary fact gamma.") {
		t.Fatalf("a dropped change in confirmed mode got %q, want it sent again", got)
	}
}

// A history that never holds the hook's messages costs two whole
// deliveries: one lost delivery is sent again, and after the second the
// calls trust what they print, and the thread is told once.
func TestRunMemoryContextStopsResendingWhatTheHistoryNeverHolds(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", false)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	h := newAgyHistory(t, f)
	dropped := func() []string {
		h.add(t, cortexStepTypeUserInput, "prompt")
		return h.call(t, 0)
	}
	for call := 1; call <= 2; call++ {
		if got := dropped(); len(wholeParts(got)) != 1 {
			t.Fatalf("call %d got %q, want the memory whole", call, got)
		}
	}
	for call := 3; call <= 4; call++ {
		if got := dropped(); len(got) != 0 {
			t.Fatalf("call %d got %q, want nothing", call, got)
		}
	}
	writeFact(t, f.userDir, "beta.md", "Canary fact beta.")
	if got := dropped(); len(got) != 1 || !strings.HasPrefix(got[0], memory.ChangesHeading) {
		t.Fatalf("a change got %q, want only the change", got)
	}
	if notes := unconfirmedNotes(t, f); len(notes) != 1 {
		t.Fatalf("notes = %q, want the thread told once", notes)
	}
}

// A checkpoint found once costs one whole delivery: the calls after it
// read the history from past it.
func TestRunMemoryContextFindsACheckpointOnce(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", false)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	h := newAgyHistory(t, f)
	h.prompt(t)
	h.add(t, cortexStepTypeUserInput, "/compact")
	h.add(t, cortexStepTypeCheckpoint, "summary")
	if got := h.prompt(t); len(wholeParts(got)) != 1 {
		t.Fatalf("the call after the checkpoint got %q", got)
	}
	for call := range 3 {
		if got := h.prompt(t); len(got) != 0 {
			t.Fatalf("call %d after the whole delivery got %q", call, got)
		}
	}
}

// A scope that was sent but never confirmed, and that leaves the plan,
// is named as gone even when the call that finds it gone cannot read the
// history.
func TestRunMemoryContextNamesALostScopeGoneWithAnUnreadableHistory(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", true)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	writeFact(t, f.projectDir, "gamma.md", "Canary fact gamma.")
	h := newAgyHistory(t, f)
	h.add(t, cortexStepTypeUserInput, "prompt")
	if got := h.call(t, 0); len(got) != 2 {
		t.Fatalf("first call messages = %q", got)
	}
	plan := f.plan
	plan.Projects = nil
	f.writePlan(t, plan)
	h.add(t, cortexStepTypeUserInput, "prompt")
	data, _ := json.Marshal(map[string]any{
		"conversationId": f.sessionID, "artifactDirectoryPath": filepath.Join(f.appData, "artifacts", f.sessionID), "initialNumSteps": h.next(t),
	})
	code, stdout, stderr := f.runAt(t, string(data), memoryHookDay.Add(time.Minute))
	got := injectedMessages(t, stdout)
	if code != 0 || len(got) != 2 || !strings.Contains(got[1], "### Project memory: repo") || !strings.Contains(got[1], "[This is no longer part of your memory.]") {
		t.Fatalf("exit %d, %q (%s), want the user part and the project named as gone", code, got, stderr)
	}
}

// fillUserIndex writes n facts into the user folder, which together put
// the user part over the message bound when n is 200.
func fillUserIndex(t *testing.T, f memoryHookFixture, n int) {
	t.Helper()
	for i := range n {
		writeFact(t, f.userDir, fmt.Sprintf("fact-%03d.md", i), strings.Repeat("Canary filler é ", 15))
	}
}

// An index part over the message bound is cut at a line: its first facts
// with their file names, which a read-only session can read, and how many
// were left out in which folder; the user part keeps its write rules, and
// nothing is written for the model to read. The other parts are untouched.
// The cut goes again only when what it shows changes: a change to a fact
// it shows, or a fact added past it, which changes its count, but not a
// change to a fact it left out.
func TestRunMemoryContextCutsAnIndexOverTheBound(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", true)
	writeFact(t, f.projectDir, "gamma.md", "Canary fact gamma.")
	fillUserIndex(t, f, 200)
	h := newAgyHistory(t, f)
	messages := h.prompt(t)
	if len(messages) != 2 || !strings.Contains(messages[0], "Canary fact gamma.") {
		t.Fatalf("messages = %d, want the project part whole and the user part", len(messages))
	}
	requireCut(t, f, messages[1], 200)
	if !strings.Contains(messages[1], "(fact-000.md") || strings.Contains(messages[1], "(fact-199.md") {
		t.Fatalf("the cut does not show the first facts by file name:\n%.600s", messages[1])
	}
	files, err := os.ReadDir(f.records(t))
	if err != nil || len(files) != 1 || !strings.HasSuffix(files[0].Name(), "-"+memoryStateName+".json") {
		t.Fatalf("records = %v (%v), want only the state", files, err)
	}
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("an unchanged prompt got %q", got)
	}
	writeFact(t, f.userDir, "fact-199.md", "Canary changed fact the cut leaves out.")
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("a change to a fact the cut leaves out got %q, want nothing", got)
	}
	writeFact(t, f.userDir, "fact-000.md", "Canary changed fact the cut shows.")
	got := h.prompt(t)
	if len(got) != 1 || !strings.Contains(got[0], "Canary changed fact the cut shows.") {
		t.Fatalf("a change to a fact the cut shows got %.300q, want the cut again with it", got)
	}
	left := requireCut(t, f, got[0], 200)
	writeFact(t, f.userDir, "zz-new.md", "Canary fact past the cut.")
	if got := h.prompt(t); len(got) != 1 || requireCut(t, f, got[0], 201) != left+1 {
		t.Fatalf("a fact added past the cut got %.300q, want the cut again with one more left out", got)
	}
}

var cutNotice = regexp.MustCompile(`so it is cut here: ([0-9]+) more facts are files in (.+), each opening with a description line\.\]`)

// requireCut checks message is the user part over the bound, cut, with its
// write rules, and that the facts it shows and the count it gives add up
// to facts; it returns the count left out.
func requireCut(t *testing.T, f memoryHookFixture, message string, facts int) int {
	t.Helper()
	match := cutNotice.FindStringSubmatch(message)
	if len(message) > maxMemoryMessageBytes || !strings.HasPrefix(message, memory.Heading) || !strings.Contains(message, memory.StampPrefix) ||
		!strings.Contains(message, "### Keeping memory") || !strings.HasSuffix(message, memory.Ending) || match == nil ||
		match[2] != f.userDir+string(filepath.Separator) {
		t.Fatalf("the user part over the bound is %d bytes:\n%.600s\n…\n%s", len(message), message, message[max(len(message)-3000, 0):])
	}
	left, _ := strconv.Atoi(match[1])
	if shown := strings.Count(message, ".md;") + strings.Count(message, ".md)"); shown+left != facts || shown == 0 {
		t.Fatalf("the cut shows %d facts and leaves out %d, want %d in all", shown, left, facts)
	}
	return left
}

// A confirmed part that grows past the bound sends its changes while they
// fit, a notice once they do not, and the whole part once it fits again:
// the model may never have read the folder the notice named.
func TestRunMemoryContextFollowsAPartPastTheBoundAndBack(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", false)
	writeFact(t, f.userDir, "kept.md", "Canary fact kept.")
	fillUserIndex(t, f, 135)
	// Pad the part to within 60 bytes of the bound, so one short fact puts
	// its whole over it.
	for pad := 0; ; pad++ {
		outputs, _ := memory.Build(f.plan, memoryHookDay)
		if size := outputs[0].Size; size >= maxMemoryMessageBytes-60 || pad == 400 {
			if size < maxMemoryMessageBytes-60 || size > maxMemoryMessageBytes {
				t.Fatalf("the padded part is %d bytes", size)
			}
			break
		}
		writeFact(t, f.userDir, fmt.Sprintf("p%03d.md", pad), "Pad.")
	}
	h := newAgyHistory(t, f)
	first := h.prompt(t)
	if len(first) != 1 || !strings.HasPrefix(first[0], memory.Heading) || len(first[0]) < maxMemoryMessageBytes-60 || len(first[0]) > maxMemoryMessageBytes {
		t.Fatalf("the first call got %d bytes, want the part whole near the bound:\n%.3000s", len(first[0]), first[0])
	}
	writeFact(t, f.userDir, "short.md", "Canary short: one more fact added to a part just under the bound.")
	if outputs, _ := memory.Build(f.plan, memoryHookDay); outputs[0].Size <= maxMemoryMessageBytes {
		t.Fatalf("the part with the short fact is %d bytes, want it over the bound whole", outputs[0].Size)
	}
	if got := h.prompt(t); len(got) != 1 || !strings.HasPrefix(got[0], memory.ChangesHeading) || !strings.Contains(got[0], "Canary short:") {
		t.Fatalf("one short fact added to a confirmed part at the bound got %.300q, want the change", got)
	}
	fillUserIndex(t, f, 400)
	facts, err := filepath.Glob(filepath.Join(f.userDir, "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	requireCut(t, f, h.prompt(t)[0], len(facts))
	for i := range 400 {
		if err := os.Remove(filepath.Join(f.userDir, fmt.Sprintf("fact-%03d.md", i))); err != nil {
			t.Fatal(err)
		}
	}
	got := h.prompt(t)
	if len(got) != 1 || !strings.HasPrefix(got[0], memory.Heading) || !strings.Contains(got[0], "Canary fact kept.") ||
		!strings.Contains(got[0], "### Keeping memory") || strings.Contains(got[0], "Removed:") {
		t.Fatalf("the call after the part fit again got %q, want it whole", got)
	}
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("an unchanged prompt got %q", got)
	}
}

// A run that dies after it printed, before it replaced its state file,
// leaves the last saved state, so the next call sends its change again whether or not agy kept
// it: nothing is taken as delivered before the history confirms it.
func TestRunMemoryContextSendsAgainWhatAnUnsavedRunSent(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", false)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	h := newAgyHistory(t, f)
	h.prompt(t)
	states, err := filepath.Glob(filepath.Join(f.records(t), "*-"+memoryStateName+".json"))
	if err != nil || len(states) != 1 {
		t.Fatalf("state files = %v (%v), want one", states, err)
	}
	saved, err := os.ReadFile(states[0])
	if err != nil {
		t.Fatal(err)
	}
	writeFact(t, f.userDir, "beta.md", "Canary fact beta.")
	h.add(t, cortexStepTypeUserInput, "prompt")
	// agy discards the change, and the run died before it replaced its
	// state file.
	if got := h.call(t, 0); len(got) != 1 || !strings.Contains(got[0], "Canary fact beta.") {
		t.Fatalf("the change got %q", got)
	}
	if err := os.WriteFile(states[0], saved, 0o600); err != nil {
		t.Fatal(err)
	}
	again := h.prompt(t)
	if len(again) != 1 || !strings.HasPrefix(again[0], memory.ChangesHeading) || !strings.Contains(again[0], "Canary fact beta.") {
		t.Fatalf("the call after the unsaved run got %q, want the change again", again)
	}
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("the call after the confirmed change got %q", got)
	}
}

// A run whose state cannot be saved still exits 0 with its delivery, and
// says why on stderr, which agy does not take as a failure.
func TestRunMemoryContextDeliversWhenItsStateCannotBeSaved(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", false)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	h := newAgyHistory(t, f)
	h.prompt(t)
	writeFact(t, f.userDir, "beta.md", "Canary fact beta.")
	if err := os.Chmod(f.records(t), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.records(t), 0o700) })
	h.add(t, cortexStepTypeUserInput, "prompt")
	code, stdout, stderr := f.runAt(t, h.input(t), memoryHookDay.Add(time.Minute))
	if got := injectedMessages(t, stdout); code != 0 || len(got) != 1 || !strings.Contains(got[0], "Canary fact beta.") ||
		!strings.Contains(stderr, "sends what this one did again") {
		t.Fatalf("exit %d, messages %q, stderr %q", code, got, stderr)
	}
}

// A part the plan no longer has is named as gone by a message of its own;
// when agy drops it, the next call names it again, and once agy keeps it,
// never again.
func TestRunMemoryContextNamesADroppedRemovalAgain(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", true)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	writeFact(t, f.projectDir, "gamma.md", "Canary fact gamma.")
	h := newAgyHistory(t, f)
	if got := h.prompt(t); len(got) != 2 {
		t.Fatalf("first call messages = %q", got)
	}
	plan := f.plan
	plan.Projects = nil
	f.writePlan(t, plan)
	// The user part's write rules change too, since they name no project
	// folder now; the removal is the last message.
	isRemoval := func(messages []string) bool {
		if len(messages) != 2 {
			return false
		}
		removal := messages[1]
		return strings.HasPrefix(removal, memory.ChangesHeading+"\n"+memory.StampPrefix) && strings.Contains(removal, "### Project memory: repo") &&
			strings.Contains(removal, "[This is no longer part of your memory.]") && !strings.Contains(removal, "### Keeping memory")
	}
	h.add(t, cortexStepTypeUserInput, "prompt")
	if got := h.call(t, 0); !isRemoval(got) {
		t.Fatalf("the call after the project left got %q, want the removal", got)
	}
	if got := h.prompt(t); !isRemoval(got) {
		t.Fatalf("the call after the dropped removal got %q, want the removal again", got)
	}
	if got := h.prompt(t); len(got) != 0 {
		t.Fatalf("the call after the kept removal got %q", got)
	}
}

// A call the index cannot route to a thread's own session sends nothing
// and records nothing: an unknown conversation, a subagent's, and an input
// that names no conversation.
func TestRunMemoryContextSendsNothingItCannotRoute(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", false)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	f.index(t, "subagent-1", MemorySession{ThreadID: f.threadID, SessionID: "subagent-1"})
	for name, input := range map[string]string{
		"unknown conversation": preInvocation("agy-session-9", "agy-session-9"),
		"subagent":             preInvocation("subagent-1", f.sessionID),
		"no conversation":      preInvocation("", ""),
		"unparseable":          "{not json",
	} {
		code, stdout, stderr := f.run(t, input)
		if code != 0 || stdout != noInjection {
			t.Errorf("%s: exit %d, stdout %q (%s), want {}", name, code, stdout, stderr)
		}
	}
	records, err := memory.RecordsDir(f.configDir, f.threadID)
	if err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(records); len(entries) != 0 {
		t.Fatalf("calls that sent nothing wrote records: %v", entries)
	}
	// The thread's own session still gets its first delivery whole.
	if _, stdout, _ := f.run(t, preInvocation(f.sessionID, "")); len(injectedMessages(t, stdout)) != 1 {
		t.Fatalf("the thread's session got %q", stdout)
	}
}

// A refused argument or a plan that cannot be read fails the run with
// nothing on stdout, which agy takes as a hook that did not answer.
func TestRunMemoryContextFailsWithNothingOnStdout(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", false)
	input := preInvocation(f.sessionID, f.sessionID)
	for name, args := range map[string][]string{
		"no argument":     nil,
		"one argument":    {f.configDir},
		"relative index":  {f.configDir, "index"},
		"three arguments": {f.configDir, f.indexDir, f.indexDir},
	} {
		var out, errOut bytes.Buffer
		if code := runMemoryContextAt(t.Context(), args, strings.NewReader(input), &out, &errOut, memoryHookDay); code != 1 || out.Len() != 0 {
			t.Errorf("%s: exit %d, stdout %q", name, code, out.String())
		}
	}
	planFile, err := memory.PlanFile(f.configDir, f.threadID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(planFile); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := f.run(t, input); code != 1 || stdout != "" || !strings.Contains(stderr, MemoryContextSubcommand+":") {
		t.Fatalf("missing plan: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	// An index entry that cannot be read, or that names another session,
	// is not taken for no entry.
	if err := os.Mkdir(filepath.Join(f.indexDir, memorySessionName("agy-session-9")), 0o700); err != nil {
		t.Fatal(err)
	}
	f.index(t, "misfiled-1", MemorySession{ThreadID: f.threadID, SessionID: f.sessionID})
	for _, session := range []string{"agy-session-9", "misfiled-1"} {
		if code, stdout, stderr := f.run(t, preInvocation(session, session)); code != 1 || stdout != "" || !strings.Contains(stderr, session) {
			t.Fatalf("entry of %s: exit %d, stdout %q, stderr %q", session, code, stdout, stderr)
		}
	}
}

// The index is read by its exact path, so a config directory whose name
// holds pattern characters finds its route.
func TestRunMemoryContextRoutesUnderAPatternConfigDirectory(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, filepath.Join(t.TempDir(), "AO [dev] *?"), false)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	h := newAgyHistory(t, f)
	if got := h.prompt(t); len(got) != 1 || !strings.Contains(got[0], "Canary fact alpha.") {
		t.Fatalf("the session under a pattern config directory got %q", got)
	}
}

// TestMemoryContextHookCommandRunsThroughAShell runs the memory hook's
// command from a built hooks.json through /bin/sh, as agy runs a command
// hook, with this test binary as the executable and a config directory at
// paths holding a space and a single quote. The run must deliver the
// thread's memory as agy reads it.
func TestMemoryContextHookCommandRunsThroughAShell(t *testing.T) {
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
	configDir := filepath.Join(dir, "config dir's")
	f := newMemoryHookFixture(t, configDir, false)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	handler, err := MemoryContextHook(exe, configDir, f.indexDir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := HooksFile([]HookHandler{handler})
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]struct {
		PreInvocation []struct {
			Command string `json:"command"`
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	command := doc[memoryContextHookName].PreInvocation[0].Command
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", command)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(preInvocation(f.sessionID, f.sessionID))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("sh -c %q: %v: %s", command, err, stderr.Bytes())
	}
	messages := injectedMessages(t, string(stdout))
	if len(messages) != 1 || !strings.Contains(messages[0], "Canary fact alpha.") {
		t.Fatalf("messages = %q", messages)
	}
	if _, err := MemoryContextHook(exe, "relative", f.indexDir); err == nil {
		t.Fatal("a relative config directory was accepted")
	}
	if _, err := MemoryContextHook(exe, configDir, "relative"); err == nil {
		t.Fatal("a relative index folder was accepted")
	}
}
