package chatdev

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A device's run folder is its unit's to write. A unit that got out of its emulator and
// put links there (the adb or control socket, the run folder itself, the last word's file)
// must not have the manager, root on a root install, connect the chat's adb or its own
// control calls to the socket the link names (the machine's Docker socket, say), nor read
// the file it names.
func TestRunFolderLinksAreNotFollowed(t *testing.T) {
	r := newRig(t)
	const th = "tlink000001"
	sock := r.chat(th)
	if out, err := ADB(sock, "hi"); err != nil || out != "adbd:hi" {
		t.Fatalf("adb before: %q %v", out, err)
	}
	// the socket the links name: anything reaching it is the bug
	victim := filepath.Join(t.TempDir(), "v")
	_ = os.MkdirAll(victim, 0o700)
	var reached atomic.Int32
	for _, name := range []string{adbSock, ctlSock} {
		ln, err := net.Listen("unix", filepath.Join(victim, name))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				reached.Add(1)
				c.Close()
			}
		}()
	}
	if err := os.WriteFile(filepath.Join(victim, stateFile), []byte(`{"state":"failed","reason":"another's file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victim, consoleLog), []byte("ERROR another's log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := r.m.runDir(th)
	check := func(what string) {
		t.Helper()
		_, _ = ADB(sock, "to the link")
		_, _ = r.m.launcherStatus(context.Background(), th)
		time.Sleep(100 * time.Millisecond)
		if n := reached.Load(); n != 0 {
			t.Fatalf("%s: the manager connected to the linked socket (%d times)", what, n)
		}
		if ls := r.m.lastState(th); ls.Reason != "" || ls.State != "" {
			t.Fatalf("%s: the linked file was read: %+v", what, ls)
		}
		if h := consoleHint(r.m.chatDir(th), "dev", "run", consoleLog); h != "" {
			t.Fatalf("%s: the linked log was read: %q", what, h)
		}
	}
	// 1. the files themselves as links
	for _, name := range []string{adbSock, ctlSock, stateFile, consoleLog} {
		_ = os.Remove(filepath.Join(run, name))
		if err := os.Symlink(filepath.Join(victim, name), filepath.Join(run, name)); err != nil {
			t.Fatal(err)
		}
	}
	check("linked files")
	// 2. the run folder as a link
	if err := os.Rename(run, run+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, run); err != nil {
		t.Fatal(err)
	}
	check("a linked run folder")
	// (and the start's removal of the last word doesn't reach through it)
	_ = removeBeneath(r.m.chatDir(th), stateFile, "dev", "run")
	if _, err := os.Stat(filepath.Join(victim, stateFile)); err != nil {
		t.Fatalf("the linked folder's file was removed: %v", err)
	}
	// 3. a file of another kind, or another user's, isn't the launcher's socket
	_ = os.Remove(run)
	_ = os.Rename(run+".real", run)
	_ = os.Remove(filepath.Join(run, adbSock))
	if err := os.WriteFile(filepath.Join(run, adbSock), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := dialBeneath(context.Background(), r.m.chatDir(th), os.Getuid(), "dev", "run", adbSock); err == nil || !strings.Contains(err.Error(), errNotOurs.Error()) {
		t.Fatalf("a plain file as the socket: %v", err)
	}
	ln, err := net.Listen("unix", filepath.Join(victim, "own.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := dialBeneath(context.Background(), victim, os.Getuid()+1, "own.sock"); err == nil {
		t.Fatal("another user's socket was dialled")
	}
	if fd, err := openBeneath(victim, syscall.S_IFSOCK, os.Getuid(), "own.sock"); err != nil {
		t.Fatalf("its own socket: %v", err)
	} else {
		_ = syscall.Close(fd)
	}
	_ = r.m.Forget(context.Background(), th)
}
