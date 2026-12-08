package listen

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Mesh runs the -listen-iface listeners: it binds them, and every 30 seconds checks each
// interface again: one that went away is waited for, one whose index or addresses changed is
// bound again, and one that became unsafe is closed (with its connections).
type Mesh struct {
	specs []Spec
	allow []netip.Prefix
	serve func(net.Listener) // hands a listener to the HTTP server
	read  func() (System, error)
	bind  func(index int, ap netip.AddrPort) (net.Listener, error)

	mu          sync.Mutex
	state       map[string]*ifState
	seen        []netip.Prefix // every network these interfaces ever had (agents may not reach them)
	snap        atomic.Pointer[snapshot]
	drops       atomic.Int64
	lastDropLog atomic.Int64
}

type ifState struct {
	index   int
	addrs   []netip.Addr
	sources []netip.Prefix
	lns     []*filtered
	err     error
}

type snapshot struct {
	addrs  []netip.AddrPort
	status []Status
	deny   []netip.Prefix
}

// NewMesh: serve is called with each listener (and again after a rebind).
func NewMesh(specs []Spec, allow []netip.Prefix, serve func(net.Listener)) *Mesh {
	m := &Mesh{specs: specs, allow: allow, serve: serve, read: ReadSystem, bind: bindDevice, state: map[string]*ifState{}}
	for _, s := range specs {
		m.state[s.Iface] = &ifState{err: ErrAbsent}
	}
	m.publish()
	return m
}

func bindDevice(index int, ap netip.AddrPort) (net.Listener, error) {
	lc := net.ListenConfig{Control: BindToIndex(index)}
	return lc.Listen(context.Background(), "tcp", ap.String())
}

// Precheck refuses, before the server starts anything, an interface that's there but unsafe
// and an -allow-cidr over a network that isn't a mesh.
func Precheck(specs []Spec, allow []netip.Prefix) error {
	sys, err := ReadSystem()
	if err != nil {
		return err
	}
	names := make([]string, len(specs))
	for i, s := range specs {
		names[i] = s.Iface
	}
	if err := CheckAllow(sys, allow, names); err != nil {
		return err
	}
	for _, s := range specs {
		if _, err := Check(sys, s.Iface, s.AllowTap); err != nil && !errors.Is(err, ErrAbsent) {
			return err
		}
	}
	return nil
}

// Start checks and binds every interface once. An interface that's there but unsafe stops
// the server (a configuration mistake); one that isn't there yet is waited for.
func (m *Mesh) Start() error { return m.reconcile(true) }

// Run checks the interfaces again every 30 seconds until ctx ends, then closes the listeners.
func (m *Mesh) Run(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			m.Close()
			return
		case <-t.C:
			if err := m.reconcile(false); err != nil {
				log.Printf("mesh listeners: %v", err)
			}
		}
	}
}

func (m *Mesh) reconcile(startup bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	defer m.publish()
	sys, err := m.read()
	if err == nil {
		names := make([]string, len(m.specs))
		for i, s := range m.specs {
			names[i] = s.Iface
		}
		err = CheckAllow(sys, m.allow, names)
	}
	if err != nil { // can't tell: nothing is safe
		for _, s := range m.specs {
			m.down(s.Iface, err)
		}
		return err
	}
	for _, s := range m.specs {
		st := m.state[s.Iface]
		ifc, err := Check(sys, s.Iface, s.AllowTap)
		if err != nil {
			if startup && !errors.Is(err, ErrAbsent) {
				return err
			}
			if errors.Is(err, ErrAbsent) && st.err != ErrAbsent {
				log.Printf("mesh listener: waiting for %s (it isn't there or has no address)", s.Iface)
			}
			m.down(s.Iface, err)
			continue
		}
		addrs, sources := BindAddrs(ifc), Sources(ifc, m.allow)
		for _, p := range sources {
			if !slices.Contains(m.seen, p) {
				m.seen = append(m.seen, p)
			}
		}
		if len(st.lns) > 0 && st.index == ifc.Index && slices.Equal(st.addrs, addrs) {
			st.sources = sources // (a change of prefix length only)
			for _, l := range st.lns {
				l.setSources(sources)
			}
			continue
		}
		m.down(s.Iface, nil)
		var lns []*filtered
		for _, a := range addrs {
			ln, err := m.bind(ifc.Index, netip.AddrPortFrom(a, uint16(s.Port)))
			if err != nil {
				for _, l := range lns {
					l.Close()
				}
				lns = nil
				err = fmt.Errorf("listening on %s (%s): %w", s.Iface, a, err)
				if startup {
					return err
				}
				m.down(s.Iface, err)
				log.Print(err)
				break
			}
			lns = append(lns, &filtered{Listener: ln, iface: s.Iface, m: m, conns: map[net.Conn]struct{}{}})
		}
		if lns == nil {
			continue
		}
		*st = ifState{index: ifc.Index, addrs: addrs, sources: sources, lns: lns}
		for _, l := range lns {
			l.setSources(sources)
			log.Printf("listening on http://%s (%s; connections from %v only)", l.Addr(), s.Iface, sources)
			go m.serve(l)
		}
	}
	return nil
}

// down closes an interface's listeners and their connections.
func (m *Mesh) down(name string, why error) {
	st := m.state[name]
	if len(st.lns) > 0 {
		for _, l := range st.lns {
			l.Close()
		}
		if why != nil && !errors.Is(why, ErrAbsent) {
			log.Printf("mesh listener on %s closed: %v", name, why)
		} else if why != nil {
			log.Printf("mesh listener on %s closed: the interface went away", name)
		}
	}
	*st = ifState{err: why}
}

func (m *Mesh) publish() {
	s := &snapshot{deny: append(slices.Clone(m.allow), m.seen...)}
	for _, sp := range m.specs {
		st := m.state[sp.Iface]
		out := Status{Interface: sp.Iface, Port: sp.Port, Up: len(st.lns) > 0, Addresses: []string{}, Sources: []string{}}
		for _, a := range st.addrs {
			ap := netip.AddrPortFrom(a, uint16(sp.Port))
			s.addrs = append(s.addrs, ap)
			out.Addresses = append(out.Addresses, ap.String())
		}
		for _, p := range st.sources {
			out.Sources = append(out.Sources, p.String())
		}
		if errors.Is(st.err, ErrAbsent) {
			out.Error = "waiting for the interface (it isn't there or has no address)"
		} else if st.err != nil {
			out.Error = st.err.Error()
		}
		s.status = append(s.status, out)
	}
	m.snap.Store(s)
}

// Addrs: the addresses listened on now.
func (m *Mesh) Addrs() []netip.AddrPort { return m.snap.Load().addrs }

// Status: each listener, for whoami.
func (m *Mesh) Status() []Status { return m.snap.Load().status }

// Denied: the networks agents may never reach (the -allow-cidr ranges and every network the
// mesh interfaces had, also while they're down).
func (m *Mesh) Denied() []netip.Prefix { return m.snap.Load().deny }

// Close closes every listener and its connections.
func (m *Mesh) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.specs {
		m.down(s.Iface, nil)
	}
	m.publish()
}

func (m *Mesh) dropped(iface string, from netip.Addr) {
	m.drops.Add(1)
	now := time.Now().Unix()
	if last := m.lastDropLog.Load(); now-last >= 60 && m.lastDropLog.CompareAndSwap(last, now) {
		log.Printf("refused a connection on %s from %s: not from the mesh's networks (%d refused so far)", iface, from, m.drops.Load())
	}
}

// filtered accepts only connections from the interface's networks; the rest are closed at
// once, before a byte is read. It remembers its connections to close them with it.
type filtered struct {
	net.Listener
	iface   string
	m       *Mesh
	sources atomic.Pointer[[]netip.Prefix]
	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	closed  bool
}

func (l *filtered) setSources(p []netip.Prefix) { l.sources.Store(&p) }

func (l *filtered) allowed(a netip.Addr) bool {
	a = a.Unmap()
	if p := l.sources.Load(); p != nil {
		for _, n := range *p {
			if n.Contains(a) {
				return true
			}
		}
	}
	return false
}

func (l *filtered) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ta, ok := c.RemoteAddr().(*net.TCPAddr)
		if !ok || !l.allowed(ta.AddrPort().Addr()) {
			from := netip.Addr{}
			if ok {
				from = ta.AddrPort().Addr().Unmap()
			}
			c.Close()
			l.m.dropped(l.iface, from)
			continue
		}
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			c.Close()
			return nil, net.ErrClosed
		}
		tc := &trackedConn{Conn: c, l: l}
		l.conns[tc] = struct{}{}
		l.mu.Unlock()
		return tc, nil
	}
}

func (l *filtered) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	conns := l.conns
	l.conns = nil
	l.mu.Unlock()
	err := l.Listener.Close()
	for c := range conns {
		c.(*trackedConn).Conn.Close()
	}
	return err
}

type trackedConn struct {
	net.Conn
	l    *filtered
	once sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		c.l.mu.Lock()
		delete(c.l.conns, c)
		c.l.mu.Unlock()
	})
	return c.Conn.Close()
}
