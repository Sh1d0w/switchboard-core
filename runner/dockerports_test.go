package runner

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The runner listens on each port the chat's Docker publishes, connects each connection
// through the chat's docker.sock, and stops listening on one no longer published.
func TestDockerPorts(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	free := func() int {
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	p1, p2 := free(), free()
	var mu sync.Mutex
	ports := []int{p1}
	setPorts := func(p ...int) { mu.Lock(); ports = p; mu.Unlock() }
	sock := fakeDockerSock(t, func() []int { mu.Lock(); defer mu.Unlock(); return ports })
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
		`const { forwardDockerPorts } = await import("./dockerports.ts"); await forwardDockerPorts(process.argv[1]);`, sock)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	talk := func(port int) (string, error) {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err != nil {
			return "", err
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(c, "hi")
		_ = c.(*net.TCPConn).CloseWrite()
		b, err := io.ReadAll(c)
		return string(b), err
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
			if ok() {
				return
			}
		}
		t.Fatal(what)
	}
	waitFor("the first port forwarded", func() bool { s, _ := talk(p1); return s == fmt.Sprintf("VM %d: hi", p1) })
	setPorts(p2)
	waitFor("the second port forwarded", func() bool { s, _ := talk(p2); return s == fmt.Sprintf("VM %d: hi", p2) })
	waitFor("the first port closed", func() bool { _, err := talk(p1); return err != nil })
}

// fakeDockerSock serves a chat's docker.sock as chatvm does for the runner: the published
// ports (a long poll) and CONNECT to one, answered "VM <port>: " and an echo.
func fakeDockerSock(t *testing.T, ports func() []int) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if req.Method == "CONNECT" {
					fmt.Fprintf(c, "HTTP/1.1 200 Connection established\r\n\r\n")
					fmt.Fprintf(c, "VM %s: ", strings.TrimPrefix(req.RequestURI, "/_switchboard/port/"))
					_, _ = io.Copy(c, br)
					return
				}
				for range 50 { // (a long poll: answers when they differ)
					cur := strings.Trim(strings.Join(strings.Fields(fmt.Sprint(ports())), ","), "[]")
					if cur != req.URL.Query().Get("known") {
						body := `{"ports":[` + cur + `]}`
						fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
						return
					}
					time.Sleep(100 * time.Millisecond)
				}
				fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: 12\r\n\r\n{\"ports\":[]}")
			}()
		}
	}()
	return sock
}

// The chat's browser reaches a port the chat's Docker publishes (a compose stack's): the
// runner's listener for it is the stack's, so a dial line for it through web.sock (the
// browser's way to the chat's localhost) is answered and joined through docker.sock to the
// container, as the agent's own curl is; Switchboard's own ports stay refused beside it.
func TestStackPortReachesTheBrowser(t *testing.T) {
	node := nodeOrSkip(t)
	dir := t.TempDir()
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	docker := fakeDockerSock(t, func() []int { return []int{port} })
	web := filepath.Join(dir, "web.sock")
	ln, err := net.Listen("unix", web)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	startNode(t, node, fmt.Sprintf(`
const { servePorts } = await import("./listeners.ts");
const { forwardDockerPorts } = await import("./dockerports.ts");
const { relayWeb } = await import("./webrelay.ts");
servePorts(process.env.SB_RUNNER_PORTS);
console.log("on");
forwardDockerPorts(%q);
await relayWeb(%q);`, docker, web), "SB_RUNNER_PORTS="+filepath.Join(dir, "ports.sock"))
	dial := func(p int) (string, net.Conn) {
		t.Helper()
		_ = ln.(*net.UnixListener).SetDeadline(time.Now().Add(15 * time.Second))
		c, err := ln.Accept()
		if err != nil {
			t.Fatalf("no parked connection: %v", err)
		}
		_ = c.SetDeadline(time.Now().Add(15 * time.Second))
		fmt.Fprintf(c, "DIAL %d\n", p)
		line, _ := bufio.NewReader(c).ReadString('\n')
		return strings.TrimSpace(line), c
	}
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		line, c := dial(port)
		if line == "OK" {
			_, _ = io.WriteString(c, "GET / HTTP/1.1\r\n\r\n")
			want := fmt.Sprintf("VM %d: GET / HTTP/1.1\r\n\r\n", port)
			b := make([]byte, len(want))
			if _, err := io.ReadFull(c, b); err != nil || string(b) != want {
				t.Fatalf("through to the container: %q %v", b, err)
			}
			c.Close()
			break
		}
		c.Close()
		if time.Now().After(end) {
			t.Fatalf("the stack's port isn't reached: %q", line)
		}
	}
	if line, c := dial(9222); !strings.HasPrefix(line, "ERR") {
		t.Errorf("9222 beside it: %q", line)
	} else {
		c.Close()
	}
}
