package listen

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestPlainHTTPAddr(t *testing.T) {
	for a, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "10.8.0.1": true, "172.16.3.4": true, "192.168.1.5": true, "100.64.0.7": true,
		"fd7a:115c:a1e0::1": true, "::ffff:10.8.0.1": true,
		"8.8.8.8": false, "169.254.1.1": false, "fe80::1": false, "2001:db8::1": false, "100.128.0.1": false,
	} {
		if got := PlainHTTPAddr(netip.MustParseAddr(a)); got != want {
			t.Errorf("PlainHTTPAddr(%s) = %v", a, got)
		}
	}
}

// Plain http to "localhost" is dialled on its loopback addresses only; to any other name it is
// refused; nothing goes through a proxy.
func TestServerTransportNames(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	local := "http://localhost:" + port
	c := &http.Client{Transport: ServerTransport(nil, local)}
	resp, err := c.Get(local + "/")
	if err != nil {
		t.Fatalf("localhost: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "ok" {
		t.Errorf("localhost answered %q", b)
	}
	if _, err := ServerTransport(nil, local).DialContext(context.Background(), "tcp", "127.0.0.1:"+port); err == nil {
		t.Error("dialled another address than localhost's")
	}
	named := ServerTransport(nil, "http://box.example:7777")
	if _, err := named.DialContext(context.Background(), "tcp", "box.example:7777"); err == nil || !strings.Contains(err.Error(), "could resolve anywhere") {
		t.Errorf("a name over plain http: %v", err)
	}
	for _, s := range []string{"https://box.example", "http://127.0.0.1:7777", "http://10.255.255.1:7777", local} {
		if ServerTransport(nil, s).Proxy != nil {
			t.Errorf("%s: proxied", s)
		}
	}
}

// An address of this computer itself never leaves it: its route is the loopback interface.
func TestMeshRouteOwnAddress(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("route lookups need Linux")
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err != nil || p.Addr().IsLoopback() || p.Addr().IsLinkLocalUnicast() {
			continue
		}
		ifc, err := MeshRoute(p.Addr())
		if err != nil || !ifc.Loopback {
			t.Errorf("this computer's own %s: %+v %v", p.Addr(), ifc, err)
		}
		return
	}
	t.Skip("no address but loopback here")
}

// Plain http to this computer's own mesh address (swbctl on the server, SB_ADDR as the setup
// printed it) reaches it: a socket bound to lo would send from 127.0.0.1 and never be answered.
// Nothing listens on the port here, so the answer is a refusal, at once, not a timeout.
func TestServerTransportOwnAddress(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("route lookups need Linux")
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err != nil || !p.Addr().Is4() || !PlainHTTPAddr(p.Addr()) || p.Addr().IsLoopback() {
			continue
		}
		l, err := net.Listen("tcp", "127.0.0.1:0") // (a port free here, closed again)
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		server := "http://" + netip.AddrPortFrom(p.Addr(), uint16(port)).String()
		tr := ServerTransport(nil, server)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err = tr.DialContext(ctx, "tcp", strings.TrimPrefix(server, "http://"))
		if err == nil || !strings.Contains(err.Error(), "connection refused") {
			t.Fatalf("dialling this computer's own %s: %v", p.Addr(), err)
		}
		return
	}
	t.Skip("no private address of this computer's own here")
}

func TestLoopbackIface(t *testing.T) {
	sys := System{Ifaces: []Iface{{Name: "eth0", Index: 2}, {Name: "lo", Index: 1, Loopback: true}}}
	if ifc, err := loopbackIface(sys, netip.MustParseAddr("10.8.0.1")); err != nil || ifc.Name != "lo" {
		t.Errorf("%+v %v", ifc, err)
	}
	if _, err := loopbackIface(System{Ifaces: sys.Ifaces[:1]}, netip.MustParseAddr("10.8.0.1")); err == nil {
		t.Error("no loopback interface, yet one was found")
	}
}
