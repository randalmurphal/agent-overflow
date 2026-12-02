package loopback

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"syscall"
	"testing"
)

func TestEphemeralIPv6BindsIPv6Loopback(t *testing.T) {
	ln, err := net.Listen("tcp6", EphemeralIPv6)
	if IsIPv6Unavailable(err) {
		t.Skipf("IPv6 loopback unavailable on this host: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	addr, err := netip.ParseAddrPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if addr.Addr() != netip.IPv6Loopback() || addr.Port() == 0 {
		t.Fatalf("bound %s, want [::1] on an ephemeral port", addr)
	}
	accepted := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			accepted <- ""
			return
		}
		accepted <- conn.RemoteAddr().String()
		_ = conn.Close()
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if peer := <-accepted; !PeerAddress(peer) {
		t.Fatalf("peer %q is not loopback; clients must keep loopback trust", peer)
	}
}

func TestListenEphemeralBindsLoopback(t *testing.T) {
	ln, err := ListenEphemeral()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	addr, err := netip.ParseAddrPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if !addr.Addr().IsLoopback() || addr.Port() == 0 {
		t.Fatalf("bound %s, want loopback on an ephemeral port", addr)
	}
	accepted := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			accepted <- ""
			return
		}
		accepted <- conn.RemoteAddr().String()
		_ = conn.Close()
	}()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if peer := <-accepted; !PeerAddress(peer) {
		t.Fatalf("peer %q is not loopback; clients must keep loopback trust", peer)
	}
}

func TestListenEphemeralFallsBackToIPv4WhenIPv6Unavailable(t *testing.T) {
	for _, errno := range ipv6UnavailableErrnos {
		t.Run(errno.Error(), func(t *testing.T) {
			var calls []string
			ln, err := listenEphemeralWith(func(network, address string) (net.Listener, error) {
				calls = append(calls, network+":"+address)
				if network == "tcp6" {
					return nil, &net.OpError{
						Op:  "listen",
						Net: network,
						Err: &os.SyscallError{Syscall: "bind", Err: errno},
					}
				}
				return net.Listen(network, address)
			})
			if err != nil {
				t.Fatalf("listenEphemeralWith: %v", err)
			}
			defer func() { _ = ln.Close() }()
			if len(calls) != 2 || calls[0] != "tcp6:"+EphemeralIPv6 || calls[1] != "tcp4:"+EphemeralIPv4 {
				t.Fatalf("calls = %v, want [tcp6:%s tcp4:%s]", calls, EphemeralIPv6, EphemeralIPv4)
			}
			addr, err := netip.ParseAddrPort(ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			if addr.Addr() != netip.MustParseAddr("127.0.0.1") || addr.Port() == 0 {
				t.Fatalf("bound %s, want 127.0.0.1 on an ephemeral port", addr)
			}
		})
	}
}

func TestListenEphemeralDoesNotFallbackOnOtherErrors(t *testing.T) {
	wantErr := &net.OpError{
		Op:  "listen",
		Net: "tcp6",
		Err: &os.SyscallError{Syscall: "bind", Err: syscall.EACCES},
	}
	calls := 0
	ln, err := listenEphemeralWith(func(network, address string) (net.Listener, error) {
		calls++
		return nil, wantErr
	})
	if ln != nil {
		_ = ln.Close()
		t.Fatal("expected nil listener on non-IPv6-unavailable error")
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (must not fall back on EACCES)", calls)
	}
}

func TestListenEphemeralReportsIPv4FallbackFailure(t *testing.T) {
	v6Err := &os.SyscallError{Syscall: "socket", Err: syscall.EAFNOSUPPORT}
	v4Err := errors.New("ipv4 exhausted")
	ln, err := listenEphemeralWith(func(network, address string) (net.Listener, error) {
		if network == "tcp6" {
			return nil, v6Err
		}
		return nil, v4Err
	})
	if ln != nil {
		_ = ln.Close()
		t.Fatal("expected nil listener")
	}
	if !errors.Is(err, v4Err) {
		t.Fatalf("err = %v, want wrapped %v", err, v4Err)
	}
}
