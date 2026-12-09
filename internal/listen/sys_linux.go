package listen

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const (
	rtaMultipath = 0x9  // RTA_MULTIPATH
	rtaNhID      = 0x1e // RTA_NH_ID: the route names a nexthop object
)

// ReadSystem reads the interfaces (with what sysfs says about each) and every unicast route
// of every routing table. Anything it can't tell makes an interface unsafe, not safe.
func ReadSystem() (System, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return System{}, err
	}
	var sys System
	for _, i := range ifs {
		ifc := Iface{Name: i.Name, Index: i.Index, Loopback: i.Flags&net.FlagLoopback != 0}
		addrs, err := i.Addrs()
		if err != nil {
			return System{}, err
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(n.IP)
			if !ok {
				continue
			}
			ones, bits := n.Mask.Size()
			if ip.Is4In6() && bits == 128 {
				ones -= 96
			}
			if ip = ip.Unmap(); ones >= 0 && ones <= ip.BitLen() {
				ifc.Prefixes = append(ifc.Prefixes, netip.PrefixFrom(ip, ones))
			}
		}
		// sysfs (of this network namespace): missing means unknown, which is refused
		dir := "/sys/class/net/" + i.Name
		if _, err := os.Stat(dir); err == nil {
			ifc.Physical = exists(dir + "/device")
			ifc.Bridge = exists(dir + "/bridge")
			ifc.BridgePort = exists(dir + "/brport")
			switch {
			case devtype(dir) == "wireguard":
				ifc.Kind = "wireguard"
			case exists(dir + "/tun_flags"):
				ifc.Kind = "tun"
				// IFF_TAP: a virtual Ethernet port (ZeroTier, or a VM's tap): unknown flags count as tap
				f, err := os.ReadFile(dir + "/tun_flags")
				v, perr := strconv.ParseUint(strings.TrimSpace(string(f)), 0, 32)
				ifc.Tap = err != nil || perr != nil || v&0x0002 != 0
			}
		}
		sys.Ifaces = append(sys.Ifaces, ifc)
	}
	sys.Routes, sys.OpaqueRoutes, err = readRoutes()
	return sys, err
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func devtype(dir string) string {
	f, err := os.Open(dir + "/uevent")
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "DEVTYPE="); ok {
			return v
		}
	}
	return ""
}

// readRoutes dumps the routes of all tables (an exit node's or a VPN's default route lives in
// a table of its own, not in main).
func readRoutes() (map[int][]netip.Prefix, bool, error) {
	rib, err := syscall.NetlinkRIB(syscall.RTM_GETROUTE, syscall.AF_UNSPEC)
	if err != nil {
		return nil, false, fmt.Errorf("reading the routes: %w", err)
	}
	msgs, err := syscall.ParseNetlinkMessage(rib)
	if err != nil {
		return nil, false, fmt.Errorf("reading the routes: %w", err)
	}
	routes, opaque := map[int][]netip.Prefix{}, false
	for i := range msgs {
		m := &msgs[i]
		if m.Header.Type != syscall.RTM_NEWROUTE || len(m.Data) < syscall.SizeofRtMsg {
			continue
		}
		rt := (*syscall.RtMsg)(unsafe.Pointer(&m.Data[0]))
		if rt.Type != syscall.RTN_UNICAST || rt.Family != syscall.AF_INET && rt.Family != syscall.AF_INET6 {
			continue
		}
		attrs, err := syscall.ParseNetlinkRouteAttr(m)
		if err != nil {
			return nil, false, fmt.Errorf("reading the routes: %w", err)
		}
		dst := netip.IPv4Unspecified()
		if rt.Family == syscall.AF_INET6 {
			dst = netip.IPv6Unspecified()
		}
		var oifs []int
		named := false
		for _, a := range attrs {
			switch a.Attr.Type {
			case syscall.RTA_DST:
				if d, ok := netip.AddrFromSlice(a.Value); ok {
					dst = d
				}
			case syscall.RTA_OIF:
				if len(a.Value) >= 4 {
					oifs = append(oifs, int(binary.NativeEndian.Uint32(a.Value)))
					named = true
				}
			case rtaMultipath: // struct rtnexthop { u16 len; u8 flags; u8 hops; s32 ifindex; } + attributes
				for b := a.Value; len(b) >= 8; {
					l := int(binary.NativeEndian.Uint16(b))
					oifs = append(oifs, int(int32(binary.NativeEndian.Uint32(b[4:]))))
					named = true
					if l < 8 || l > len(b) {
						break
					}
					b = b[(l+3)&^3:]
				}
			case rtaNhID:
				opaque = true
			}
		}
		if !named {
			opaque = true // a unicast route with no interface we can see
			continue
		}
		p := netip.PrefixFrom(dst, int(rt.Dst_len))
		for _, o := range oifs {
			routes[o] = append(routes[o], p)
		}
	}
	return routes, opaque, nil
}

const soBindToIfindex = 62 // SO_BINDTOIFINDEX (Linux 5.0)

// BindToIndex is a socket's Control that binds it to the interface with this index (the one
// that was checked, not whatever has its name by then): a listening socket then only takes
// packets that came in on it (a container on docker0 sending to the mesh address is refused
// by the kernel), and a dialling one only sends through it.
func BindToIndex(index int) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) { serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, soBindToIfindex, index) }); err != nil {
			return err
		}
		if serr != nil {
			return fmt.Errorf("binding to interface %d (SO_BINDTOIFINDEX): %w", index, serr)
		}
		return nil
	}
}

// routeGet asks the kernel which interface it would send a packet to ip through (as `ip route
// get`: policy rules and every table apply).
func routeGet(ip netip.Addr) (int, error) {
	ip = ip.Unmap()
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.NETLINK_ROUTE)
	if err != nil {
		return 0, err
	}
	defer syscall.Close(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return 0, err
	}
	fam := syscall.AF_INET
	if ip.Is6() {
		fam = syscall.AF_INET6
	}
	dst := ip.AsSlice()
	alen := syscall.SizeofRtAttr + len(dst)
	b := make([]byte, syscall.NLMSG_HDRLEN+syscall.SizeofRtMsg+alen)
	ne := binary.NativeEndian
	ne.PutUint32(b[0:], uint32(len(b)))
	ne.PutUint16(b[4:], syscall.RTM_GETROUTE)
	ne.PutUint16(b[6:], syscall.NLM_F_REQUEST)
	ne.PutUint32(b[8:], 1)
	b[16] = byte(fam)         // rtm_family
	b[17] = byte(ip.BitLen()) // rtm_dst_len
	a := b[syscall.NLMSG_HDRLEN+syscall.SizeofRtMsg:]
	ne.PutUint16(a[0:], uint16(alen))
	ne.PutUint16(a[2:], syscall.RTA_DST)
	copy(a[4:], dst)
	if err := syscall.Sendto(fd, b, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return 0, err
	}
	buf := make([]byte, 16384)
	n, _, err := syscall.Recvfrom(fd, buf, 0)
	if err != nil {
		return 0, err
	}
	msgs, err := syscall.ParseNetlinkMessage(buf[:n])
	if err != nil {
		return 0, err
	}
	for i := range msgs {
		m := &msgs[i]
		switch m.Header.Type {
		case syscall.NLMSG_ERROR:
			if len(m.Data) >= 4 {
				if e := int32(ne.Uint32(m.Data)); e != 0 {
					return 0, fmt.Errorf("no route to %s: %w", ip, syscall.Errno(-e))
				}
			}
		case syscall.RTM_NEWROUTE:
			if len(m.Data) < syscall.SizeofRtMsg {
				continue
			}
			rt := (*syscall.RtMsg)(unsafe.Pointer(&m.Data[0]))
			if rt.Type == syscall.RTN_LOCAL {
				return 0, errLocal
			}
			if rt.Type != syscall.RTN_UNICAST {
				return 0, fmt.Errorf("no route to %s (unreachable)", ip)
			}
			attrs, err := syscall.ParseNetlinkRouteAttr(m)
			if err != nil {
				return 0, err
			}
			for _, at := range attrs {
				if at.Attr.Type == syscall.RTA_OIF && len(at.Value) >= 4 {
					return int(ne.Uint32(at.Value)), nil
				}
			}
		}
	}
	return 0, fmt.Errorf("no route to %s", ip)
}
