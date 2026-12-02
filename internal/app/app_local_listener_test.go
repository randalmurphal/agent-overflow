package app

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"syscall"
	"testing"
	"time"

	"agent-overflow/internal/localcontrol"
	"agent-overflow/internal/loopback"
	"agent-overflow/internal/store"
)

func newLocalListenerTestApp(t *testing.T) (*App, string) {
	t.Helper()
	app := newTestAppWithStore(t)
	srv := startTestTransportServer(t)
	app.SetTransportServer(srv)
	app.configDir = t.TempDir()
	project := store.Project{ID: "local-listener", Path: t.TempDir(), Name: "Repo", CreatedAt: 1, UpdatedAt: 1}
	if _, err := app.store.CreateProject(project); err != nil {
		t.Fatal(err)
	}
	return app, srv.Addr()
}

// Clients beside the providers dial ::1, which stays in the Linux kernel
// under WSL virtioproxy, while the main bind keeps the IPv4 address Windows
// reaches. The ::1 door serves the same routes and credentials, and the page
// it mints still names the main bind, so a desktop window's origin is stable.
func TestLocalClientsUseTheIPv6LoopbackListener(t *testing.T) {
	t.Parallel()
	probe, err := net.Listen("tcp6", loopback.EphemeralIPv6)
	if loopback.IsIPv6Unavailable(err) {
		t.Skipf("IPv6 loopback unavailable on this host: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = probe.Close()

	app, mainAddr := newLocalListenerTestApp(t)
	app.startLocalListener()
	local := app.localListenerAddr()
	addr, err := netip.ParseAddrPort(local)
	if err != nil || addr.Addr() != netip.IPv6Loopback() {
		t.Fatalf("local listener = %q, want a [::1] address", local)
	}

	app.publishLocalControl()
	endpoint, err := localcontrol.Read(app.configDir)
	if err != nil {
		t.Fatal(err)
	}
	if endpoint.Address != local {
		t.Fatalf("control.json address = %q, want %q", endpoint.Address, local)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	answer, err := localcontrol.Page(ctx, endpoint)
	if err != nil {
		t.Fatalf("authenticated request through %s: %v", local, err)
	}
	page, err := url.Parse(answer.URL)
	if err != nil {
		t.Fatal(err)
	}
	if page.Host != mainAddr {
		t.Fatalf("page URL host = %q, want the main bind %q", page.Host, mainAddr)
	}
}

func TestLocalClientsReturnToTheMainBindWhenTheListenerFails(t *testing.T) {
	t.Parallel()
	app, mainAddr := newLocalListenerTestApp(t)
	// Inject a loopback listener that works on IPv4-only hosts too so this
	// test exercises accept-loop failure independently of host IPv6 support.
	app.startLocalListenerWith(func(_, _ string) (net.Listener, error) {
		return net.Listen("tcp4", loopback.EphemeralIPv4)
	})
	app.publishLocalControl()
	s := &app.localListener
	s.mu.Lock()
	ln := s.ln
	s.mu.Unlock()
	if ln == nil {
		t.Fatal("expected injected local listener to be active")
	}

	app.localListenerFailed(ln, errors.New("accept loop ended"))

	if local := app.localListenerAddr(); local != "" {
		t.Fatalf("failed listener still advertised at %q", local)
	}
	// Assert on the listener, not by dialing its freed port: a parallel
	// test can bind that port, and a dial to a closed local port can
	// connect to itself. The deadline keeps an open listener from blocking.
	if tcp, ok := ln.(*net.TCPListener); ok {
		_ = tcp.SetDeadline(time.Now().Add(time.Second))
	}
	if conn, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatalf("the failed listener is still open: Accept = %v", err)
	}
	endpoint, err := localcontrol.Read(app.configDir)
	if err != nil {
		t.Fatal(err)
	}
	if endpoint.Address != mainAddr {
		t.Fatalf("control.json address = %q, want the main bind %q", endpoint.Address, mainAddr)
	}
}

func TestLocalListenerSkipsQuietlyWhenIPv6Unavailable(t *testing.T) {
	t.Parallel()
	app, mainAddr := newLocalListenerTestApp(t)
	progress := newRecordingBootProgress("")
	app.bootProgress = progress

	app.startLocalListenerWith(func(network, address string) (net.Listener, error) {
		return nil, &net.OpError{
			Op:  "listen",
			Net: network,
			Err: &os.SyscallError{Syscall: "socket", Err: syscall.EAFNOSUPPORT},
		}
	})

	if failures := progress.failures(); len(failures) != 0 {
		t.Fatalf("bootPhaseFailed called for IPv6 unavailable: %v", failures)
	}
	if local := app.localListenerAddr(); local != "" {
		t.Fatalf("localListenerAddr = %q, want empty", local)
	}
	app.publishLocalControl()
	endpoint, err := localcontrol.Read(app.configDir)
	if err != nil {
		t.Fatal(err)
	}
	if endpoint.Address != mainAddr {
		t.Fatalf("control.json address = %q, want the main bind %q", endpoint.Address, mainAddr)
	}
}

func TestLocalListenerReportsUnexpectedBindFailure(t *testing.T) {
	t.Parallel()
	app, _ := newLocalListenerTestApp(t)
	progress := newRecordingBootProgress("")
	app.bootProgress = progress

	app.startLocalListenerWith(func(network, address string) (net.Listener, error) {
		return nil, &net.OpError{
			Op:  "listen",
			Net: network,
			Err: &os.SyscallError{Syscall: "bind", Err: syscall.EACCES},
		}
	})

	if failures := progress.failures(); len(failures) != 1 {
		t.Fatalf("bootPhaseFailed count = %d, want 1", len(failures))
	}
}
