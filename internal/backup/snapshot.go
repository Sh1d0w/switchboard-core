package backup

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Snapshots of git directories, taken while they may be changing and without running git:
// the shared repositories are written by agents in containers (pushes, gc), and host git
// must never run there. A snapshot reads through os.Root (a link can't lead outside the
// repository) and takes only plain files and directories.
//
// Order makes it consistent: HEAD and the refs first, then the objects (loose, then
// packs). Git writes objects before the refs that point to them, so every object a copied
// ref needs was already there. A repack meanwhile can move loose objects into a new pack
// after they were listed: so the pack directory is listed again at the end, and a new pack
// (or a file that vanished while being copied) starts the snapshot over.

var errChanged = errors.New("changed while copying")

// SnapshotRepo copies the bare repository src into dst (which must not exist), linking
// object files (they never change) rather than copying them where it can.
func SnapshotRepo(src, dst string) error {
	parent, err := os.OpenRoot(filepath.Dir(src))
	if err != nil {
		return err
	}
	defer parent.Close()
	return SnapshotRepoIn(parent, filepath.Base(src), dst)
}

// SnapshotRepoIn is SnapshotRepo of the repository name in parent: a repository directory
// swapped for a link meanwhile can't lead outside parent.
func SnapshotRepoIn(parent *os.Root, name, dst string) error {
	var err error
	for attempt := range 8 {
		if attempt > 0 { // a busy repository: give its gc or push a moment
			time.Sleep(time.Duration(attempt*attempt) * 100 * time.Millisecond)
		}
		_ = os.RemoveAll(dst)
		if err = snapshotRepoOnce(parent, name, dst); err == nil {
			return nil
		}
		if !errors.Is(err, errChanged) && !errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	_ = os.RemoveAll(dst)
	return fmt.Errorf("snapshot of %s: %w", name, err)
}

func snapshotRepoOnce(parent *os.Root, name, dst string) error {
	if fi, err := parent.Lstat(name); err != nil {
		return err
	} else if !fi.IsDir() {
		return fmt.Errorf("not a directory")
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := GitSkeleton(dst); err != nil {
		return err
	}
	c := &copier{root: root, dst: dst}
	head, err := c.small("HEAD")
	if err != nil {
		// (%v: git never takes HEAD away, so it's no busy repository to try again 8 times, 14 s)
		return fmt.Errorf("not a repository (no HEAD): %v", err)
	}
	if err := c.put("HEAD", head); err != nil {
		return err
	}
	if cfg, err := c.small("config"); err == nil {
		if err := c.put("config", SanitizeGitConfig(cfg, true)); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// refs: loose ones before packed-refs (pack-refs writes packed-refs, then deletes loose)
	for _, d := range []string{"refs", "reftable"} {
		if err := c.tree(d, false); err != nil {
			return err
		}
	}
	for _, f := range []string{"packed-refs", "shallow"} {
		if b, err := c.small(f); err == nil {
			if err := c.put(f, b); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	before, err := c.names("objects/pack")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := c.tree("objects", true); err != nil {
		return err
	}
	after, err := c.names("objects/pack")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, n := range after {
		if !slices.Contains(before, n) && !SkipInGitDir("objects/pack/"+n) {
			return errChanged // repacked meanwhile
		}
	}
	return nil
}

// SnapshotTree copies a directory that doesn't change while copied (a memory, under its
// lock), with its .git made safe the same way.
func SnapshotTree(src, dst string) error {
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer root.Close()
	c := &copier{root: root, dst: dst, memory: true}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	if err := c.tree(".", false); err != nil {
		return err
	}
	if cfg, err := c.small(".git/config"); err == nil {
		return c.put(".git/config", SanitizeGitConfig(cfg, false))
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

type copier struct {
	root   *os.Root
	dst    string
	memory bool // a work tree with .git inside (else a bare repository)
}

// open opens a file for reading without following a final link and without waiting (an
// agent can leave a FIFO in a repository: a plain open would block forever).
func (c *copier) open(rel string) (*os.File, error) {
	return c.root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}

// small reads a small regular file.
func (c *copier) small(rel string) ([]byte, error) {
	f, err := c.open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 64<<20 {
		return nil, fmt.Errorf("%s: not a plain file", rel)
	}
	return io.ReadAll(io.LimitReader(f, 64<<20))
}

func (c *copier) put(rel string, b []byte) error {
	p := filepath.Join(c.dst, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o600)
}

func (c *copier) names(rel string) ([]string, error) {
	d, err := c.root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	n, err := d.Readdirnames(-1)
	slices.Sort(n)
	return n, err
}

// tree copies a directory of the source (plain files and directories only; links and
// devices are left out). In objects, loose objects come before packs.
func (c *copier) tree(rel string, objects bool) error {
	d, err := c.root.Open(rel)
	if errors.Is(err, fs.ErrNotExist) && rel != "." {
		return nil
	}
	if err != nil {
		return err
	}
	ents, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return err
	}
	if objects { // the pack directory last
		slices.SortStableFunc(ents, func(a, b fs.DirEntry) int {
			return boolInt(rel == "objects" && a.Name() == "pack") - boolInt(rel == "objects" && b.Name() == "pack")
		})
	}
	for _, e := range ents {
		if !storableName(e.Name()) || len(rel)+len(e.Name()) > 3500 {
			continue // can't be in an archive (and git never makes such names)
		}
		p := path.Join(rel, e.Name())
		if rel == "." {
			p = e.Name()
		}
		if c.skip(p) {
			continue
		}
		switch {
		case e.Type().IsDir():
			if err := c.tree(p, objects); err != nil {
				return err
			}
		case e.Type().IsRegular():
			if err := c.file(p, objects); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *copier) skip(rel string) bool {
	inner := rel
	if c.memory {
		g, ok := strings.CutPrefix(rel, ".git/")
		if !ok {
			return rel != ".git" && strings.Contains("/"+rel+"/", "/.git/") // a nested repository
		}
		inner = g
	}
	return SkipInGitDir(inner) || inner == "config"
}

// file copies one file: object files are linked (from the open file, so a link swapped in
// meanwhile can't redirect it), anything else is copied.
func (c *copier) file(rel string, link bool) error {
	f, err := c.open(rel)
	if errors.Is(err, syscall.ELOOP) {
		return nil // swapped for a link meanwhile: left out
	}
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return nil
	}
	p := filepath.Join(c.dst, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	if link {
		// linkat of /proc/self/fd/N links exactly the file that was opened
		if linkOpen(f, p) == nil {
			return nil
		}
	}
	out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, f)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != fi.Size() && link {
		return errChanged
	}
	return err
}

// linkOpen hard-links an open file to dst: linkat(AT_SYMLINK_FOLLOW) of /proc/self/fd/N.
func linkOpen(f *os.File, dst string) error {
	const atFDCWD, atSymlinkFollow = -100, 0x400
	from, err := syscall.BytePtrFromString("/proc/self/fd/" + strconv.Itoa(int(f.Fd())))
	if err != nil {
		return err
	}
	to, err := syscall.BytePtrFromString(dst)
	if err != nil {
		return err
	}
	cwd := atFDCWD
	_, _, errno := syscall.Syscall6(syscall.SYS_LINKAT, uintptr(cwd), uintptr(unsafe.Pointer(from)), uintptr(cwd), uintptr(unsafe.Pointer(to)), atSymlinkFollow, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// GitSkeleton makes the directories git needs to see a repository (an archive has no empty
// directories).
func GitSkeleton(gitDir string) error {
	for _, d := range []string{"refs/heads", "refs/tags", "objects/pack", "objects/info"} {
		if err := os.MkdirAll(filepath.Join(gitDir, d), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// storableName: a directory entry an archive can hold.
func storableName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, "\\\x00/")
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
