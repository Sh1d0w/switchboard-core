// Package listen decides whether the server may listen on a mesh (VPN) interface, and runs
// those listeners. They speak plain HTTP (the mesh encrypts it), so one is allowed only
// on an interface that can carry nothing but the mesh: a WireGuard or tun/tap device that
// isn't loopback, a container network or bridged, has no public address and doesn't route the
// internet. Connections come in only on that device (SO_BINDTODEVICE) and only from the
// interface's own networks (plus -allow-cidr ranges).
package listen

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// Iface is what the checks need to know about one network interface.
type Iface struct {
	Name     string
	Index    int
	Loopback bool
	Prefixes []netip.Prefix // its addresses, with their network's length
	// Kind is "wireguard" or "tun" (tun/tap: Tailscale, ZeroTier, Nebula, userspace WireGuard);
	// anything else ("") is never listened on.
	Kind       string
	Tap        bool // a tun/tap device in tap mode: a virtual Ethernet port (ZeroTier, a VM's tap)
	Physical   bool // backed by hardware (a NIC or Wi-Fi)
	Bridge     bool // a bridge (docker0, br-…, virbr0)
	BridgePort bool // enslaved to a bridge: it reaches whatever the bridge reaches
}

// System is a snapshot of this computer's interfaces and routes.
type System struct {
	Ifaces []Iface
	// Routes: the destinations of every unicast route, in every routing table, by the index of
	// the interface it goes out of.
	Routes map[int][]netip.Prefix
	// OpaqueRoutes: a route whose interface couldn't be told (nexthop objects): it might go
	// out of any interface, so none is safe.
	OpaqueRoutes bool
}

// prefixOf is an interface's address with its network's length.
func prefixOf(n *net.IPNet) (netip.Prefix, bool) {
	ip, ok := netip.AddrFromSlice(n.IP)
	if !ok {
		return netip.Prefix{}, false
	}
	ones, bits := n.Mask.Size()
	if ip.Is4In6() && bits == 128 {
		ones -= 96
	}
	if ip = ip.Unmap(); ones < 0 || ones > ip.BitLen() {
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(ip, ones), true
}

// ErrAbsent: the interface isn't there (yet) or has no address to listen on; the server waits
// for it.
var ErrAbsent = errors.New("not there")

// Spec is one -listen-iface flag: the interface's name and the port. AllowTap (-allow-tap)
// accepts a tap device (ZeroTier's are), which is otherwise refused: a VM's tap looks the same.
type Spec struct {
	Iface    string
	Port     int
	AllowTap bool
}

// ParseSpec reads "wg0" or "wg0:7777" (defaultPort when none is given).
func ParseSpec(s string, defaultPort int) (Spec, error) {
	name, port := s, defaultPort
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		p, err := strconv.Atoi(s[i+1:])
		if err != nil || p < 1 || p > 65535 {
			return Spec{}, fmt.Errorf("-listen-iface %q: the port must be 1-65535", s)
		}
		name, port = s[:i], p
	}
	if !validName(name) {
		return Spec{}, fmt.Errorf("-listen-iface %q: not an interface name", s)
	}
	return Spec{Iface: name, Port: port}, nil
}

// validName: what Linux allows in an interface name (at most 15 bytes, no '/', no spaces), and
// a little less.
func validName(s string) bool {
	if s == "" || len(s) > 15 || !(s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z' || s[0] >= '0' && s[0] <= '9') {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

var (
	cgnat     = netip.MustParsePrefix("100.64.0.0/10")
	ula       = netip.MustParsePrefix("fc00::/7")
	linkLocal = []netip.Prefix{netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("fe80::/10")}
	// meshRanges: where a mesh's addresses live (private, CGNAT, unique local)
	meshRanges = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"), cgnat, ula}
)

// inMesh: the whole prefix lies in a private, CGNAT or unique-local range.
func inMesh(p netip.Prefix) bool {
	p = p.Masked()
	for _, r := range meshRanges {
		if r.Bits() <= p.Bits() && r.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

func isLinkLocal(a netip.Addr) bool {
	for _, p := range linkLocal {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// containerName: interfaces Docker, Podman, libvirt and Kubernetes make. (Their bridges are
// caught as bridges too; a veth is caught as a bridge port or by its kind.)
func containerName(n string) bool {
	for _, p := range []string{"docker", "br-", "veth", "virbr", "cni", "podman", "flannel", "cali", "kube", "vnet", "lxc", "lxd"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// Check finds the interface and says whether it's safe to listen on (or to send to the server
// through): ErrAbsent when it isn't there or has no address yet, another error when it must
// never be. A tap device passes only with allowTap.
//
// It can't tell a mesh of your own devices from a shared one (a split-tunnel company or
// commercial VPN with a private subnet, a public ZeroTier network): every device on it can
// reach the server, so it must be yours.
func Check(sys System, name string, allowTap bool) (Iface, error) {
	var ifc *Iface
	for i := range sys.Ifaces {
		if sys.Ifaces[i].Name == name {
			ifc = &sys.Ifaces[i]
		}
	}
	if ifc == nil {
		return Iface{}, ErrAbsent
	}
	switch {
	case ifc.Loopback:
		return *ifc, fmt.Errorf("%s is the loopback interface (the server always listens on 127.0.0.1)", name)
	case containerName(name) || ifc.Bridge || ifc.BridgePort:
		return *ifc, fmt.Errorf("%s is a bridge or a container network: containers and the LAN could reach the server through it", name)
	case ifc.Physical || ifc.Kind != "wireguard" && ifc.Kind != "tun":
		return *ifc, fmt.Errorf("%s isn't a mesh (VPN) interface: Switchboard listens only on WireGuard and tun/tap devices (Tailscale, Headscale, NetBird, ZeroTier, Nebula), never on a LAN or the internet", name)
	case ifc.Tap && !allowTap:
		return *ifc, fmt.Errorf("%s is a tap device (a virtual Ethernet port, like a VM's): it's accepted only with -allow-tap, for a ZeroTier network that is private and yours", name)
	}
	for _, p := range ifc.Prefixes {
		if a := p.Addr().Unmap(); !isLinkLocal(a) && !inMesh(netip.PrefixFrom(a, a.BitLen())) {
			return *ifc, fmt.Errorf("%s has a public address (%s): it's reachable from outside the mesh", name, a)
		}
	}
	if sys.OpaqueRoutes {
		return *ifc, errors.New("this computer has a route whose interface can't be told (nexthop objects), so no interface can be shown not to carry internet traffic")
	}
	for _, d := range sys.Routes[ifc.Index] {
		if a := d.Addr().Unmap(); !isLinkLocal(a) && !inMesh(d) && !a.IsMulticast() {
			if d.Bits() == 0 {
				return *ifc, fmt.Errorf("%s carries the default route: it's this computer's way to the internet", name)
			}
			return *ifc, fmt.Errorf("%s routes internet addresses (%s): it's a way to the internet, not only a mesh", name, d)
		}
	}
	if len(BindAddrs(*ifc)) == 0 {
		return *ifc, ErrAbsent
	}
	return *ifc, nil
}

// BindAddrs: the interface's own addresses to listen on (not link-local ones, which need a
// zone and aren't what other devices use).
func BindAddrs(ifc Iface) []netip.Addr {
	var out []netip.Addr
	for _, p := range ifc.Prefixes {
		if a := p.Addr().Unmap(); !isLinkLocal(a) {
			out = append(out, a)
		}
	}
	return out
}

// Sources: the networks connections may come from: the interface's own (not link-local) and
// the -allow-cidr ranges.
func Sources(ifc Iface, allow []netip.Prefix) []netip.Prefix {
	var out []netip.Prefix
	for _, p := range ifc.Prefixes {
		if a := p.Addr().Unmap(); !isLinkLocal(a) {
			out = append(out, p.Masked())
		}
	}
	return append(out, allow...)
}

// ParseAllow reads an -allow-cidr: a network inside a private, CGNAT or unique-local range
// (never "any address", never the internet), for meshes whose interface has a /32 address.
func ParseAllow(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(strings.TrimSpace(s))
	if err != nil || p.Addr().Is4In6() {
		return netip.Prefix{}, fmt.Errorf("-allow-cidr %q isn't a network like 10.8.0.0/24", s)
	}
	if p = p.Masked(); !inMesh(p) {
		return netip.Prefix{}, fmt.Errorf("-allow-cidr %s: only private, CGNAT (100.64.0.0/10) or unique-local (fc00::/7) networks", p)
	}
	return p, nil
}

// CheckAllow refuses an -allow-cidr that overlaps a container network or the LAN (an
// interface that isn't a mesh one): sources from there must never pass.
func CheckAllow(sys System, allow []netip.Prefix, meshIfaces []string) error {
	mesh := map[string]bool{}
	for _, n := range meshIfaces {
		mesh[n] = true
	}
	for _, ifc := range sys.Ifaces {
		if mesh[ifc.Name] || ifc.Loopback {
			continue
		}
		for _, p := range ifc.Prefixes {
			if isLinkLocal(p.Addr().Unmap()) {
				continue
			}
			for _, a := range allow {
				if a.Overlaps(p.Masked()) {
					return fmt.Errorf("-allow-cidr %s overlaps %s on %s, which isn't a mesh interface", a, p.Masked(), ifc.Name)
				}
			}
		}
	}
	return nil
}

// errLocal: ip is an address of this computer (the kernel's route to it is "local").
var errLocal = errors.New("an address of this computer")

// MeshRoute is the interface this computer sends to ip through, refused unless it passes
// Check (taps allowed: ZeroTier): plain http to a mesh address must never leave through a LAN
// that happens to use the same range, or go anywhere while the mesh is down. An address of this
// computer itself (a server's own mesh address, used on the server) never leaves it: its route is
// the loopback interface, which is returned. Dial through a mesh interface with
// BindToIndex(its Index); to the loopback one, from ip itself (bound to lo, the kernel would
// send from 127.0.0.1, which ip never answers).
func MeshRoute(ip netip.Addr) (Iface, error) {
	idx, err := routeGet(ip)
	local := errors.Is(err, errLocal)
	if err != nil && !local {
		return Iface{}, err
	}
	sys, err := ReadSystem()
	if err != nil {
		return Iface{}, err
	}
	if local {
		return loopbackIface(sys, ip)
	}
	return routeIface(sys, ip, idx)
}

// loopbackIface is the loopback interface, through which this computer reaches its own address
// ip.
func loopbackIface(sys System, ip netip.Addr) (Iface, error) {
	for _, ifc := range sys.Ifaces {
		if ifc.Loopback {
			return ifc, nil
		}
	}
	return Iface{}, fmt.Errorf("%s is an address of this computer, which has no loopback interface", ip)
}

func routeIface(sys System, ip netip.Addr, idx int) (Iface, error) {
	for _, ifc := range sys.Ifaces {
		if ifc.Index != idx {
			continue
		}
		got, err := Check(sys, ifc.Name, true)
		if errors.Is(err, ErrAbsent) {
			err = fmt.Errorf("%s has no address", ifc.Name)
		}
		if err != nil {
			return Iface{}, fmt.Errorf("the route to %s goes through %s, not a mesh this computer can trust: %w (is the mesh up?)", ip, ifc.Name, err)
		}
		return got, nil
	}
	return Iface{}, fmt.Errorf("the route to %s goes through an interface that went away", ip)
}
