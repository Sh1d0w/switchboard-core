package listen

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func pfx(ss ...string) []netip.Prefix {
	var out []netip.Prefix
	for _, s := range ss {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// a computer with a LAN card, Docker, and several meshes
func testSystem() System {
	return System{
		Ifaces: []Iface{
			{Name: "lo", Index: 1, Loopback: true, Prefixes: pfx("127.0.0.1/8", "::1/128")},
			{Name: "eth0", Index: 2, Physical: true, Prefixes: pfx("192.168.1.5/24", "fe80::1/64")},
			{Name: "docker0", Index: 3, Bridge: true, Prefixes: pfx("172.17.0.1/16")},
			{Name: "veth12ab", Index: 4, BridgePort: true},
			{Name: "wg0", Index: 5, Kind: "wireguard", Prefixes: pfx("10.8.0.1/24")},
			{Name: "tailscale0", Index: 6, Kind: "tun", Prefixes: pfx("100.101.102.103/32", "fd7a:115c:a1e0::1/128", "fe80::2/64")},
			{Name: "ztabc", Index: 7, Kind: "tun", Tap: true, Prefixes: pfx("10.147.17.4/24")},
			{Name: "pub0", Index: 8, Kind: "wireguard", Prefixes: pfx("10.9.0.1/24", "203.0.113.7/24")},
			{Name: "gw0", Index: 9, Kind: "wireguard", Prefixes: pfx("10.66.0.2/32")},
			{Name: "def1", Index: 10, Kind: "tun", Prefixes: pfx("10.70.0.2/24")},
			{Name: "zt-br", Index: 11, Kind: "tun", BridgePort: true, Prefixes: pfx("10.147.18.4/24")},
			{Name: "dummy0", Index: 12, Prefixes: pfx("10.1.1.1/24")},
			{Name: "wg-empty", Index: 13, Kind: "wireguard"},
			{Name: "wg6", Index: 14, Kind: "wireguard", Prefixes: pfx("2001:db8:1::1/64")},
			{Name: "wgll", Index: 15, Kind: "wireguard", Prefixes: pfx("fe80::5/64")},
			{Name: "usbtun", Index: 16, Kind: "tun", Physical: true, Prefixes: pfx("10.2.2.2/24")},
		},
		Routes: map[int][]netip.Prefix{
			2:  pfx("0.0.0.0/0", "192.168.1.0/24", "::/0"),
			5:  pfx("10.8.0.0/24"),
			6:  pfx("100.64.0.0/10", "fd7a:115c:a1e0::/48", "fe80::/64", "ff00::/8"),
			9:  pfx("0.0.0.0/0"), // wg-quick with AllowedIPs 0.0.0.0/0 (its own table)
			10: pfx("0.0.0.0/1", "128.0.0.0/1"),
		},
	}
}

func TestCheckInterfaces(t *testing.T) {
	sys := testSystem()
	for name, want := range map[string]string{
		"wg0":        "",
		"tailscale0": "",
		"ztabc":      "tap device",
		"lo":         "loopback",
		"eth0":       "isn't a mesh",
		"docker0":    "bridge or a container",
		"veth12ab":   "bridge or a container",
		"docker1":    "not there",
		"pub0":       "public address (203.0.113.7)",
		"gw0":        "default route",
		"def1":       "routes internet addresses (0.0.0.0/1)",
		"zt-br":      "bridge or a container",
		"dummy0":     "isn't a mesh",
		"wg-empty":   "not there",
		"wg6":        "public address (2001:db8:1::1)",
		"wgll":       "not there",
		"usbtun":     "isn't a mesh",
		"nope":       "not there",
	} {
		_, err := Check(sys, name, false)
		switch {
		case want == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: %v, want %q", name, err, want)
		}
	}
	// a tap (ZeroTier) only when allowed
	if _, err := Check(sys, "ztabc", true); err != nil {
		t.Errorf("ztabc with -allow-tap: %v", err)
	}
	// a route nobody can attribute makes every interface unsafe
	sys.OpaqueRoutes = true
	if _, err := Check(sys, "wg0", false); err == nil || errors.Is(err, ErrAbsent) {
		t.Errorf("opaque routes: %v", err)
	}
}

func TestBindAddrsAndSources(t *testing.T) {
	sys := testSystem()
	ts, _ := Check(sys, "tailscale0", false)
	if got := BindAddrs(ts); len(got) != 2 || got[0].String() != "100.101.102.103" || got[1].String() != "fd7a:115c:a1e0::1" {
		t.Errorf("bind addrs (no link-local): %v", got)
	}
	// a /32 tailnet address: only itself, unless -allow-cidr widens it
	if got := Sources(ts, nil); len(got) != 2 || got[0].String() != "100.101.102.103/32" {
		t.Errorf("sources: %v", got)
	}
	wg, _ := Check(sys, "wg0", false)
	if got := Sources(wg, pfx("10.9.9.0/24")); len(got) != 2 || got[0].String() != "10.8.0.0/24" || got[1].String() != "10.9.9.0/24" {
		t.Errorf("sources: %v", got)
	}
}

func TestParseAllow(t *testing.T) {
	for s, ok := range map[string]bool{
		"10.8.0.0/24": true, "100.64.0.0/10": true, "fd7a:115c:a1e0::/48": true, "192.168.50.0/24": true, "172.20.0.0/16": true,
		"0.0.0.0/0": false, "::/0": false, "10.0.0.0/7": false, "8.8.8.0/24": false, "100.0.0.0/8": false,
		"2001:db8::/32": false, "fe80::/10": false, "127.0.0.0/8": false, "::ffff:10.0.0.0/104": false, "10.8.0.1": false, "x": false,
	} {
		if _, err := ParseAllow(s); (err == nil) != ok {
			t.Errorf("ParseAllow(%q): %v", s, err)
		}
	}
	if p, _ := ParseAllow("10.8.0.7/24"); p.String() != "10.8.0.0/24" {
		t.Errorf("not masked: %v", p)
	}
}

func TestCheckAllow(t *testing.T) {
	sys := testSystem()
	mesh := []string{"wg0", "tailscale0"}
	if err := CheckAllow(sys, pfx("100.64.0.0/10", "fd7a:115c:a1e0::/48", "10.8.0.0/16"), mesh); err != nil {
		t.Errorf("tailnet ranges: %v", err)
	}
	// Docker's network and the LAN never pass as sources
	for _, a := range []string{"172.16.0.0/12", "172.17.5.0/24", "192.168.0.0/16", "10.1.0.0/16"} {
		if err := CheckAllow(sys, pfx(a), mesh); err == nil {
			t.Errorf("%s overlaps docker0, eth0 or dummy0 but passed", a)
		}
	}
}

func TestParseSpec(t *testing.T) {
	for s, want := range map[string]string{"wg0": "wg0:7777", "wg0:8080": "wg0:8080", "zt-abc.1:1": "zt-abc.1:1"} {
		sp, err := ParseSpec(s, 7777)
		if err != nil || sp.Iface+":"+itoa(sp.Port) != want {
			t.Errorf("ParseSpec(%q) = %v %v", s, sp, err)
		}
	}
	for _, s := range []string{"", ":7777", "wg0:0", "wg0:70000", "wg0:x", "a/b", "../x", "0123456789abcdef", "wg 0", "-x"} {
		if sp, err := ParseSpec(s, 7777); err == nil {
			t.Errorf("ParseSpec(%q) = %v, want an error", s, sp)
		}
	}
}

func itoa(n int) string {
	return netip.AddrPortFrom(netip.IPv4Unspecified(), uint16(n)).String()[len("0.0.0.0:"):]
}

// Plain http to the server goes only through a mesh interface that passes Check: never out of
// a LAN that uses the same range (the mesh being down), nor through a full-tunnel VPN.
func TestRouteIface(t *testing.T) {
	sys := testSystem()
	ip := netip.MustParseAddr("10.8.0.1")
	if ifc, err := routeIface(sys, ip, 5); err != nil || ifc.Name != "wg0" {
		t.Errorf("through wg0: %v %v", ifc.Name, err)
	}
	if ifc, err := routeIface(sys, netip.MustParseAddr("10.147.17.1"), 7); err != nil || ifc.Name != "ztabc" {
		t.Errorf("through ZeroTier's tap: %v %v", ifc.Name, err)
	}
	for idx, want := range map[int]string{
		2:  "not a mesh",     // the mesh is down: the LAN (same range) would take it
		3:  "not a mesh",     // docker0
		9:  "default route",  // a full-tunnel VPN
		12: "not a mesh",     // a dummy
		13: "has no address", // a WireGuard device with no address
		99: "went away",      // gone
	} {
		if _, err := routeIface(sys, ip, idx); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("through %d: %v, want %q", idx, err, want)
		}
	}
}
