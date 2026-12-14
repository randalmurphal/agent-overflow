//go:build physicalpeer && !noremote && !providersmoke

package app

import (
	"bufio"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
)

var (
	physicalLocal = flag.String("physical.local", "", "this machine's private IPv4 address")
	physicalServe = flag.String("physical.serve", "", "accept only this peer IP")
	physicalJoin  = flag.String("physical.join", "", "join this peer IP:port")
)

// TestPhysicalPeer is built separately by scripts/physical-peer.sh. No
// environment variable, installed profile or saved pairing enables it.
func TestPhysicalPeer(t *testing.T) {
	if *physicalLocal == "" && *physicalServe == "" && *physicalJoin == "" {
		t.Skip("manual physical test")
	}
	if (*physicalServe == "") == (*physicalJoin == "") {
		t.Fatal("choose exactly one role")
	}
	local, err := netip.ParseAddr(*physicalLocal)
	if err != nil {
		t.Fatal(err)
	}
	var peer netip.Addr
	if *physicalJoin != "" {
		dest, err := netip.ParseAddrPort(*physicalJoin)
		if err != nil || dest.Port() == 0 {
			t.Fatal("join requires an IP and port")
		}
		peer = dest.Addr()
	} else {
		peer, err = netip.ParseAddr(*physicalServe)
		if err != nil {
			t.Fatal(err)
		}
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	if !physicalPairAllowed(local, peer, addrs) {
		t.Fatal("need distinct private IPv4 addresses on one directly connected subnet")
	}
	if *physicalServe != "" {
		host := servePhysicalPeer(t, local, peer)
		fmt.Println("Join", host.address)
		input := bufio.NewScanner(os.Stdin)
		fmt.Println("Enter the viewer's comparison number:")
		if !input.Scan() {
			t.Fatal("no comparison number", input.Err())
		}
		host.confirm(t, strings.TrimSpace(input.Text()))
		fmt.Println("Paired. Enter done after the viewer passes.")
		if !input.Scan() || strings.TrimSpace(input.Text()) != "done" {
			t.Fatal("viewer did not confirm completion", input.Err())
		}
		return
	}
	checkPhysicalPeer(t, local, *physicalJoin, func(code string) { fmt.Println("Comparison number:", code) })
}
