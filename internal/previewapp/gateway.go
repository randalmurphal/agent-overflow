package previewapp

import (
	"context"
	"errors"
	"fmt"
	"os"

	"agent-overflow/internal/devscan"
	"agent-overflow/internal/filepreview"
	"agent-overflow/internal/transport"
)

// reconcileListeners moves the gateway's served set to match the scan, then
// folds the gateway's answer back into the rows: a port that is in the set
// but has no listener carries the sentence saying why, and stops claiming it
// is allowed. "Allowed" on a row is a promise that a link will work, and a
// promise nothing can keep is worse than a refusal.
func (s *Service) reconcileListeners(servers []devscan.DevServer) []devscan.DevServer {
	servers = refuseOwnPorts(servers, os.Getpid())

	gateway := s.Gateway()
	if gateway == nil {
		return servers
	}
	gateway.SetPorts(targets(servers))
	return foldGatewayState(servers, gateway)
}

// foldGatewayState folds the gateway's currently served ports and notes into
// rows without opening or closing listeners: a row that claims Allowed
// without a live listener stops claiming Allowed so clients never see an
// Open action that MintURL would reject. A nil gateway is treated as an
// empty served set.
func foldGatewayState(servers []devscan.DevServer, gateway *transport.PreviewGateway) []devscan.DevServer {
	var notes map[int]string
	var served map[int]struct{}
	if gateway != nil {
		notes = gateway.Notes()
		served = make(map[int]struct{}, len(servers))
		for _, port := range gateway.Ports() {
			served[port] = struct{}{}
		}
	}
	for i := range servers {
		if !servers[i].Allowed {
			continue
		}
		if _, ok := served[servers[i].Port]; ok {
			continue
		}
		servers[i].Allowed = false
		servers[i].Note = notes[servers[i].Port]
	}
	return servers
}

// targets is the preview set as the gateway wants it: every allowed row,
// with the scheme discovery found it speaking. The scheme travels the whole
// way rather than being re-derived, because the only thing that knows an
// https dev server is https is the probe that reached it.
func targets(servers []devscan.DevServer) []transport.PreviewTarget {
	out := make([]transport.PreviewTarget, 0, len(servers))
	for _, row := range servers {
		if !row.Allowed {
			continue
		}
		out = append(out, transport.PreviewTarget{Port: row.Port, Scheme: row.Scheme, Addr: row.Addr})
	}
	return out
}

// releaseListeners retires every listener the last pass bound.
//
// A halted enumerator or ending loop invalidates the discovery set. This
// releases its ports while preserving the gateway. Merely losing the remote
// readers uses ReleaseIdlePorts instead: an external browser's ticket or
// grant has an independent lifetime. Shutdown is Close, which retires the
// grants too.
//
// Nothing is built here. A gateway that was never constructed has no
// listeners to release, and building one to hand it an empty set would bind
// the transport server into a backend that served no preview.
func (s *Service) releaseListeners() {
	s.mu.Lock()
	gateway := s.gateway
	s.mu.Unlock()
	if gateway != nil {
		gateway.SetPorts(nil)
	}
}

// Gateway returns the service's one gateway, building it on first use. Nil
// until the transport server is wired and after Close; a nil gateway means
// the list is published with no listeners behind it rather than not
// published.
func (s *Service) Gateway() *transport.PreviewGateway {
	srv := s.deps.Server()
	if srv == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gateway == nil && !s.closed {
		s.gateway = transport.NewPreviewGateway(transport.PreviewGatewayConfig{
			// Every source reads its own state on every bind, so the list is
			// built once and never goes stale.
			Sources: s.deps.Sources(srv),
			// The same conjunction every other path consults, asked fresh
			// on every request: a session admits work only while its own
			// row and its device's row are both unrevoked.
			SessionLive: srv.SessionLive,
		})
	}
	return s.gateway
}

// Built reports whether a gateway or a file-preview manager is held, without
// building one. Shutdown asks so a backend that served no preview does not
// record a step it never took.
func (s *Service) Built() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gateway != nil || s.files != nil
}

// Close retires every preview listener and every grant it handed out, and
// refuses to build either again. A backend that restarted ends the previews
// it was serving.
func (s *Service) Close() error {
	s.mu.Lock()
	gateway, files := s.gateway, s.files
	s.gateway, s.files = nil, nil
	s.closed = true
	s.mu.Unlock()
	if gateway != nil {
		gateway.Close()
	}
	if files != nil {
		files.Close()
	}
	return nil
}

// ResetNetwork makes a sharing-policy change end the listeners it previously
// admitted. Disconnecting app sockets alone does not stop a browser preview,
// and a listener bound to a LAN address survives a main-mux rebind.
func (s *Service) ResetNetwork() {
	s.mu.Lock()
	gateway, files := s.gateway, s.files
	s.gateway = nil
	s.mu.Unlock()
	if gateway != nil {
		gateway.Close()
	}
	if files != nil {
		files.CloseNetwork()
	}
}

// PreviewHost is the authority a preview URL on this machine names, and it
// is the SOURCES that answer it: the same objects the gateway binds through,
// asked the same way. Deriving it separately is how the screen would come to
// show an address nothing is listening on.
//
// Empty means this backend has no address to share a preview on at all,
// which the client renders as its own sentence rather than as a broken link.
func (s *Service) PreviewHost() string {
	srv := s.deps.Server()
	if srv == nil {
		return ""
	}
	for _, source := range s.deps.Sources(srv) {
		if host := source.PreviewHost(); host != "" {
			return host
		}
	}
	return ""
}

// MintURL returns the URL that opens a thread's dev server for the session
// in ctx. The thread routes the call to this machine; it does not authorize
// it.
func (s *Service) MintURL(ctx context.Context, mode transport.PreviewMode, threadID string, port int, path string) (string, error) {
	if threadID == "" {
		return "", fmt.Errorf("a preview URL is minted for a thread; none was named")
	}
	gateway := s.Gateway()
	if gateway == nil {
		return "", fmt.Errorf("this backend is not serving previews")
	}
	// A port this backend holds itself has no listener, so the gateway
	// would refuse it anyway; what this adds is the sentence that says
	// which port it is and why, rather than the generic one for a port
	// nobody shared.
	if s.selfHeldPort(port) {
		return "", errors.New(selfPortSentence(port))
	}
	// The caller's own session is the principal. A call with no session is
	// the page on this machine, whose principal is the host presence
	// itself: an empty id, which the gateway reads as exactly that.
	return gateway.MintURL(mode, transport.SessionFromContext(ctx), port, path)
}

// MintFileURL opens an HTML file and its directory assets on a separate
// origin. The caller's authenticated session determines local versus remote
// access; neither a path nor a caller argument can choose a cleartext
// network bind.
func (s *Service) MintFileURL(ctx context.Context, mode transport.PreviewMode, path, workspacePath string) (string, error) {
	srv := s.deps.Server()
	if srv == nil {
		return "", errors.New("this computer is not serving previews")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", errors.New("this computer is shutting down")
	}
	if s.files == nil {
		s.files = filepreview.New(transport.PreviewGatewayConfig{
			Sources:     s.deps.Sources(srv),
			SessionLive: srv.SessionLive,
		})
	}
	files := s.files
	s.mu.Unlock()
	principal := transport.SessionFromContext(ctx)
	local := principal == "" || transport.CallerProofFromContext(ctx).HostPresent
	return files.Open(mode, path, workspacePath, principal, local)
}
