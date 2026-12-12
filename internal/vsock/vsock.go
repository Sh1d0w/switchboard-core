//go:build linux

// Package vsock is AF_VSOCK stream sockets for Go's net types: a listener and a dialer whose
// connections are net.Conns on the runtime's poller. The standard library doesn't know the
// address family (net.FileConn refuses it), so the sockets are made with x/sys/unix and
// wrapped in *os.File, which polls a non-blocking descriptor.
//
// A chat's Docker runs in a virtual machine with no network device; vsock is how the machine
// and the guest reach each other (internal/chatvm).
package vsock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Well-known context ids.
const (
	CIDAny   = unix.VMADDR_CID_ANY   // listen on every context
	CIDLocal = unix.VMADDR_CID_LOCAL // this computer, through the loopback transport
	CIDHost  = unix.VMADDR_CID_HOST  // the host, as a guest dials it
)

// Addr is a vsock address: a context id and a port.
type Addr struct {
	CID  uint32
	Port uint32
}

func (a Addr) Network() string { return "vsock" }
func (a Addr) String() string  { return fmt.Sprintf("vsock:%d:%d", a.CID, a.Port) }

func addrOf(sa unix.Sockaddr) Addr {
	if v, ok := sa.(*unix.SockaddrVM); ok {
		return Addr{CID: v.CID, Port: v.Port}
	}
	return Addr{}
}

// Conn is one vsock stream.
type Conn struct {
	*os.File
	local, remote Addr
}

var _ net.Conn = (*Conn)(nil)

// Read and Write report errors as a network connection does (*net.OpError): an *os.File's
// own (*fs.PathError) isn't a net.Error, so net/http took the deadline it sets itself to stop
// its look for a closed connection for the connection failing, and cancelled every request
// after a connection's first (the registry cache's pulls, found 2026-12-12).
func (c *Conn) Read(b []byte) (int, error) {
	n, err := c.File.Read(b)
	return n, c.opError("read", err)
}

func (c *Conn) Write(b []byte) (int, error) {
	n, err := c.File.Write(b)
	return n, c.opError("write", err)
}

func (c *Conn) opError(op string, err error) error {
	if err == nil || err == io.EOF {
		return err
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return &net.OpError{Op: op, Net: "vsock", Source: c.local, Addr: c.remote, Err: err}
}

func (c *Conn) LocalAddr() net.Addr  { return c.local }
func (c *Conn) RemoteAddr() net.Addr { return c.remote }

// Peer is the other end's address (its context id says which guest it is: the kernel sets
// it, a guest can't choose it).
func (c *Conn) Peer() Addr { return c.remote }

// CloseWrite shuts the sending half: the other end reads EOF, and can still answer.
func (c *Conn) CloseWrite() error {
	rc, err := c.File.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) { serr = unix.Shutdown(int(fd), unix.SHUT_WR) }); err != nil {
		return err
	}
	return serr
}

// CloseRead shuts the receiving half.
func (c *Conn) CloseRead() error {
	rc, err := c.File.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) { serr = unix.Shutdown(int(fd), unix.SHUT_RD) }); err != nil {
		return err
	}
	return serr
}

func socket() (int, error) {
	return unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
}

// Listener accepts vsock streams on one port.
type Listener struct {
	f    *os.File
	addr Addr
}

var _ net.Listener = (*Listener)(nil)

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

func (l *Listener) Addr() net.Addr { return l.addr }
func (l *Listener) Close() error   { return l.f.Close() }

// Accept waits for the next stream (on the poller: Close ends a waiting Accept).
func (l *Listener) Accept() (net.Conn, error) { return l.AcceptVsock() }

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
