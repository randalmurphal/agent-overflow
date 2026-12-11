package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

func TestNormalizeAndClassifyProtocol(t *testing.T) {
	if got := NormalizeProtocolVersion(0); got != 1 {
		t.Fatalf("NormalizeProtocolVersion(0) = %d, want 1", got)
	}
	if got := NormalizeProtocolVersion(-3); got != 1 {
		t.Fatalf("NormalizeProtocolVersion(-3) = %d, want 1", got)
	}
	if got := NormalizeProtocolVersion(2); got != 2 {
		t.Fatalf("NormalizeProtocolVersion(2) = %d, want 2", got)
	}

	cases := []struct {
		local, peer int
		want        ProtocolCompatibility
	}{
		{1, 0, ProtocolCompatible},
		{1, 1, ProtocolCompatible},
		{2, 2, ProtocolCompatible},
		{2, 0, ProtocolPeerOutdated},
		{2, 1, ProtocolPeerOutdated},
		{1, 2, ProtocolSelfOutdated},
	}
	for _, tc := range cases {
		if got := ClassifyProtocol(tc.local, tc.peer); got != tc.want {
			t.Errorf("ClassifyProtocol(%d, %d) = %q, want %q", tc.local, tc.peer, got, tc.want)
		}
	}
}

func TestProtocolMismatchErrorAndExtraction(t *testing.T) {
	peerOld := &ProtocolMismatchError{
		Compatibility: ProtocolPeerOutdated,
		LocalVersion:  2,
		PeerVersion:   1,
		PeerRelease:   "v0.0.22",
	}
	if !strings.Contains(peerOld.Error(), "older") || !strings.Contains(peerOld.Error(), "v0.0.22") {
		t.Fatalf("unexpected peer-outdated error: %q", peerOld.Error())
	}
	selfOld := &ProtocolMismatchError{
		Compatibility: ProtocolSelfOutdated,
		LocalVersion:  1,
		PeerVersion:   2,
		PeerRelease:   "v0.1.0",
	}
	if !strings.Contains(selfOld.Error(), "newer") || !strings.Contains(selfOld.Error(), "v0.1.0") {
		t.Fatalf("unexpected self-outdated error: %q", selfOld.Error())
	}
	if got, ok := AsProtocolMismatch(peerOld); !ok || got != peerOld {
		t.Fatalf("AsProtocolMismatch failed: got=%v ok=%v", got, ok)
	}
}

func TestHealthzAndHelloReportProtocolVersion(t *testing.T) {
	d := NewDispatcher()
	bus := NewEventBus(16)
	srv, err := New(Config{
		Dispatcher:      d,
		EventBus:        bus,
		Version:         "v0.1.0-test",
		ProtocolVersion: ProtocolVersion + 1,
		BackendIdentity: func() (string, string) { return "backend-1", "gen-1" },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	// /healthz advertises the overridden protocolVersion.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, HealthPath, nil)
	req.Host = srv.Addr()
	srv.handleHealthz(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", rec.Code)
	}
	var health Health
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if health.ProtocolVersion != ProtocolVersion+1 {
		t.Fatalf("/healthz protocolVersion = %d, want %d", health.ProtocolVersion, ProtocolVersion+1)
	}

	// hello frame advertises the same protocolVersion.
	ctx := context.Background()
	wsURL := "ws://" + srv.Addr() + "/ws?token=" + srv.Token()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read hello: %v", err)
	}
	var hello helloFrame
	if err := json.Unmarshal(raw, &hello); err != nil {
		t.Fatalf("decode hello: %v", err)
	}
	if hello.Type != frameTypeHello {
		t.Fatalf("first frame = %q, want %q", hello.Type, frameTypeHello)
	}
	if hello.ProtocolVersion != ProtocolVersion+1 {
		t.Fatalf("hello protocolVersion = %d, want %d", hello.ProtocolVersion, ProtocolVersion+1)
	}
}

func TestHarnessPageProtocolVersionRequiresHarness(t *testing.T) {
	d := NewDispatcher()
	bus := NewEventBus(16)
	if _, err := New(Config{
		Dispatcher:                 d,
		EventBus:                   bus,
		HarnessPageProtocolVersion: 2,
	}); err == nil {
		t.Fatal("expected New to refuse HarnessPageProtocolVersion when Harness is false")
	}
	srv, err := New(Config{
		Dispatcher:                 d,
		EventBus:                   bus,
		Harness:                    true,
		HarnessPageProtocolVersion: 2,
	})
	if err != nil {
		t.Fatalf("New with Harness=true failed: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/bootstrap.json", nil)
	req.Host = srv.Addr()
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Authorization", "Bearer "+srv.Token())
	srv.handleBootstrap(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/bootstrap.json status = %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var boot Bootstrap
	if err := json.Unmarshal(rec.Body.Bytes(), &boot); err != nil {
		t.Fatalf("decode /bootstrap.json: %v", err)
	}
	if boot.HarnessPageProtocolVersion != 2 {
		t.Fatalf("Bootstrap.HarnessPageProtocolVersion = %d, want 2", boot.HarnessPageProtocolVersion)
	}
}

func TestGeneratedBridgeMethodsAllowlist(t *testing.T) {
	want := map[string]bool{
		"BeginDeviceStepUp":       true,
		"BeginPasskeyStepUp":      true,
		"CancelServiceUpdate":     true,
		"CheckServiceUpdate":      true,
		"CloseTerminalsForUpdate": true,
		"DeviceStepUpStatus":      true,
		"FinishDeviceStepUp":      true,
		"FinishPasskeyStepUp":     true,
		"GetServiceUpdateStatus":  true,
		"ListServiceReleases":     true,
		"RequestServiceUpdate":    true,
	}
	got := map[string]bool{}
	for _, m := range GeneratedMethods {
		if m.Bridge {
			got[m.Name] = true
		}
	}
	if len(got) != len(want) {
		t.Fatalf("bridge methods = %v, want %v", got, want)
	}
	for name := range want {
		if !got[name] {
			t.Errorf("missing expected //ao:bridge method %q", name)
		}
	}
}
