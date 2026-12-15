package sidecar

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// A sidecar's folders (an Android device's, a browser's) are its unit's to write (the
// launcher's sockets and last word live in its run folder, a browser's profile and downloads
// beside it), and the manager reaches into them as root on a root install. So nothing in
// them is reached by name: a unit that got out of its emulator or browser could put a link
// there (run, or run/adb.sock → the machine's Docker socket) and have the manager connect
// the chat's adb, or its own control calls, to whatever the link names. Every step below a
// folder the unit can't write is opened without following links, the last one checked for
// what it is and whose, and then used through its descriptor.

// ErrNotOurs: what's there isn't the launcher's own file (a link, another kind, another's).
var ErrNotOurs = errors.New("not the device's own file")

// OpenBeneath opens root/rel[0]/…/rel[n-1] as a path descriptor, following no link at any
// step below root; the last step must be of kind (syscall.S_IFSOCK, S_IFREG, S_IFDIR) and,
// with uid ≥ 0, that user's.
func OpenBeneath(root string, kind uint32, uid int, rel ...string) (int, error) {
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	for i, name := range rel {
		flags := unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC
		if i < len(rel)-1 {
			flags |= unix.O_DIRECTORY
		}
		next, err := unix.Openat(fd, name, flags, 0)
		unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return -1, err
	}
	if st.Mode&unix.S_IFMT != kind || uid >= 0 && int(st.Uid) != uid {
		unix.Close(fd)
		return -1, ErrNotOurs
	}
	return fd, nil
}

// DialBeneath connects to the unix socket root/rel…, which must be uid's own (-1: anyone's),
// following no link below root.
func DialBeneath(ctx context.Context, root string, uid int, rel ...string) (net.Conn, error) {
	fd, err := OpenBeneath(root, syscall.S_IFSOCK, uid, rel...)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	var d net.Dialer
	return d.DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d", fd))
}

// OpenFileBeneath opens the regular file root/rel… for reading, following no link below root.
func OpenFileBeneath(root string, rel ...string) (*os.File, error) {
	fd, err := OpenBeneath(root, syscall.S_IFREG, -1, rel...)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	return os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", fd), os.O_RDONLY, 0)
}

// RemoveBeneath removes root/dir…/name (not a folder), following no link below root.
func RemoveBeneath(root string, name string, dir ...string) error {
	fd, err := OpenBeneath(root, syscall.S_IFDIR, -1, dir...)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Unlinkat(fd, name, 0)
}

// sizeDepth bounds SizeBeneath's descent (a unit can make folders as deep as it likes; each
// level holds a descriptor open).
const sizeDepth = 64

// SizeTooDeep is what SizeBeneath answers for a folder nested past what it enters: more than
// any cap, since what lies below wasn't measured (a unit could keep anything there).
const SizeTooDeep = 1 << 50

// SizeBeneath is the space the folder root/rel… takes on disk (allocated blocks), walked
// through descriptors: no step, the first included, follows a link, so a unit that swaps a
// folder for a link while it is measured (a link to /, to another chat's folder) gets
// nothing counted from outside its own. A folder that can't be opened counts as empty;
// folders past sizeDepth aren't entered, and the answer is then SizeTooDeep.
func SizeBeneath(root string, rel ...string) int64 {
	fd, err := OpenBeneath(root, syscall.S_IFDIR, -1, rel...)
	if err != nil {
		return 0
	}
	defer unix.Close(fd)
	// (O_PATH can't be read: the folder is opened again, through the descriptor)
	dfd, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0
	}
	n, deep := sizeDir(dfd, 0)
	if deep {
		return SizeTooDeep
	}
	return n
}

// sizeDir measures the open folder dfd (and closes it); deep: it holds folders past
// sizeDepth, which weren't entered.
func sizeDir(dfd, depth int) (n int64, deep bool) {
	d := os.NewFile(uintptr(dfd), "")
	defer d.Close()
	for {
		names, err := d.Readdirnames(256)
		for _, name := range names {
			var st unix.Stat_t
			if unix.Fstatat(dfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
				continue
			}
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				n += st.Blocks * 512 // (files and links; a folder's own blocks aren't counted)
				continue
			}
			if depth >= sizeDepth {
				deep = true
				continue
			}
			sub, err := unix.Openat(dfd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				continue
			}
			subN, subDeep := sizeDir(sub, depth+1)
			n, deep = n+subN, deep || subDeep
		}
		if err != nil || len(names) == 0 {
			return n, deep
		}
	}
}
