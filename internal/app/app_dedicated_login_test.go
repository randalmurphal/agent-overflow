package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/store"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/triage"
)

// boundClaudeThread is a Claude thread bound to the rig's dedicated account,
// whose sessions run binary, in a new workspace.
func boundClaudeThread(t *testing.T, rig *dedicatedRig, id, binary string) store.Thread {
	t.Helper()
	app := rig.app
	app.dedicatedAccountsOn = true
	app.setTriageRouter(triage.NewRouter(app.withTriageQueue(triage.RouterConfig{Store: app.store, Emit: (&emitRecorder{}).captureChannel})))
	if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
		t.Fatal(err)
	}
	thread := testThread(id)
	thread.Provider = "claude"
	thread.WorkspacePath = t.TempDir()
	if err := app.store.CreateThread(thread); err != nil {
		t.Fatal(err)
	}
	if err := app.bindThreadAccount(t.Context(), thread.ID, rig.claudeID); err != nil {
		t.Fatal(err)
	}
	return thread
}

// refusedLoginThread is boundClaudeThread whose workspace points Claude Code
// at another login, so its session start is refused
// (claude.CheckDedicatedLogin).
func refusedLoginThread(t *testing.T, rig *dedicatedRig, id string) string {
	t.Helper()
	thread := boundClaudeThread(t, rig, id, testutil.WriteMockLoginClaudeScript(t, t.TempDir(), nil))
	settings := filepath.Join(thread.WorkspacePath, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte(`{"env": {"ANTHROPIC_AUTH_TOKEN": "t"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return thread.ID
}

// threadHasRow reports whether the thread holds a row of kind whose summary
// contains text.
func threadHasRow(t *testing.T, app *App, threadID, kind, text string) bool {
	t.Helper()
	items, err := app.store.ListItems(threadID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	for _, item := range items {
		if item.Kind == kind && strings.Contains(item.Summary, text) {
			return true
		}
	}
	return false
}

// A send whose dedicated session is refused keeps the person's text, shows
// the refusal on the thread, and holds no use of the account: a removal
// right after it finishes.
func TestASendRefusedForItsDedicatedLoginKeepsTheText(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	threadID := refusedLoginThread(t, rig, "refused-send")
	refusal := claude.CheckDedicatedLogin(provider.AccountInfo{}, "").Error()

	_, err := rig.app.SendMessageWithOptions(context.Background(), threadID, "still here", pageSendOptions(uuid.NewString()))
	if err == nil || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("SendMessage error = %v, want the refusal", err)
	}
	if threadHasRow(t, rig.app, threadID, "user_text", "still here") || !threadHasRow(t, rig.app, threadID, "error", refusal) {
		t.Fatal("expected only the refusal in history")
	}
	if _, registered := rig.app.sessionManager().get(threadID); registered {
		t.Fatal("a refused session was registered")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := rig.app.removeDedicatedAccount(ctx, "claude", rig.claudeID); err != nil {
		t.Fatalf("removing the account after a refused start: %v", err)
	}
}

// A message queued with no session whose dedicated session is refused goes
// back to the composer, with the reason on the thread.
func TestAQueuedMessageRefusedForItsDedicatedLoginReturnsToTheComposer(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	threadID := refusedLoginThread(t, rig, "refused-queue")

	if _, err := rig.app.RegisterQueueItem(context.Background(), threadID, "queued, refused", SendMessageOptions{SendID: "send-refused", ConsumeDraft: &DraftSnapshot{}}); err != nil {
		t.Fatalf("RegisterQueueItem: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		draft, _, err := rig.app.store.GetThreadDraft(threadID)
		return err == nil && draft.Content == "queued, refused"
	})
	waitUntil(t, 10*time.Second, func() bool {
		return threadHasRow(t, rig.app, threadID, "error", "back in the composer")
	})
}

// A cold resume of a bound thread whose conversation is gone ends before the
// CLI reports its login: the send fails with the absent conversation, and
// nothing the process wrote reaches the thread, so there is no death to
// restore from and no reconnect.
func TestARefusedColdResumeReachesNothing(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	spawns := filepath.Join(t.TempDir(), "spawns")
	binary := mockexec.Write(t, filepath.Join(t.TempDir(), "claude"), "#!/bin/sh\necho \"$*\" >> "+stringsx.ShellQuote(spawns)+"\n"+
		"printf '%s\\n' '{\"type\":\"result\",\"subtype\":\"error_during_execution\",\"is_error\":true,\"num_turns\":0,\"errors\":[\"No conversation found with session ID: gone\"]}'\nexit 1\n")
	thread := boundClaudeThread(t, rig, "cold-resume", binary)
	thread.SessionRef = uuid.NewString()
	if err := rig.app.store.UpdateThread(thread); err != nil {
		t.Fatal(err)
	}
	var handled atomic.Int32
	rig.app.providerEventHandleForTest = func(id string, _ provider.ProviderEvent) {
		if id == thread.ID {
			handled.Add(1)
		}
	}

	_, err := rig.app.SendMessageWithOptions(context.Background(), thread.ID, "still here", pageSendOptions(uuid.NewString()))
	if err == nil || !strings.Contains(err.Error(), "No conversation found") {
		t.Fatalf("SendMessage error = %v, want the absent conversation", err)
	}
	if err := rig.app.providerEvents.drain(thread.ID); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if n := handled.Load(); n != 0 {
		t.Fatalf("the refused process's events reached the thread: %d handled", n)
	}
	// Other runs of the binary (a version check, a title) are not sessions.
	if data, err := os.ReadFile(spawns); err != nil || strings.Count(string(data), "--input-format") != 1 {
		t.Fatalf("runs = %q, %v; want the one session start and no reconnect", data, err)
	}
	if threadHasRow(t, rig.app, thread.ID, "user_text", "still here") {
		t.Fatal("an unconsumed message appeared in history")
	}
}

// silentClaude writes a mock Claude that records its pid at pidFile and
// never answers.
func silentClaude(t *testing.T, pidFile string) string {
	t.Helper()
	return mockexec.Write(t, filepath.Join(t.TempDir(), "claude"),
		"#!/bin/sh\nIFS= read -r line\nprintf '%s' \"$$\" > "+stringsx.ShellQuote(pidFile)+".tmp && mv "+stringsx.ShellQuote(pidFile)+".tmp "+stringsx.ShellQuote(pidFile)+"\ncat >/dev/null\n")
}

// The wait for a dedicated login ends when the start's caller cancels it or
// the app shuts down, with that as the cause, and the account is released.
func TestADedicatedLoginWaitEndsWithItsStart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		end  func(app *App, cancel context.CancelFunc)
		want error
	}{
		"the caller cancels": {func(_ *App, cancel context.CancelFunc) { cancel() }, context.Canceled},
		"shutdown":           {func(app *App, _ context.CancelFunc) { app.cancelLifeCtx() }, ErrShuttingDown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rig := newDedicatedRig(t)
			pidFile := filepath.Join(t.TempDir(), "pid")
			thread := boundClaudeThread(t, rig, "silent", silentClaude(t, pidFile))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := make(chan error, 1)
			go func() { started <- rig.app.startSessionTakingLock(ctx, thread.ID) }()
			waitUntil(t, 10*time.Second, func() bool {
				_, err := os.Stat(pidFile)
				return err == nil
			})
			tc.end(rig.app, cancel)
			select {
			case err := <-started:
				if !errors.Is(err, tc.want) {
					t.Fatalf("start error = %v, want %v", err, tc.want)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the start kept waiting for the login")
			}
			removeCtx, cancelRemove := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancelRemove()
			if _, err := rig.app.removeDedicatedAccount(removeCtx, "claude", rig.claudeID); err != nil {
				t.Fatalf("removing the account after the start ended: %v", err)
			}
		})
	}
}
