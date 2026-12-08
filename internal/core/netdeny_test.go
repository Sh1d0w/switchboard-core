package core

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"testing"
)

// The mesh listeners' networks are refused like the private ones, even a mesh that uses
// public-looking addresses.
func TestDenyNets(t *testing.T) {
	a := netip.MustParseAddr("44.31.7.9")
	if !publicAddr(a) {
		t.Skip("44.31.7.9 is a local network here")
	}
	DenyNets(func() []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix("44.31.7.0/24")} })
	defer DenyNets(func() []netip.Prefix { return nil })
	if publicAddr(a) {
		t.Error("a mesh network's address passed")
	}
	if !publicAddr(netip.MustParseAddr("44.31.8.9")) {
		t.Error("an address outside it was refused")
	}
}

// A private git host may be on the mesh, but never this computer: loopback, its own
// addresses (where the server listens), or a name for them; a failed lookup refuses when
// strict.
func TestNotTheServer(t *testing.T) {
	ctx := context.Background()
	own := ""
	if addrs, _ := net.InterfaceAddrs(); len(addrs) > 0 {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() {
				own = n.IP.String()
				break
			}
		}
	}
	cases := map[string]bool{"127.0.0.1": true, "127.0.0.1.": true, "[::1].": true, "[::1]": true, "0.0.0.0": true, "localhost": true, "localhost.": true,
		"10.255.255.77": false, "[fd00:77::1]": false}
	if own != "" {
		cases[own] = true
	}
	for host, bad := range cases {
		// (as this computer, not merely as a failed lookup)
		if got := strings.Contains(notTheServer(ctx, host, true, true), "(the server)"); got != bad {
			t.Errorf("%s: refused as this computer %v", host, got)
		}
	}
	if notTheServer(ctx, "no-such-host.invalid", true, true) == "" {
		t.Error("a failed lookup passed when strict")
	}
	if notTheServer(ctx, "no-such-host.invalid", true, false) != "" || notTheServer(ctx, "no-such-host.invalid", false, true) != "" {
		t.Error("a failed lookup refused when lenient, or looked up when static")
	}
}
