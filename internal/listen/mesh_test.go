package listen

import (
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"
)

// a Mesh whose system and binds are made up: binds are real listeners on 127.0.0.1
type fakeNet struct {
	mu    sync.Mutex
	sys   System
	binds []string
}

func (f *fakeNet) mesh(t *testing.T, specs []Spec, allow []netip.Prefix) (*Mesh, chan net.Listener) {
	served := make(chan net.Listener, 16)
	m := NewMesh(specs, allow, func(l net.Listener) { served <- l })
	m.read = func() (System, error) { f.mu.Lock(); defer f.mu.Unlock(); return f.sys, nil }
	m.bind = func(index int, ap netip.AddrPort) (net.Listener, error) {
		f.mu.Lock()
		f.binds = append(f.binds, fmt.Sprint(index)+"="+ap.String())
		f.mu.Unlock()
		return net.Listen("tcp", "127.0.0.1:0")
	}
	t.Cleanup(m.Close)
	return m, served
}

func TestMeshStartRefusesUnsafe(t *testing.T) {
	for _, name := range []string{"eth0", "docker0", "lo", "pub0", "gw0"} {
		f := &fakeNet{sys: testSystem()}
		m, _ := f.mesh(t, []Spec{{Iface: name, Port: 7777}}, nil)
		if err := m.Start(); err == nil {
			t.Errorf("%s: started", name)
		}
		if len(f.binds) != 0 {
			t.Errorf("%s: bound %v", name, f.binds)
		}
	}
	// -allow-cidr over Docker's network
	f := &fakeNet{sys: testSystem()}
	m, _ := f.mesh(t, []Spec{{Iface: "wg0", Port: 7777}}, pfx("172.17.0.0/16"))
	if err := m.Start(); err == nil {
		t.Error("an -allow-cidr over docker0 started")
	}
}

func TestMeshLifecycle(t *testing.T) {
	sys := testSystem()
	full := sys.Ifaces
	sys.Ifaces = full[:4] // wg0 isn't up yet
	f := &fakeNet{sys: sys}
	m, served := f.mesh(t, []Spec{{Iface: "wg0", Port: 7777}}, nil)
	if err := m.Start(); err != nil {
		t.Fatalf("an absent interface should be waited for: %v", err)
	}
	if st := m.Status()[0]; st.Up || !strings.Contains(st.Error, "waiting") {
		t.Errorf("status: %+v", st)
	}
	set := func(fn func(*System)) {
		f.mu.Lock()
		fn(&f.sys)
		f.mu.Unlock()
		if err := m.reconcile(false); err != nil {
			t.Logf("reconcile: %v", err)
		}
	}
	// it comes up: bound on its address
	set(func(s *System) { s.Ifaces = full })
	if got := m.Addrs(); len(got) != 1 || got[0].String() != "10.8.0.1:7777" {
		t.Fatalf("addrs: %v", got)
	}
	l1 := <-served
	if st := m.Status()[0]; !st.Up || st.Sources[0] != "10.8.0.0/24" {
		t.Errorf("status: %+v", st)
	}
	// nothing changed: not bound again
	set(func(*System) {})
	if len(f.binds) != 1 {
		t.Errorf("rebound for nothing: %v", f.binds)
	}
	// a connection is open when the interface turns unsafe: both close
	l1.(*filtered).setSources(pfx("127.0.0.0/8"))
	c, err := net.Dial("tcp", l1.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	sc, err := l1.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	set(func(s *System) { s.Routes = map[int][]netip.Prefix{5: pfx("0.0.0.0/0")} })
	if st := m.Status()[0]; st.Up || !strings.Contains(st.Error, "default route") || len(m.Addrs()) != 0 {
		t.Errorf("unsafe but up: %+v %v", st, m.Addrs())
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err != io.EOF && !isReset(err) {
		t.Errorf("the connection stayed open: %v", err)
	}
	if _, err := l1.Accept(); err == nil {
		t.Error("the listener stayed open")
	}
	// safe again, then re-created with another index (a new device): bound again each time
	set(func(s *System) { s.Routes = testSystem().Routes })
	<-served
	set(func(s *System) {
		ifs := append([]Iface(nil), full...)
		ifs[4].Index = 99
		s.Ifaces = ifs
	})
	<-served
	// its address changes: bound on the new one
	set(func(s *System) {
		ifs := append([]Iface(nil), s.Ifaces...)
		ifs[4].Prefixes = pfx("10.8.1.1/24")
		s.Ifaces = ifs
	})
	<-served
	if got := m.Addrs(); len(got) != 1 || got[0].String() != "10.8.1.1:7777" {
		t.Errorf("addrs after the change: %v", got)
	}
	if len(f.binds) != 4 {
		t.Errorf("binds: %v", f.binds)
	}
	// agents may not reach any network it ever had
	deny := m.Denied()
	for _, want := range []string{"10.8.0.0/24", "10.8.1.0/24"} {
		found := false
		for _, p := range deny {
			found = found || p.String() == want
		}
		if !found {
			t.Errorf("denied %v lacks %s", deny, want)
		}
	}
	// renamed away: closed, waited for
	set(func(s *System) {
		ifs := append([]Iface(nil), s.Ifaces...)
		ifs[4].Name = "wg9"
		s.Ifaces = ifs
	})
	if st := m.Status()[0]; st.Up || len(m.Addrs()) != 0 {
		t.Errorf("renamed but up: %+v", st)
	}
}

func isReset(err error) bool { return err != nil && strings.Contains(err.Error(), "reset") }

// Connections from outside the interface's networks are closed before anything is read.
func TestFilteredDropsOutsiders(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := NewMesh(nil, nil, nil)
	l := &filtered{Listener: ln, iface: "wg0", m: m, conns: map[net.Conn]struct{}{}}
	defer l.Close()
	l.setSources(pfx("10.8.0.0/24"))
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			accepted <- c
		}
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err != io.EOF && !isReset(err) {
		t.Errorf("an outsider's connection stayed open: %v", err)
	}
	select {
	case <-accepted:
		t.Fatal("an outsider was accepted")
	case <-time.After(100 * time.Millisecond):
	}
	if m.drops.Load() != 1 {
		t.Errorf("drops: %d", m.drops.Load())
	}
	// from inside: accepted (IPv4-mapped too)
	l.setSources(pfx("127.0.0.0/8"))
	c2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	select {
	case sc := <-accepted:
		sc.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("an insider wasn't accepted")
	}
}
