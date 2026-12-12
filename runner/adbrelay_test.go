package runner

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// The runner relays 127.0.0.1:<port> to the chat's adb.sock while the socket is there, and
// stops listening when it goes.
func TestADBRelay(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	sock := filepath.Join(dir, "adb.sock")
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", "--input-type=module", "-e",
		`const { relayADB } = await import("./adbrelay.ts"); await relayADB(process.argv[1], Number(process.argv[2]));`, sock, fmt.Sprint(port))
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	talk := func() (string, error) {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err != nil {
			return "", err
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(c, "CNXN")
		_ = c.(*net.TCPConn).CloseWrite()
		b, err := io.ReadAll(c)
		return string(b), err
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := talk(); err == nil {
		t.Fatal("listening without the socket")
	}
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
			go func() {
				defer c.Close()
				b, _ := io.ReadAll(c)
				fmt.Fprintf(c, "device: %s", b)
			}()
		}
	}()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			if ok() {
				return
			}
		}
		t.Fatal(what)
	}
	waitFor("the relay", func() bool { s, _ := talk(); return s == "device: CNXN" })
	ln.Close()
	_ = os.Remove(sock)
	waitFor("the relay closed", func() bool { _, err := talk(); return err != nil })
}
