package runner

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
)

// Every listener of the runner's names its class (listeners.ts): a .listen( anywhere but there
// fails the build, and so does a listenTCP without one of the three classes. A new listener of
// the runner's must say whether the chat's browser may reach it (browser-sidecar plan §4.3).
func TestEveryListenerIsClassified(t *testing.T) {
	listen := regexp.MustCompile(`\.listen\(`)
	call := regexp.MustCompile(`listenTCP\(([^)]*)`)
	class := regexp.MustCompile(`^[^,]+,\s*"(switchboard|browser|stack)"\s*,`)
	seen := 0
	err := fs.WalkDir(os.DirFS("."), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == "testdata") { // (tests' fixtures: not the runner)
			return fs.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".ts") && !strings.HasSuffix(p, ".js") && !strings.HasSuffix(p, ".mjs") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(b), "\n") {
			if listen.MatchString(line) && p != "listeners.ts" {
				t.Errorf("%s:%d: a listener outside listeners.ts (listenTCP names its class): %s", p, i+1, strings.TrimSpace(line))
			}
			for _, m := range call.FindAllStringSubmatch(line, -1) {
				if strings.HasPrefix(strings.TrimSpace(line), "export function listenTCP") {
					continue
				}
				seen++
				if !class.MatchString(m[1]) {
					t.Errorf("%s:%d: listenTCP without its class as a literal: %s", p, i+1, strings.TrimSpace(line))
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen < 4 { // (main.ts, sockrelay.ts, dockerports.ts, motion)
		t.Errorf("only %d listenTCP calls found", seen)
	}
}

// The runner's fixed list of Switchboard's ports is the manager's (chatweb.SwitchboardPorts):
// both refuse them.
func TestSwitchboardPortsAgree(t *testing.T) {
	b, err := os.ReadFile("listeners.ts")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`SWITCHBOARD_PORTS: readonly number\[\] = \[([0-9, ]+)\]`).FindSubmatch(b)
	if m == nil {
		t.Fatal("SWITCHBOARD_PORTS not found")
	}
	var ports []int
	for _, f := range strings.Split(string(m[1]), ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil {
			t.Fatal(err)
		}
		ports = append(ports, n)
	}
	if !slices.Equal(ports, chatweb.SwitchboardPorts) {
		t.Errorf("runner %v, manager %v", ports, chatweb.SwitchboardPorts)
	}
}

func nodeOrSkip(t *testing.T) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		skipOrFail(t, "node is not installed")
	}
	return node
}

// skipOrFail skips a test that can't run here. On GitHub's runners it can and must (go test
// says nothing of a skip, so a run that tested nothing would look like one that passed).
func skipOrFail(t *testing.T, why string) {
	t.Helper()
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		t.Fatal("this run must not skip this test: ", why)
	}
	t.Skip(why)
}

// startNode runs script (an ES module) under node; its first line of output is returned.
func startNode(t *testing.T, node, script string, env ...string) string {
	t.Helper()
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e", script)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line := make(chan string, 1)
	go func() {
		s := bufio.NewScanner(out)
		if s.Scan() {
			line <- s.Text()
		}
		close(line)
		_, _ = io.Copy(io.Discard, out)
	}()
	select {
	case l := <-line:
		return l
	case <-time.After(20 * time.Second):
		t.Fatal("node said nothing")
	}
	return ""
}

// The chat's browser reaches the chat's localhost through the runner (webrelay.ts): its parked
// connections answer the manager's dial lines; Switchboard's ports, the runner's own and a
// tool's in another process (registered with the runner) are refused; a server on ::1 only is
// reached.
func TestWebRelay(t *testing.T) {
	node := nodeOrSkip(t)
	dir := t.TempDir()
	web, reg := filepath.Join(dir, "web.sock"), filepath.Join(dir, "ports.sock")
	ln, err := net.Listen("unix", web)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	env := "SB_RUNNER_PORTS=" + reg
	// the host runner: the registry, a listener of its own, the relay
	own := startNode(t, node, fmt.Sprintf(`
const net = await import("node:net");
const { servePorts, listenTCP } = await import("./listeners.ts");
const { relayWeb } = await import("./webrelay.ts");
servePorts(process.env.SB_RUNNER_PORTS);
const p = await listenTCP(net.createServer(() => {}), "switchboard", 0, "127.0.0.1");
console.log(p);
await relayWeb(%q);`, web), env)
	// a tool's page server in another process (the MCP server's)
	tool := startNode(t, node, `
const net = await import("node:net");
const { listenTCP } = await import("./listeners.ts");
const p = await listenTCP(net.createServer(() => {}), "switchboard", 0, "127.0.0.1");
console.log(p);
setInterval(() => {}, 1000);`, env)
	// a tool told where the registry is, which doesn't answer: its listener doesn't stay open
	if got := startNode(t, node, `
const net = await import("node:net");
const { listenTCP } = await import("./listeners.ts");
const srv = net.createServer(() => {});
listenTCP(srv, "switchboard", 0, "127.0.0.1").then(() => console.log("open"), () => console.log(srv.listening ? "open" : "closed"));`, "SB_RUNNER_PORTS="+filepath.Join(dir, "none.sock")); got != "closed" {
		t.Errorf("without the registry: %q", got)
	}
	// a registry that hangs up without its answer: the same
	hang, err := net.Listen("unix", filepath.Join(dir, "hang.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer hang.Close()
	go func() {
		for {
			c, err := hang.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if got := startNode(t, node, `
const net = await import("node:net");
const { listenTCP } = await import("./listeners.ts");
const srv = net.createServer(() => {});
listenTCP(srv, "switchboard", 0, "127.0.0.1").then(() => console.log("open"), () => console.log(srv.listening ? "open" : "closed"));`, "SB_RUNNER_PORTS="+filepath.Join(dir, "hang.sock")); got != "closed" {
		t.Errorf("a registry that hangs up: %q", got)
	}
	echo := func(network, addr string) int {
		l, err := net.Listen(network, addr)
		if err != nil {
			skipOrFail(t, fmt.Sprint("no ", addr, ": ", err))
		}
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() { defer c.Close(); io.Copy(c, c) }()
			}
		}()
		return l.Addr().(*net.TCPAddr).Port
	}
	app := echo("tcp4", "127.0.0.1:0")
	dialLine := func(port string) (string, net.Conn) {
		t.Helper()
		_ = ln.(*net.UnixListener).SetDeadline(time.Now().Add(15 * time.Second))
		c, err := ln.Accept()
		if err != nil {
			t.Fatalf("no parked connection: %v", err)
		}
		_ = c.SetDeadline(time.Now().Add(15 * time.Second))
		fmt.Fprintf(c, "DIAL %s\n", port)
		br := bufio.NewReader(c)
		l, _ := br.ReadString('\n')
		return strings.TrimSpace(l), c
	}
	for _, p := range []string{"4000", "3128", "5555", "9222", own, tool, "0", "x"} {
		l, c := dialLine(p)
		c.Close()
		if !strings.HasPrefix(l, "ERR") {
			t.Errorf("port %s: %q", p, l)
		}
	}
	l, c := dialLine(strconv.Itoa(app))
	if l != "OK" {
		t.Fatalf("the app: %q", l)
	}
	io.WriteString(c, "ping")
	b := make([]byte, 4)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "ping" {
		t.Errorf("%q %v", b, err)
	}
	c.Close()
	// nothing listens: said
	dead, _ := net.Listen("tcp", "127.0.0.1:0")
	deadPort := dead.Addr().(*net.TCPAddr).Port
	dead.Close()
	if l, c := dialLine(strconv.Itoa(deadPort)); !strings.Contains(l, "nothing listens") {
		t.Errorf("%q", l)
	} else {
		c.Close()
	}
	// a dev server on ::1 only
	v6 := echo("tcp6", "[::1]:0")
	if l, c := dialLine(strconv.Itoa(v6)); l != "OK" {
		t.Errorf("::1: %q", l)
	} else {
		c.Close()
	}
	// the manager goes (a server's restart): the connections it held parked end, and its
	// socket comes back at the same path; the runner parks on the new one
	_ = ln.(*net.UnixListener).SetDeadline(time.Now().Add(2 * time.Second))
	for {
		c, err := ln.Accept()
		if err != nil {
			break
		}
		c.Close()
	}
	ln.Close()
	if ln, err = net.Listen("unix", web); err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if l, c := dialLine(strconv.Itoa(app)); l != "OK" {
		t.Errorf("after the manager came back: %q", l)
	} else {
		c.Close()
	}
}

// The chat's debugging port is relayed to cdp.sock while it is there (cdprelay.ts). Switchboard
// serves cdp.sock from its own process: when that restarts, a relayed connection ends at once
// (never left open), and a new one made while the socket refuses (a stopping Switchboard and a
// crashed one both leave it) waits for it to come back; one made after the socket went (the
// browser switched off) fails at once, and the port closes.
func TestCDPRelay(t *testing.T) {
	node := nodeOrSkip(t)
	dir := t.TempDir()
	sock := filepath.Join(dir, "cdp.sock")
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	held := make(chan net.Conn, 16)
	serve := func() *net.UnixListener {
		t.Helper()
		_ = os.Remove(sock) // (as the manager does: a crash leaves the file)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				held <- c
				go func() { defer c.Close(); io.Copy(c, c) }()
			}
		}()
		return ln.(*net.UnixListener)
	}
	ln := serve()
	defer func() { ln.Close() }()
	// the relay's clock stands still at what this file says while it's there: a slow machine uses up no wait
	clock := filepath.Join(dir, "clock")
	setClock := func(ms int64) {
		t.Helper()
		if err := os.WriteFile(clock+".new", fmt.Append(nil, ms), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(clock+".new", clock); err != nil {
			t.Fatal(err)
		}
	}
	clockRead := func(times int64) { // since the last call: the relay reads it as a connection comes, and at each failed attempt
		t.Helper()
		for end := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if st, err := os.Stat(clock + ".read"); err == nil && st.Size() >= times {
				_ = os.Remove(clock + ".read")
				return
			}
			if time.Now().After(end) {
				t.Fatal("the relay doesn't try the socket")
			}
		}
	}
	startNode(t, node, fmt.Sprintf(`
const fs = await import("node:fs");
const real = Date.now;
Date.now = () => { try { const ms = Number(fs.readFileSync(%[1]q, "utf8")); fs.appendFileSync(%[1]q + ".read", "."); return ms; } catch { return real(); } };
const { servePorts } = await import("./listeners.ts");
const { relayCDP } = await import("./cdprelay.ts");
servePorts(process.env.SB_RUNNER_PORTS);
console.log("on");
await relayCDP(%[2]q, %[3]d, ["127.0.0.1"]);`, clock, sock, port), "SB_RUNNER_PORTS="+filepath.Join(dir, "ports.sock"))
	ask := func(c net.Conn) error {
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.WriteString(c, "GET /json/version"); err != nil {
			return err
		}
		b := make([]byte, 17)
		if _, err := io.ReadFull(c, b); err != nil {
			return err
		}
		if string(b) != "GET /json/version" {
			return fmt.Errorf("%q", b)
		}
		return nil
	}
	dial := func() net.Conn {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	var live net.Conn
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err == nil {
			if err = ask(c); err == nil {
				live = c
				break
			}
			c.Close()
		}
		if time.Now().After(end) {
			t.Fatal("the debugging port isn't relayed")
		}
	}
	defer live.Close()
	// a stop: the relayed connection ends, the socket stays (sidecar.CloseKeep); a new
	// connection then waits
	ln.SetUnlinkOnClose(false)
	ln.Close()
	for len(held) > 0 {
		(<-held).Close()
	}
	// (the manager's side of the live one: a restart cuts it)
	_ = live.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := live.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("a relayed connection after the restart: %d, %v (want its end)", n, err)
	}
	stopped := time.Now().UnixMilli()
	setClock(stopped)
	early := dial()
	defer early.Close()
	clockRead(2)
	setClock(stopped + 1500)
	// (the server that comes back removes the old socket before it makes its own: a connection
	// that has waited longer than a gone socket is waited for may see it gone for a moment)
	_ = os.Remove(sock)
	_ = os.Remove(clock + ".read")
	clockRead(2) // (the first may be of an attempt from before)
	ln = serve()
	if err := ask(early); err != nil {
		t.Fatalf("a connection made while it restarted: %v", err)
	}
	_ = os.Remove(clock)
	// switched off: the socket goes; a connection isn't kept waiting, and the port closes
	ln.Close()
	for len(held) > 0 {
		(<-held).Close()
	}
	gone := dial()
	defer gone.Close()
	_ = gone.SetReadDeadline(time.Now().Add(10 * time.Second)) // (a restart is waited for 20 s)
	if _, err := gone.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a connection after the socket went: %v", err)
	}
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(end) {
			t.Fatal("the port stays open without the socket")
		}
	}
}
