//go:build unix

package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/claude"
	"agent-overflow/internal/provider/claude/claudefake"
	"agent-overflow/internal/stringsx"
	"agent-overflow/internal/testutil/mockexec"
)

const dedicatedUsageEmail = "dedicated@example.com"

// dedicatedUsageEndpoint answers the usage endpoint for the dedicated
// account's login once hold returns, and records each request's bearer.
type dedicatedUsageEndpoint struct {
	answers *claudefake.Usage
	started chan struct{}
	ended   chan error
	hold    func(*http.Request) error
	mu      sync.Mutex
	bearers []string
}

func (e *dedicatedUsageEndpoint) RoundTrip(req *http.Request) (*http.Response, error) {
	if !claudefake.IsUsage(req) {
		return nil, errors.New("test: only the usage endpoint is answered")
	}
	e.mu.Lock()
	e.bearers = append(e.bearers, strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "))
	e.mu.Unlock()
	select {
	case e.started <- struct{}{}:
	default:
	}
	if e.hold != nil {
		if err := e.hold(req); err != nil {
			e.ended <- err
			return nil, err
		}
	}
	resp, ok, err := e.answers.Serve(req)
	if !ok && err == nil {
		err = errors.New("test: no usage answer for this bearer")
	}
	return resp, err
}

func (e *dedicatedUsageEndpoint) sent() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.bearers...)
}

// withDedicatedUsage gives the rig's Claude account a live login and points
// the app's usage requests at an endpoint that answers it, and returns the
// login's token.
func withDedicatedUsage(t *testing.T, rig *dedicatedRig, endpoint *dedicatedUsageEndpoint) string {
	t.Helper()
	token := claudefake.AccessToken(dedicatedUsageEmail, "org-1", "own")
	login := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"r","expiresAt":%d,"refreshTokenExpiresAt":%d,"scopes":["user:inference","user:profile"]}}`,
		token, time.Now().Add(8*time.Hour).UnixMilli(), time.Now().Add(30*24*time.Hour).UnixMilli())
	if err := rig.credentials.WriteDedicatedCredential("claude", rig.claudeID, []byte(login)); err != nil {
		t.Fatal(err)
	}
	endpoint.answers = claudefake.NewUsage()
	if err := endpoint.answers.Set(dedicatedUsageEmail, []claudefake.UsageLimit{{Kind: "session", Group: "session", Percent: 37}}); err != nil {
		t.Fatal(err)
	}
	endpoint.started = make(chan struct{}, 1)
	endpoint.ended = make(chan error, 1)
	rig.app.rateLimitProbeClientOverride = &http.Client{Transport: endpoint}
	return token
}

// A dedicated session's start queues a read of its account and never waits
// for it; the reading lands under the account with its own login, outside
// the pool, and the account's removal forgets it with its usage hold.
func TestADedicatedSessionStartReadsItsAccountsUsage(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	release := make(chan struct{})
	endpoint := &dedicatedUsageEndpoint{hold: func(req *http.Request) error {
		select {
		case <-release:
			return nil
		case <-req.Context().Done():
			return req.Context().Err()
		}
	}}
	token := withDedicatedUsage(t, rig, endpoint)
	thread := boundClaudeThread(t, rig, "usage-at-start", ownLoginClaude(t, "cat >/dev/null"))

	// The read is held until the start returns: a start that waited for it
	// would never return.
	if err := app.startSessionTakingLock(t.Context(), thread.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	close(release)
	lifecycle := app.providerLifecycleService()
	waitUntil(t, 10*time.Second, func() bool {
		_, ok := lifecycle.Snapshot("claude", rig.claudeID)
		return ok
	})
	snapshot, _ := lifecycle.Snapshot("claude", rig.claudeID)
	if len(snapshot.Limits) != 1 || snapshot.Limits[0].UsedPercent != 37 {
		t.Fatalf("reading = %+v", snapshot)
	}
	if got := endpoint.sent(); len(got) != 1 || got[0] != token {
		t.Fatalf("usage requests carried %v, want the dedicated login's token once", got)
	}
	if snapshots := lifecycle.Snapshots(); len(snapshots) != 1 {
		t.Fatalf("cache = %+v, want only the dedicated account's reading", snapshots)
	}

	lifecycle.Note("claude", rig.claudeID, &claude.RateLimitedError{RetryAfter: time.Hour})
	if _, err := app.removeDedicatedAccount(t.Context(), "claude", rig.claudeID); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, ok := lifecycle.Snapshot("claude", rig.claudeID); ok {
		t.Fatal("the removed account's reading survived")
	}
	if remaining := lifecycle.Remaining("claude", rig.claudeID); remaining != 0 {
		t.Fatalf("the removed account's usage hold survived: %v", remaining)
	}
}

// The read a session start queued ends with the app's lifetime.
func TestADedicatedSessionStartReadEndsWithTheApp(t *testing.T) {
	t.Parallel()
	rig := newDedicatedRig(t)
	app := rig.app
	endpoint := &dedicatedUsageEndpoint{hold: func(req *http.Request) error {
		<-req.Context().Done()
		return req.Context().Err()
	}}
	withDedicatedUsage(t, rig, endpoint)
	thread := boundClaudeThread(t, rig, "usage-at-shutdown", ownLoginClaude(t, "cat >/dev/null"))
	if err := app.startSessionTakingLock(t.Context(), thread.ID); err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-endpoint.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the session start queued no read")
	}
	app.cancelLifeCtx()
	select {
	case err := <-endpoint.ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the read ended with %v, want the app's cancellation", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the read outlived the app")
	}
}

// A completed turn of a session on a dedicated account paces that account's
// reads, never the pool's; a pooled session's turn paces the pool's.
func TestADedicatedSessionsTurnMarksOnlyItsAccount(t *testing.T) {
	t.Parallel()
	result := `printf '%s\n' '{"type":"result","subtype":"success","is_error":false}'`
	run := func(t *testing.T, dedicated bool) (poolMarked bool, reads int) {
		rig := newDedicatedRig(t)
		app := rig.app
		app.usagePollInterval = 10 * time.Millisecond
		app.usageProbeGap = time.Millisecond
		endpoint := &dedicatedUsageEndpoint{}
		withDedicatedUsage(t, rig, endpoint)
		gate := filepath.Join(t.TempDir(), "gate")
		binary := ownLoginClaude(t, "read -r _ < "+stringsx.ShellQuote(gate)+"\n"+result+"\ncat >/dev/null")
		if !dedicated {
			binary = mockexec.Write(t, filepath.Join(t.TempDir(), "claude"),
				"#!/bin/sh\nread -r _ < "+stringsx.ShellQuote(gate)+"\n"+result+"\ncat >/dev/null\n")
		}
		if err := syscall.Mkfifo(gate, 0o600); err != nil {
			t.Fatal(err)
		}
		thread := boundClaudeThread(t, rig, "turn-marks", binary)
		if !dedicated {
			if err := app.bindThreadAccount(t.Context(), thread.ID, ""); err != nil {
				t.Fatal(err)
			}
		}
		lifecycle := app.providerLifecycleService()
		lifecycle.StartDedicatedPoll()
		if err := app.startSessionTakingLock(t.Context(), thread.ID); err != nil {
			t.Fatalf("start: %v", err)
		}
		if dedicated {
			// The start's own read, before the turn.
			waitUntil(t, 10*time.Second, func() bool { return len(endpoint.sent()) == 1 })
		}
		before := time.Now()
		var completed sync.Once
		done := make(chan struct{})
		app.providerEventHandleForTest = func(id string, evt provider.ProviderEvent) {
			if id == thread.ID && evt.Kind == provider.EventTurnComplete {
				completed.Do(func() { close(done) })
			}
		}
		if err := os.WriteFile(gate, []byte("go\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the turn never completed")
		}
		if err := app.providerEvents.drain(thread.ID); err != nil {
			t.Fatalf("drain: %v", err)
		}
		if dedicated {
			waitUntil(t, 10*time.Second, func() bool { return len(endpoint.sent()) == 2 })
		}
		return lifecycle.TurnCompletedSince("claude", before), len(endpoint.sent())
	}
	if marked, reads := run(t, true); marked || reads != 2 {
		t.Fatalf("dedicated turn: pool marked %v, dedicated reads %d; want false, 2", marked, reads)
	}
	if marked, reads := run(t, false); !marked || reads != 0 {
		t.Fatalf("pooled turn: pool marked %v, dedicated reads %d; want true, 0", marked, reads)
	}
}

// The dedicated usage poll runs only while dedicated accounts are on. Both
// apps mark a dedicated turn and start the poll the boot starts; the app
// with them off reads nothing in the time the other reads twice.
func TestTheDedicatedUsagePollRunsOnlyWhileDedicatedAccountsAreOn(t *testing.T) {
	t.Parallel()
	start := func(on bool) (*App, *dedicatedRig, *dedicatedUsageEndpoint) {
		rig := newDedicatedRig(t)
		app := rig.app
		app.dedicatedAccountsOn = on
		app.usagePollInterval = 10 * time.Millisecond
		app.usageProbeGap = time.Millisecond
		endpoint := &dedicatedUsageEndpoint{}
		withDedicatedUsage(t, rig, endpoint)
		app.providerLifecycleService().NoteDedicatedTurnActivity("claude", rig.claudeID)
		app.startDedicatedUsagePoll()
		return app, rig, endpoint
	}
	offApp, offRig, off := start(false)
	onApp, onRig, on := start(true)
	waitUntil(t, 10*time.Second, func() bool { return len(on.sent()) == 1 })
	onApp.providerLifecycleService().NoteDedicatedTurnActivity("claude", onRig.claudeID)
	offApp.providerLifecycleService().NoteDedicatedTurnActivity("claude", offRig.claudeID)
	waitUntil(t, 10*time.Second, func() bool { return len(on.sent()) == 2 })
	if got := len(off.sent()); got != 0 {
		t.Fatalf("the poll read %d times while dedicated accounts were off", got)
	}
}
