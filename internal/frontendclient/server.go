// Package frontendclient hosts a desktop frontend with no execution backend.
// Pairings and presentation services are local; every execution computer is an
// ordinary attached transport. Boot never waits for a remote computer.
package frontendclient

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"runtime"
	"sync"
	"time"

	"agent-overflow/internal/appidentity"
	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/downloads"
	"agent-overflow/internal/transport"
)

type Config struct {
	DeviceName                                                *appidentity.DeviceName
	Profiles, ConfigDir, ClientID, ComputerID, Label, Version string
	Assets                                                    fs.FS
	Port                                                      int
	EphemeralPortFallback                                     bool
	SetWindowBackground                                       func(uint8, uint8, uint8) error
	ConfigureUpdater                                          func(*appupdate.Service)
	// ActivationProbe is the pending-pairing confirmation poll. Zero keeps
	// the product interval; only the end-to-end fixture shortens it.
	ActivationProbe time.Duration
	// LoopbackOnly turns off multicast discovery of nearby computers
	// (attachedbackends.DisableLANDiscovery). Only the end-to-end fixture
	// sets it, from network.IsolatedReach.
	LoopbackOnly bool
	// SSHConfigHome and SSHConfigIsolated mirror App's sshSetup config so
	// tests and fixtures can supply a deterministic home or empty list
	// rather than hitting UserHome's testing guard.
	SSHConfigHome     string
	SSHConfigIsolated bool
}

type Server struct {
	transport *transport.Server
	service   *service
	decorate  func(string) string
	stopOnce  sync.Once
}

func Serve(cfg Config) (*Server, error) {
	if cfg.Assets == nil || cfg.ConfigDir == "" {
		return nil, errors.New("frontend client: assets and a local configuration directory are required")
	}
	if cfg.DeviceName == nil {
		cfg.DeviceName = appidentity.NewDeviceName(cfg.ConfigDir)
	}
	computers, err := attachedbackends.New(cfg.Profiles, cfg.Label, runtime.GOOS)
	if err != nil {
		return nil, err
	}
	computers.SetLabelGetter(cfg.DeviceName.Get)
	computers.SetActivationProbe(cfg.ActivationProbe)
	if cfg.LoopbackOnly {
		computers.DisableLANDiscovery()
	}
	bus := transport.NewEventBus(64)
	// The frontend's lifetime root: Serve is the process entry the desktop
	// launcher calls, and Shutdown cancels it.
	ctx, cancel := context.WithCancel(context.Background())
	services, err := newService(ctx, cancel, cfg, computers, bus)
	if err != nil {
		cancel()
		computers.Close()
		bus.Close()
		return nil, err
	}
	if !cfg.LoopbackOnly {
		computers.StartNetworkWatch()
	}
	dispatcher := transport.NewDispatcher()
	// These are the existing App wire methods, backed by the same small
	// package services. No App, database, provider process or local project is
	// constructed. Unregistered execution methods fail at the dispatcher.
	if _, err := dispatcher.Register(services, transport.RegisterOptions{
		Package: "main", TypeName: "App", AllowList: transport.NewMethodAllowList(),
	}); err != nil {
		services.close()
		return nil, err
	}
	decorate := func(base string) string {
		u, err := url.Parse(base)
		if err != nil {
			return base
		}
		q := u.Query()
		q.Set("mode", "frontend")
		q.Set("cid", cfg.ClientID)
		if cfg.ComputerID != "" {
			q.Set("computer", cfg.ComputerID)
		}
		u.RawQuery = q.Encode()
		return u.String()
	}
	server, err := transport.New(transport.Config{
		BindAddr: "127.0.0.1", Port: cfg.Port, EphemeralPortFallback: cfg.EphemeralPortFallback,
		Dispatcher: dispatcher, EventBus: bus, Version: cfg.Version,
		AssetHandler: http.FileServerFS(cfg.Assets), AttachedBackends: computers,
		DecoratePageURL: decorate,
		SaveDownload:    downloads.Destination{ConfigDir: cfg.ConfigDir, Isolated: cfg.LoopbackOnly}.Save,
	})
	if err != nil {
		services.close()
		return nil, err
	}
	services.transport = server
	if err := server.Start(); err != nil {
		services.close()
		return nil, err
	}
	computers.StartOwnDevices(ctx, computers.FrontendOwnDeviceHooks())
	return &Server{transport: server, service: services, decorate: decorate}, nil
}

func (s *Server) AppURL() string                  { return s.decorate(s.transport.WebviewPageURL()) }
func (s *Server) Addr() string                    { return s.transport.Addr() }
func (s *Server) MintPageTicket() (string, error) { return s.transport.MintPageTicket() }
func (s *Server) Shutdown(ctx context.Context) error {
	// Cancel owned jobs before joining transport calls that may await them.
	s.stopOnce.Do(s.service.close)
	return s.transport.Shutdown(ctx)
}
