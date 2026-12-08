package daemon

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/api"
	"github.com/Sh1d0w/switchboard-core/internal/listen"
)

// listFlag is a flag that may be given more than once.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// netFlags: how the server is reached. They're only ever set from the server's shell (the
// setup script, the unit's flags), never through the API.
type netFlags struct {
	addr     string
	public   listFlag
	kind     string
	ifaces   listFlag // -listen-iface
	allows   listFlag // -allow-cidr
	allowTap bool     // -allow-tap

	specs []listen.Spec
	allow []netip.Prefix
}

var kindRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)

func (f *netFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.addr, "addr", "127.0.0.1:7777", "listen address (loopback only; other devices come through tailscale serve, a mesh listener (-listen-iface) or an SSH tunnel)")
	fs.Var(&f.public, "public-url", "an address other devices and browsers use, e.g. https://box.tailnet.ts.net; repeatable, the first is the primary one (default http://<addr>)")
	fs.Var(&f.ifaces, "listen-iface", "also listen on this mesh (VPN) interface's own addresses, e.g. wg0 or wg0:7777 (repeatable; Linux; never a LAN, Docker or internet-facing interface)")
	fs.Var(&f.allows, "allow-cidr", "with -listen-iface: also accept connections from this private network, e.g. 10.8.0.0/24 when the interface has a /32 address (repeatable)")
	fs.BoolVar(&f.allowTap, "allow-tap", false, "with -listen-iface: accept a tap device (ZeroTier's are); only for a private ZeroTier network of your own devices (a VM's tap looks the same)")
	fs.StringVar(&f.kind, "network", "", "the kind of network, as setup chose it (local, tailscale, headscale, wireguard, netbird, zerotier, nebula, …); only shown in Settings")
}

// network checks the flags and describes how the server is reached.
func (f *netFlags) network() (*api.Network, error) {
	host, port, err := net.SplitHostPort(f.addr)
	if err != nil || !(host == "127.0.0.1" || host == "localhost" || host == "::1") {
		return nil, errors.New("the server listens on loopback only (e.g. 127.0.0.1:7777); for other devices use tailscale serve, a mesh listener (-listen-iface) or an SSH tunnel")
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return nil, errors.New("-addr needs a port, e.g. 127.0.0.1:7777")
	}
	if f.kind != "" && !kindRe.MatchString(f.kind) {
		return nil, fmt.Errorf("-network %q: a word like tailscale or wireguard", f.kind)
	}
	n := &api.Network{Kind: f.kind, Loopback: f.addr, Strict: f.kind != "" || len(f.public) > 1 || len(f.ifaces) > 0 || len(f.allows) > 0 || f.allowTap}
	lport, _ := strconv.Atoi(port)
	f.specs, f.allow = nil, nil
	seen := map[string]bool{}
	for _, s := range f.ifaces {
		sp, err := listen.ParseSpec(s, lport)
		if err != nil {
			return nil, err
		}
		if seen[sp.Iface] {
			return nil, fmt.Errorf("-listen-iface %s is given twice", sp.Iface)
		}
		seen[sp.Iface] = true
		sp.AllowTap = f.allowTap
		f.specs = append(f.specs, sp)
	}
	for _, s := range f.allows {
		p, err := listen.ParseAllow(s)
		if err != nil {
			return nil, err
		}
		f.allow = append(f.allow, p)
	}
	if (len(f.allow) > 0 || f.allowTap) && len(f.specs) == 0 {
		return nil, errors.New("-allow-cidr and -allow-tap are for -listen-iface")
	}
	for _, p := range f.public {
		u, err := url.Parse(p)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" && u.Path != "/" ||
			u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("-public-url %q must be a base URL like https://box.tailnet.ts.net", p)
		}
		n.PublicURLs = append(n.PublicURLs, strings.TrimRight(p, "/"))
	}
	return n, nil
}

// NetworkCheck (swbctl network check <network flags>): whether the server would start
// with these flags, and, for each mesh listener, the URL to reach it and the networks it
// accepts (url=…, sources=… lines, for the setup script).
func NetworkCheck(args []string) error {
	var nf netFlags
	fs := flag.NewFlagSet("network check", flag.ContinueOnError)
	nf.register(fs)
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return usageErr("swbctl network check: %v", err)
	}
	if fs.NArg() > 0 {
		return usageErr("swbctl network check takes the server's network flags only, not %q", fs.Arg(0))
	}
	if _, err := nf.network(); err != nil {
		return err
	}
	if len(nf.specs) == 0 {
		return nil
	}
	if err := listen.Precheck(nf.specs, nf.allow); err != nil {
		return err
	}
	sys, err := listen.ReadSystem()
	if err != nil {
		return err
	}
	for _, sp := range nf.specs {
		ifc, err := listen.Check(sys, sp.Iface, sp.AllowTap)
		if errors.Is(err, listen.ErrAbsent) {
			return fmt.Errorf("%s isn't there or has no address yet: bring the mesh up first", sp.Iface)
		} else if err != nil {
			return err
		}
		addrs := listen.BindAddrs(ifc)
		best := addrs[0]
		for _, a := range addrs {
			if a.Is4() {
				best = a
				break
			}
		}
		var src []string
		for _, p := range listen.Sources(ifc, nf.allow) {
			src = append(src, p.String())
		}
		fmt.Fprintf(Stdout, "url=http://%s\nsources=%s\n", netip.AddrPortFrom(best, uint16(sp.Port)), strings.Join(src, ","))
	}
	return nil
}
