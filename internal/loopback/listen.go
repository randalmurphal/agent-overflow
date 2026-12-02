package loopback

import (
	"errors"
	"fmt"
	"net"
)

// EphemeralIPv6 is the address a server binds, with network "tcp6", when its
// clients run on this machine on the same side of any WSL boundary: provider
// CLIs, MCP clients, hook commands and the backend's own dialers.
//
// IPv6 rather than 127.0.0.1 because WSL's virtioproxy (consomme)
// networking routes IPv4 loopback inside the distro through a Windows-side
// relay. That relay refuses connects past about ten at once and adds
// milliseconds to every round trip; ::1 stays in the Linux kernel. A
// listener a Windows process must reach stays on 127.0.0.1 instead, because
// WSL forwards only IPv4 loopback to Windows.
const EphemeralIPv6 = "[::1]:0"

// EphemeralIPv4 is the IPv4 loopback ephemeral address used when a host has
// no IPv6 loopback available.
const EphemeralIPv4 = "127.0.0.1:0"

// IsIPv6Unavailable reports whether err indicates that the host lacks IPv6
// support or an IPv6 loopback address (such as ipv6.disable=1 or
// net.ipv6.conf.lo.disable_ipv6=1). Other bind failures (permission errors,
// file descriptor exhaustion, address already in use) return false.
func IsIPv6Unavailable(err error) bool {
	if err == nil {
		return false
	}
	for _, errno := range ipv6UnavailableErrnos {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// ListenEphemeral binds an ephemeral loopback TCP listener. It prefers
// IPv6 (EphemeralIPv6) so in-distro WSL traffic stays in the Linux kernel,
// and falls back to IPv4 (EphemeralIPv4) when the host has no IPv6 loopback.
func ListenEphemeral() (net.Listener, error) {
	return listenEphemeralWith(net.Listen)
}

func listenEphemeralWith(listen func(network, address string) (net.Listener, error)) (net.Listener, error) {
	ln, err := listen("tcp6", EphemeralIPv6)
	if err == nil || !IsIPv6Unavailable(err) {
		return ln, err
	}
	ln4, err4 := listen("tcp4", EphemeralIPv4)
	if err4 != nil {
		return nil, fmt.Errorf("loopback listen failed (ipv6: %v): %w", err, err4)
	}
	return ln4, nil
}
