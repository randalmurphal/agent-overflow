package agy

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/memory"
)

// memoryHookDay is the time the memory hook tests deliver at.
var memoryHookDay = time.Date(2026, 10, 21, 12, 0, 0, 0, time.Local)

// memoryHookFixture is a config directory holding one thread's memory plan
// and an index entry routing one agy session to it.
type memoryHookFixture struct {
	configDir  string
	threadID   string
	sessionID  string
	userDir    string
	projectDir string
}

// newMemoryHookFixture writes a plan for a thread, with a project when
// withProject is set, and indexes sessionID to it. configDir may be "" for
// a temporary one.
func newMemoryHookFixture(t *testing.T, configDir string, withProject bool) memoryHookFixture {
	t.Helper()
	if configDir == "" {
		configDir = t.TempDir()
	}
	f := memoryHookFixture{configDir: configDir, threadID: "thread-1", sessionID: "agy-session-1", userDir: memory.UserDir(configDir)}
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
	planFile, err := memory.PlanFile(configDir, f.threadID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(planFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := memory.WritePlan(planFile, plan); err != nil {
		t.Fatal(err)
	}
	f.index(t, f.sessionID, MemorySession{ThreadID: f.threadID, SessionID: f.sessionID})
	return f
}

// index writes entry as sessionID's entry in the index.
func (f memoryHookFixture) index(t *testing.T, sessionID string, entry MemorySession) {
	t.Helper()
	root := MemorySessionsRoot(f.configDir)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, memorySessionName(sessionID)), data, 0o600); err != nil {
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
// when root differs.
func preInvocation(conversation, root string) string {
	data, _ := json.Marshal(map[string]any{
		"conversationId": conversation, "rootConversationId": root, "hookEventName": "PreInvocation",
		"initialNumSteps": 1, "invocationNum": 0, "lastUserInput": "hello",
	})
	return string(data)
}

// run runs the memory hook on input with the fixture's config directory.
func (f memoryHookFixture) run(t *testing.T, input string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = runMemoryContextAt([]string{f.configDir}, strings.NewReader(input), &out, &errOut, memoryHookDay)
	return code, out.String(), errOut.String()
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
// as a delivery of changes.
func TestRunMemoryContextDeliversWholeThenChangesThenNothing(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", true)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	writeFact(t, f.projectDir, "gamma.md", "Canary fact gamma.")
	input := preInvocation(f.sessionID, f.sessionID)

	code, stdout, stderr := f.run(t, input)
	if code != 0 {
		t.Fatalf("first call exit %d: %s", code, stderr)
	}
	first := injectedMessages(t, stdout)
	if len(first) != 2 || !strings.Contains(first[0], "Canary fact gamma.") || !strings.Contains(first[1], "Canary fact alpha.") {
		t.Fatalf("first call messages = %q, want the project part then the user part", first)
	}
	for _, message := range first {
		if !strings.HasPrefix(message, memory.Heading) || !strings.Contains(message, memory.StampPrefix) {
			t.Fatalf("a first call's part is not a stamped whole part: %q", message)
		}
	}

	code, stdout, stderr = f.run(t, input)
	if code != 0 || len(injectedMessages(t, stdout)) != 0 {
		t.Fatalf("unchanged call = exit %d, %q (%s), want {}", code, stdout, stderr)
	}

	writeFact(t, f.userDir, "beta.md", "Canary fact beta.")
	code, stdout, stderr = f.run(t, input)
	changed := injectedMessages(t, stdout)
	if code != 0 || len(changed) != 1 {
		t.Fatalf("changed call = exit %d, %q (%s), want one message", code, changed, stderr)
	}
	if !strings.HasPrefix(changed[0], memory.ChangesHeading) || !strings.Contains(changed[0], "Canary fact beta.") ||
		strings.Contains(changed[0], "Canary fact alpha.") {
		t.Fatalf("changed call message = %q, want only the change", changed[0])
	}

	code, stdout, _ = f.run(t, input)
	if code != 0 || len(injectedMessages(t, stdout)) != 0 {
		t.Fatalf("call after the change = exit %d, %q, want {}", code, stdout)
	}
}

// A call the index cannot route to a thread's own session sends nothing
// and records nothing: an unknown conversation, a subagent's, an entry that
// names another session, and an input that names no conversation.
func TestRunMemoryContextSendsNothingItCannotRoute(t *testing.T) {
	t.Parallel()
	f := newMemoryHookFixture(t, "", false)
	writeFact(t, f.userDir, "alpha.md", "Canary fact alpha.")
	f.index(t, "subagent-1", MemorySession{ThreadID: f.threadID, SessionID: "subagent-1"})
	f.index(t, "misfiled-1", MemorySession{ThreadID: f.threadID, SessionID: f.sessionID})
	for name, input := range map[string]string{
		"unknown conversation": preInvocation("agy-session-9", "agy-session-9"),
		"subagent":             preInvocation("subagent-1", f.sessionID),
		"misfiled entry":       preInvocation("misfiled-1", "misfiled-1"),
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
		"no argument":       nil,
		"relative argument": {"config"},
		"two arguments":     {f.configDir, f.configDir},
	} {
		var out, errOut bytes.Buffer
		if code := runMemoryContextAt(args, strings.NewReader(input), &out, &errOut, memoryHookDay); code != 1 || out.Len() != 0 {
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
	handler, err := MemoryContextHook(exe, configDir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := HooksFile([]HookHandler{handler})
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]struct {
		PreInvocation []struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	command := doc[memoryContextHookName].PreInvocation[0].Hooks[0].Command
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
	if _, err := MemoryContextHook(exe, "relative"); err == nil {
		t.Fatal("a relative config directory was accepted")
	}
}
