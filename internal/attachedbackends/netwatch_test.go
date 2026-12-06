//go:build !noremote

package attachedbackends

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"tailscale.com/net/netmon"
	"tailscale.com/types/logger"
	"tailscale.com/util/eventbus"
)

// TestShouldNotifyNetworkDelta exercises the netmon ChangeDelta filter against
// real netmon.NewChangeDelta values, including wall-clock sleep jumps and
// interface/IP transitions.
func TestShouldNotifyNetworkDelta(t *testing.T) {
	baseState := func(defIf string, ip string) *netmon.State {
		return &netmon.State{
			DefaultRouteInterface: defIf,
			Interface: map[string]netmon.Interface{
				defIf: {Interface: &net.Interface{
					Name:  defIf,
					Flags: net.FlagUp | net.FlagBroadcast | net.FlagMulticast | net.FlagRunning,
				}},
			},
			InterfaceIPs: map[string][]netip.Prefix{
				defIf: {netip.MustParsePrefix(ip)},
			},
			HaveV4: true,
		}
	}

	if shouldNotifyNetworkDelta(nil) {
		t.Fatal("nil delta returned true")
	}

	initial, err := netmon.NewChangeDelta(nil, baseState("en0", "192.168.1.10/24"), 0, false)
	if err != nil {
		t.Fatalf("NewChangeDelta(initial): %v", err)
	}
	if shouldNotifyNetworkDelta(initial) {
		t.Fatal("initial state delta returned true, want false")
	}

	same, err := netmon.NewChangeDelta(baseState("en0", "192.168.1.10/24"), baseState("en0", "192.168.1.10/24"), 0, false)
	if err != nil {
		t.Fatalf("NewChangeDelta(same): %v", err)
	}
	if shouldNotifyNetworkDelta(same) {
		t.Fatal("unchanged state with no time jump returned true, want false")
	}

	slept, err := netmon.NewChangeDelta(baseState("en0", "192.168.1.10/24"), baseState("en0", "192.168.1.10/24"), 45*time.Second, false)
	if err != nil {
		t.Fatalf("NewChangeDelta(slept): %v", err)
	}
	if !slept.TimeJumped() {
		t.Fatal("expected TimeJumped() == true for 45s jump")
	}
	if !shouldNotifyNetworkDelta(slept) {
		t.Fatal("sleep time-jump delta returned false, want true")
	}

	ifChanged, err := netmon.NewChangeDelta(baseState("en0", "192.168.1.10/24"), baseState("en1", "192.168.1.10/24"), 0, false)
	if err != nil {
		t.Fatalf("NewChangeDelta(default-if): %v", err)
	}
	if !shouldNotifyNetworkDelta(ifChanged) {
		t.Fatal("default interface change delta returned false, want true")
	}

	ipChanged, err := netmon.NewChangeDelta(baseState("en0", "192.168.1.10/24"), baseState("en0", "10.0.0.5/24"), 0, false)
	if err != nil {
		t.Fatalf("NewChangeDelta(ip-change): %v", err)
	}
	if !shouldNotifyNetworkDelta(ipChanged) {
		t.Fatal("interface IP change delta returned false, want true")
	}
}

// TestNetmonInitializesOnHost verifies that tailscale.com/net/netmon initializes
// and closes cleanly on this OS rather than falling back to the clock ticker.
func TestNetmonInitializesOnHost(t *testing.T) {
	bus := eventbus.New()
	defer bus.Close()
	mon, err := netmon.New(bus, logger.Discard)
	if err != nil {
		t.Fatalf("netmon.New failed on host: %v", err)
	}
	mon.Start()
	if err := mon.Close(); err != nil {
		t.Fatalf("netmon.Close: %v", err)
	}
}
