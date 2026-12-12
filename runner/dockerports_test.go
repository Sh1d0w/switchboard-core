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
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	free := func() int {
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	p1, p2 := free(), free()
	var mu sync.Mutex
	ports := []int{p1}
	setPorts := func(p ...int) { mu.Lock(); ports = p; mu.Unlock() }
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
					mu.Lock()
					cur := strings.Trim(strings.Join(strings.Fields(fmt.Sprint(ports)), ","), "[]")
					mu.Unlock()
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
