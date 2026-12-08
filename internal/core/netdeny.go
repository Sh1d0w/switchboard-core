package core

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
)

var deniedNets atomic.Pointer[func() []netip.Prefix]

// DenyNets adds networks agents may never reach through their proxy, a public repository
// address or connected tools: the server's mesh listeners' networks (the server answers there,
// and every device on the mesh can manage it). A repository on a host listed in "Private git
// hosts" is the user's own choice and may be on the mesh, but never this computer itself
// (notTheServer). Set once at startup.
func DenyNets(f func() []netip.Prefix) { deniedNets.Store(&f) }

// thisComputer: loopback, unspecified, or one of this computer's own addresses (its tailnet
// and mesh addresses, where the server answers, included), in every network mode
func thisComputer(a netip.Addr) bool {
	a = a.Unmap()
	if a.IsLoopback() || a.IsUnspecified() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true // can't tell: refuse
	}
	for _, x := range addrs {
		if n, ok := x.(*net.IPNet); ok {
			if b, ok := netip.AddrFromSlice(n.IP); ok && b.Unmap() == a {
				return true
			}
		}
	}
	return false
}

// notTheServer: a private git host must not be this computer (the server) by address or by
// what its name resolves to. resolve: look the name up (not for the static check); strict: a
// failed lookup refuses.
func notTheServer(ctx context.Context, host string, resolve, strict bool) string {
	h := strings.Trim(strings.TrimSuffix(host, "."), "[]") // ("127.0.0.1." is 127.0.0.1 to a resolver)
	if a, err := netip.ParseAddr(h); err == nil {
		if thisComputer(a) {
			return host + " is this computer's own address (the server)"
		}
		return ""
	}
	if strings.EqualFold(h, "localhost") {
		return host + " is this computer (the server)"
	}
	if !resolve {
		return ""
	}
	addrs, err := lookupIP(ctx, h)
	if err != nil || len(addrs) == 0 {
		if strict {
			return fmt.Sprintf("couldn't resolve %s to check it isn't this computer", host)
		}
		return ""
	}
	for _, a := range addrs {
		if thisComputer(a) {
			return fmt.Sprintf("%s resolves to %s, this computer's own address (the server)", host, a)
		}
	}
	return ""
}

func extraDenied(a netip.Addr) bool {
	if f := deniedNets.Load(); f != nil {
		for _, p := range (*f)() {
			if p.Contains(a) {
				return true
			}
		}
	}
	return false
}
