package chatdev

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// A device's folder is its unit's to write (the launcher's sockets and last word live in its
// run folder), and the manager reaches into it as root on a root install. So nothing in it is
// reached by name: a unit that got out of its emulator could put a link there (run, or
// run/adb.sock → the machine's Docker socket) and have the manager connect the chat's adb, or
// its own control calls, to whatever the link names. Every step below a folder the unit can't
// write is opened without following links, the last one checked for what it is and whose, and
// then used through its descriptor.

// errNotOurs: what's there isn't the launcher's own file (a link, another kind, another's).
var errNotOurs = errors.New("not the device's own file")

// openBeneath opens root/rel[0]/…/rel[n-1] as a path descriptor, following no link at any
// step below root; the last step must be of kind (syscall.S_IFSOCK, S_IFREG, S_IFDIR) and,
// with uid ≥ 0, that user's.
func openBeneath(root string, kind uint32, uid int, rel ...string) (int, error) {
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
		return -1, errNotOurs
	}
	return fd, nil
}

// dialBeneath connects to the unix socket root/rel…, which must be uid's own (-1: anyone's),
// following no link below root.
func dialBeneath(ctx context.Context, root string, uid int, rel ...string) (net.Conn, error) {
	fd, err := openBeneath(root, syscall.S_IFSOCK, uid, rel...)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	var d net.Dialer
	return d.DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d", fd))
}

// openFileBeneath opens the regular file root/rel… for reading, following no link below root.
func openFileBeneath(root string, rel ...string) (*os.File, error) {
	fd, err := openBeneath(root, syscall.S_IFREG, -1, rel...)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	return os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", fd), os.O_RDONLY, 0)
}

// removeBeneath removes root/dir…/name (not a folder), following no link below root.
func removeBeneath(root string, name string, dir ...string) error {
	fd, err := openBeneath(root, syscall.S_IFDIR, -1, dir...)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Unlinkat(fd, name, 0)
}
