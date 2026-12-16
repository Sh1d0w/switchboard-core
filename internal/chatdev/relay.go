package chatdev

import (
	"container/list"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The relay runs in the device's empty network namespace and is the guest's only way out
// (design §3.4, measured in spike S2). The emulator is started with
// `-http-proxy http://127.0.0.1:3128 -dns-server 127.0.0.1`: every guest TCP connection,
// whatever its address (10.0.2.2 and 127.0.0.1 included), reaches the proxy as
// `CONNECT address:port` (or an absolute-URI request for port 80), and the guest's DNS
// queries reach the DNS listener. The DNS answers every A query with an address from
// 198.18.0.0/15 that it maps to the name asked (AAAA and the rest: no data), so the proxy can
// hand the chat's egress proxy a host name ("CONNECT example.com:443"), which decides as it
// does for the chat itself. An address the DNS didn't hand out is refused: no literal
// address, no loopback port, no mesh address gets through. No DNS query leaves the machine.

const fakeNames = 8192 // names kept, least recently used out

var fakeNet = netip.MustParsePrefix("198.18.0.0/15")

// quietHosts are the Android platform's own background hosts (connectivity checks, time,
// check-in, Play services' housekeeping), measured on an idle Google APIs device: they are
// still decided by the chat's network rules, but a refusal isn't reported to the chat, so
// its "refused hosts" show what the app under test asked for. Hosts an app could use itself
// (www.google.com, www.gstatic.com, fonts.gstatic.com, dl.google.com, app-measurement.com,
// firebaseinstallations, www.googleapis.com, storage.googleapis.com) aren't on the list.
// The machine side decides it from the host the egress proxy refused (Quiet): nothing the
// guest sends can mark a refusal quiet.
var quietHosts = []string{
	"connectivitycheck.gstatic.com", "connectivitycheck.android.com", "clients1.google.com", "clients3.google.com",
	"clients4.google.com", "time.android.com", "android.googleapis.com",
	"android.clients.google.com", "play.googleapis.com", "gmscompliance-pa.googleapis.com", "geller-pa.googleapis.com",
	"remoteprovisioning.googleapis.com", "digitalassetlinks.googleapis.com", "clientservices.googleapis.com",
	"instantmessaging-pa.googleapis.com", "mtalk.google.com", "inbox.google.com", "update.googleapis.com",
	"tachyon-playground-autopush-grpc.sandbox.googleapis.com", "lamssettings-pa.googleapis.com",
	"semanticlocation-pa.googleapis.com", "growth-pa.googleapis.com", "notifications-pa.googleapis.com",
	"people-pa.googleapis.com", "auditrecording-pa.googleapis.com", "playatoms-pa.googleapis.com",
}

// Quiet: a refusal of host isn't reported to the chat.
func Quiet(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, q := range quietHosts {
		if host == q {
			return true
		}
	}
	return false
}

// fakeDNS maps names to addresses of 198.18.0.0/15.
type fakeDNS struct {
	mu     sync.Mutex
	byName map[string]*list.Element
	byAddr map[netip.Addr]*list.Element
	lru    *list.List // front: most recent; values *fakeEntry
	next   uint32
}

type fakeEntry struct {
	name string
	addr netip.Addr
}

func newFakeDNS() *fakeDNS {
	return &fakeDNS{byName: map[string]*list.Element{}, byAddr: map[netip.Addr]*list.Element{}, lru: list.New()}
}

func (f *fakeDNS) addr(name string) netip.Addr {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e, ok := f.byName[name]; ok {
		f.lru.MoveToFront(e)
		return e.Value.(*fakeEntry).addr
	}
	if f.lru.Len() >= fakeNames { // (the oldest name goes, and its address with it)
		e := f.lru.Back()
		fe := e.Value.(*fakeEntry)
		delete(f.byName, fe.name)
		delete(f.byAddr, fe.addr)
		f.lru.Remove(e)
	}
	var a netip.Addr
	for {
		f.next = f.next%(1<<17-2) + 1 // 198.18.0.1 … 198.19.255.254
		b := fakeNet.Addr().As4()
		v := binary.BigEndian.Uint32(b[:]) + f.next
		binary.BigEndian.PutUint32(b[:], v)
		a = netip.AddrFrom4(b)
		if _, used := f.byAddr[a]; !used {
			break
		}
	}
	e := f.lru.PushFront(&fakeEntry{name: name, addr: a})
	f.byName[name], f.byAddr[a] = e, e
	return a
}

func (f *fakeDNS) name(a netip.Addr) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.byAddr[a.Unmap()]
	if !ok {
		return "", false
	}
	f.lru.MoveToFront(e)
	return e.Value.(*fakeEntry).name, true
}

// validName: a host name the proxy may pass on (letters, digits, '-', '.', '_'), never one
// that reads as an address (127.1, 2130706433, 0x7f.1: a last label of digits or hex) or
// localhost.
func validName(n string) bool {
	if n == "" || len(n) > 253 || n == "localhost" || strings.HasSuffix(n, ".localhost") {
		return false
	}
	labels := strings.Split(n, ".")
	last := labels[len(labels)-1]
	if strings.Trim(last, "0123456789") == "" || strings.HasPrefix(last, "0x") {
		return false
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 {
			return false
		}
		for _, c := range l {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return false
			}
		}
	}
	return true
}

// answer builds the reply to one DNS query (nil: no reply).
func (f *fakeDNS) answer(q []byte) []byte {
	if len(q) < 12 || q[2]&0x80 != 0 || binary.BigEndian.Uint16(q[4:]) != 1 {
		return nil
	}
	var labels []string
	i := 12
	for i < len(q) && q[i] != 0 {
		l := int(q[i])
		if l&0xC0 != 0 || i+1+l > len(q) {
			return nil
		}
		labels = append(labels, string(q[i+1:i+1+l]))
		i += 1 + l
	}
	if i+5 > len(q) {
		return nil
	}
	qtype := binary.BigEndian.Uint16(q[i+1:])
	qclass := binary.BigEndian.Uint16(q[i+3:])
	qend := i + 5
	name := strings.ToLower(strings.Join(labels, "."))
	resp := make([]byte, 0, qend+16)
	resp = append(resp, q[0], q[1], 0x81|q[2]&0x01, 0x80, 0, 1, 0, 0, 0, 0, 0, 0)
	resp = append(resp, q[12:qend]...)
	switch {
	case qtype == 1 && qclass == 1 && validName(name):
		a := f.addr(name).As4()
		binary.BigEndian.PutUint16(resp[6:], 1)
		resp = append(resp, 0xC0, 12, 0, 1, 0, 1, 0, 0, 0, 30, 0, 4, a[0], a[1], a[2], a[3])
	case !validName(name):
		resp[3] = 0x83 // NXDOMAIN
	}
	return resp
}

// relay is the device namespace's proxy and DNS: the proxy half is the shared one
// (internal/sidecar), with the device's rule for where a request goes (target).
type relay struct {
	dns *fakeDNS
	px  *sidecar.Proxy
}

// newRelay: egress is the chat's egress (nil or failing: refused).
func newRelay(egress func(ctx context.Context) (net.Conn, error)) *relay {
	r := &relay{dns: newFakeDNS()}
	r.px = sidecar.NewProxy(r.target, egress)
	return r
}

// serveDNS answers queries on pc until it's closed.
func (r *relay) serveDNS(pc net.PacketConn) {
	buf := make([]byte, 1500)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		if a := r.dns.answer(buf[:n]); a != nil {
			_, _ = pc.WriteTo(a, from)
		}
	}
}

// serveProxy accepts the emulator's proxy connections on ln until it's closed.
func (r *relay) serveProxy(ln net.Listener) { r.px.Serve(ln) }

// target is where a request goes once its fake address is a name again.
func (r *relay) target(hostport string) (host, port string, err error) {
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return "", "", err
	}
	a, err := netip.ParseAddr(h)
	if err != nil { // (a name: the emulator passes addresses, but a guest's own proxy setting passes names)
		h = strings.ToLower(strings.TrimSuffix(h, "."))
		if !validName(h) {
			return "", "", fmt.Errorf("%q isn't a host name", h)
		}
		return h, p, nil
	}
	n, ok := r.dns.name(a)
	if !ok {
		return "", "", fmt.Errorf("%s isn't an address this device's DNS handed out", a)
	}
	return n, p, nil
}

// closeWrite ends c's sending half.
func closeWrite(c net.Conn) { sidecar.CloseWrite(c) }
