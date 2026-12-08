package app

import (
	"context"
	"fmt"
	"strings"

	"agent-overflow/internal/network"
)

// HostNetworkStatus is what the local `agent-overflow network` console and an
// SSH setup read: how another device reaches this computer. It is built for
// that purpose rather than serialized from network.Settings, so no launch
// credential, certificate path or DNS hook can ride it.
type HostNetworkStatus struct {
	// Route names the best address another device can use: "tailnet",
	// "https" (a canonical domain with a browser-valid certificate),
	// "lan", or "local" when the backend answers this computer only.
	Route string `json:"route"`
	// URL is that address, credential-free; empty for "local".
	URL string `json:"url,omitempty"`
	// HTTPS reports whether URL is https.
	HTTPS bool `json:"https"`

	LAN      bool   `json:"lan"`
	LANURL   string `json:"lanUrl,omitempty"`
	LANError string `json:"lanError,omitempty"`

	Tailnet      bool   `json:"tailnet"`
	TailnetState string `json:"tailnetState,omitempty"`
	TailnetURL   string `json:"tailnetUrl,omitempty"`
	// SignInURL is the node's temporary Tailscale sign-in link while it waits
	// for the owner to approve it.
	SignInURL    string `json:"signInUrl,omitempty"`
	TailnetError string `json:"tailnetError,omitempty"`
}

// Host network access kinds SetHostNetworkAccess accepts.
const (
	hostNetworkLAN     = "lan"
	hostNetworkTailnet = "tailnet"
)

// GetHostNetworkStatus answers the local network console.
//
//ao:scope host
//ao:route home
//ao:remote
func (a *App) GetHostNetworkStatus(ctx context.Context) (HostNetworkStatus, error) {
	if err := ctx.Err(); err != nil {
		return HostNetworkStatus{}, err
	}
	return hostNetworkStatus(network.FromServer(a.transportServer.Load(), a.persistedNetworkSettings(), a.netReach)), nil
}

// SetHostNetworkAccess turns LAN or tailnet access on or off for a caller at
// this computer, such as `agent-overflow network tailnet enable` over SSH on
// a host with no browser that could complete a step-up. It changes only the
// named toggle: the persisted record is read and applied under one hold of
// networkApply, so a concurrent settings save cannot be overwritten with a
// stale copy.
//
//ao:scope host
//ao:route home
//ao:remote
func (a *App) SetHostNetworkAccess(ctx context.Context, access string, enabled bool) (HostNetworkStatus, error) {
	var patch func(*network.Settings)
	switch access {
	case hostNetworkLAN:
		patch = func(s *network.Settings) { s.BindAll = enabled }
	case hostNetworkTailnet:
		patch = func(s *network.Settings) { s.TailnetEnabled = enabled }
	default:
		return HostNetworkStatus{}, fmt.Errorf("network access must be %q or %q", hostNetworkLAN, hostNetworkTailnet)
	}
	settings, err := a.patchNetworkSettings(ctx, patch)
	if err != nil {
		return HostNetworkStatus{}, err
	}
	return hostNetworkStatus(settings), nil
}

// patchNetworkSettings applies one change to the persisted network record.
// The read, the patch and the apply share one hold of networkApply, and an
// unchanged record applies nothing.
func (a *App) patchNetworkSettings(ctx context.Context, patch func(*network.Settings)) (network.Settings, error) {
	a.networkApply.Lock()
	defer a.networkApply.Unlock()
	current := a.persistedNetworkSettings()
	next := current
	patch(&next)
	if next.BindAll == current.BindAll && next.TailnetEnabled == current.TailnetEnabled {
		return network.FromServer(a.transportServer.Load(), current, a.netReach), nil
	}
	applied, err := a.applyNetworkSettings(ctx, next)
	if err != nil {
		return network.Settings{}, err
	}
	applied.Token = ""
	return applied, nil
}

// hostNetworkStatus projects the server-derived settings onto the console
// answer. The tailnet wins over the share URL because it is authenticated end
// to end; an https share URL wins over a cleartext LAN one.
func hostNetworkStatus(s network.Settings) HostNetworkStatus {
	out := HostNetworkStatus{
		Route:        "local",
		LAN:          s.BindAll,
		Tailnet:      s.TailnetEnabled,
		TailnetError: s.Tailnet.LastError,
	}
	if s.BindAll {
		out.LANURL = s.URL
		if s.LAN != nil {
			out.LANError = s.LAN.Error
		}
	}
	if s.TailnetEnabled {
		out.TailnetState = s.Tailnet.State
		out.TailnetURL = s.Tailnet.URL
		out.SignInURL = s.Tailnet.AuthURL
	}
	switch {
	case out.TailnetURL != "":
		out.Route, out.URL = "tailnet", out.TailnetURL
	case strings.HasPrefix(s.URL, "https://"):
		out.Route, out.URL = "https", s.URL
	case s.BindAll && s.URL != "":
		out.Route, out.URL = "lan", s.URL
	}
	out.HTTPS = strings.HasPrefix(out.URL, "https://")
	return out
}
