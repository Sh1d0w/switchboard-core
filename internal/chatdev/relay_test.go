package chatdev

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// dnsQuery builds a query for name of type qtype.
func dnsQuery(id uint16, name string, qtype uint16) []byte {
	q := []byte{byte(id >> 8), byte(id), 1, 0, 0, 1, 0, 0, 0, 0, 0, 0}
	for _, l := range strings.Split(name, ".") {
		q = append(q, byte(len(l)))
		q = append(q, l...)
	}
	q = append(q, 0, byte(qtype>>8), byte(qtype), 0, 1)
	return q
}

func answerAddr(t *testing.T, a []byte) (netip.Addr, bool) {
	t.Helper()
	if len(a) < 12 {
		t.Fatalf("short answer %x", a)
	}
	if binary.BigEndian.Uint16(a[6:]) == 0 {
		return netip.Addr{}, false
	}
	return netip.AddrFrom4([4]byte(a[len(a)-4:])), true
}

func TestFakeDNS(t *testing.T) {
	f := newFakeDNS()
	a1, ok := answerAddr(t, f.answer(dnsQuery(7, "Example.COM", 1)))
	if !ok || !fakeNet.Contains(a1) {
		t.Fatalf("A example.com = %v %v", a1, ok)
	}
	a2, _ := answerAddr(t, f.answer(dnsQuery(8, "example.com", 1)))
	if a1 != a2 {
		t.Fatalf("the same name got two addresses: %v %v", a1, a2)
	}
	if n, ok := f.name(a1); !ok || n != "example.com" {
		t.Fatalf("name(%v) = %q %v", a1, n, ok)
	}
	if _, ok := answerAddr(t, f.answer(dnsQuery(9, "example.com", 28))); ok {
		t.Fatal("AAAA answered: the guest must get no IPv6 address")
	}
	for _, bad := range []string{"localhost", "127.1", "2130706433", "x.0x7f", "foo.localhost"} {
		if a := f.answer(dnsQuery(10, bad, 1)); a == nil || a[3]&0x0f != 3 {
			t.Errorf("%q: answer %x, want NXDOMAIN", bad, a)
		}
	}
	if f.answer([]byte{1, 2, 3}) != nil {
		t.Fatal("a malformed query answered")
	}
	if f.answer(append(dnsQuery(11, "a.b", 1)[:2], 0x80)) != nil { // (an answer, not a query)
		t.Fatal("a response answered")
	}
}

func TestFakeDNSEvicts(t *testing.T) {
	f := newFakeDNS()
	first := f.addr("n0.example")
	for i := 1; i <= fakeNames; i++ {
		f.addr("n" + itoa(i) + ".example")
	}
	if _, ok := f.name(first); ok {
		t.Fatal("the oldest name wasn't evicted")
	}
	if len(f.byName) != fakeNames || len(f.byAddr) != fakeNames || f.lru.Len() != fakeNames {
		t.Fatalf("sizes %d %d %d", len(f.byName), len(f.byAddr), f.lru.Len())
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

// fakeEgress is a stand-in for the chat's egress proxy: it records what it's asked and allows
// only allow, answering an allowed CONNECT by echoing.
type fakeEgress struct {
	mu    sync.Mutex
	asked []string
	allow string
}

func (e *fakeEgress) serve(t *testing.T) func(ctx context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			br := bufio.NewReader(b)
			req, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			target := req.Host
			if req.Method != http.MethodConnect {
				target = req.URL.String()
			}
			e.mu.Lock()
			e.asked = append(e.asked, req.Method+" "+target)
			e.mu.Unlock()
			host, _, _ := net.SplitHostPort(req.Host)
			if host == "" {
				host = req.URL.Hostname()
			}
			if host != e.allow {
				io.WriteString(b, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
				return
			}
			if req.Method == http.MethodConnect {
				io.WriteString(b, "HTTP/1.1 200 OK\r\n\r\n")
				io.Copy(b, br) // echo
				return
			}
			io.WriteString(b, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
		}()
		return a, nil
	}
}

func proxyServe(t *testing.T, r *relay) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go r.serveProxy(ln)
	return ln.Addr().String()
}

func TestRelayConnect(t *testing.T) {
	eg := &fakeEgress{allow: "example.com"}
	r := newRelay(eg.serve(t))
	addr := proxyServe(t, r)
	fake := r.dns.addr("example.com")

	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "CONNECT "+fake.String()+":443 HTTP/1.1\r\nHost: "+fake.String()+":443\r\n\r\n")
	br := bufio.NewReader(c)
	line, _ := br.ReadString('\n')
	if !strings.Contains(line, " 200 ") {
		t.Fatalf("CONNECT to a handed-out address: %q", line)
	}
	for l, _ := br.ReadString('\n'); l != "\r\n" && l != ""; l, _ = br.ReadString('\n') {
	}
	io.WriteString(c, "ping")
	buf := make([]byte, 4)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("tunnel: %q %v", buf, err)
	}
	eg.mu.Lock()
	asked := strings.Join(eg.asked, ";")
	eg.mu.Unlock()
	if asked != "CONNECT example.com:443" {
		t.Fatalf("the egress was asked %q, want the name", asked)
	}
}

func TestRelayRefuses(t *testing.T) {
	eg := &fakeEgress{allow: "example.com"}
	r := newRelay(eg.serve(t))
	addr := proxyServe(t, r)
	r.dns.addr("example.com")
	other := r.dns.addr("other.example")
	cases := map[string]string{
		"a literal address":          "1.1.1.1:443",
		"the host's loopback":        "10.0.2.2:5554",
		"loopback":                   "127.0.0.1:8554",
		"an address not handed out":  "198.18.200.200:443",
		"IPv6":                       "[2001:db8::1]:443",
		"a name with an address end": "127.1:443",
		"a name the policy refuses":  other.String() + ":443",
	}
	for what, target := range cases {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(c, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n")
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		line, _ := bufio.NewReader(c).ReadString('\n')
		c.Close()
		if !strings.Contains(line, " 403 ") {
			t.Errorf("%s (%s): %q, want 403", what, target, line)
		}
	}
	eg.mu.Lock()
	defer eg.mu.Unlock()
	for _, a := range eg.asked {
		if a != "CONNECT other.example:443" {
			t.Errorf("the egress was asked %q: only names the DNS handed out may reach it", a)
		}
	}
}

func TestRelayNoNetwork(t *testing.T) {
	r := newRelay(nil)
	addr := proxyServe(t, r)
	fake := r.dns.addr("example.com")
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "CONNECT "+fake.String()+":443 HTTP/1.1\r\n\r\n")
	line, _ := bufio.NewReader(c).ReadString('\n')
	if !strings.Contains(line, " 502 ") {
		t.Fatalf("without an egress: %q, want 502", line)
	}
}

func TestRelayForward(t *testing.T) {
	eg := &fakeEgress{allow: "example.com"}
	r := newRelay(eg.serve(t))
	addr := proxyServe(t, r)
	fake := r.dns.addr("example.com")
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET http://"+fake.String()+"/x HTTP/1.1\r\nHost: "+fake.String()+"\r\nProxy-Connection: keep-alive\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(b) != "ok" {
		t.Fatalf("%d %q", resp.StatusCode, b)
	}
	eg.mu.Lock()
	defer eg.mu.Unlock()
	if len(eg.asked) != 1 || eg.asked[0] != "GET http://example.com/x" {
		t.Fatalf("asked %q", eg.asked)
	}
}

func TestQuiet(t *testing.T) {
	if !Quiet("connectivitycheck.gstatic.com") || !Quiet("TIME.android.com.") {
		t.Fatal("the platform's own hosts aren't quiet")
	}
	for _, h := range []string{"www.google.com", "fonts.gstatic.com", "example.com", "firebaseinstallations.googleapis.com"} {
		if Quiet(h) {
			t.Errorf("%s is quiet: an app under test may use it", h)
		}
	}
}
