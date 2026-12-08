package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/buildvariant/remotetest"
	"agent-overflow/internal/deviceclient"
	"agent-overflow/internal/eventchan"
)

// A pairing a later one with the same computer replaced (an earlier,
// cancelled SSH setup's) ends its wait without a backend:attach frame, so it
// can never clear or fail the later pairing's row in any page.
func TestAReplacedPairingsWaitAnnouncesNothing(t *testing.T) {
	t.Parallel()
	remotetest.Require(t)
	app := newTestApp(t)
	dir := t.TempDir()
	if _, err := deviceclient.EnrollDeviceKey(dir); err != nil {
		t.Fatal(err)
	}
	manager, err := newTestBackends(t, dir, "test source", "linux")
	if err != nil {
		t.Fatal(err)
	}
	app.backends = manager
	if err := os.MkdirAll(filepath.Join(dir, deviceclient.SessionsDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := false
	if err := deviceclient.SaveSession(dir, deviceclient.Session{RefreshRecovery: &legacy, BackendID: "peer", Endpoint: "http://127.0.0.1:1", SessionID: "later", Credential: "c"}); err != nil {
		t.Fatal(err)
	}
	rec := &emitRecorder{}
	app.setTestEmitHook(rec.capture)
	err = app.settleAttachment(context.Background(), BackendAttachment{ID: "peer", SessionID: "earlier"})
	if !errors.Is(err, attachedbackends.ErrPairingReplaced) {
		t.Fatalf("settle of a replaced pairing = %v", err)
	}
	if rec.hasEvent(string(eventchan.BackendAttach)) {
		t.Fatal("a replaced pairing's wait announced an outcome")
	}
}
