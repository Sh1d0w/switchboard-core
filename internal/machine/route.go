package machine

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/listen"
)

// serverTransport carries everything to the control plane. Plain http to anything but
// loopback (a mesh address) leaves only through a mesh interface: before every connection the
// route to the server must go out of a WireGuard or tun/tap device that passes listen.Check
// (no LAN card, no bridge, no default route), and the socket is bound to it. While the mesh
// is down, or when a LAN uses the same range, nothing is sent: the token, chats' secrets and
// the self-update binary would otherwise go to whoever answers for that address.
func serverTransport(server string) *http.Transport {
	tr := &http.Transport{Proxy: nil, IdleConnTimeout: 90 * time.Second}
	u, err := url.Parse(server)
	if err != nil || u.Scheme != "http" {
		return tr
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || ip.Unmap().IsLoopback() {
		return tr // (a name over http never passes secureServer; loopback: an SSH tunnel)
	}
	want := net.JoinHostPort(ip.String(), u.Port())
	if u.Port() == "" {
		want = net.JoinHostPort(ip.String(), "80")
	}
	d := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if a, err := netip.ParseAddrPort(addr); err != nil || a.String() != netip.MustParseAddrPort(want).String() {
			return nil, fmt.Errorf("refusing plain http to %s: only the control plane's mesh address %s", addr, want)
		}
		ifc, err := listen.MeshRoute(ip)
		if err != nil {
			return nil, err
		}
		bd := d
		bd.Control = listen.BindToIndex(ifc.Index)
		return bd.DialContext(ctx, network, addr)
	}
	return tr
}

// CheckServer (swbctl machine check): can this computer reach the control plane at
// server the way the agent would, and through which interface.
func CheckServer(server string, plainOK bool) (string, error) {
	if err := secureServer(server, plainOK); err != nil {
		return "", err
	}
	via := "https"
	if u, _ := url.Parse(server); u.Scheme == "http" {
		via = "loopback"
		if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !ip.Unmap().IsLoopback() {
			ifc, err := listen.MeshRoute(ip)
			if err != nil {
				return "", err
			}
			via = "plain http through " + ifc.Name
		}
	}
	c := &http.Client{Transport: serverTransport(server), Timeout: 15 * time.Second}
	r, err := c.Get(server + "/api/v1/health")
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	_, _ = io.Copy(io.Discard, r.Body)
	if r.StatusCode != 200 {
		return "", fmt.Errorf("%s answered %s", server, r.Status)
	}
	return "reached " + server + " (" + via + ")", nil
}
