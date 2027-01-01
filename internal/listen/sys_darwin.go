package listen

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"syscall"

	"golang.org/x/net/route"
	"golang.org/x/sys/unix"
)

// ReadSystem reads the interfaces and the routes. On macOS every VPN (WireGuard, Tailscale,
// NetBird) is a utun device; all else is of no known kind, so never taken for a mesh.
func ReadSystem() (System, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return System{}, err
	}
	var sys System
	for _, i := range ifs {
		ifc := Iface{Name: i.Name, Index: i.Index, Loopback: i.Flags&net.FlagLoopback != 0, Bridge: strings.HasPrefix(i.Name, "bridge")}
		if strings.HasPrefix(i.Name, "utun") {
			ifc.Kind = "tun"
		}
		addrs, err := i.Addrs()
		if err != nil {
			return System{}, err
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if p, ok := prefixOf(n); ok {
					ifc.Prefixes = append(ifc.Prefixes, p)
				}
			}
		}
		sys.Ifaces = append(sys.Ifaces, ifc)
	}
	sys.Routes, err = readRoutes()
	return sys, err
}

func readRoutes() (map[int][]netip.Prefix, error) {
	rib, err := route.FetchRIB(unix.AF_UNSPEC, route.RIBTypeRoute, 0)
	if err != nil {
		return nil, fmt.Errorf("reading the routes: %w", err)
	}
	msgs, err := route.ParseRIB(route.RIBTypeRoute, rib)
	if err != nil {
		return nil, fmt.Errorf("reading the routes: %w", err)
	}
	routes := map[int][]netip.Prefix{}
	for _, m := range msgs {
		r, ok := m.(*route.RouteMessage)
		// (a scoped route, which every utun has a default one of, serves only sockets bound to
		// its interface: nothing else of this computer's leaves by it)
		if !ok || r.Flags&unix.RTF_UP == 0 || r.Flags&unix.RTF_IFSCOPE != 0 || len(r.Addrs) <= unix.RTAX_DST {
			continue
		}
		dst, ok := addrOf(r.Addrs[unix.RTAX_DST])
		if !ok {
			continue
		}
		bits := dst.BitLen()
		if r.Flags&unix.RTF_HOST == 0 {
			bits = 0 // (a mask that can't be read counts as every address)
			if len(r.Addrs) > unix.RTAX_NETMASK {
				if mask, ok := addrOf(r.Addrs[unix.RTAX_NETMASK]); ok {
					bits = max(0, maskBits(mask))
				}
			}
		}
		routes[r.Index] = append(routes[r.Index], netip.PrefixFrom(dst, bits))
	}
	return routes, nil
}

func maskBits(mask netip.Addr) int {
	ones, _ := net.IPMask(mask.AsSlice()).Size()
	return ones
}

func addrOf(a route.Addr) (netip.Addr, bool) {
	switch a := a.(type) {
	case *route.Inet4Addr:
		return netip.AddrFrom4(a.IP), true
	case *route.Inet6Addr:
		return netip.AddrFrom16(a.IP), true
	}
	return netip.Addr{}, false
}

// BindToIndex is a socket's Control that binds it to the interface with this index: what it sends
// leaves through it only.
func BindToIndex(index int) func(network, address string, c syscall.RawConn) error {
	return func(network, _ string, c syscall.RawConn) error {
		level, opt := unix.IPPROTO_IP, unix.IP_BOUND_IF
		if strings.HasSuffix(network, "6") {
			level, opt = unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF
		}
		var serr error
		if err := c.Control(func(fd uintptr) { serr = unix.SetsockoptInt(int(fd), level, opt, index) }); err != nil {
			return err
		}
		if serr != nil {
			return fmt.Errorf("binding to interface %d: %w", index, serr)
		}
		return nil
	}
}

// routeGet asks the kernel which interface it would send a packet to ip through (as `route get`).
func routeGet(ip netip.Addr) (int, error) {
	ip = ip.Unmap()
	fd, err := unix.Socket(unix.AF_ROUTE, unix.SOCK_RAW, unix.AF_UNSPEC)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	// (its answer is there at once; a lost one mustn't be waited for)
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 5}); err != nil {
		return 0, err
	}
	var dst route.Addr
	if ip.Is4() {
		dst = &route.Inet4Addr{IP: ip.As4()}
	} else {
		dst = &route.Inet6Addr{IP: ip.As16()}
	}
	ask := route.RouteMessage{Version: unix.RTM_VERSION, Type: unix.RTM_GET, Flags: unix.RTF_UP | unix.RTF_HOST, ID: uintptr(os.Getpid()), Seq: 1,
		Addrs: []route.Addr{unix.RTAX_DST: dst}}
	b, err := ask.Marshal()
	if err != nil {
		return 0, err
	}
	if _, err := unix.Write(fd, b); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return 0, fmt.Errorf("no route to %s", ip)
		}
		return 0, err
	}
	buf := make([]byte, os.Getpagesize())
	for {
		n, err := unix.Read(fd, buf)
		if err != nil {
			return 0, fmt.Errorf("no answer for the route to %s: %w", ip, err)
		}
		msgs, err := route.ParseRIB(route.RIBTypeRoute, buf[:n])
		if err != nil {
			return 0, err
		}
		for _, m := range msgs {
			r, ok := m.(*route.RouteMessage)
			if !ok || r.Type != unix.RTM_GET || r.ID != ask.ID || r.Seq != ask.Seq {
				continue // (the socket hears of every change of a route)
			}
			switch {
			case r.Err != nil:
				return 0, fmt.Errorf("no route to %s: %w", ip, r.Err)
			case r.Flags&unix.RTF_LOCAL != 0:
				return 0, errLocal
			case r.Flags&(unix.RTF_REJECT|unix.RTF_BLACKHOLE) != 0:
				return 0, fmt.Errorf("no route to %s (unreachable)", ip)
			}
			return r.Index, nil
		}
	}
}
