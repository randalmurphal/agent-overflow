//go:build unix

package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil/mockexec"
)

// ownLoginClaude writes a mock Claude that reads initialize, writes each of
// early, answers with the account's own login, and then runs rest.
func ownLoginClaude(t *testing.T, rest string, early ...string) string {
	t.Helper()
	script := "#!/bin/sh\nIFS= read -r line\n" +
		"reqid=$(printf '%s' \"$line\" | sed -n 's/.*\"request_id\":\"\\([^\"]*\\)\".*/\\1/p')\n"
	for _, line := range early {
		script += "printf '%s\\n' " + stringsx.ShellQuote(line) + "\n"
	}
	script += "printf '{\"type\":\"control_response\",\"response\":{\"subtype\":\"success\",\"request_id\":\"%s\",\"response\":{\"account\":{\"apiProvider\":\"firstParty\"}}}}\\n' \"$reqid\"\n" + rest + "\n"
	return mockexec.Write(t, filepath.Join(t.TempDir(), "claude"), script)
}

// A session whose process exits before the session is registered ends as one
// that died after: its disconnect is handled with its entry present, which
// unregisters it, and the thread shows the same rows. A dedicated session's
// child answers its login and exits before the start registers it; a pooled
// session's child exits once the start has returned.
func TestASessionThatDiesBeforeItsRegistrationEndsAsOneThatDiedAfter(t *testing.T) {
	t.Parallel()
	type ending struct {
		handledWithEntry bool
		rows             []string
	}
	run := func(t *testing.T, dedicated bool) ending {
		rig := newDedicatedRig(t)
		app := rig.app
		gate := filepath.Join(t.TempDir(), "gate")
		binary := ownLoginClaude(t, "exit 1")
		if !dedicated {
			if err := syscall.Mkfifo(gate, 0o600); err != nil {
				t.Fatal(err)
			}
			binary = mockexec.Write(t, filepath.Join(t.TempDir(), "claude"), "#!/bin/sh\nread -r line < "+stringsx.ShellQuote(gate)+"\nexit 1\n")
		}
		thread := boundClaudeThread(t, rig, "dies-at-start", binary)
		if !dedicated {
			if err := app.bindThreadAccount(t.Context(), thread.ID, ""); err != nil {
				t.Fatal(err)
			}
		}
		var handledWithEntry atomic.Bool
		app.providerEventHandleForTest = func(id string, evt provider.ProviderEvent) {
			if id == thread.ID && evt.Kind == provider.EventSessionStatus && evt.Content == "disconnected" {
				_, ok := app.sessionManager().get(thread.ID)
				handledWithEntry.Store(ok)
			}
		}
		// The dedicated process has exited and reported it, and the worker
		// has handled everything that reached it, before the registration.
		app.providerSessionSpawnedForTest = func(id string, sess session) {
			if !dedicated || id != thread.ID {
				return
			}
			<-sess.Claude.Connection().Done()
			if err := app.providerEvents.drain(id); err != nil {
				t.Errorf("drain: %v", err)
			}
		}
		if err := app.startSessionTakingLock(t.Context(), thread.ID); err != nil {
			t.Fatalf("start: %v", err)
		}
		if !dedicated {
			if err := os.WriteFile(gate, []byte("go\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		waitUntil(t, 10*time.Second, func() bool {
			_, registered := app.sessionManager().get(thread.ID)
			return !registered
		})
		if err := app.providerEvents.drain(thread.ID); err != nil {
			t.Fatalf("drain: %v", err)
		}
		items, err := app.store.ListItems(thread.ID)
		if err != nil {
			t.Fatal(err)
		}
		var rows []string
		for _, item := range items {
			rows = append(rows, item.Kind+": "+item.Summary)
		}
		return ending{handledWithEntry: handledWithEntry.Load(), rows: rows}
	}
	pooled := run(t, false)
	dedicated := run(t, true)
	if !pooled.handledWithEntry {
		t.Fatal("the pooled session's disconnect found no entry")
	}
	if !reflect.DeepEqual(dedicated, pooled) {
		t.Fatalf("dedicated ending = %+v, want the pooled one %+v", dedicated, pooled)
	}
}

// Shutdown that closes a dedicated session after its registration and
// before its events are published sees all it will ever deliver: once the
// start goes on, nothing reaches the thread.
func TestADedicatedSessionClosedBeforeItsPublicationDeliversNothing(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	// The CLI writes its init before it answers, so the session holds it.
	thread := boundClaudeThread(t, rig, "closed-before-publication", ownLoginClaude(t, "cat >/dev/null",
		`{"type":"system","subtype":"init","session_id":"s-early","model":"claude-opus-4-7","cwd":"/tmp","tools":[]}`))
	var handled atomic.Int32
	app.providerEventHandleForTest = func(id string, _ provider.ProviderEvent) {
		if id == thread.ID {
			handled.Add(1)
		}
	}
	paused, release := make(chan struct{}), make(chan struct{})
	app.providerSessionRegisteredForTest = func(id string) {
		if id == thread.ID {
			close(paused)
			<-release
		}
	}
	started := make(chan error, 1)
	go func() { started <- app.startSessionTakingLock(t.Context(), thread.ID) }()
	<-paused

	sessions := app.sessionManager().closeAndSnapshot()
	if _, ok := sessions[thread.ID]; !ok {
		t.Fatal("the registered session is not in the shutdown snapshot")
	}
	if errs := closeSessionsParallel(app, sessions, 10*time.Second); len(errs) != 0 {
		t.Fatalf("close: %v", errs)
	}
	if err := app.providerEvents.drainAll(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	atDrain := handled.Load()

	close(release)
	if err := <-started; err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := app.providerEvents.drainAll(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if n := handled.Load(); n != 0 || atDrain != 0 {
		t.Fatalf("events handled: %d by the shutdown drain, %d in all; want none", atDrain, n)
	}
}

// A dedicated session's process outlives the start that proved its login and
// the caller that asked for it, as a pooled one does: with both contexts
// ended before the session is registered, an answer written on the process's
// own context, which either end would already have reached, still goes
// through.
func TestADedicatedSessionOutlivesItsStart(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	thread := boundClaudeThread(t, rig, "outlives", ownLoginClaude(t, "cat >/dev/null",
		`{"type":"control_request","request_id":"early-question","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[{"question":"Pick one","options":[{"label":"A","description":""}]}]}}}`))
	ctx, cancel := context.WithCancel(t.Context())
	answered := make(chan error, 1)
	app.providerSessionSpawnedForTest = func(id string, sess session) {
		if id == thread.ID {
			cancel()
			answered <- sess.Claude.RespondToUserInput(t.Context(), provider.UserInputResponse{RequestID: "early-question", Decision: "accept"})
		}
	}
	if err := app.startSessionTakingLock(ctx, thread.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := <-answered; err != nil {
		t.Fatalf("answering on the process after its start ended: %v", err)
	}
}
