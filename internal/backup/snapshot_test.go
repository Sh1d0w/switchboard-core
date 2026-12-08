package backup

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// Snapshots taken while another goroutine commits, pushes and repacks are always complete
// repositories (git fsck passes, every branch is there).
func TestSnapshotRepoWhileItChanges(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	bare := filepath.Join(dir, "app.git")
	git(t, dir, "init", "--bare", "-q", "-b", "main", bare)
	work := filepath.Join(dir, "work")
	git(t, dir, "init", "-q", "-b", "main", work)
	commit := func(i int) {
		_ = os.WriteFile(filepath.Join(work, fmt.Sprintf("f%d.txt", i%7)), []byte(strings.Repeat(fmt.Sprint(i), 500)), 0o644)
		git(t, work, "add", "-A")
		git(t, work, "commit", "-q", "-m", fmt.Sprint(i))
	}
	commit(0)
	git(t, work, "push", "-q", bare, "main", "main:sb/main")

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // the agent side: commits, pushes to several branches, gc now and then
		defer wg.Done()
		for i := 1; !stop.Load(); i++ {
			commit(i)
			git(t, work, "push", "-q", "-f", bare, "main", "main:sb/main", fmt.Sprintf("main:sb/c%d", i%5))
			if i%4 == 0 {
				git(t, bare, "gc", "-q", "--prune=now")
			} else if i%3 == 0 {
				git(t, bare, "repack", "-q", "-d")
			}
		}
	}()
	defer func() { stop.Store(true); wg.Wait() }()
	for n := range 25 {
		snap := filepath.Join(dir, fmt.Sprintf("snap%d.git", n))
		if err := SnapshotRepo(bare, snap); err != nil {
			t.Fatal(err)
		}
		git(t, snap, "fsck", "--no-progress", "--strict")
		if git(t, snap, "rev-parse", "--verify", "sb/main") == "" {
			t.Fatal("sb/main missing")
		}
		_ = os.RemoveAll(snap)
	}
}

// A snapshot leaves out links (they could point anywhere on the host), hooks and the
// config's commands.
func TestSnapshotRepoSafe(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	bare := filepath.Join(dir, "app.git")
	git(t, dir, "init", "--bare", "-q", "-b", "main", bare)
	secret := filepath.Join(dir, "secret")
	_ = os.WriteFile(secret, []byte("host secret"), 0o600)
	_ = os.Symlink(secret, filepath.Join(bare, "objects", "ab"))
	_ = os.Symlink(secret, filepath.Join(bare, "refs", "heads", "evil"))
	_ = os.WriteFile(filepath.Join(bare, "hooks", "post-update"), []byte("#!/bin/sh\necho pwned"), 0o755)
	_ = os.WriteFile(filepath.Join(bare, "objects", "info", "alternates"), []byte(dir+"\n"), 0o644)
	f, _ := os.OpenFile(filepath.Join(bare, "config"), os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString("[core]\n\tfsmonitor = touch " + dir + "/pwned\n")
	f.Close()
	snap := filepath.Join(dir, "snap.git")
	if err := SnapshotRepo(bare, snap); err != nil {
		t.Fatal(err)
	}
	_ = filepath.Walk(snap, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("link copied: %s", p)
		}
		if b, _ := os.ReadFile(p); strings.Contains(string(b), "host secret") || strings.Contains(string(b), "pwned") {
			t.Errorf("%s carries what it shouldn't", p)
		}
		return nil
	})
	for _, gone := range []string{"hooks", "objects/info/alternates"} {
		if _, err := os.Lstat(filepath.Join(snap, gone)); err == nil {
			t.Errorf("%s copied", gone)
		}
	}
}

func TestSnapshotTreeMemory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	mem := filepath.Join(dir, "memory")
	_ = os.MkdirAll(filepath.Join(mem, "notes"), 0o700)
	git(t, dir, "init", "-q", "-b", "main", mem)
	_ = os.WriteFile(filepath.Join(mem, "MEMORY.md"), []byte("# m\n"), 0o644)
	_ = os.WriteFile(filepath.Join(mem, "notes", "a.md"), []byte("a\n"), 0o644)
	git(t, mem, "add", "-A")
	git(t, mem, "commit", "-q", "-m", "init")
	_ = os.WriteFile(filepath.Join(mem, ".git", "hooks", "post-commit"), []byte("#!/bin/sh\nexit 1"), 0o755)
	snap := filepath.Join(dir, "snap")
	if err := SnapshotTree(mem, snap); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(snap, ".git", "hooks")); err == nil {
		t.Fatal("hooks copied")
	}
	git(t, snap, "fsck", "--no-progress")
	if s := git(t, snap, "status", "--porcelain"); s != "" {
		t.Fatalf("snapshot differs from its commit: %q", s)
	}
	if b, _ := os.ReadFile(filepath.Join(snap, "notes", "a.md")); string(b) != "a\n" {
		t.Fatal("notes missing")
	}
}

// What an agent can leave in a repository never hangs or misleads a snapshot: a FIFO (an
// open would block forever), names an archive can't hold, a repository swapped for a link.
func TestSnapshotRepoHostile(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	bare := filepath.Join(dir, "app.git")
	git(t, dir, "init", "--bare", "-q", "-b", "main", bare)
	if err := syscall.Mkfifo(filepath.Join(bare, "packed-refs"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(bare, "refs", "heads", `a\b`), []byte("x\n"), 0o600)
	done := make(chan error, 1)
	go func() { done <- SnapshotRepo(bare, filepath.Join(dir, "snap.git")) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a FIFO for packed-refs was accepted")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a FIFO hung the snapshot")
	}
	_ = os.Remove(filepath.Join(bare, "packed-refs"))
	if err := SnapshotRepo(bare, filepath.Join(dir, "snap2.git")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "snap2.git", "refs", "heads", `a\b`)); err == nil {
		t.Fatal("a name an archive can't hold was copied")
	}
	// a repository that is a link to one outside its directory
	repos := filepath.Join(dir, "repos")
	_ = os.MkdirAll(repos, 0o700)
	_ = os.Symlink(bare, filepath.Join(repos, "evil.git"))
	parent, _ := os.OpenRoot(repos)
	defer parent.Close()
	if err := SnapshotRepoIn(parent, "evil.git", filepath.Join(dir, "snap3.git")); err == nil {
		t.Fatal("followed a linked repository out of its directory")
	}
}
