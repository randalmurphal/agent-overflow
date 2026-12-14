package app

import (
	"context"

	"agent-overflow/internal/devscan"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/transport"
)

// The dev-server list and its preview listeners are owned by
// internal/previewapp. This file is the App's side of it: the bound
// methods, WHO the owners are (the live provider sessions and thread
// terminals a listener can descend from) and whether anybody off this
// machine is in a position to read the list.

// startDevServerPreviews starts the discovery loop. Called from Start;
// Shutdown stops and joins it.
func (a *App) startDevServerPreviews() {
	a.previewApplication().Start()
}

// devServerScanWanted reports whether anybody off this machine is in a
// position to use the list. Channel SUBSCRIPTION is deliberately not the
// signal: an SPA subscriber takes every channel by default, so it would
// answer yes for the webview sitting in front of the machine.
func (a *App) devServerScanWanted() bool {
	if a.shuttingDown.Load() {
		return false
	}
	bus := a.eventBus.Load()
	if bus == nil {
		return false
	}
	return bus.RemoteReceiverCount(eventchan.DevServerList.String()) > 0
}

// devServerOwners is the set of processes this app started that a
// listening socket can be traced back to: each thread's provider session
// and each thread's running terminals.
//
// Both spawn paths call procutil.ConfigureGroup, so each of these leads
// its own process group and PGID equals PID. They are carried separately
// anyway, because the two are matched differently: a dev server that
// daemonised has left the ancestor chain and is still in the group.
func (a *App) devServerOwners() []devscan.Owner {
	var owners []devscan.Owner
	if a.sessionRuntime != nil {
		for _, process := range a.sessionRuntime.ThreadProcesses() {
			pgid := process.PGID
			if pgid <= 0 {
				pgid = process.PID
			}
			owners = append(owners, devscan.Owner{
				ThreadID: process.ThreadID,
				PID:      process.PID,
				PGID:     pgid,
				WorkDir:  process.WorkDir,
			})
		}
	}
	if a.terminals != nil {
		for _, process := range a.terminals.ThreadProcesses() {
			owners = append(owners, devscan.Owner{
				ThreadID: process.ThreadID,
				PID:      process.PID,
				PGID:     process.PID,
			})
		}
	}
	return owners
}

// previewGateway returns the App's one gateway, building it on first use.
// Nil until the transport server is wired.
func (a *App) previewGateway() *transport.PreviewGateway {
	return a.previewApplication().Gateway()
}

// previewGatewayBuilt reports whether a gateway or file-preview manager was
// built, without building one.
func (a *App) previewGatewayBuilt() bool {
	return a.previewApplication().Built()
}

// closePreviewGateway retires every preview listener and every grant it
// handed out. Called from Shutdown.
func (a *App) closePreviewGateway() error {
	return a.previewApplication().Close()
}

// resetNetworkPreviews makes a sharing-policy change end the listeners it
// previously admitted. Disconnecting app sockets alone does not stop a browser
// preview, and a listener bound to a LAN address survives a main-mux rebind.
func (a *App) resetNetworkPreviews() {
	a.previewApplication().ResetNetwork()
}

// MintPreviewURL returns the URL that opens a thread's dev server from
// the device asking. The ticket it carries is single-use, expires in a
// minute and is bound to (this caller, this port), so the URL is worth
// nothing to anyone else and nothing at all after it is opened once.
//
// The path is the dev server's own, taken verbatim from the link the
// person clicked and preserved byte for byte: a dev server routes its
// hot-reload upgrade only when the path matches exactly.
//
// The thread is what ROUTES the call — the preview lives on the machine
// running that thread — and it is deliberately not what authorizes it.
// `preview:open` is, on the machine that answers.
//
//ao:scope preview:open
//ao:remote
func (a *App) MintPreviewURL(ctx context.Context, threadID string, port int, path string) (string, error) {
	return a.previewApplication().MintURL(ctx, transport.PreviewDirect, threadID, port, path)
}

// GetDevServers returns this machine's dev-server list.
//
// It scans on demand rather than reading whatever the loop last
// published, because the loop is idle on every install nobody is
// watching this machine from — which includes the ordinary desktop case
// where this call is the only reader there will ever be.
//
// `preview:open`, not a read scope. The list names every loopback port
// on this host that answers like a page, along with the process holding
// each one: that is a port-scan of the machine, and it rides the same
// execute-tier capability as the gateway it feeds.
//
//ao:scope preview:open
//ao:route selected
func (a *App) GetDevServers(ctx context.Context) (devscan.DevServerList, error) {
	return a.previewApplication().List(ctx)
}

// AllowPreviewPort adds a port to this machine's hand-named preview set,
// so a dev server the scan could not attribute to a thread becomes
// reachable from the owner's other devices. Returns the whole set.
//
// `access:admin` and deliberately no step-up. The act exposes the
// owner's own dev server to the owner's own paired devices, over the
// same authenticated listener everything else here rides; it changes
// nothing about what this backend binds, which is the class of change
// step-up exists for.
//
//ao:scope access:admin
//ao:route selected
//ao:remote
func (a *App) AllowPreviewPort(ctx context.Context, port int) ([]int, error) {
	return a.previewApplication().AllowPort(ctx, port)
}

// DisallowPreviewPort removes a port from the hand-named preview set.
// A port the scan attributed to a live thread stays in the list on its
// own account: this call removes the owner's standing choice, and the
// answer says what the set is now.
//
//ao:scope access:admin
//ao:route selected
func (a *App) DisallowPreviewPort(ctx context.Context, port int) ([]int, error) {
	return a.previewApplication().DisallowPort(ctx, port)
}
