package sidecar

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A socket whose path is past sun_path's limit is bound and reached through its folder;
// closing it removes it by its real path, and nothing else.
func TestLongSocketPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("deep-folder/", 10))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "adb.sock")
	if len(path) < 110 {
		t.Fatalf("not long: %d", len(path))
	}
	ln, err := ListenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		c, err := ln.Accept()
		if err == nil {
			_, _ = c.Write([]byte("hello"))
			c.Close()
		}
	}()
	c, err := DialUnix(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(c)
	c.Close()
	if string(b) != "hello" {
		t.Fatalf("read %q", b)
	}
	other := filepath.Join(dir, "keep")
	_ = os.WriteFile(other, nil, 0o600)
	ln.Close()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("socket left: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("removed too much: %v", err)
	}
	short := filepath.Join(t.TempDir(), "s.sock")
	if p, done, err := ShortSock(short); err != nil || p != short {
		t.Fatalf("a short path changed: %q %v", p, err)
	} else {
		done()
	}
}

// A socket left by a killed process is made anew; a file that isn't a socket is kept.
func TestListenOverStaleSocket(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("deep-folder/", 10))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "adb.sock")
	old, err := ListenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	old.(*unixListener).Listener.Close() // (closed without its removal: as a kill leaves it)
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("no stale socket to test with: %v", err)
	}
	ln, err := ListenUnix(path)
	if err != nil {
		t.Fatalf("over a stale socket: %v", err)
	}
	ln.Close()
	plain := filepath.Join(dir, "plain")
	_ = os.WriteFile(plain, []byte("x"), 0o600)
	if _, err := ListenUnix(plain); err == nil {
		t.Fatal("bound over a plain file")
	}
	if b, _ := os.ReadFile(plain); string(b) != "x" {
		t.Fatal("a plain file was removed")
	}
}

// A limited listener closes the connections past its bound, and takes one again once one of
// its own has closed.
func TestLimitListener(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := LimitListener(raw, 2)
	defer ln.Close()
	got := make(chan net.Conn, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			got <- c
		}
	}()
	dial := func() net.Conn {
		t.Helper()
		c, err := net.Dial("tcp", raw.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		return c
	}
	dial()
	dial()
	first, second := <-got, <-got
	defer second.Close()
	if _, err := dial().Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("a third connection wasn't closed: %v", err)
	}
	first.Close()
	first.Close() // (its place is given back once)
	dial()
	select {
	case c := <-got:
		c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("no place after one closed")
	}
	select {
	case c := <-got:
		c.Close()
		t.Fatal("the closed third connection was served")
	default:
	}
}

// A listener closed again (an http.Server closes its listener once more as its Serve
// returns, which can be late) or closed only after a new listener took its path leaves the
// new one's socket in place. (A device's next start lost its control socket this way: its
// unit up, nothing to reach, "didn't boot in 4m".)
func TestSocketCloseLeavesTheNextOne(t *testing.T) {
	for _, long := range []bool{false, true} {
		dir := t.TempDir()
		if long {
			dir = filepath.Join(dir, strings.Repeat("deep-folder/", 10))
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(dir, "ctl.sock")
		reach := func() error {
			c, err := DialUnix(context.Background(), path)
			if err == nil {
				c.Close()
			}
			return err
		}
		// closed, then closed again after the next listener
		first, err := ListenUnix(path)
		if err != nil {
			t.Fatal(err)
		}
		first.Close()
		next, err := ListenUnix(path)
		if err != nil {
			t.Fatal(err)
		}
		first.Close()
		if err := reach(); err != nil {
			t.Fatalf("long %v: the next listener's socket went with the last one's second close: %v", long, err)
		}
		// a listener left open, then closed after the next one took its path
		third, err := ListenUnix(path) // (as a start after a kill: the stale socket is replaced)
		if err != nil {
			t.Fatal(err)
		}
		next.Close()
		if err := reach(); err != nil {
			t.Fatalf("long %v: the newest listener's socket went with an older one's close: %v", long, err)
		}
		third.Close()
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("long %v: the socket stayed after its own close: %v", long, err)
		}
	}
}
