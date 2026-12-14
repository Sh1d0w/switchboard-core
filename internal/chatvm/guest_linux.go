package chatvm

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/vsock"
)

// The guest agent (`swbctl vm guest`), inside a chat's Docker VM, as root: it mounts the
// chat's disk and workspace, starts Docker, relays the guest's proxy traffic to the host, and
// answers the host on its vsock port. Every connection starts with one line, "<token> <op>
// [arg]": docker (then the Docker API), dial <port> (a published port), stats, shutdown.

const (
	dataDev   = "/dev/disk/by-id/virtio-sbdata"
	proxyAddr = "198.18.0.1" // (the dummy sbproxy address containers reach the proxy at)
)

// relayMirror is the containers' registry cache (ContainerMirrorAddr; tests: their own): a
// proxy request for it is served here, never sent to the host's proxy.
var relayMirror = ContainerMirrorAddr

// The guest agent's ways out, which the compose tier's engine agent (engine_linux.go) sets
// to its own: Docker's socket, the host's ports (vsock in a VM, unix sockets beside an
// engine), and what shutdown does.
var (
	guestDocker = "/run/docker.sock"
	dialHost    = func(ctx context.Context, port uint32) (net.Conn, error) { return vsock.Dial(ctx, vsock.CIDHost, port) }
	guestOff    = func() { _ = exec.Command("systemctl", "--no-block", "poweroff").Run() }
)

// Guest runs the guest agent until the guest powers off.
func Guest(seedPath string) error {
	log.SetFlags(0)
	log.SetPrefix("sb-guest: ")
	s, err := ReadSeed(seedPath)
	if err != nil {
		return err
	}
	if err := guestMounts(s); err != nil {
		return err
	}
	if err := guestNetwork(s); err != nil {
		return err
	}
	ln, err := vsock.Listen(vsock.CIDAny, s.AgentPort)
	if err != nil {
		return err
	}
	if err := run("systemctl", "start", "docker.service"); err != nil {
		return err
	}
	if err := waitDocker(context.Background(), time.Minute); err != nil {
		return err
	}
	log.Printf("ready")
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go serveHost(c, s)
	}
}

// guestNetwork: loopback up, the proxy's dummy address, and the relays of the proxy and the
// registry cache to the host.
func guestNetwork(s Seed) error {
	if err := run("ip", "link", "set", "lo", "up"); err != nil {
		return err
	}
	if err := run("ip", "link", "add", "sbproxy", "type", "dummy"); err != nil {
		return err
	}
	if err := run("ip", "addr", "add", proxyAddr+"/32", "dev", "sbproxy"); err != nil {
		return err
	}
	if err := run("ip", "link", "set", "sbproxy", "up"); err != nil {
		return err
	}
	for _, a := range []string{"127.0.0.1:3128", proxyAddr + ":3128"} {
		ln, err := net.Listen("tcp", a)
		if err != nil {
			return err
		}
		go forwardToHost(ln, s.EgressPort)
	}
	if s.MirrorPort != 0 { // (the registry cache: containerd's mirror for every registry, hosts.toml)
		if ln, err := net.Listen("tcp", MirrorAddr); err != nil {
			log.Printf("registry cache: %v (pulls go to the registries)", err)
		} else {
			go forwardPlain(ln, s.MirrorPort)
		}
		// and the containers' (k3s, kind, BuildKit: guestmirror.go)
		if ln, err := net.Listen("tcp", ContainerMirrorAddr); err != nil {
			log.Printf("registry cache for containers: %v (their pulls go to the registries)", err)
		} else {
			port := s.MirrorPort
			srv := &http.Server{Handler: containerMirror(func(ctx context.Context) (net.Conn, error) { return dialHost(ctx, port) }),
				ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute, ErrorLog: log.New(io.Discard, "", 0)}
			go func() { _ = srv.Serve(ln) }()
		}
	}
	return nil
}

func run(name string, args ...string) error {
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// guestMounts: the chat's disk (made at its first boot) for Docker's state, and the chat's
// workspace over virtiofs at the chat's own path.
func guestMounts(s Seed) error {
	var dev string
	for range 100 {
		if _, err := os.Stat(dataDev); err == nil {
			dev = dataDev
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if dev == "" {
		return errors.New("the chat's disk isn't there")
	}
	if !isExt4(dev) {
		if err := run("mkfs.ext4", "-q", "-L", "sbdata", "-E", "lazy_itable_init=1,lazy_journal_init=1,nodiscard", dev); err != nil {
			return err
		}
	}
	if err := os.MkdirAll("/var/lib/sb", 0o700); err != nil {
		return err
	}
	if err := run("mount", "-o", "discard,noatime", dev, "/var/lib/sb"); err != nil {
		return err
	}
	for _, d := range []string{"docker", "containerd"} {
		if err := os.MkdirAll("/var/lib/sb/"+d, 0o710); err != nil {
			return err
		}
		if err := run("mount", "--bind", "/var/lib/sb/"+d, "/var/lib/"+d); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.Work, 0o755); err != nil {
		return err
	}
	return run("mount", "-t", "virtiofs", "work", s.Work)
}

// isExt4: the device holds an ext4 (or ext2/3) file system (its superblock's magic).
func isExt4(dev string) bool {
	f, err := os.Open(dev)
	if err != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, 2)
	if _, err := f.ReadAt(b, 1024+56); err != nil {
		return false
	}
	return b[0] == 0x53 && b[1] == 0xEF
}

// forwardToHost sends each connection to the host's egress proxy over vsock.
func forwardToHost(ln net.Listener, port uint32) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go relayProxy(c, port)
	}
}

// forwardPlain relays each connection to the host's port as it is.
func forwardPlain(ln net.Listener, port uint32) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			v, err := dialHost(ctx, port)
			cancel()
			if err != nil {
				c.Close()
				return
			}
			splice(c, v, nil, nil)
		}()
	}
}

// relayProxy serves one proxy connection: to a container of this VM itself (guestproxy.go),
// or on to the host's egress proxy, which applies the chat's network policy.
func relayProxy(c net.Conn, port uint32) {
	br := bufio.NewReaderSize(c, 8192)
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
	line, err := br.ReadSlice('\n')
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return
	}
	first := string(line)
	if method, host, p, origin, ok := proxyTarget(first); ok {
		if net.JoinHostPort(host, p) == relayMirror { // (the registry cache, asked by a client that ignores NO_PROXY)
			serveLocal(c, br, method, origin, relayMirror)
			return
		}
		var src net.IP
		if ta, ok := c.RemoteAddr().(*net.TCPAddr); ok {
			src = ta.IP
		}
		if addr, local := lookupLocal(src, host); local {
			serveLocal(c, br, method, origin, net.JoinHostPort(addr, p))
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	v, err := dialHost(ctx, port)
	cancel()
	if err != nil {
		c.Close()
		return
	}
	if _, err := io.WriteString(v, first); err != nil {
		c.Close()
		v.Close()
		return
	}
	splice(c, v, br, nil)
}

// lookupLocal asks the VM's Docker where host is, as seen from src (guestproxy.go): its
// list, then each container's own details for its addresses and the names it answers to on
// a network (a compose service's name is one of those aliases, which the list leaves out,
// and a container just started can be in the list without its address yet).
func lookupLocal(src net.IP, host string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, err := dockerGet(ctx, "/containers/json")
	if err != nil {
		return "", false
	}
	var cs []guestContainer
	if json.Unmarshal(b, &cs) != nil {
		return "", false
	}
	if h := strings.ToLower(strings.TrimSuffix(host, ".")); net.ParseIP(host) == nil && h != "localhost" && !strings.HasSuffix(h, ".localhost") {
		for i := range cs {
			if b, err := dockerGet(ctx, "/containers/"+cs[i].ID+"/json"); err == nil {
				var full guestContainer
				if json.Unmarshal(b, &full) == nil {
					full.Names = append(cs[i].Names, full.Name)
					cs[i] = full
				}
			}
		}
	}
	return localAddr(cs, src, host)
}

// serveLocal connects a proxy request to a container here: a CONNECT's tunnel, or the
// request itself in its path form, with the connection closed after its answer (a client's
// next request on it may be for another host).
func serveLocal(c net.Conn, br *bufio.Reader, method, origin, addr string) {
	tp := textproto.NewReader(br)
	_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
	h, err := tp.ReadMIMEHeader()
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return
	}
	t, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		log.Printf("proxy: %s: %v", addr, err)
		io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
		c.Close()
		return
	}
	if method == "CONNECT" {
		if _, err := io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
			c.Close()
			t.Close()
			return
		}
		splice(c, t, br, nil)
		return
	}
	for _, k := range []string{"Proxy-Connection", "Proxy-Authorization", "Connection", "Keep-Alive"} {
		h.Del(k)
	}
	h.Set("Connection", "close")
	var head strings.Builder
	head.WriteString(origin)
	for k, vs := range h {
		for _, v := range vs {
			head.WriteString(k + ": " + v + "\r\n")
		}
	}
	head.WriteString("\r\n")
	if _, err := io.WriteString(t, head.String()); err != nil {
		c.Close()
		t.Close()
		return
	}
	splice(c, t, br, nil)
}

func waitDocker(ctx context.Context, d time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	for {
		if c, err := (&net.Dialer{}).DialContext(ctx, "unix", guestDocker); err == nil {
			c.Close()
			if _, err := dockerGet(ctx, "/_ping"); err == nil {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("Docker didn't start in the VM")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

var guestClient = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", guestDocker)
}}}

func dockerGet(ctx context.Context, path string) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://docker"+path, nil)
	resp, err := guestClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s: %s", path, resp.Status)
	}
	return b, err
}

// GuestStats is what the guest tells the host about itself.
type GuestStats struct {
	Containers int      `json:"containers"` // running
	Ports      []uint16 `json:"ports"`      // TCP ports its containers publish
	MemUsed    int64    `json:"mem_used"`   // bytes (total less available)
}

func guestStats(ctx context.Context) GuestStats {
	var st GuestStats
	if b, err := dockerGet(ctx, "/containers/json"); err == nil {
		var cs []struct {
			Ports []struct {
				PublicPort uint16 `json:"PublicPort"`
				Type       string `json:"Type"`
			} `json:"Ports"`
		}
		_ = json.Unmarshal(b, &cs)
		st.Containers = len(cs)
		seen := map[uint16]bool{}
		for _, c := range cs {
			for _, p := range c.Ports {
				if p.Type == "tcp" && p.PublicPort != 0 && !seen[p.PublicPort] {
					seen[p.PublicPort] = true
					st.Ports = append(st.Ports, p.PublicPort)
				}
			}
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		var total, avail int64
		for _, l := range strings.Split(string(b), "\n") {
			f := strings.Fields(l)
			if len(f) >= 2 {
				n, _ := strconv.ParseInt(f[1], 10, 64)
				switch f[0] {
				case "MemTotal:":
					total = n * 1024
				case "MemAvailable:":
					avail = n * 1024
				}
			}
		}
		st.MemUsed = total - avail
	}
	return st
}

func serveHost(c net.Conn, s Seed) {
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReaderSize(c, 4096)
	line, err := br.ReadString('\n')
	if err != nil {
		c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	f := strings.Fields(line)
	if len(f) < 2 || subtle.ConstantTimeCompare([]byte(f[0]), []byte(s.Token)) != 1 {
		c.Close()
		return
	}
	switch f[1] {
	case "docker":
		d, err := net.Dial("unix", guestDocker)
		if err != nil {
			fmt.Fprintf(c, "ERR %v\n", err)
			c.Close()
			return
		}
		if _, err := io.WriteString(c, "OK\n"); err != nil {
			c.Close()
			d.Close()
			return
		}
		splice(c, d, br, nil)
	case "dial":
		port, err := strconv.ParseUint(get(f, 2), 10, 16)
		if err != nil || port == 0 {
			c.Close()
			return
		}
		d, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.FormatUint(port, 10)), 5*time.Second)
		if err != nil {
			fmt.Fprintf(c, "ERR %v\n", err)
			c.Close()
			return
		}
		if _, err := io.WriteString(c, "OK\n"); err != nil {
			c.Close()
			d.Close()
			return
		}
		splice(c, d, br, nil)
	case "stats":
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		b, _ := json.Marshal(guestStats(ctx))
		cancel()
		_, _ = c.Write(append(b, '\n'))
		c.Close()
	case "shutdown":
		_, _ = io.WriteString(c, "OK\n")
		c.Close()
		guestOff()
	default:
		c.Close()
	}
}

func get(f []string, i int) string {
	if i < len(f) {
		return f[i]
	}
	return ""
}
