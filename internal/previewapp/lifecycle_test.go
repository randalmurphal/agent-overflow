package previewapp

import (
	"context"
	"strings"
	"testing"

	"agent-overflow/internal/devscan"
	"agent-overflow/internal/transport"
)

// populatedService has scanned once with a gateway wired, so the gateway
// holds the scan's port (as a note, since nothing here can bind).
func populatedService(t *testing.T) (*testService, func() int) {
	t.Helper()
	svc := newTestService(t, &fakeScanner{servers: []devscan.DevServer{
		{Port: 5173, ThreadID: "thread-a", Allowed: true, Source: devscan.SourceAttributed, Listening: true},
	}})
	svc.serve(t)
	t.Cleanup(func() { _ = svc.Close() })
	if _, err := svc.Scan(context.Background()); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	gateway := svc.Gateway()
	held := func() int { return len(gateway.Notes()) + len(gateway.Ports()) }
	if held() == 0 {
		t.Fatal("a scan with an allowed port left the gateway holding nothing")
	}
	return svc, held
}

// Stop joins the loop, and the loop hands its listeners back on the way
// out. The gateway itself survives for Close.
func TestStopEndsTheLoopAndReleasesItsListeners(t *testing.T) {
	t.Parallel()
	svc, held := populatedService(t)

	svc.Start()
	svc.Stop()
	if held() != 0 {
		t.Fatal("the stopped loop left its listeners bound")
	}
	if !svc.Built() {
		t.Fatal("Stop closed the gateway; only Close may")
	}
	// A second Stop, and a Stop with no Start, are no-ops.
	svc.Stop()
	newTestService(t, &fakeScanner{}).Stop()
}

// The loop also ends with its owner's context, without a Stop.
func TestTheLoopEndsWithItsOwnersContext(t *testing.T) {
	t.Parallel()
	svc, held := populatedService(t)
	life, cancel := context.WithCancel(context.Background())
	svc.life = life

	svc.Start()
	cancel()
	svc.loops.Wait()
	if held() != 0 {
		t.Fatal("the loop ended with its owner's context but left its listeners bound")
	}
}

// Close is the stop gate: nothing is built after it, so a call that races
// shutdown cannot leave a listener behind. A sharing-policy reset is not a
// stop; the next use builds a fresh gateway.
func TestCloseRefusesToBuildAgainButResetDoesNot(t *testing.T) {
	t.Parallel()
	svc := newTestService(t, &fakeScanner{})
	svc.serve(t)
	t.Cleanup(func() { _ = svc.Close() })

	first := svc.Gateway()
	if first == nil {
		t.Fatal("no gateway was built with a transport server wired")
	}
	svc.ResetNetwork()
	if svc.Built() {
		t.Fatal("the reset kept the old gateway")
	}
	if again := svc.Gateway(); again == nil || again == first {
		t.Fatalf("after a reset Gateway = %p, want a fresh gateway (old %p)", again, first)
	}

	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if svc.Gateway() != nil {
		t.Fatal("a gateway was built after Close")
	}
	_, err := svc.MintFileURL(context.Background(), transport.PreviewDirect, "index.html", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatalf("MintFileURL after Close = %v, want the shutting-down refusal", err)
	}
	if svc.Built() {
		t.Fatal("Close left something built")
	}
}
