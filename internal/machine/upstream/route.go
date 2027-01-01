package upstream

import (
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/listen"
)

// secureServer refuses a control plane reached in the clear: the token, chats' secrets and
// the self-update binary travel this way. https, or http to this computer or a Tailscale or
// Headscale address (WireGuard encrypts those); with plainOK (SB_PLAIN_OK=1, which the server's install command adds only
// when its address is a mesh listener's), also http to a private or unique-local IP address:
// the mesh encrypts it. Never to a name, which could resolve anywhere.
func secureServer(raw string, plainOK bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("SB_SERVER %q isn't a URL", raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	if a, err := netip.ParseAddr(u.Hostname()); u.Scheme == "http" && err == nil && a.Zone() == "" {
		a = a.Unmap()
		if a.IsLoopback() || netip.MustParsePrefix("100.64.0.0/10").Contains(a) || netip.MustParsePrefix("fd7a:115c:a1e0::/48").Contains(a) {
			return nil
		}
		if plainOK && (a.IsPrivate() && !a.IsLinkLocalUnicast()) {
			return nil
		}
	}
	return fmt.Errorf("SB_SERVER must be https (e.g. https://box.tailnet.ts.net, via tailscale serve), or http to a mesh address: %s would send the machine's token and chats' secrets in the clear", raw)
}

// serverTransport carries everything to the control plane (listen.ServerTransport): never through
// a proxy, and plain http to anything but loopback (a mesh address) only out of a mesh interface:
// before every connection the route to the server must go out of a WireGuard or tun/tap device
// that passes listen.Check (no LAN card, no bridge, no default route), and the socket is bound to
// it. While the mesh is down, or when a LAN uses the same range, nothing is sent: the token,
// chats' secrets and the self-update binary would otherwise go to whoever answers for that
// address.
func serverTransport(server string) *http.Transport {
	return listen.ServerTransport(&http.Transport{IdleConnTimeout: 90 * time.Second}, server)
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
