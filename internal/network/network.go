package network

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"agent-overflow/internal/transport"
)

// Settings is the wire-shaped network preferences a settings UI reads
// / writes. Mirrors settings.NetworkSettings (which only persists
// user-controlled state) plus server-derived URL + Token fields the
// user can copy. The URL and Token are read-only on Set — the server
// owns those.
// LANStatus reports a native launcher's externally reachable LAN endpoints.
// Nil means the backend itself owns LAN ingress; an empty list never falls
// back to an unreachable WSL-internal address.
type LANStatus struct {
	Addresses []string `json:"addresses"`
	Error     string   `json:"error"`
}

type Settings struct {
	LAN *LANStatus `json:"lan,omitempty"`
	// BindAll, when true, asks the transport server to listen on the
	// LAN-reachable bind (0.0.0.0) so other devices on the network
	// can reach the app. Default false keeps the server on
	// 127.0.0.1.
	BindAll bool `json:"bindAll"`

	// ListenPort is the port the transport binds, or 0 for automatic
	// (settings.NetworkSettings.ListenPort argues the choice). It is a
	// PREFERENCE, not an observation: the port actually bound right now
	// is the authority in URL below, and the two differ for exactly as
	// long as it takes a saved change to rebind.
	ListenPort int `json:"listenPort"`

	// CanonicalDomain is the one HTTPS name this backend answers to
	// (docs/specs/remote-access.md §7). Bare hostname, no scheme, no
	// port. Empty means the backend is reached by address only.
	CanonicalDomain string `json:"canonicalDomain"`

	// ACMEDNSHook is the argv of the command that publishes and removes
	// the DNS-01 challenge record. Empty means this backend never orders
	// a certificate — the name is served by whatever terminates in front
	// of it, or not over TLS at all.
	ACMEDNSHook []string `json:"acmeDnsHook"`

	// ExternalCertFile / ExternalKeyFile are absolute paths to a
	// certificate this backend did not obtain. Both or neither. The pair
	// wins over issuance: with it set, nothing is ordered.
	ExternalCertFile string `json:"externalCertFile"`
	ExternalKeyFile  string `json:"externalKeyFile"`

	// TailnetEnabled asks this backend to join the owner's tailnet as its
	// own node (docs/specs/remote-access.md §7). Off by default; turning
	// it on is what makes the app reachable from outside the LAN without
	// a public listener or a tunnel.
	TailnetEnabled bool `json:"tailnetEnabled"`

	// TailnetControlURL is the coordination server the node registers
	// with. Empty means the Tailscale service, which is what nearly every
	// install wants; a self-hosted control plane is why it is settable.
	TailnetControlURL string `json:"tailnetControlUrl"`

	// TLS is read-only status, filled by the app from what is actually
	// loaded. Ignored on Set — nothing here is a preference.
	TLS TLSStatus `json:"tls"`

	// Tailnet is read-only status about the node, on the same terms as
	// TLS: every field is observed, none is a preference, and the screen
	// re-reads GetNetworkSettings rather than subscribing.
	Tailnet TailnetStatus `json:"tailnet"`

	// URL is the credential-free share address for this backend
	// (`https://<canonicalDomain>[:port]/` when the listener serves that
	// certificate, or `http://<lanIP>:<port>/` when LAN access is on), or
	// empty when neither is active. Opening it on a paired browser connects
	// directly; an unpaired browser must pair or sign in with a passkey.
	URL string `json:"url"`

	// Token is this launch's session credential — what a client that is
	// not a browser presents (`agent-overflow --connect
	// ws://host:port/ws?token=<value>`, the `ao-harness` CLI). Filled only
	// for host-present callers in internal/app; never populated by this
	// package and never sent off-host.
	Token string `json:"token"`

	// Insecure is true when the URL above traverses an untrusted
	// network in cleartext. That is any LAN bind whose URL is still
	// http://: every byte the paired device exchanges afterwards is
	// readable by anything on the same Wi-Fi. The frontend renders a
	// warning banner when Insecure is true so the user knows to front
	// the bind with Tailscale Serve, an SSH tunnel, or a reverse proxy
	// before sharing. A URL that came out https:// — which happens only
	// when a certificate for the canonical domain is actually loaded —
	// is not flagged.
	Insecure bool `json:"insecure"`
}

// The values TLSStatus.Serving takes. They answer one question — what
// does this listener present for the canonical domain — and the UI
// renders each as its own sentence.
const (
	// TLSServingNone: no certificate at all. The listener answers
	// cleartext only and nothing can pin it.
	TLSServingNone = "none"
	// TLSServingSelfSigned: the install's own certificate, which a
	// paired Go client pins by fingerprint and no browser accepts.
	TLSServingSelfSigned = "self-signed"
	// TLSServingACME: a certificate this backend obtained for the
	// canonical domain and renews.
	TLSServingACME = "acme"
	// TLSServingExternal: the user's own certificate files.
	TLSServingExternal = "external"
)

// TLSStatus is what the Network settings screen shows about the
// certificate half. Read-only in both directions: every field is
// observed, none is a preference, and there is no push channel — the
// screen re-reads GetNetworkSettings.
type TLSStatus struct {
	// Serving is one of the constants above.
	Serving string `json:"serving"`

	// NotAfter is when the certificate for the canonical domain expires,
	// in unix milliseconds. Zero when none is loaded. The self-signed
	// certificate's expiry is deliberately not reported here: it is ten
	// years out and nothing renews it.
	NotAfter int64 `json:"notAfter"`

	// Renewing is true while an issuance or renewal is in flight. The
	// screen polls while it is set, which is why issuance is not an RPC
	// that blocks — a DNS-01 round trip outlives any call timeout.
	Renewing bool `json:"renewing"`

	// LastError is the last issuance or load failure, verbatim and
	// naming its stage. Cleared by the next success. Errors are
	// user-facing state, not log entries.
	LastError string `json:"lastError"`

	// SelfSignedFingerprint is the `sha256:<hex>` a paired Go client
	// pins, the same string the pairing payload carries. Shown so the
	// two can be compared by eye when a pin is refused.
	SelfSignedFingerprint string `json:"selfSignedFingerprint"`
}

// TailnetStatus is what the Network settings screen shows about the
// tailnet node. Read-only in both directions, like TLSStatus.
//
// The state vocabulary is Tailscale's own, carried verbatim rather than
// mapped onto a local set. Mapping would mean a table that has to be
// extended before this backend can even describe a state its dependency
// added, and "the node reports a state this build does not have a
// sentence for" is better shown than swallowed.
type TailnetStatus struct {
	// Running is true when the node is on the tailnet and answering.
	// Derived from State, and carried separately so the screen does not
	// have to know which spelling means "up".
	Running bool `json:"running"`

	// State is the node's backend state — "NeedsLogin", "Starting",
	// "Running", "Stopped". Empty when the feature is off, which is not
	// a state the node can be in.
	State string `json:"state"`

	// AuthURL is the sign-in link to open while the node waits for the
	// owner to approve it, and empty otherwise. Single use: it is
	// published only while it is live, and cleared the moment the node
	// joins.
	AuthURL string `json:"authUrl"`

	// DNSName is the node's MagicDNS name — what the owner types to
	// reach this backend from any of their devices.
	DNSName string `json:"dnsName"`

	// IPs are the node's tailnet addresses. Shown because a tailnet with
	// MagicDNS turned off has nothing but these.
	IPs []string `json:"ips"`

	// URL is the credential-free address to open on another device on the
	// same tailnet, or empty while the node is not running.
	//
	// There is deliberately no Insecure flag beside it. An http:// URL
	// here is not the same act as an http:// URL on a LAN: every byte of
	// it crosses an encrypted, authenticated WireGuard link between two
	// devices the owner enrolled, so warning about it would teach the
	// user to ignore a warning that does mean something on the LAN URL.
	URL string `json:"url"`

	// HTTPS is true when the node also answers TLS on its ts.net name,
	// which needs HTTPS enabled in the tailnet's admin panel. False
	// means the URL above is http:// and the reason is the tailnet's
	// settings, not this backend's.
	HTTPS bool `json:"https"`

	// HasState is true when a node identity exists on disk. It is what
	// makes "forget this node" offerable only when there is something to
	// forget — and, while the feature is off, the only sign that this
	// backend is still a device in the owner's tailnet admin panel.
	HasState bool `json:"hasState"`

	// LastError is the last node failure, verbatim. Cleared by the next
	// success. Errors are user-facing state, not log entries.
	LastError string `json:"lastError"`
}

// tailnetURL renders the credential-free address to open on another tailnet
// device, or "" when there is nothing reachable to publish.
func tailnetURL(srv *transport.Server, s TailnetStatus) string {
	page, ok := tailnetPage(srv, s)
	if !ok {
		return ""
	}
	return page.URL()
}

// tailnetPage is the tailnet's page, false when the node is not up.
func tailnetPage(srv *transport.Server, s TailnetStatus) (PairingPage, bool) {
	name := strings.TrimSuffix(strings.TrimSpace(s.DNSName), ".")
	if !s.Running || name == "" {
		return PairingPage{}, false
	}
	if s.HTTPS {
		// tsnet answers TLS on 443 for the node's own name, so the URL is
		// the bare name — which is the whole point of the ts.net
		// certificate.
		return PairingPage{Scheme: "https", Authority: name}, true
	}
	_, port, err := net.SplitHostPort(srv.Addr())
	if err != nil {
		return PairingPage{}, false
	}
	return PairingPage{Scheme: "http", Authority: net.JoinHostPort(name, port)}, true
}

// PairingPage is where a pairing invitation or share address on one network
// sends the device: the page's scheme and authority, and the certificate pin
// that authority presents ("" for WebPKI). Carries no page ticket.
type PairingPage struct {
	Scheme, Authority, Fingerprint string
}

// URL renders the credential-free page URL (`scheme://authority/`), or "" if
// the page is unset.
func (p PairingPage) URL() string {
	if p.Scheme == "" || p.Authority == "" {
		return ""
	}
	return p.Scheme + "://" + p.Authority + "/"
}

// PairingURL chooses the reachable pairing address and its TLS trust root.
// Prefer the tailnet when it is up; its listeners never serve the main
// listener's self-signed certificate. A canonical HTTPS domain likewise
// uses WebPKI, so only the main listener's address carries a certificate pin.
// Falls back to the loopback listener for same-machine pairing and local
// transfer offers. Never mints a page ticket.
func PairingURL(srv *transport.Server, s Settings, reach Reach) (pageURL, fingerprint string) {
	if srv == nil {
		return "", ""
	}
	if page, ok := tailnetPage(srv, s.Tailnet); ok {
		return page.URL(), ""
	}
	lanIP := ""
	if s.BindAll {
		lanIP = reach.LANIP()
	}
	if page, ok := sharePage(srv, s, lanIP); ok {
		return page.URL(), page.Fingerprint
	}
	addr := srv.Addr()
	if addr == "" {
		return "", ""
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return "", ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/", s.TLS.SelfSignedFingerprint
}

// PairingURLOnNetwork never substitutes another network for an explicit choice.
// LAN uses the main listener's private address and matching certificate pin,
// independently of any canonical domain or running tailnet. Never mints a page
// ticket.
func PairingURLOnNetwork(srv *transport.Server, s Settings, reach Reach, choice string) (pageURL, fingerprint string, err error) {
	page, err := PairingPageOnNetwork(srv, s, reach, choice)
	if err != nil {
		return "", "", err
	}
	return page.URL(), page.Fingerprint, nil
}

// PairingPageOnNetwork is the page PairingURLOnNetwork mints a ticket for,
// or why choice has none.
func PairingPageOnNetwork(srv *transport.Server, s Settings, reach Reach, choice string) (PairingPage, error) {
	if srv == nil {
		return PairingPage{}, fmt.Errorf("the computer's network listener is unavailable")
	}
	switch choice {
	case "lan":
		if !s.BindAll {
			return PairingPage{}, fmt.Errorf("turn on Local network (LAN) under Settings → Devices → Access & network before pairing over the local network")
		}
		ip := LANIP(s, reach.LANIP())
		if !reach.pairable(net.ParseIP(ip)) {
			return PairingPage{}, fmt.Errorf("no local network address is available for pairing")
		}
		_, port, err := net.SplitHostPort(srv.Addr())
		if err != nil || port == "" || port == "0" {
			return PairingPage{}, fmt.Errorf("the local network listener is unavailable")
		}
		return PairingPage{Scheme: "http", Authority: net.JoinHostPort(ip, port), Fingerprint: s.TLS.SelfSignedFingerprint}, nil
	case "tailnet":
		if !s.Tailnet.Running || s.Tailnet.DNSName == "" {
			return PairingPage{}, fmt.Errorf("connect this computer to Tailscale before pairing over the tailnet")
		}
		page, ok := tailnetPage(srv, s.Tailnet)
		if !ok {
			return PairingPage{}, fmt.Errorf("could not create a Tailscale pairing link")
		}
		return page, nil
	default:
		return PairingPage{}, fmt.Errorf("unknown pairing network %q", choice)
	}
}

// OriginPatterns returns the extra origins the WS upgrade accepts
// beyond the one it is addressed to, for the given LAN toggle, the
// discovered LAN IP, and the PORT this listener actually bound.
//
// On loopback the list is nil, which is not "accept anything": the
// upgrade always accepts a request carrying no Origin (every client
// that is not a browser) and a request whose Origin is this listener's
// own authority, and refuses every other Origin. That refusal is what
// keeps a page served by some other port on this machine from opening
// an authenticated socket with the cookie the browser would attach for
// it — cookies are scoped by host, not by port. See
// transport.OriginAllowed.
//
// EVERY PATTERN NAMES ONE PORT, and that is the whole point of the port
// parameter. Until wave 9 the LAN entries were `http://127.0.0.1:*`,
// `http://localhost:*` and `http://<lanIP>:*`, so a document served by
// ANY port on this machine named an origin the allow-list accepted, and
// the browser attached this backend's page cookie to the handshake it
// opened. No case ever needed the wildcard: it was written when the list
// was handed to the WebSocket library's own matcher and the bound port
// was simply not threaded down to the helper. The port is load-bearing
// now for a second reason as well — this machine's preview listeners
// (docs/specs/remote-access.md §7, "the port gateway") serve
// agent-authored bytes on OTHER ports of these same hosts.
//
// Each host is named under both schemes because the listener answers
// both on the one port it binds: with a certificate configured it
// classifies each connection by its first byte (transport's TLS sniffer),
// so `https://<host>:<port>` and `http://<host>:<port>` are two spellings
// of the same listener rather than two surfaces.
//
// A canonical domain adds its https origins whatever the bind is, and
// the port-bearing spelling is the load-bearing one: a page served at
// https://<domain> through something that terminates TLS in front of
// this backend reaches the socket over cleartext, so the request
// authority this server computes is http://<domain> and would not match
// the page's own origin. Naming the origin is how that deployment is
// answered rather than half-broken. It does NOT relax the Host guard —
// that reads the bind address and the canonical name, not this list.
//
// A port outside 1-65535 is a bind this process has not resolved yet, so
// every port-bearing pattern is DROPPED rather than guessed at. The
// caller's remaining admission — the request's own authority — is exact
// by construction, so the failure mode is a refusal, never a widening.
func OriginPatterns(bindAll bool, lanIP, canonicalDomain string, port int) []string {
	known := port > 0 && port <= 65535
	var patterns []string
	if bindAll && known {
		hosts := []string{"127.0.0.1", "localhost"}
		if lanIP != "" && !slices.Contains(hosts, lanIP) {
			hosts = append(hosts, lanIP)
		}
		for _, host := range hosts {
			authority := net.JoinHostPort(host, strconv.Itoa(port))
			patterns = append(patterns, "http://"+authority, "https://"+authority)
		}
	}
	if canonicalDomain != "" {
		// The bare name first: a proxy fronting this backend on 443 is
		// the deployment the canonical domain exists for, and a browser
		// spells that origin with no port at all.
		patterns = append(patterns, "https://"+canonicalDomain)
		if known {
			patterns = append(patterns,
				"https://"+net.JoinHostPort(canonicalDomain, strconv.Itoa(port)))
		}
	}
	return patterns
}

// sharePage chooses the credential-free remote share page for the main
// listener: the canonical HTTPS domain when this backend holds a certificate
// for it, otherwise the LAN IP when BindAll is on. Returns false on a
// loopback-only bind: a bare 127.0.0.1 URL cannot open an unauthenticated
// browser session and is not shareable off-host.
func sharePage(srv *transport.Server, s Settings, lanIP string) (PairingPage, bool) {
	if srv == nil {
		return PairingPage{}, false
	}
	lanIP = LANIP(s, lanIP)
	if s.BindAll && s.LAN != nil && lanIP == "" {
		return PairingPage{}, false
	}
	if s.CanonicalDomain != "" && srv.ServesDomain(s.CanonicalDomain) {
		return PairingPage{
			Scheme:    "https",
			Authority: authorityFor(srv, s.CanonicalDomain, "443"),
		}, true
	}
	if !s.BindAll || lanIP == "" {
		return PairingPage{}, false
	}
	_, port, err := net.SplitHostPort(srv.Addr())
	if err != nil || port == "" || port == "0" {
		return PairingPage{}, false
	}
	return PairingPage{
		Scheme:      "http",
		Authority:   net.JoinHostPort(lanIP, port),
		Fingerprint: s.TLS.SelfSignedFingerprint,
	}, true
}

// AppURLWithLAN renders the credential-free share URL using a caller-supplied
// LAN IP so discovery isn't called twice in a Set flow. Returns "" when
// neither a served canonical domain nor a reachable LAN address is active.
func AppURLWithLAN(srv *transport.Server, s Settings, lanIP string) string {
	page, ok := sharePage(srv, s, lanIP)
	if !ok {
		return ""
	}
	return page.URL()
}

// authorityFor spells host[:port] for a URL, dropping the port when it
// is the scheme's default — a domain fronted on 443 reads as the name
// alone, which is what the user would type.
func authorityFor(srv *transport.Server, host, defaultPort string) string {
	_, port, err := net.SplitHostPort(srv.Addr())
	if err != nil || port == "" || port == defaultPort {
		return host
	}
	return net.JoinHostPort(host, port)
}

// FromServer builds the wire record from the persisted half plus the
// credential-free addresses observed on the live transport server (URL,
// Tailnet.URL, and Insecure). It never populates Token and never mints page
// tickets; host-present callers in internal/app attach Token separately.
func FromServer(srv *transport.Server, s Settings, reach Reach) Settings {
	lanIP := ""
	if s.BindAll {
		lanIP = reach.LANIP()
	}
	return FromServerWithLAN(srv, s, lanIP)
}

// FromServerWithLAN is the primitive form used by callers that already know
// which LAN IP to embed in the URL (post-rebind, where the IP was computed
// once for both the allow-list and the URL).
//
// Token is always cleared here so this package can never leak the launch
// credential; host-present callers in internal/app attach it explicitly.
func FromServerWithLAN(srv *transport.Server, s Settings, lanIP string) Settings {
	out := s
	out.URL = ""
	out.Token = ""
	out.Insecure = false
	out.Tailnet.URL = ""
	if srv == nil {
		return out
	}
	out.URL = AppURLWithLAN(srv, s, lanIP)
	out.Tailnet.URL = tailnetURL(srv, s.Tailnet)
	// A LAN bind whose URL is http:// carries every later byte in cleartext.
	// Surface that to the UI so the user sees a clear warning before sharing
	// the URL on an untrusted network. An https:// URL is only ever produced
	// when a certificate for the canonical domain is loaded.
	if s.BindAll && strings.HasPrefix(out.URL, "http://") {
		out.Insecure = true
	}
	return out
}

// Interfaces is the iface enumeration hook. Production binds it to
// net.Interfaces; tests substitute a fake to exercise the iteration
// order, range filters, and Tailscale fallback without depending on
// the host's real network configuration.
var Interfaces = net.Interfaces

// InterfaceAddrs is the per-iface address hook paired with
// Interfaces. Splitting the lookups (rather than embedding the
// addresses on a synthetic interface struct) keeps the production
// path using the standard library directly, which avoids a slow
// path for the default case.
var InterfaceAddrs = func(iface net.Interface) ([]net.Addr, error) {
	return iface.Addrs()
}

// DiscoverLocalLANIP returns a deterministic LAN IPv4 to publish in
// the share URL. Iterates interfaces sorted by Index ascending so a
// multi-homed host always returns the same answer across runs (the
// Go runtime's net.Interfaces order is not specified). Preference
// order:
//
//  1. RFC1918 / link-local IPv4 ("traditional" LAN). Most users
//     want this — it's the address other devices on their home
//     network or office subnet will route to.
//  2. Tailscale CGNAT IPv4 (100.64.0.0/10). Tailscale assigns each
//     node a CGNAT address; if the user is on Tailscale at all,
//     that IP is typically the intended remote-access path.
//     Picking it over "no LAN URL" lets the LAN-bind toggle do the
//     right thing on Tailscale-only hosts.
//  3. Empty string — caller falls back to the loopback URL.
//
// The function never returns a public IPv4. A cloud VM toggling
// LAN-bind shouldn't auto-publish its public address — without
// TLS, that invites a user to share a token over an open port.
func DiscoverLocalLANIP() string {
	ifaces, err := Interfaces()
	if err != nil {
		return ""
	}

	// Sort for determinism. The Go runtime makes no guarantee
	// about net.Interfaces ordering across runs (it's typically
	// kernel-order, but a multi-homed reboot can shuffle indices).
	// Sorting by Index pins the result so the user sees the same
	// URL across restarts — or at least a stable choice that only
	// changes when their network configuration genuinely changes.
	sorted := make([]net.Interface, len(ifaces))
	copy(sorted, ifaces)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Index < sorted[j].Index
	})

	var tailscaleFallback string
	for _, iface := range sorted {
		// Skip down, carrier-less, loopback and container-bridge interfaces:
		// none helps a LAN peer, and a Docker or libvirt bridge carries a
		// private address at a low index that would win over the real NIC.
		if iface.Flags&(net.FlagUp|net.FlagRunning) != net.FlagUp|net.FlagRunning {
			continue
		}
		if iface.Flags&net.FlagLoopback != 0 || isVirtualBridge(iface.Name) {
			continue
		}
		addrs, err := InterfaceAddrs(iface)
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP.To4()
			if ip == nil {
				// IPv6 LAN URLs are uncommon for the casual paste-
				// into-browser path; skipping keeps the UI string short.
				continue
			}
			if ip.IsPrivate() || ip.IsLinkLocalUnicast() {
				return ip.String()
			}
			if isTailscaleCGNAT(ip) && tailscaleFallback == "" {
				// Stash the first Tailscale IP we see but keep
				// scanning — a real RFC1918 address (if one
				// exists) wins.
				tailscaleFallback = ip.String()
			}
		}
	}
	return tailscaleFallback
}

// isVirtualBridge names the Linux container and VM bridges (Docker's
// docker0 and br-<network>, libvirt's virbr0) and their veth ends, whose
// private subnets reach no LAN peer.
func isVirtualBridge(name string) bool {
	for _, prefix := range [...]string{"docker", "br-", "veth", "virbr"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// isTailscaleCGNAT reports whether the IPv4 falls inside the
// 100.64.0.0/10 carrier-grade NAT range Tailscale uses for its
// mesh. net.IP doesn't have a built-in for this — RFC6598 isn't a
// "private" range in the IsPrivate() sense — so we hand-check the
// prefix.
func isTailscaleCGNAT(ip net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	return v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127
}

// LANIP resolves the actual ingress, which can be on the Windows host rather
// than inside its WSL backend. Runtime reports were validated by the App.
func LANIP(s Settings, fallback string) string {
	if s.LAN == nil {
		return fallback
	}
	if len(s.LAN.Addresses) == 0 {
		return ""
	}
	u, err := url.Parse(s.LAN.Addresses[0])
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// PairingAddressOnNetwork is the credential-free address for native setup.
// Opening a pairing window must not spend an unused browser page ticket.
func PairingAddressOnNetwork(srv *transport.Server, s Settings, reach Reach, choice string) (string, error) {
	if srv == nil {
		return "", fmt.Errorf("the computer's network listener is unavailable")
	}
	if choice == "tailnet" {
		if !s.Tailnet.Running || !s.Tailnet.HTTPS || s.Tailnet.DNSName == "" {
			return "", fmt.Errorf("turn on Tailscale under Settings → Devices → Access & network, and turn HTTPS on in your tailnet's admin panel, before pairing")
		}
		return "https://" + strings.TrimSuffix(s.Tailnet.DNSName, "."), nil
	}
	if choice != "lan" || !s.BindAll {
		return "", fmt.Errorf("turn on Local network (LAN) under Settings → Devices → Access & network before pairing")
	}
	ip := LANIP(s, reach.LANIP())
	if !reach.pairable(net.ParseIP(ip)) {
		return "", fmt.Errorf("the computer's local network connection is not ready")
	}
	_, port, err := net.SplitHostPort(srv.Addr())
	if err != nil || port == "" || port == "0" {
		return "", fmt.Errorf("the local network listener is unavailable")
	}
	return "https://" + net.JoinHostPort(ip, port), nil
}
