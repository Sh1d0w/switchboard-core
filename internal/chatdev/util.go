package chatdev

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Who or what stopped a device (the resource's `by`, as the Docker VM's).
const (
	ByAgent   = "agent"
	ByUser    = "user"
	ByIdle    = "idle"
	ByChat    = "chat"
	ByMachine = "machine"
	ByError   = "error"
)

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// writeFileAtomic writes through a temporary file renamed into place.
func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// io64k bounds what's read of an answer from a unit (its launcher runs as the VM user).
func io64k(r io.Reader) io.Reader { return io.LimitReader(r, 64<<10) }

// openNoFollow opens a file in a folder the VM user writes, never through a link.
func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// cgroupMemory is a control group's memory in use (0: unknown).
func cgroupMemory(cg string) int64 {
	if cg == "" {
		return 0
	}
	b, err := os.ReadFile(filepath.Join(cg, "memory.current"))
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}

// memoryCapped: the unit in control group cg (a folder; "": unknown) has a memory limit of
// at most max. False only when the group says it has none, or a larger one: a group that
// can't be read (none yet, another control group layout) isn't judged.
func memoryCapped(cg string, max int64) bool {
	if cg == "" {
		return true
	}
	b, err := os.ReadFile(filepath.Join(cg, "memory.max"))
	if err != nil {
		return true
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64) // ("max": none)
	return err == nil && n <= max
}

// lookupUser is a user's uid and gid.
func lookupUser(name string) (int, int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return uid, gid, nil
}
