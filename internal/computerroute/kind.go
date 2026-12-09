package computerroute

import (
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// Kind names the network an endpoint is reached through, for display. It
// is not trust: every kind is verified the same way before use.
type Kind string

const (
	// KindTailnet is a Tailscale MagicDNS name or tailnet address.
	KindTailnet Kind = "tailnet"
	// KindLAN is a private, link-local or mDNS address on a local network.
	KindLAN Kind = "lan"
	// KindAddress is any other address, such as a public domain.
	KindAddress Kind = "address"
)

var (
	tailnetIPv4 = netip.MustParsePrefix("100.64.0.0/10")
	tailnetIPv6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// KindOf classifies an endpoint's host. The frontend's
// transport/computerRoute.ts computerRouteKind applies the same rule.
func KindOf(endpoint string) Kind {
	u, err := url.Parse(endpoint)
	if err != nil {
		return KindAddress
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		switch {
		case tailnetIPv4.Contains(addr) || tailnetIPv6.Contains(addr):
			return KindTailnet
		case net.IP(addr.AsSlice()).IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLoopback():
			return KindLAN
		}
		return KindAddress
	}
	switch {
	case strings.HasSuffix(host, ".ts.net"):
		return KindTailnet
	case strings.HasSuffix(host, ".local"):
		return KindLAN
	}
	return KindAddress
}
