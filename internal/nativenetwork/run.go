package nativenetwork

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"slices"
	"strconv"
	"time"

	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/nearby"
)

type Bridge interface {
	GetNativeNetworkConfig(context.Context) (Config, error)
	ReportNativeNetworkState(context.Context, State) error
}

// Run binds only while the authenticated backend explicitly enables LAN access.
// Configuration, errors and scan results use the existing owner RPC connection.
// A lost bridge closes the relay before its next bounded retry. A build
// without remote access never binds and never polls.
func Run(ctx context.Context, bridge Bridge) {
	runWithInterval(ctx, bridge, 3*time.Second)
}

func runWithInterval(ctx context.Context, bridge Bridge, interval time.Duration) {
	runWithDeps(ctx, bridge, interval, LANAddresses)
}

func runWithDeps(ctx context.Context, bridge Bridge, interval time.Duration, lanAddresses func() ([]string, error)) {
	if !buildvariant.RemoteAccess {
		return
	}
	host := hostNetwork{lanAddresses: lanAddresses}
	defer host.closeLogged()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var reported bool
	var lastReported State
	for {
		config, err := bridge.GetNativeNetworkConfig(ctx)
		if err != nil {
			host.closeLogged()
			reported = false
		} else {
			state := host.reconcile(ctx, config)
			if !reported || !statesEqual(state, lastReported) {
				if err := bridge.ReportNativeNetworkState(ctx, state); err != nil {
					host.closeLogged()
					reported = false
				} else {
					reported = true
					lastReported = cloneState(state)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func statesEqual(a, b State) bool {
	return a.Generation == b.Generation &&
		a.ScanID == b.ScanID &&
		a.Error == b.Error &&
		slices.Equal(a.Addresses, b.Addresses) &&
		slices.Equal(a.Nearby, b.Nearby)
}

func cloneState(s State) State {
	s.Addresses = slices.Clone(s.Addresses)
	s.Nearby = slices.Clone(s.Nearby)
	return s
}

type hostNetwork struct {
	lanAddresses func() ([]string, error)
	relay        *Relay
	advertiser   *nearby.Server
	config       Config
	interfaces   []string
	state        State
}

// close releases the listener set and returns its close failures.
func (h *hostNetwork) close() error {
	var failures []error
	if h.advertiser != nil {
		failures = append(failures, h.advertiser.Close())
		h.advertiser = nil
	}
	if h.relay != nil {
		failures = append(failures, h.relay.Close())
		h.relay = nil
	}
	h.interfaces = nil
	h.config = Config{}
	h.state = State{}
	return errors.Join(failures...)
}

// closeLogged closes the listener set when no report follows to carry a
// close failure: the bridge is gone or the loop is ending.
func (h *hostNetwork) closeLogged() {
	if err := h.close(); err != nil {
		log.Printf("nativenetwork: close listeners: %v", err)
	}
}
func (h *hostNetwork) reconcile(ctx context.Context, config Config) State {
	var interfaces []string
	var err error
	if config.Enabled {
		readAddrs := h.lanAddresses
		if readAddrs == nil {
			readAddrs = LANAddresses
		}
		interfaces, err = readAddrs()
		if err != nil {
			err = errors.Join(err, h.close())
			return State{Error: err.Error(), ScanID: config.ScanID, Generation: config.Generation}
		}
	}
	changed := config.Generation != h.config.Generation || config.Enabled != h.config.Enabled || config.Target != h.config.Target || !slices.Equal(interfaces, h.interfaces)
	var failures []error
	if changed {
		if err := h.close(); err != nil {
			failures = append(failures, err)
		}
	}
	h.interfaces = interfaces
	if config.Enabled {
		target, err := url.Parse(config.Target)
		if err != nil {
			failures = append(failures, err)
		} else if _, _, err := relayTarget(config.Target); err != nil {
			failures = append(failures, err)
		} else if slices.Contains(interfaces, target.Hostname()) {
			// WSL mirrored mode already shares this Windows interface. Binding a
			// second listener at the same endpoint would compete with the backend.
			h.state.Addresses = []string{config.Target}
		} else {
			if h.relay == nil {
				h.relay, err = StartRelay(ctx, config.Target, interfaces)
			}
			if err != nil {
				failures = append(failures, err)
			} else {
				h.state.Addresses = h.relay.Addresses()
				if err := h.relay.Err(); err != nil {
					failures = append(failures, err)
				}
			}
		}
	}
	advertisementChanged := changed || config.PairingOpen != h.config.PairingOpen || config.Name != h.config.Name || config.BackendID != h.config.BackendID
	if advertisementChanged && h.advertiser != nil {
		if err := h.advertiser.Close(); err != nil {
			failures = append(failures, fmt.Errorf("close nearby discovery: %w", err))
		}
		h.advertiser = nil
	}
	if config.Enabled && config.PairingOpen && len(h.state.Addresses) > 0 && h.advertiser == nil {
		addresses := make([]string, 0, len(h.state.Addresses))
		port := 0
		for _, address := range h.state.Addresses {
			u, _ := url.Parse(address)
			addresses = append(addresses, u.Hostname())
			port, _ = strconv.Atoi(u.Port())
		}
		h.advertiser, err = nearby.Start(nearby.Advertisement{BackendID: config.BackendID, Name: func() string { return config.Name }, Port: port, Addresses: addresses})
		if err != nil {
			failures = append(failures, fmt.Errorf("nearby discovery unavailable: %v", err))
		}
	}
	if config.ScanID != 0 && config.ScanID != h.state.ScanID {
		h.state.Nearby, err = nearby.Discover(ctx)
		h.state.ScanID = config.ScanID
		if err != nil {
			failures = append(failures, err)
		}
	}
	h.config = config
	h.state.Generation = config.Generation
	h.state.Error = ""
	if err := errors.Join(failures...); err != nil {
		h.state.Error = err.Error()
	}
	return h.state
}
