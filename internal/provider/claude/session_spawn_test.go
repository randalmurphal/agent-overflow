package claude

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/procutil/procutiltest"
	"agent-overflow/internal/provider"
)

// -- Session unit tests (wire format verification) --

func TestBuildArgsDefault(t *testing.T) {
	args := buildArgs(Config{Reaper: procutiltest.Reaper()}, "", "")

	// Baseline flags that every spawn must include. Adding a new flag to
	// buildArgs should extend this list intentionally.
	expected := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--permission-prompt-tool", "stdio",
		"--include-partial-messages",
		"--replay-user-messages",
		"--forward-subagent-text",
		"--session-mirror",
		"--thinking-display", "summarized",
	}
	if len(args) != len(expected) {
		t.Fatalf("expected %d args, got %d: %v", len(expected), len(args), args)
	}
	for i, want := range expected {
		if args[i] != want {
			t.Errorf("args[%d]: got %q, want %q", i, args[i], want)
		}
	}
}

// An agent launched with an explicit `run_in_background: false` runs the
// CLI's synchronous Task path, whose progress emitter drops every content
// block that is not a tool_use or tool_result before it reaches the parent
// stream. Without this flag such an agent's prose, thinking and final
// answer never leave the CLI, and its pane is a wall of tool rows.
//
// The flag is unconditional: it only relaxes a filter, an agent that
// already forwards everything is unaffected, and the CLI has carried it
// since 2.1.211 (bisected against published linux-x64 builds), below the
// supported floor.
func TestBuildArgsForwardsSubagentText(t *testing.T) {
	for _, cfg := range []Config{{}, {Resume: "sess-1"}, {Model: "opus"}} {
		args := buildArgs(cfg, "", "")
		if !slices.Contains(args, "--forward-subagent-text") {
			t.Fatalf("spawn args omit --forward-subagent-text: %v", args)
		}
	}
}

func TestBuildArgsOmitsResumeAtWithoutResume(t *testing.T) {
	args := buildArgs(Config{Reaper: procutiltest.Reaper(), ResumeAt: "leaf-456"}, "", "")
	for _, arg := range args {
		if arg == "--resume-session-at" {
			t.Fatalf("args include --resume-session-at without --resume: %v", args)
		}
	}
}

func TestBuildArgsWithAllOptions(t *testing.T) {
	cfg := Config{
		Reaper:          procutiltest.Reaper(),
		Model:           "opus",
		Resume:          "session-123",
		ResumeAt:        "leaf-456",
		ForkSession:     true,
		SystemPrompt:    "Be helpful",
		OutputSchema:    `{"type":"object"}`,
		PermissionFlags: []string{"--permission-mode", "acceptEdits"},
		MaxTurns:        5,
		AllowedTools:    []string{"Bash", "Edit"},
	}
	systemPromptPath, err := WriteSystemPromptFile(t.TempDir(), cfg.SystemPrompt)
	if err != nil {
		t.Fatalf("WriteSystemPromptFile() error = %v", err)
	}
	t.Cleanup(func() { RemoveSystemPromptFile(systemPromptPath) })
	args := buildArgs(cfg, systemPromptPath, "")

	// Check that all flags are present.
	findFlag := func(flag, value string) bool {
		for i, a := range args {
			if a == flag && i+1 < len(args) && args[i+1] == value {
				return true
			}
		}
		return false
	}

	if !findFlag("--model", "opus") {
		t.Error("missing --model opus")
	}
	if !findFlag("--resume", "session-123") {
		t.Error("missing --resume session-123")
	}
	if !findFlag("--resume-session-at", "leaf-456") {
		t.Error("missing --resume-session-at leaf-456")
	}
	foundForkFlag := false
	for _, arg := range args {
		if arg == "--fork-session" {
			foundForkFlag = true
			break
		}
	}
	if !foundForkFlag {
		t.Error("missing --fork-session")
	}
	// The prompt travels by path, never in argv (MAX_ARG_STRLEN + /proc —
	// see WriteSystemPromptFile), so the flag is only half the assertion:
	// what the CLI will actually read is the file's content.
	if !findFlag("--system-prompt-file", systemPromptPath) {
		t.Errorf("missing --system-prompt-file %s: %v", systemPromptPath, args)
	}
	if slices.Contains(args, "--system-prompt") {
		t.Errorf("argv still carries --system-prompt: %v", args)
	}
	written, err := os.ReadFile(systemPromptPath)
	if err != nil {
		t.Fatalf("read system prompt file: %v", err)
	}
	if string(written) != "Be helpful" {
		t.Errorf("system prompt file content = %q, want %q", written, "Be helpful")
	}
	if !findFlag("--json-schema", `{"type":"object"}`) {
		t.Error("missing --json-schema inline JSON")
	}
	if !findFlag("--permission-mode", "acceptEdits") {
		t.Error("missing --permission-mode acceptEdits")
	}
	if !findFlag("--max-turns", "5") {
		t.Error("missing --max-turns 5")
	}
	if !findFlag("--allowedTools", "Bash") {
		t.Error("missing --allowedTools Bash")
	}
	if !findFlag("--allowedTools", "Edit") {
		t.Error("missing --allowedTools Edit")
	}
}

// The system-prompt file is the one spawn artifact AO leaves on disk, so
// its properties are pinned: a session without an override writes nothing
// at all, the file a session DOES write is in the directory it was given and
// readable only by the user running AO (the prompt carries workspace paths
// and git state), and a prompt with no directory is refused rather than
// written to the shared temp directory.
func TestWriteSystemPromptFile(t *testing.T) {
	sharedTemp := t.TempDir()
	t.Setenv("TMPDIR", sharedTemp)
	dir := t.TempDir()
	path, err := WriteSystemPromptFile(dir, "")
	if err != nil {
		t.Fatalf("WriteSystemPromptFile(\"\") error = %v", err)
	}
	if path != "" {
		RemoveSystemPromptFile(path)
		t.Fatalf("WriteSystemPromptFile(\"\") = %q, want no file for a session with no override", path)
	}
	if args := buildArgs(Config{Reaper: procutiltest.Reaper()}, "", ""); slices.Contains(args, "--system-prompt-file") {
		t.Errorf("argv carries --system-prompt-file without a prompt: %v", args)
	}

	if path, err := WriteSystemPromptFile("", "secret prompt"); err == nil {
		RemoveSystemPromptFile(path)
		t.Fatalf("WriteSystemPromptFile with no directory = %q, want an error", path)
	}
	if left := promptFilesIn(t, sharedTemp); len(left) > 0 {
		t.Fatalf("prompt files written to the shared temp directory: %v", left)
	}

	path, err = WriteSystemPromptFile(dir, "secret prompt")
	if err != nil {
		t.Fatalf("WriteSystemPromptFile() error = %v", err)
	}
	if filepath.Dir(path) != dir {
		t.Errorf("system prompt file = %s, want it in %s", path, dir)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat system prompt file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("system prompt file mode = %o, want 0600", perm)
	}

	RemoveSystemPromptFile(path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("system prompt file still present after removal: %v", err)
	}
	// Removal is idempotent: Close runs after a failed-spawn path may
	// already have cleaned up.
	RemoveSystemPromptFile(path)
}

func TestWriteMCPConfigFile(t *testing.T) {
	dir := t.TempDir()
	path, err := WriteMCPConfigFile(dir, nil)
	if err != nil {
		t.Fatalf("WriteMCPConfigFile(nil) error = %v", err)
	}
	if path != "" {
		RemoveMCPConfigFile(path)
		t.Fatalf("WriteMCPConfigFile(nil) = %q, want empty", path)
	}
	servers := map[string]any{
		"ao-thread-tools": map[string]any{"url": "http://127.0.0.1:4321/mcp/11111111-2222-3333-4444-555555555555"},
	}
	if path, err := WriteMCPConfigFile("", servers); err == nil {
		RemoveMCPConfigFile(path)
		t.Fatalf("WriteMCPConfigFile with no dir = %q, want error", path)
	}
	path, err = WriteMCPConfigFile(dir, servers)
	if err != nil {
		t.Fatalf("WriteMCPConfigFile() error = %v", err)
	}
	if filepath.Dir(path) != dir {
		t.Errorf("mcp config file = %s, want it in %s", path, dir)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat mcp config file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("mcp config file mode = %o, want 0600", perm)
	}
	RemoveMCPConfigFile(path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("mcp config file still present after removal: %v", err)
	}
	RemoveMCPConfigFile(path)
}

// TestBuildArgsDangerousSkipPermissions confirms the full-access flow emits
// the bypass permission mode plus the bare dangerous-skip allow flag.
func TestBuildArgsDangerousSkipPermissions(t *testing.T) {
	args := buildArgs(Config{Reaper: procutiltest.Reaper(), PermissionFlags: []string{"--permission-mode", "bypassPermissions", "--allow-dangerously-skip-permissions"}}, "", "")
	found := false
	for i, a := range args {
		if a != "--allow-dangerously-skip-permissions" {
			continue
		}
		found = true
		// Next arg should not be a companion value — either end of slice
		// or another flag.
		if i+1 < len(args) && !isFlagToken(args[i+1]) {
			t.Errorf("--allow-dangerously-skip-permissions should not carry a value; got %q", args[i+1])
		}
	}
	if !found {
		t.Errorf("expected --allow-dangerously-skip-permissions in args: %v", args)
	}
}

// TestWithClaudeSessionEnvDefaults pins the env-merge helper that tags
// every spawned `claude` subprocess with
// `CLAUDE_CODE_ENTRYPOINT=agent-overflow` and opts it into the todo
// tool surface with `CLAUDE_CODE_ENABLE_TODO_TOOLS=true`.
//
// The CLI's resume picker filters sessions whose entrypoint is `sdk-cli`
// (the auto-detected default for stream-json invocations); setting our
// own value keeps agent-overflow's threads resumable from a normal
// `claude --resume`. See docs/references/claude.md and the `Ka8(H)`
// override in the binary that rewrites the literal string `"cli"` to
// `"sdk-cli"` — any other preset value survives. The todo opt-in exists
// because claude ≥2.1.233 removes TodoWrite/Task* for modern models
// unless the session opts back in (withClaudeSessionEnvDefaults's comment has
// the gate details).
func TestWithClaudeSessionEnvDefaults(t *testing.T) {
	child := func(custom map[string]string, disableTodoReminders bool) map[string]string {
		env := provider.BuildEnvironment(withClaudeSessionEnvDefaults(provider.EnvInput{Custom: custom}, disableTodoReminders))
		values := make(map[string]string, len(env))
		for _, entry := range env {
			name, value, _ := strings.Cut(entry, "=")
			values[name] = value
		}
		return values
	}

	t.Run("an empty custom environment gets every default", func(t *testing.T) {
		got := child(nil, false)
		if got["CLAUDE_CODE_ENTRYPOINT"] != "agent-overflow" {
			t.Fatalf("CLAUDE_CODE_ENTRYPOINT = %q, want agent-overflow", got["CLAUDE_CODE_ENTRYPOINT"])
		}
		if got["CLAUDE_CODE_ENABLE_TODO_TOOLS"] != "true" {
			t.Fatalf("CLAUDE_CODE_ENABLE_TODO_TOOLS = %q, want true", got["CLAUDE_CODE_ENABLE_TODO_TOOLS"])
		}
		if got["CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH"] != "16384" {
			t.Fatalf("CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH = %q, want 16384", got["CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH"])
		}
	})

	t.Run("preserves custom variables", func(t *testing.T) {
		got := child(map[string]string{"FOO": "bar"}, false)
		if got["FOO"] != "bar" {
			t.Errorf("FOO clobbered: got %q, want bar", got["FOO"])
		}
		if got["CLAUDE_CODE_ENTRYPOINT"] != "agent-overflow" {
			t.Errorf("CLAUDE_CODE_ENTRYPOINT not added: got %q", got["CLAUDE_CODE_ENTRYPOINT"])
		}
	})

	// The entrypoint is what keeps the session in `claude --resume`, so it
	// is pinned; settings refuses the name in the custom environment.
	t.Run("the entrypoint is pinned over a custom value", func(t *testing.T) {
		got := child(map[string]string{"CLAUDE_CODE_ENTRYPOINT": "test-override"}, false)
		if got["CLAUDE_CODE_ENTRYPOINT"] != "agent-overflow" {
			t.Errorf("CLAUDE_CODE_ENTRYPOINT = %q, want agent-overflow", got["CLAUDE_CODE_ENTRYPOINT"])
		}
		if got["CLAUDE_CODE_ENABLE_TODO_TOOLS"] != "true" {
			t.Errorf("CLAUDE_CODE_ENABLE_TODO_TOOLS not added: got %q", got["CLAUDE_CODE_ENABLE_TODO_TOOLS"])
		}
	})

	t.Run("user can disable the todo opt-in", func(t *testing.T) {
		got := child(map[string]string{"CLAUDE_CODE_ENABLE_TODO_TOOLS": "false"}, false)
		if got["CLAUDE_CODE_ENABLE_TODO_TOOLS"] != "false" {
			t.Errorf("todo opt-out clobbered: got %q, want false", got["CLAUDE_CODE_ENABLE_TODO_TOOLS"])
		}
	})

	t.Run("user can lower the MCP description cap", func(t *testing.T) {
		got := child(map[string]string{"CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH": "4096"}, false)
		if got["CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH"] != "4096" {
			t.Errorf("MCP description cap clobbered: got %q, want 4096", got["CLAUDE_CODE_MAX_MCP_DESCRIPTION_LENGTH"])
		}
	})

	t.Run("does not mutate the caller's input", func(t *testing.T) {
		input := provider.EnvInput{Custom: map[string]string{"FOO": "bar"}}
		_ = withClaudeSessionEnvDefaults(input, true)
		if len(input.Custom) != 1 || input.Pins != nil || input.Defaults != nil {
			t.Errorf("input was mutated: %+v", input)
		}
	})

	t.Run("reminders disabled exports the off mode", func(t *testing.T) {
		got := child(nil, true)
		if got["CLAUDE_CODE_TODO_REMINDER_MODE"] != "off" {
			t.Fatalf("CLAUDE_CODE_TODO_REMINDER_MODE = %q with reminders disabled, want off", got["CLAUDE_CODE_TODO_REMINDER_MODE"])
		}
	})

	t.Run("reminders enabled leaves the mode to the CLI", func(t *testing.T) {
		got := withClaudeSessionEnvDefaults(provider.EnvInput{}, false)
		if v, ok := got.Defaults[provider.ClaudeTodoReminderModeEnv]; ok {
			t.Fatalf("CLAUDE_CODE_TODO_REMINDER_MODE defaulted to %q with reminders enabled, want unset (the CLI owns its default)", v)
		}
		if _, ok := got.Pins[provider.ClaudeTodoReminderModeEnv]; ok {
			t.Fatal("CLAUDE_CODE_TODO_REMINDER_MODE pinned with reminders enabled")
		}
	})

	t.Run("user reminder-mode value outranks the setting", func(t *testing.T) {
		got := child(map[string]string{"CLAUDE_CODE_TODO_REMINDER_MODE": "baseline"}, true)
		if got["CLAUDE_CODE_TODO_REMINDER_MODE"] != "baseline" {
			t.Errorf("user reminder mode clobbered: got %q, want baseline", got["CLAUDE_CODE_TODO_REMINDER_MODE"])
		}
	})
}

// Headless Claude's todo defaults outrank a value exported in the shell Agent
// Overflow runs under; claude-tui's do not (claudetui's
// TestBuildEnvLeavesAnInheritedTodoValueOverItsDefault). Serial: it sets the
// process environment.
func TestSessionTodoDefaultsOutrankAnInheritedValue(t *testing.T) {
	t.Setenv("CLAUDE_CODE_ENABLE_TODO_TOOLS", "false")
	t.Setenv("CLAUDE_CODE_TODO_REMINDER_MODE", "baseline")
	cfg := ConfigFromOptions(provider.SessionOptions{Provider: "claude", Model: "claude-opus-4-7"})
	cfg.DisableTodoReminders = true

	env := claudeChildEnv(cfg)
	if value, _ := envLookup(env, "CLAUDE_CODE_ENABLE_TODO_TOOLS"); value != "true" {
		t.Fatalf("CLAUDE_CODE_ENABLE_TODO_TOOLS = %q, want the default true over the inherited false", value)
	}
	if value, _ := envLookup(env, "CLAUDE_CODE_TODO_REMINDER_MODE"); value != "off" {
		t.Fatalf("CLAUDE_CODE_TODO_REMINDER_MODE = %q, want the default off over the inherited baseline", value)
	}
}

// One `--add-dir <dir>` per entry, and always before PermissionFlags so a
// following token can never be swallowed. The CLI declares the option
// variadic; commander concatenates a repeated variadic option's values
// (Option._concatValue), so repeating the flag builds the same array a
// single space-separated occurrence would — verified against commander
// 11.1.0 and `--add-dir <directories...>` in the CLI's main.tsx.
func TestBuildArgsEmitsOneAddDirPerAdditionalDir(t *testing.T) {
	args := buildArgs(Config{
		Reaper:          procutiltest.Reaper(),
		AdditionalDirs:  []string{"/var/attachments", "/var/other"},
		PermissionFlags: []string{"--permission-mode", "acceptEdits"},
	}, "", "")

	var dirs []string
	addDirEnd := -1
	for i, arg := range args {
		if arg == "--add-dir" {
			if i+1 >= len(args) {
				t.Fatal("--add-dir is the last argument, with no directory")
			}
			dirs = append(dirs, args[i+1])
			addDirEnd = i + 1
		}
	}
	if len(dirs) != 2 || dirs[0] != "/var/attachments" || dirs[1] != "/var/other" {
		t.Fatalf("--add-dir values = %v, want both directories in order", dirs)
	}
	if got := slices.Index(args, "--permission-mode"); got < addDirEnd {
		t.Fatalf("--add-dir must precede the permission flags; args = %v", args)
	}
}
