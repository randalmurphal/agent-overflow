//go:build !noremote

package deviceclient

import (
	"agent-overflow/internal/testutil/waitfor"
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// keepRenewed runs KeepRenewed until the test ends and answers its result.
func keepRenewed(t *testing.T, client *Client, report func(error)) (<-chan error, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- client.KeepRenewed(ctx, report) }()
	return done, cancel
}

// TestKeepRenewed_RotatesBeforeExpiryWithoutADial — the credential is
// rotated as it enters renewMargin, with no ticket minted and nothing
// dialled, and the rotated pair is stored before the loop waits again.
func TestKeepRenewed_RotatesBeforeExpiryWithoutADial(t *testing.T) {
	// Every wait the loop takes is reported before it is slept. The few
	// short waits before the rotation fit the buffer unread.
	waits := make(chan time.Duration, 16)
	prevSleep := renewSleep
	renewSleep = func(ctx context.Context, d time.Duration) error {
		select {
		case waits <- d:
		case <-ctx.Done():
			return ctx.Err()
		}
		return sleepCtx(ctx, d)
	}
	t.Cleanup(func() { renewSleep = prevSleep })
	be := newBackend(t)
	client, dir := openAgainst(t, be, func(s *Session) {
		s.ExpiresAtMs = time.Now().Add(renewMargin + 200*time.Millisecond).UnixMilli()
	})
	reported := func(err error) { t.Errorf("reported %v, want no transient failure", err) }
	done, cancel := keepRenewed(t, client, reported)

	// A rotation is finished when the new pair is on disk, not when the
	// backend begins answering: the counter moves as the request arrives,
	// and the client writes the session and adopts it afterwards, under one
	// lock. Waiting on the counter reads the file mid-exchange and sees the
	// credential the rotation is replacing.
	waitfor.Until(t, "the rotated pair to be stored", func() bool {
		stored, err := LoadSession(dir, "backend-a")
		return err == nil && stored.Credential != "ao1.issued-0"
	})
	stored, err := LoadSession(dir, "backend-a")
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	// Written before it is adopted, so a stored rotation is also this
	// client's: nothing may present a credential it failed to write down.
	if stored.Credential != client.Session().Credential {
		t.Fatalf("stored credential %q, in memory %q, want the rotated one in both", stored.Credential, client.Session().Credential)
	}
	if be.rotations.Load() != 1 {
		t.Fatalf("rotations = %d, want exactly one", be.rotations.Load())
	}
	if be.tickets.Load() != 0 {
		t.Fatal("a proactive renewal minted a socket ticket")
	}
	// The fresh credential lasts an hour: the loop's next step is a whole
	// wake interval's wait, not another rotation.
	for {
		if d := awaitWithin(t, "the loop's next wait", waits); d == renewWakeInterval {
			break
		}
	}
	if be.rotations.Load() != 1 {
		t.Fatalf("rotations = %d, want one until the next window closes", be.rotations.Load())
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("KeepRenewed after cancel = %v, want context.Canceled", err)
	}
}

// TestKeepRenewed_RetriesAnOutageAndKeepsThePairing — a rotation the
// network dropped is reported and retried until it lands, and the pairing
// is never removed for an outage.
func TestKeepRenewed_RetriesAnOutageAndKeepsThePairing(t *testing.T) {
	previous := renewRetryDelay
	renewRetryDelay = 20 * time.Millisecond
	t.Cleanup(func() { renewRetryDelay = previous })

	be := newBackend(t)
	be.failureStatus.Store(http.StatusServiceUnavailable)
	client, dir := openAgainst(t, be, func(s *Session) {
		s.ExpiresAtMs = time.Now().Add(renewMargin / 2).UnixMilli()
	})
	var reports atomic.Int32
	done, cancel := keepRenewed(t, client, func(error) { reports.Add(1) })
	waitfor.Until(t, "a second attempt", func() bool { return reports.Load() >= 2 })
	if be.rotations.Load() != 0 {
		t.Fatalf("rotations = %d during the outage", be.rotations.Load())
	}
	if stored, err := LoadSession(dir, "backend-a"); err != nil || stored.RefreshSecret != "refresh-0" {
		t.Fatalf("the outage changed the stored session: %+v %v", stored, err)
	}
	be.failureStatus.Store(0)
	waitfor.Until(t, "the rotation after the outage", func() bool { return be.rotations.Load() == 1 })
	waitfor.Until(t, "the rotated session", func() bool {
		stored, err := LoadSession(dir, "backend-a")
		return err == nil && stored.RefreshSecret != "refresh-0"
	})
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("KeepRenewed after cancel = %v, want context.Canceled", err)
	}
}

// TestKeepRenewed_BacksOffAfterWindowExpiryAndResetsOnRecovery verifies that
// transient failures stay at renewRetryDelay while the current access window
// is still open, double up to renewRetryMax once the window expires, and reset
// after a successful rotation.
func TestKeepRenewed_BacksOffAfterWindowExpiryAndResetsOnRecovery(t *testing.T) {
	prevSleep := renewSleep
	var mu sync.Mutex
	var sleeps []time.Duration
	var onSleep func(d time.Duration)
	renewSleep = func(ctx context.Context, d time.Duration) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		mu.Lock()
		sleeps = append(sleeps, d)
		cb := onSleep
		mu.Unlock()
		if cb != nil {
			cb(d)
		}
		return ctx.Err()
	}
	t.Cleanup(func() { renewSleep = prevSleep })

	be := newBackend(t)
	be.failureStatus.Store(http.StatusServiceUnavailable)
	now := time.Now()
	var clockMu sync.Mutex
	client, _ := openAgainst(t, be, func(s *Session) {
		// Inside renewMargin, but still unexpired for 45 seconds.
		s.ExpiresAtMs = now.Add(45 * time.Second).UnixMilli()
	})
	client.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	phase := 0
	mu.Lock()
	onSleep = func(d time.Duration) {
		mu.Lock()
		count := len(sleeps)
		curPhase := phase
		mu.Unlock()
		switch {
		case curPhase == 0 && count == 2:
			// Two unexpired failures stayed flat at 15s; now expire the window
			// and let backoff climb to the 5m cap.
			clockMu.Lock()
			now = now.Add(time.Minute)
			clockMu.Unlock()
			mu.Lock()
			phase = 1
			mu.Unlock()
		case curPhase == 1 && count == 9:
			// Recover after hitting the 5m ceiling twice.
			be.failureStatus.Store(0)
			mu.Lock()
			phase = 2
			mu.Unlock()
		case curPhase == 2 && be.rotations.Load() == 1:
			// Advance past the newly issued window, fail again, and check that
			// backoff restarts at renewRetryDelay (15s).
			be.failureStatus.Store(http.StatusServiceUnavailable)
			clockMu.Lock()
			now = now.Add(2 * time.Hour)
			clockMu.Unlock()
			mu.Lock()
			phase = 3
			mu.Unlock()
		case curPhase == 3:
			cancel()
		}
	}
	mu.Unlock()

	done := make(chan error, 1)
	go func() { done <- client.KeepRenewed(ctx, func(error) {}) }()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("KeepRenewed = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("KeepRenewed did not finish backoff cycle")
	}

	wantOutage := []time.Duration{
		// Unexpired inside renewMargin: flat 15s retries.
		15 * time.Second,
		15 * time.Second,
		// Expired: exponential backoff up to 5m.
		15 * time.Second,
		30 * time.Second,
		time.Minute,
		2 * time.Minute,
		4 * time.Minute,
		5 * time.Minute,
		5 * time.Minute,
	}
	mu.Lock()
	got := append([]time.Duration(nil), sleeps...)
	mu.Unlock()
	if len(got) < len(wantOutage)+1 || !slices.Equal(got[:len(wantOutage)], wantOutage) {
		t.Fatalf("outage sleep sequence = %v, want prefix %v", got, wantOutage)
	}
	if got[len(got)-1] != renewRetryDelay {
		t.Fatalf("post-recovery retry delay = %v, want reset to %v (all sleeps: %v)", got[len(got)-1], renewRetryDelay, got)
	}
}

// TestKeepRenewed_EndsWhenTheBackendRefusesTheSessionForGood — a revoked
// session is the verdict: the loop returns it, the owner is retired and the
// stored session is gone, without a retry.
func TestKeepRenewed_EndsWhenTheBackendRefusesTheSessionForGood(t *testing.T) {
	be := newBackend(t)
	be.refusal = "revoked_session"
	client, dir := openAgainst(t, be, func(s *Session) {
		s.ExpiresAtMs = time.Now().Add(renewMargin / 2).UnixMilli()
	})
	done, _ := keepRenewed(t, client, func(err error) { t.Errorf("reported %v, want the verdict returned", err) })

	select {
	case err := <-done:
		if !errors.Is(err, ErrSessionEnded) {
			t.Fatalf("KeepRenewed = %v, want ErrSessionEnded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the verdict did not end the loop")
	}
	if !client.Retired() {
		t.Fatal("a revoked session left the owner live")
	}
	if _, err := LoadSession(dir, "backend-a"); !errors.Is(err, ErrNoSession) {
		t.Fatalf("stored session after revocation: %v, want it gone", err)
	}
	if be.rotations.Load() != 1 {
		t.Fatalf("rotations = %d, want the one refused attempt", be.rotations.Load())
	}
}

// TestKeepRenewed_StopsOnceTheOwnerIsRetired — a replacement owner or a
// removal retires this one, and a retired owner never presents anything
// again.
func TestKeepRenewed_StopsOnceTheOwnerIsRetired(t *testing.T) {
	be := newBackend(t)
	client, _ := openAgainst(t, be, nil)
	client.Retire()
	done, _ := keepRenewed(t, client, func(err error) { t.Errorf("reported %v", err) })
	select {
	case err := <-done:
		if !errors.Is(err, ErrSessionEnded) {
			t.Fatalf("KeepRenewed on a retired owner = %v, want ErrSessionEnded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a retired owner kept its renewal loop")
	}
	if be.rotations.Load() != 0 {
		t.Fatal("a retired owner rotated")
	}
}
