package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/listen"
)

// Golden: with today's flags (no listener flags, one -public-url or none) HostGuard and guard
// behave exactly as before the network modes, quirks included (any IP literal and any
// *.ts.net name pass; only the one base is an own origin).
var legacyHostCases = []struct {
	base, host string
	want       int
}{
	{"https://box.tail1234.ts.net", "127.0.0.1:7777", 200},
	{"https://box.tail1234.ts.net", "localhost", 200},
	{"https://box.tail1234.ts.net", "LOCALHOST:7777", 200},
	{"https://box.tail1234.ts.net", "[::1]:7777", 200},
	{"https://box.tail1234.ts.net", "box.tail1234.ts.net", 200},
	{"https://box.tail1234.ts.net", "BOX.tail1234.ts.net:443", 200},
	{"https://box.tail1234.ts.net", "other.tail9999.ts.net", 200},
	{"https://box.tail1234.ts.net", "100.101.102.103", 200},
	{"https://box.tail1234.ts.net", "8.8.8.8:80", 200},
	{"https://box.tail1234.ts.net", "[2001:db8::1]:80", 200},
	{"https://box.tail1234.ts.net", "evil.example.com", 421},
	{"https://box.tail1234.ts.net", "ts.net", 421},
	{"https://box.tail1234.ts.net", "box.tail1234.ts.net.evil.example", 421},
	{"https://box.tail1234.ts.net", "box", 421},
	{"https://box.tail1234.ts.net", "", 421},
	{"https://box.example.org", "box.example.org", 200},
	{"https://box.example.org", "box.tail1234.ts.net", 200},
	{"https://box.example.org", "example.org", 421},
	{"http://127.0.0.1:7777", "127.0.0.1:7777", 200},
	{"http://127.0.0.1:7777", "localhost:7777", 200},
	{"http://127.0.0.1:7777", "box.tail1234.ts.net", 200},
	{"http://127.0.0.1:7777", "attacker.test", 421},
	{"http://127.0.0.1:7777", "", 421},
}

func hostStatus(h http.Handler, host string, hdr map[string]string) int {
	req := httptest.NewRequest("GET", "/api/v1/health", nil)
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestHostGuardLegacyGolden(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	for _, c := range legacyHostCases {
		if got := hostStatus(HostGuard(ok, c.base), c.host, nil); got != c.want {
			t.Errorf("base %s, Host %q: %d, want %d", c.base, c.host, got, c.want)
		}
	}
	// X-Forwarded-* never count
	h := HostGuard(ok, "https://box.tail1234.ts.net")
	if got := hostStatus(h, "evil.example.com", map[string]string{"X-Forwarded-Host": "box.tail1234.ts.net", "X-Forwarded-For": "127.0.0.1"}); got != 421 {
		t.Errorf("X-Forwarded-Host counted: %d", got)
	}
}

var legacyGuardCases = []struct {
	method, origin, site string
	want                 int
}{
	{"POST", "", "", 200},
	{"POST", "https://box.tail1234.ts.net", "same-origin", 200},
	{"POST", "https://box.tail1234.ts.net/", "", 200},
	{"POST", "HTTPS://BOX.tail1234.ts.net", "", 200},
	{"POST", "", "same-origin", 200},
	{"POST", "", "none", 200},
	{"POST", "https://evil.example", "", 403},
	{"POST", "null", "", 403},
	{"POST", "http://127.0.0.1:7777", "", 403},
	{"POST", "http://localhost:7777", "", 403},
	{"POST", "https://other.tail1234.ts.net", "", 403},
	{"POST", "", "cross-site", 403},
	{"POST", "", "same-site", 403},
	{"POST", "https://box.tail1234.ts.net", "cross-site", 403},
	{"PUT", "https://evil.example", "", 403},
	{"PATCH", "null", "", 403},
	{"DELETE", "", "cross-site", 403},
	{"OPTIONS", "https://evil.example", "", 403},
	{"GET", "https://evil.example", "cross-site", 200},
	{"GET", "null", "", 200},
	{"HEAD", "", "cross-site", 200},
}

func guardStatus(h http.Handler, method, origin, site string) int {
	req := httptest.NewRequest(method, "/api/v1/projects", nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if site != "" {
		req.Header.Set("Sec-Fetch-Site", site)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestGuardLegacyGolden(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h := (&API{base: "https://box.tail1234.ts.net"}).guard(ok)
	for _, c := range legacyGuardCases {
		if got := guardStatus(h, c.method, c.origin, c.site); got != c.want {
			t.Errorf("%s Origin %q Sec-Fetch-Site %q: %d, want %d", c.method, c.origin, c.site, got, c.want)
		}
	}
	// no -public-url: the base is the loopback address, the only own origin
	h = (&API{base: "http://127.0.0.1:7777"}).guard(ok)
	for origin, want := range map[string]int{"http://127.0.0.1:7777": 200, "http://localhost:7777": 403, "null": 403} {
		if got := guardStatus(h, "POST", origin, ""); got != want {
			t.Errorf("loopback base, Origin %q: %d, want %d", origin, got, want)
		}
	}
}

type fakeMesh struct{ addrs []netip.AddrPort }

func (f *fakeMesh) Addrs() []netip.AddrPort { return f.addrs }
func (f *fakeMesh) Status() []listen.Status {
	return []listen.Status{{Interface: "wg0", Port: 7777, Addresses: []string{"10.8.0.1:7777"}, Sources: []string{"10.8.0.0/24"}, Up: true}}
}

// With the new flags only the listed hosts pass: no *.ts.net, no stray IPs, no rebound names.
func TestHostGuardStrict(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	mesh := &fakeMesh{addrs: []netip.AddrPort{netip.MustParseAddrPort("10.8.0.1:7777"), netip.MustParseAddrPort("[fd00:8::1]:7777")}}
	n := &Network{Kind: "wireguard", Loopback: "127.0.0.1:7777", PublicURLs: []string{"http://10.8.0.1:7777", "https://sb.mesh.example"}, Strict: true, Mesh: mesh}
	h := n.HostGuard(ok)
	for host, want := range map[string]int{
		"127.0.0.1:7777": 200, "localhost:7777": 200, "[::1]:7777": 200, "127.0.0.2": 200,
		"10.8.0.1:7777": 200, "[fd00:8::1]:7777": 200, "sb.mesh.example": 200, "SB.MESH.EXAMPLE:443": 200,
		"box.tail1234.ts.net": 421, // the Tailscale suffix is gone
		"10.8.0.2:7777":       421, // another IP: not this server's
		"100.101.102.103":     421,
		"8.8.8.8":             421,
		"[::ffff:10.8.0.1]":   200, // the same address, mapped
		"evil.example.com":    421, // DNS rebinding: a name pointed at the mesh IP
		"10.8.0.1.nip.io":     421,
		"":                    421,
	} {
		if got := hostStatus(h, host, nil); got != want {
			t.Errorf("Host %q: %d, want %d", host, got, want)
		}
	}
	if got := hostStatus(h, "evil.example.com", map[string]string{"X-Forwarded-Host": "sb.mesh.example", "X-Forwarded-For": "10.8.0.5", "Forwarded": "host=sb.mesh.example"}); got != 421 {
		t.Errorf("X-Forwarded-* counted: %d", got)
	}
	// the mesh listener went down: its address no longer passes
	mesh.addrs = nil
	if got := hostStatus(h, "[fd00:8::1]:7777", nil); got != 421 {
		t.Errorf("a down listener's address: %d", got)
	}
	// Local only (-network local): loopback only
	h = (&Network{Kind: "local", Loopback: "127.0.0.1:7777", Strict: true}).HostGuard(ok)
	for host, want := range map[string]int{"127.0.0.1:7777": 200, "localhost": 200, "192.168.1.5:7777": 421, "x.ts.net": 421} {
		if got := hostStatus(h, host, nil); got != want {
			t.Errorf("local, Host %q: %d, want %d", host, got, want)
		}
	}
}

// Writes are accepted from any of the server's own origins only.
func TestGuardStrictOrigins(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	n := &Network{Loopback: "127.0.0.1:7777", PublicURLs: []string{"https://sb.mesh.example", "http://10.8.0.1:7777"}, Strict: true,
		Mesh: &fakeMesh{addrs: []netip.AddrPort{netip.MustParseAddrPort("10.9.0.1:7777")}}}
	h := (&API{base: n.Primary(), net: n}).guard(ok)
	for origin, want := range map[string]int{
		"https://sb.mesh.example": 200, "http://10.8.0.1:7777": 200, "http://10.9.0.1:7777": 200, "https://sb.mesh.example/": 200,
		"null": 403, "https://evil.example": 403, "http://10.9.0.2:7777": 403, "https://box.tail1234.ts.net": 403,
		"http://sb.mesh.example": 403, "https://sb.mesh.example:8443": 403, "http://127.0.0.1:7777": 403,
	} {
		if got := guardStatus(h, "POST", origin, ""); got != want {
			t.Errorf("Origin %q: %d, want %d", origin, got, want)
		}
	}
	if got := guardStatus(h, "POST", "https://sb.mesh.example", "cross-site"); got != 403 {
		t.Errorf("cross-site from an own origin: %d", got)
	}
}

func TestNetworkSummary(t *testing.T) {
	for _, c := range []struct {
		n    Network
		kind string
		mach bool
	}{
		{Network{Loopback: "127.0.0.1:7777"}, "local", false},
		{Network{Loopback: "127.0.0.1:7777", PublicURLs: []string{"https://box.tail1234.ts.net"}}, "tailscale", true},
		{Network{Loopback: "127.0.0.1:7777", PublicURLs: []string{"http://127.0.0.1:7777"}}, "local", false},
		{Network{Loopback: "127.0.0.1:7777", PublicURLs: []string{"https://sb.example.org"}}, "proxy", true},
		{Network{Loopback: "127.0.0.1:7777", PublicURLs: []string{"http://10.8.0.1:7777"}, Mesh: &fakeMesh{}}, "mesh", true},
		{Network{Kind: "headscale", Loopback: "127.0.0.1:7777", PublicURLs: []string{"http://100.64.0.3:7777"}}, "headscale", true},
	} {
		s := c.n.Summary()
		if s["kind"] != c.kind || s["machines"] != c.mach || !slices.Contains(s["machine_os"].([]string), "darwin") {
			t.Errorf("%+v: %v", c.n, s)
		}
	}
	s := (&Network{Loopback: "127.0.0.1:7777", PublicURLs: []string{"http://10.8.0.1:7777"}, Mesh: &fakeMesh{}}).Summary()
	b, _ := json.Marshal(s)
	if !strings.Contains(string(b), `"interface":"wg0"`) || !strings.Contains(string(b), `"sources":["10.8.0.0/24"]`) {
		t.Errorf("summary: %s", b)
	}
}

// The install command allows plain http only to a mesh listener's own address.
func TestMachineInstallPlainOK(t *testing.T) {
	mesh := &fakeMesh{addrs: []netip.AddrPort{netip.MustParseAddrPort("10.8.0.1:7777")}}
	for _, c := range []struct {
		primary string
		mesh    MeshListeners
		want    bool
	}{
		{"http://10.8.0.1:7777", mesh, true},
		{"http://10.8.0.2:7777", mesh, false},
		{"http://box.wg:7777", mesh, false}, // a name could resolve anywhere
		{"https://10.8.0.1", mesh, false},   // https needs nothing
		{"http://10.8.0.1:7777", nil, false},
		{"https://box.tail1234.ts.net", nil, false},
	} {
		n := &Network{Loopback: "127.0.0.1:7777", PublicURLs: []string{c.primary}, Mesh: c.mesh}
		out := machineCreated(&API{base: n.Primary(), net: n}, nil, "sbm_x")
		inst := out["install"].(string)
		if out["plain_ok"] != c.want || strings.Contains(inst, "SB_PLAIN_OK=1") != c.want {
			t.Errorf("%s: %v", c.primary, out)
		}
		// plain http to a mesh address: fetched only through a mesh interface
		if _, ip := plainMeshIP(c.primary); ip != strings.Contains(inst, "ip route get") {
			t.Errorf("%s: route check %v", c.primary, inst)
		}
	}
	n0 := &Network{Loopback: "127.0.0.1:7777", PublicURLs: []string{"http://10.8.0.1:7777"}, Mesh: mesh}
	t.Logf("mesh install command: %s", machineCreated(&API{base: n0.Primary(), net: n0}, nil, "x")["install"])
	// today's command, unchanged
	n := &Network{PublicURLs: []string{"https://box.tail1234.ts.net"}}
	if got := machineCreated(&API{base: n.Primary(), net: n}, nil, "sbm_x")["install"]; got != "curl -fsSL https://box.tail1234.ts.net/machine/install.sh | sh -s -- https://box.tail1234.ts.net" {
		t.Errorf("install: %v", got)
	}
	// a release's own: from GitHub, for a computer that isn't on the network yet
	old := core.Build
	t.Cleanup(func() { core.Build = old })
	core.Build = "1.2.3"
	const from = "https://raw.githubusercontent.com/Sh1d0w/switchboard-core/v1.2.3/scripts/add-machine.sh"
	if got := machineCreated(&API{base: n.Primary(), net: n}, nil, "sbm_x")["install"]; got != "if command -v curl >/dev/null; then curl -fsSL "+from+"; else wget -nv -O- "+from+"; fi | sh -s -- 1.2.3 https://box.tail1234.ts.net" {
		t.Errorf("a release's install: %v", got)
	}
	if got := machineCreated(&API{base: n0.Primary(), net: n0}, nil, "sbm_x")["install"].(string); !strings.HasSuffix(got, " | sh -s -- 1.2.3 --plain-ok "+n0.Primary()) {
		t.Errorf("a release's install over a mesh: %v", got)
	}
	own := &Network{Kind: "tailscale", PublicURLs: []string{"https://sb.example.com"}}
	if got := machineCreated(&API{base: own.Primary(), net: own}, nil, "sbm_x")["install"].(string); !strings.HasSuffix(got, " | sh -s -- 1.2.3 --network=tailscale https://sb.example.com") {
		t.Errorf("a tailnet server with a domain of its own: %v", got)
	}
}

// The install command, the machine installer and setup-host.sh carry the same mesh check.
func TestMeshCheckShared(t *testing.T) {
	for _, f := range []string{"assets/install-machine.sh", "../setup/setup-host.sh"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "\n"+meshCheckSh+"\n") {
			t.Errorf("%s doesn't carry meshCheckSh as it is", f)
		}
	}
}
