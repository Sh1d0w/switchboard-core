package api

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/listen"
	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// Network is how the server is reached, from its flags: the loopback address, its public URLs
// (the first is the primary one: machines' install command, GitHub, whoami) and, while they're
// up, the mesh listeners' addresses.
type Network struct {
	Kind       string   // -network, or "" to infer it
	Loopback   string   // -addr, e.g. 127.0.0.1:7777
	PublicURLs []string // -public-url, in order; none: http://<Loopback>
	// Strict: a network flag of the new kind was given (-listen-iface, -allow-cidr, -network,
	// a second -public-url). Then only the hosts listed are answered; without it, as before,
	// also any IP address and any *.ts.net name.
	Strict bool
	Mesh   MeshListeners // nil without -listen-iface
}

// MeshListeners: the mesh interface listeners (listen.Mesh) as they are now.
type MeshListeners interface {
	Addrs() []netip.AddrPort
	Status() []listen.Status
}

// Primary is the base URL other devices and machines use.
func (n *Network) Primary() string {
	if len(n.PublicURLs) > 0 {
		return n.PublicURLs[0]
	}
	return "http://" + n.Loopback
}

func (n *Network) urls() []string {
	if len(n.PublicURLs) > 0 {
		return n.PublicURLs
	}
	return []string{n.Primary()}
}

func (n *Network) meshAddrs() []netip.AddrPort {
	if n.Mesh == nil {
		return nil
	}
	return n.Mesh.Addrs()
}

// hostAllowed: the Host header names this server. (An IP address can't be rebound to it;
// names are what DNS rebinding uses.)
func (n *Network) hostAllowed(hostport string) bool {
	host := strings.ToLower(hostport)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	for _, u := range n.urls() {
		if p, err := url.Parse(u); err == nil && strings.ToLower(p.Hostname()) == host {
			return true
		}
	}
	if !n.Strict { // as before the network modes
		return net.ParseIP(host) != nil || strings.HasSuffix(host, ".ts.net")
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	if a = a.Unmap(); a.IsLoopback() {
		return true
	}
	for _, ap := range n.meshAddrs() {
		if ap.Addr() == a {
			return true
		}
	}
	return false
}

// ownOrigin: a page of this server's (by one of its URLs, or a mesh listener's address).
func (n *Network) ownOrigin(o string) bool {
	o = strings.TrimRight(o, "/")
	for _, u := range n.urls() {
		if strings.EqualFold(o, u) {
			return true
		}
	}
	if n.Strict {
		for _, ap := range n.meshAddrs() {
			if strings.EqualFold(o, "http://"+ap.String()) {
				return true
			}
		}
	}
	return false
}

// HostGuard answers only requests addressed to this server: by a loopback name, a public URL's
// host, or a listener's address (and, with today's flags, any IP or Tailscale name: tailscale
// serve). A web page that points its own domain at the server (DNS rebinding) gets nothing,
// not even the routes that need no token. X-Forwarded-* headers never count.
//
// Its refusal carries the Switchboard-Api header too (next, inside apiLevels, sets it on every
// other answer), and stays a 421 whatever level the request says it speaks.
func (n *Network) HostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !n.hostAllowed(r.Host) {
			w.Header().Set(APIRangeHeader, apiRange())
			http.Error(w, "unknown host", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// HostGuard with today's flags: one base URL.
func HostGuard(next http.Handler, publicURL string) http.Handler {
	return (&Network{PublicURLs: []string{publicURL}}).HostGuard(next)
}

// Summary is the read-only network part of whoami (Settings → Server shows it).
func (n *Network) Summary() map[string]any {
	kind := n.Kind
	primary := n.Primary()
	host := ""
	if u, err := url.Parse(primary); err == nil {
		host = strings.ToLower(u.Hostname())
	}
	if kind == "" {
		switch {
		case n.Mesh != nil:
			kind = "mesh"
		case len(n.PublicURLs) == 0:
			kind = "local"
		case strings.HasSuffix(host, ".ts.net"):
			kind = "tailscale"
		case loopbackHost(host):
			kind = "local"
		default:
			kind = "proxy"
		}
	}
	listeners := []any{map[string]any{"kind": "loopback", "addresses": []string{n.Loopback}, "up": true}}
	if n.Mesh != nil {
		for _, s := range n.Mesh.Status() {
			listeners = append(listeners, map[string]any{"kind": "interface", "interface": s.Interface, "port": s.Port,
				"addresses": s.Addresses, "sources": s.Sources, "up": s.Up, "error": s.Error})
		}
	}
	return map[string]any{"kind": kind, "primary": primary, "urls": n.urls(), "listeners": listeners,
		"machines":   !loopbackHost(host), // machines can join on another computer's address only
		"machine_os": []string{"linux", "darwin"}}
}

func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	a, err := netip.ParseAddr(h)
	return err == nil && a.Unmap().IsLoopback()
}

// plainOK: machines may join over plain http, because the primary URL is a mesh listener's
// address (the mesh encrypts it). Only an IP address counts: a name could resolve elsewhere.
func (n *Network) plainOK() bool {
	u, err := url.Parse(n.Primary())
	if err != nil || u.Scheme != "http" {
		return false
	}
	a, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return false
	}
	for _, ap := range n.meshAddrs() {
		if ap.Addr() == a.Unmap() {
			return true
		}
	}
	return false
}

// ownOrigin: guard's test for a page of the server's own (with no Network, as in older tests:
// the base URL only).
func (a *API) ownOrigin(o string) bool {
	if a.net == nil {
		return strings.EqualFold(strings.TrimRight(o, "/"), a.base)
	}
	return a.net.ownOrigin(o)
}

// meshCheckSh defines sbmesh <ip>: the interface the route to ip goes out of, when it passes
// the server's own interface check (internal/listen/check.go) in POSIX shell: a WireGuard or
// tun/tap device, not hardware, a bridge or a bridge port, with no address and no route (in
// any table) outside the private, CGNAT and unique-local ranges, and no nexthop-object routes
// on the computer. On a Mac every mesh is a utun device; scoped routes (flag I) are left out, as
// every utun has a default one. The machine installer and setup-host.sh carry the same line (a test checks).
const meshCheckSh = `sbmesh() { r='10(\.[0-9.]+)?(/([89]|[12][0-9]|3[0-2]))?|172\.(1[6-9]|2[0-9]|3[01])(\.[0-9.]+)?(/(1[2-9]|2[0-9]|3[0-2]))?|192\.168(\.[0-9.]+)?(/(1[6-9]|2[0-9]|3[0-2]))?|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])(\.[0-9.]+)?(/(1[0-9]|2[0-9]|3[0-2]))?|169\.254(\.[0-9.]+)?(/(1[6-9]|2[0-9]|3[0-2]))?|2(2[4-9]|3[0-9])(\.[0-9.]+)?(/([4-9]|[12][0-9]|3[0-2]))?|f[cd][0-9a-f]*:[0-9a-f:]*(/([7-9]|[1-9][0-9]|1[01][0-9]|12[0-8]))?|fe[89ab][0-9a-f]*:[0-9a-f:]*(/(1[0-9]|[2-9][0-9]|1[01][0-9]|12[0-8]))?|ff[0-9a-f]*:[0-9a-f:]*(/([89]|[1-9][0-9]|1[01][0-9]|12[0-8]))?'; a='(10\.|172\.(1[6-9]|2[0-9]|3[01])\.|192\.168\.|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.|169\.254\.)[0-9.]+|(f[cd]|fe[89ab])[0-9a-f]*:[0-9a-f:]*'; if [ "$(uname -s)" = Darwin ]; then f=; case "$1" in *:*) f=-inet6 ;; esac; d=$(route -n get $f "$1" 2>/dev/null | sed -n 's/^ *interface: *//p'); case "$d" in utun[0-9]*) ;; *) return 1 ;; esac; t=$(netstat -rn 2>/dev/null | awk -v d="$d" '$4 == d && $3 !~ /I/ { sub(/%[^\/]*/, "", $1); print $1 }'); [ -n "$t" ] || return 1; printf '%s\n' "$t" | grep -qvE "^($r)\$" && return 1; m=$(ifconfig "$d" 2>/dev/null | sed -n 's/^[[:space:]]*inet6* \([^ %]*\).*/\1/p'); else d=$(ip route get "$1" 2>/dev/null | sed -n 's/.* dev \([^ ]*\).*/\1/p;q'); case "$d" in ""|[!A-Za-z0-9]*|*[!A-Za-z0-9_.-]*|docker*|br-*|veth*|virbr*|cni*|podman*|flannel*|cali*|kube*|vnet*|lxc*|lxd*) return 1 ;; esac; s=/sys/class/net/$d; e=$(printf '%s' "$d" | sed 's/[.]/\\./g'); [ -d "$s" ] && [ ! -e "$s/device" ] && [ ! -e "$s/bridge" ] && [ ! -e "$s/brport" ] && { [ -e "$s/tun_flags" ] || grep -qx DEVTYPE=wireguard "$s/uevent" 2>/dev/null; } || return 1; t=$({ ip -o route show table all && ip -o -6 route show table all; } 2>/dev/null) || return 1; u=$(printf '%s\n' "$t" | grep -vE '^(local|broadcast|multicast|anycast|unreachable|prohibit|blackhole|throw|nat) '); printf '%s\n' "$u" | grep -qE " dev $e( |\$)" || return 1; printf '%s\n' "$t" | grep -q nhid && return 1; printf '%s\n' "$u" | grep -qv ' dev ' && return 1; printf '%s\n' "$u" | grep -E " dev $e( |\$)" | grep -qvE "^($r)( |\$)" && return 1; m=$(ip -o addr show dev "$d" 2>/dev/null | sed -n 's/.* inet6* \([^/ ]*\).*/\1/p'); fi; printf '%s\n' "$m" | grep -qvE "^($a)\$" && return 1; printf '%s\n' "$m" | grep -qvE '^(169\.254\.|fe[89ab])' || return 1; printf '%s\n' "$d"; }`

// addMachineURL is this release's scripts/add-machine.sh, "" for a build that has none.
func addMachineURL() string {
	if !release.IsRelease(core.Build) {
		return ""
	}
	return "https://raw.githubusercontent.com/" + release.Repo + "/v" + core.Build + "/scripts/add-machine.sh"
}

// machineCreated: what POST /machines answers. A release's install command starts from GitHub,
// not from here: a new computer reaches this server only once the setup has put it on the
// network (and setup-host.sh checks the route to a mesh address then). A development build's
// fetches this server's own installer, for a computer that is on the network and has Docker.
//
// The install command allows plain http (--plain-ok, SB_PLAIN_OK=1) only when the primary URL is
// a mesh listener's address; plain_ok tells clients that set the machine up themselves (the
// desktop over SSH) to pass it on. Over plain
// http to a mesh address the command first checks (sbmesh) that the route to it goes out of a
// mesh interface and fetches install.sh bound to it, never through a proxy, so a LAN or a VPN
// that uses the same range can't serve the installer.
func machineCreated(a *API, m any, token string) map[string]any {
	plain := a.net != nil && a.net.plainOK()
	fetch := "curl -fsSL " + a.base + "/machine/install.sh"
	if ip, ok := plainMeshIP(a.base); ok {
		fetch = meshCheckSh + "; { d=$(sbmesh " + ip.String() + ") && [ -n \"$d\" ] || { echo \"The route to " + ip.String() +
			" isn't through a mesh interface: is the mesh up on this computer?\" >&2; false; }; } && " +
			"curl -fsSL --noproxy '*' --interface 'if!'\"$d\" " + a.base + "/machine/install.sh"
	}
	run := "sh -s -- "
	if plain {
		run = "SB_PLAIN_OK=1 sh -s -- "
	}
	install := fetch + " | " + run + a.base
	if u := addMachineURL(); u != "" {
		install = "if command -v curl >/dev/null; then curl -fsSL " + u + "; else wget -nv -O- " + u + "; fi | sh -s -- " + core.Build + " "
		if plain {
			install += "--plain-ok "
		}
		// (the setup knows a tailnet by its name only)
		if a.net != nil && a.net.Kind == "tailscale" && !strings.HasSuffix(strings.ToLower(hostOf(a.base)), ".ts.net") {
			install += "--network=tailscale "
		}
		install += a.base
	}
	return map[string]any{"machine": m, "token": token, "install": install, "server": a.base, "plain_ok": plain}
}

func hostOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// plainMeshIP: the base URL is plain http to an IP address that isn't loopback.
func plainMeshIP(base string) (netip.Addr, bool) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" {
		return netip.Addr{}, false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || ip.Unmap().IsLoopback() {
		return netip.Addr{}, false
	}
	return ip, true
}
