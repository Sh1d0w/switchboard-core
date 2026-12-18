package sidecar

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

// RandomHex is n random bytes, as hex.
func RandomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// WriteFileAtomic writes through a temporary file renamed into place.
func WriteFileAtomic(path string, b []byte, mode os.FileMode) error {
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

// IO64k bounds what's read of an answer from a unit (its launcher runs as the chats' user).
func IO64k(r io.Reader) io.Reader { return io.LimitReader(r, 64<<10) }

// OpenNoFollow opens a file in a folder the chats' user writes, never through a link.
func OpenNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// CgroupMemory is a control group's memory in use (0: unknown).
func CgroupMemory(cg string) int64 {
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

// MemoryCapped: the unit in control group cg (a folder; "": unknown) has a memory limit of
// at most max. False only when the group says it has none, or a larger one: a group that
// can't be read (none yet, another control group layout) isn't judged.
func MemoryCapped(cg string, max int64) bool {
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

// LookupUser is a user's uid and gid.
func LookupUser(name string) (int, int, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, 0, err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return uid, gid, nil
}

// KeepLog writes what r carries into f (at path), keeping at most max bytes there (the
// previous part in path.1): a program's output mustn't fill the disk. It closes f at r's end.
func KeepLog(r io.Reader, f *os.File, path string, max int64) {
	var n int64
	buf := make([]byte, 32<<10)
	for {
		k, err := r.Read(buf)
		if k > 0 {
			if n+int64(k) > max {
				f.Close()
				_ = os.Rename(path, path+".1")
				nf, oerr := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
				if oerr != nil {
					_, _ = io.Copy(io.Discard, r)
					return
				}
				f, n = nf, 0
			}
			w, _ := f.Write(buf[:k])
			n += int64(w)
		}
		if err != nil {
			f.Close()
			return
		}
	}
}
