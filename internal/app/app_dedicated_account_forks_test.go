package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude/sessionfork"
	"agent-overflow/internal/store"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
)

// writeArgvRecordingLoginClaude is writeArgvRecordingClaude for a session in
// a dedicated home: after recording its argv it runs as
// testutil.WriteMockLoginClaudeScript, which answers the login check.
func writeArgvRecordingLoginClaude(t *testing.T, argvPath string) string {
	t.Helper()
	script := "#!/bin/sh\nfor arg in \"$@\"; do printf '%s\\n' \"$arg\"; done > " + stringsx.ShellQuote(argvPath+".tmp") + "\n" +
		"mv " + stringsx.ShellQuote(argvPath+".tmp") + " " + stringsx.ShellQuote(argvPath) + "\n" +
		"exec " + stringsx.ShellQuote(testutil.WriteMockLoginClaudeScript(t, t.TempDir(), nil)) + " \"$@\"\n"
	return mockexec.Write(t, filepath.Join(t.TempDir(), "claude-argv.sh"), script)
}

// assertForkRunsIn checks that fork is bound to accountID and that every
// operation on it resolves home.
func assertForkRunsIn(t *testing.T, app *App, fork store.Thread, accountID string, home provider.Home) {
	t.Helper()
	if _, got, err := app.store.ThreadAccount(fork.ID); err != nil || got != accountID {
		t.Errorf("fork %s is bound to %q, %v; want its source's %q", fork.ID, got, err, accountID)
	}
	if got, err := app.threadHome(fork.ProviderRef()); err != nil || got != home {
		t.Errorf("fork %s runs in %v, %v; want its source's home %v", fork.ID, got, err, home)
	}
}

// A fork of a bound Claude thread runs on its source's account: a fork cut
// at a turn writes its transcript beside the source's in the account's
// home, and a tail fork's first start resumes the source from there, pinned
// at the leaf the fork was cut at.
func TestAForkOfABoundClaudeThreadRunsInItsAccountsHome(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	workspace := initGitRepo(t)
	source := createAppTestThread(t, app, "bound-claude-source", "claude", workspace)
	if err := app.bindThreadAccount(t.Context(), source.ID, rig.claudeID); err != nil {
		t.Fatal(err)
	}
	home, err := rig.credentials.DedicatedHome("claude", rig.claudeID)
	if err != nil {
		t.Fatal(err)
	}
	projectsDir, err := home.ClaudeProjectsDir()
	if err != nil {
		t.Fatal(err)
	}
	projectDir, err := sessionfork.PlannedWorkspaceProjectDir(projectsDir, workspace)
	if err != nil {
		t.Fatal(err)
	}
	const sessionID = "bound-claude-session"
	if err := os.MkdirAll(projectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, sessionID+".jsonl"), []byte(threeTurnClaudeSession(sessionID)), 0o600); err != nil {
		t.Fatal(err)
	}
	source.SessionRef = sessionID
	if err := app.store.UpdateThread(source); err != nil {
		t.Fatal(err)
	}
	for turn := range 3 {
		insertUserItemWithMeta(t, app.store, source.ID, fmt.Sprintf("user:%d", turn), turn, fmt.Sprintf("prompt %d", turn), fmt.Sprintf(`{"provider_item_id":"u%d"}`, turn))
	}

	atTurn := 1
	cut, err := app.ForkThread(t.Context(), source.ID, &atTurn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessionfork.LocateSessionFile(projectsDir, cut.SessionRef, workspace); err != nil {
		t.Errorf("the cut fork's transcript is not in the account's home: %v", err)
	}
	assertForkRunsIn(t, app, cut, rig.claudeID, home)
	tail, err := app.ForkThread(t.Context(), source.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertForkRunsIn(t, app, tail, rig.claudeID, home)

	argvPath := filepath.Join(t.TempDir(), "argv.txt")
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": writeArgvRecordingLoginClaude(t, argvPath)}); err != nil {
		t.Fatal(err)
	}
	if err := app.startSessionTakingLock(context.Background(), tail.ID); err != nil {
		t.Fatalf("start the tail fork: %v", err)
	}
	t.Cleanup(func() { stopSessionChecked(t, app, tail.ID) })
	argv := spawnedClaudeArgv(t, argvPath)
	if !hasArgPair(argv, "--resume", sessionID) || !hasArgPair(argv, "--resume-session-at", "a2") || !slices.Contains(argv, "--fork-session") {
		t.Errorf("tail fork start argv = %v, want --resume %s --resume-session-at a2 --fork-session", argv, sessionID)
	}
}

// A Codex fork of a bound thread runs on its source's account.
func TestAForkOfABoundCodexThreadRunsInItsAccountsHome(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	app.dedicatedAccountsOn = true
	if _, err := app.settings.Update(map[string]any{"codexBinaryPath": writeCodexInstructionsAppServer(t, filepath.Join(t.TempDir(), "requests.jsonl"))}); err != nil {
		t.Fatal(err)
	}
	source := createAppTestThread(t, app, "bound-codex-source", "codex", initGitRepo(t))
	if err := app.bindThreadAccount(t.Context(), source.ID, rig.codexID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.store.UpdateSessionRef(source.ID, "codex-root"); err != nil {
		t.Fatal(err)
	}
	insertUserItemWithMeta(t, app.store, source.ID, "user:0", 0, "first", `{"provider_item_id":"provider-user-0"}`)
	insertCodexTurn(t, app.store, source.ID, 0, "turn-0")

	fork, err := app.ForkThread(t.Context(), source.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	home, err := rig.credentials.DedicatedHome("codex", rig.codexID)
	if err != nil {
		t.Fatal(err)
	}
	assertForkRunsIn(t, app, fork, rig.codexID, home)
}
