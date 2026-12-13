package chatvm

import (
	"net"
	"net/url"
	"strings"
)

// The guest's proxy (198.18.0.1:3128, which the containers' HTTP_PROXY names) sends what is
// for the internet on to the host's egress proxy, and serves itself what is for the VM's
// own containers: a compose service by its name, or a container's address. The host's proxy
// couldn't reach those, and a container's proxy settings can't list every service name.

// proxyTarget reads a proxy request's first line: "CONNECT host:port HTTP/1.1", or a request
// for an absolute URI ("GET http://host[:port]/path HTTP/1.1"). origin is the request line
// for the server itself (the path form), empty for CONNECT.
func proxyTarget(line string) (method, host, port, origin string, ok bool) {
	f := strings.Fields(line)
	if len(f) != 3 || !strings.HasPrefix(f[2], "HTTP/1.") {
		return "", "", "", "", false
	}
	method = f[0]
	if method == "CONNECT" {
		h, p, err := net.SplitHostPort(f[1])
		if err != nil || h == "" || p == "" {
			return "", "", "", "", false
		}
		return method, h, p, "", true
	}
	u, err := url.Parse(f[1])
	if err != nil || u.Scheme != "http" || u.Hostname() == "" {
		return "", "", "", "", false
	}
	port = u.Port()
	if port == "" {
		port = "80"
	}
	return method, u.Hostname(), port, method + " " + u.RequestURI() + " " + f[2] + "\r\n", true
}

// guestContainer is a running container of the VM's Docker, as its list says it.
type guestContainer struct {
	ID              string   `json:"Id"`
	Name            string   `json:"Name"` // (its details' one name)
	Names           []string `json:"Names"`
	NetworkSettings struct {
		Networks map[string]struct {
			IPAddress string   `json:"IPAddress"`
			Aliases   []string `json:"Aliases"`
			DNSNames  []string `json:"DNSNames"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// srcNetworks is the networks of the container at src.
func srcNetworks(cs []guestContainer, src net.IP) map[string]bool {
	nets := map[string]bool{}
	for _, c := range cs {
		for name, n := range c.NetworkSettings.Networks {
			if a := net.ParseIP(n.IPAddress); a != nil && src != nil && a.Equal(src) {
				nets[name] = true
			}
		}
	}
	return nets
}

// localAddr is where host is among the VM's containers, as seen from the container at src:
// a container's address, or the address of a container that answers to that name, on a
// network src is on (as Docker's own DNS and routing would answer it there).
//
// A loopback address or localhost is the asking container itself (its own loopback, which the
// host's proxy would refuse): its address on its network, so a healthcheck such as wget
// http://127.0.0.1:8123/ping (wget reads no CIDR in NO_PROXY, and some read none) reaches a
// server listening on the container's addresses. Only for a container in the list.
func localAddr(cs []guestContainer, src net.IP, host string) (string, bool) {
	ip := net.ParseIP(host)
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	srcNets := srcNetworks(cs, src)
	if (ip != nil && ip.IsLoopback()) || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		if len(srcNets) == 0 {
			return "", false
		}
		return src.String(), true
	}
	for _, c := range cs {
		for name, n := range c.NetworkSettings.Networks {
			// (only on a network the asking container is on: the proxy doesn't join networks
			// Docker keeps apart; the default bridge has no names)
			if !srcNets[name] || n.IPAddress == "" {
				continue
			}
			if ip != nil {
				if a := net.ParseIP(n.IPAddress); a != nil && a.Equal(ip) {
					return a.String(), true
				}
				continue
			}
			if name == "bridge" {
				continue
			}
			names := append(append([]string{}, n.DNSNames...), n.Aliases...)
			for _, cn := range c.Names {
				names = append(names, strings.TrimPrefix(cn, "/"))
			}
			for _, dn := range names {
				if strings.ToLower(dn) == host {
					return n.IPAddress, true
				}
			}
		}
	}
	return "", false
}
