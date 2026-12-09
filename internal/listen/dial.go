package listen

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"
)

// PlainHTTPAddr says whether plain http may go to a: an address on this computer (loopback), or
// one in a private, CGNAT or unique-local range that a mesh can use (never link-local). What
// keeps it inside the mesh is ServerTransport's route check, at every connection.
func PlainHTTPAddr(a netip.Addr) bool {
	a = a.Unmap()
	if a.Zone() != "" {
		return false
	}
	return a.IsLoopback() || !isLinkLocal(a) && inMesh(netip.PrefixFrom(a, a.BitLen()))
}

// ServerTransport makes tr (nil: a new one) carry requests to a Switchboard server at server
// (its base URL) as its secrets need, for the machine agent and swbctl's client alike:
//
//   - never through a proxy (HTTP_PROXY and the like): the server is on this computer or the
//     mesh, and what travels (provider keys, project secrets, machine tokens) goes to it only;
//   - https: as usual (TLS checks the server);
//   - plain http to loopback (an SSH tunnel, this computer): directly; to "localhost": dialled
//     only on the loopback addresses it resolves to;
//   - plain http to any other IP address: to that address only, and only out of a mesh
//     interface that passes Check (MeshRoute), the socket bound to it; or to this computer's
//     own address, which never leaves it, sent from that address. While the mesh is down, or
//     when a LAN uses the same range, nothing is sent;
//   - plain http to any other name: refused (it could resolve anywhere).
func ServerTransport(tr *http.Transport, server string) *http.Transport {
	if tr == nil {
		tr = &http.Transport{IdleConnTimeout: 90 * time.Second}
	}
	tr.Proxy = nil
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "http" {
		return tr
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	d := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	host := u.Hostname()
	if host == "localhost" {
		want := net.JoinHostPort(host, port)
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != want {
				return nil, fmt.Errorf("refusing plain http to %s: only the server's address %s", addr, want)
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			last := fmt.Errorf("localhost resolves to no loopback address here (%v): refusing plain http to it", ips)
			for _, ip := range ips {
				if ip = ip.Unmap(); !ip.IsLoopback() {
					continue
				}
				c, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return c, nil
				}
				last = err
			}
			return nil, last
		}
		return tr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		tr.DialContext = func(context.Context, string, string) (net.Conn, error) {
			return nil, fmt.Errorf("refusing plain http to the name %s, which could resolve anywhere: use https, or the server's IP address", host)
		}
		return tr
	}
	if ip.Unmap().IsLoopback() {
		return tr
	}
	want, err := netip.ParseAddrPort(net.JoinHostPort(ip.String(), port))
	if err != nil {
		tr.DialContext = func(context.Context, string, string) (net.Conn, error) {
			return nil, fmt.Errorf("refusing plain http to %s: its port %q isn't a number", server, port)
		}
		return tr
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if a, err := netip.ParseAddrPort(addr); err != nil || a != want {
			return nil, fmt.Errorf("refusing plain http to %s: only the server's mesh address %s", addr, want)
		}
		ifc, err := MeshRoute(ip)
		if err != nil {
			return nil, err
		}
		bd := d
		if ifc.Loopback {
			// this computer's own address: sent from it, so the connection fails should it be
			// gone by now rather than leave by another route (bound to lo instead, the kernel
			// would send from 127.0.0.1, which the address never answers)
			bd.LocalAddr = &net.TCPAddr{IP: ip.AsSlice(), Zone: ip.Zone()}
		} else {
			bd.Control = BindToIndex(ifc.Index)
		}
		return bd.DialContext(ctx, network, addr)
	}
	return tr
}
