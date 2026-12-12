package chatdev

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	ln, err := listenUnix(path)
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
	c, err := dialUnix(context.Background(), path)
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
	if p, done, err := shortSock(short); err != nil || p != short {
		t.Fatalf("a short path changed: %q %v", p, err)
	} else {
		done()
	}
}
