package vsock

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func addrOf(sa unix.Sockaddr) Addr {
	if v, ok := sa.(*unix.SockaddrVM); ok {
		return Addr{CID: v.CID, Port: v.Port}
	}
	return Addr{}
}

func socket() (int, error) {
	return unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
}

// Listen listens on port of context cid (CIDAny: every context this computer has).
func Listen(cid, port uint32) (*Listener, error) {
	fd, err := socket()
	if err != nil {
		return nil, os.NewSyscallError("socket", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: cid, Port: port}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("vsock bind %d:%d: %w", cid, port, err)
	}
	if err := unix.Listen(fd, 128); err != nil {
		unix.Close(fd)
		return nil, os.NewSyscallError("listen", err)
	}
	l := &Listener{f: os.NewFile(uintptr(fd), "vsock-listener"), addr: Addr{CID: cid, Port: port}}
	if sa, err := unix.Getsockname(fd); err == nil {
		l.addr = addrOf(sa)
	}
	return l, nil
}

// AcceptVsock is Accept with the concrete type.
func (l *Listener) AcceptVsock() (*Conn, error) {
	rc, err := l.f.SyscallConn()
	if err != nil {
		return nil, err
	}
	var nfd int
	var sa unix.Sockaddr
	var aerr error
	err = rc.Read(func(fd uintptr) bool {
		nfd, sa, aerr = unix.Accept4(int(fd), unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
		return !errors.Is(aerr, unix.EAGAIN) && !errors.Is(aerr, unix.EINTR)
	})
	if err != nil {
		if errors.Is(err, os.ErrClosed) {
			return nil, net.ErrClosed
		}
		return nil, err
	}
	if aerr != nil {
		return nil, os.NewSyscallError("accept", aerr)
	}
	return &Conn{File: os.NewFile(uintptr(nfd), "vsock"), local: l.addr, remote: addrOf(sa)}, nil
}

// Dial connects to port of context cid, within ctx.
func Dial(ctx context.Context, cid, port uint32) (*Conn, error) {
	fd, err := socket()
	if err != nil {
		return nil, os.NewSyscallError("socket", err)
	}
	f := os.NewFile(uintptr(fd), "vsock")
	cerr := unix.Connect(fd, &unix.SockaddrVM{CID: cid, Port: port})
	switch {
	case cerr == nil:
	case errors.Is(cerr, unix.EINPROGRESS) || errors.Is(cerr, unix.EAGAIN) || errors.Is(cerr, unix.EINTR):
		if dl, ok := ctx.Deadline(); ok {
			_ = f.SetWriteDeadline(dl)
		}
		stop := context.AfterFunc(ctx, func() { _ = f.SetWriteDeadline(time.Unix(1, 0)) })
		rc, err := f.SyscallConn()
		if err != nil {
			stop()
			f.Close()
			return nil, err
		}
		// (as net does: wait until writable, then SO_ERROR; 0 with no peer yet is still
		// connecting. The file was made before connect, so a readiness edge isn't missed.)
		var soerr int
		var gerr error
		waited := false
		werr := rc.Write(func(fd uintptr) bool {
			if !waited {
				waited = true
				return false
			}
			soerr, gerr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_ERROR)
			switch {
			case gerr != nil:
				return true
			case soerr == int(unix.EINPROGRESS) || soerr == int(unix.EALREADY) || soerr == int(unix.EINTR):
				return false
			case soerr != 0:
				return true
			}
			if _, err := unix.Getpeername(int(fd)); errors.Is(err, unix.ENOTCONN) {
				return false
			}
			return true
		})
		stop()
		_ = f.SetWriteDeadline(time.Time{})
		if werr != nil {
			f.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, werr
		}
		if gerr != nil {
			f.Close()
			return nil, os.NewSyscallError("getsockopt", gerr)
		}
		if soerr != 0 {
			f.Close()
			return nil, fmt.Errorf("vsock connect %d:%d: %w", cid, port, syscall.Errno(soerr))
		}
	default:
		f.Close()
		return nil, fmt.Errorf("vsock connect %d:%d: %w", cid, port, cerr)
	}
	c := &Conn{File: f, remote: Addr{CID: cid, Port: port}}
	if sa, err := unix.Getsockname(fd); err == nil {
		c.local = addrOf(sa)
	}
	return c, nil
}

// LocalCID is this computer's own context id as a guest (a host has CIDHost).
func LocalCID() (uint32, error) {
	f, err := os.Open("/dev/vsock")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return unix.IoctlGetUint32(int(f.Fd()), unix.IOCTL_VM_SOCKETS_GET_LOCAL_CID)
}
