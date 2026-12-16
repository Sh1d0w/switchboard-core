package sidecar

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
)

// A Unix socket's path is at most 107 bytes (sun_path), and a sidecar's folders sit deep in a
// data directory (…/android/shared/bases/e37.3.10-35-r9-phone.build/run/adb.sock is 80
// bytes past it): one in a home with a long path can't be bound or reached by name. So a
// long path is reached through its folder, opened for the call: /proc/self/fd/<n>/<name>.

const maxSockPath = 100

// ShortSock is path, or the way to it through its opened folder (done closes that).
func ShortSock(path string) (string, func(), error) {
	if len(path) < maxSockPath {
		return path, func() {}, nil
	}
	f, err := os.Open(filepath.Dir(path))
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("/proc/self/fd/%d/%s", f.Fd(), filepath.Base(path)), func() { f.Close() }, nil
}

// ListenUnix listens on the socket at path (made anew), whatever its length. Closing the
// listener removes the socket by its real path.
func ListenUnix(path string) (net.Listener, error) {
	p, done, err := ShortSock(path)
	if err != nil {
		return nil, err
	}
	defer done()
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(path) // (a socket left by a process that was killed)
	}
	ln, err := net.Listen("unix", p)
	if err != nil {
		return nil, err
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false) // (its bound name is the folder's fd, gone after this call)
	fi, _ := os.Lstat(path)
	return &unixListener{Listener: ln, path: path, made: fi}, nil
}

type unixListener struct {
	net.Listener
	path  string
	made  os.FileInfo // the socket as it was made (nil: unknown)
	close sync.Once
	err   error
}

// Close closes the listener and removes its socket, once, and only while the path is still
// that socket: an http.Server closes its listener again when its Serve returns, which can be
// after a new listener (a device or browser started again) took the same path, whose
// socket a second removal would take away.
func (l *unixListener) Close() error {
	l.close.Do(func() {
		l.err = l.Listener.Close()
		if fi, err := os.Lstat(l.path); err == nil && l.made != nil && os.SameFile(fi, l.made) {
			_ = os.Remove(l.path)
		}
	})
	return l.err
}

// CloseKeep closes the listener and leaves its socket where it is: for a process that ends
// and is started again (a restart of Switchboard), whose clients then find the socket refusing
// for a moment, not gone (gone says the chat no longer has it: runner/sockrelay.ts).
func (l *unixListener) CloseKeep() error {
	l.close.Do(func() { l.err = l.Listener.Close() })
	return l.err
}

// CloseKeep closes ln, leaving its socket in place where it is one of ListenUnix's.
func CloseKeep(ln net.Listener) error {
	if k, ok := ln.(interface{ CloseKeep() error }); ok {
		return k.CloseKeep()
	}
	return ln.Close()
}

// DialUnix connects to the socket at path, whatever its length.
func DialUnix(ctx context.Context, path string) (net.Conn, error) {
	p, done, err := ShortSock(path)
	if err != nil {
		return nil, err
	}
	defer done()
	var d net.Dialer
	return d.DialContext(ctx, "unix", p)
}

// LimitListener is ln taking at most max connections at once: one past that is closed as it
// comes. For a socket a unit connects to and this process serves (a sidecar's egress): what
// runs in the unit, were it broken out of, can't take this process's descriptors with it.
func LimitListener(ln net.Listener, max int) net.Listener {
	return &limitListener{Listener: ln, sem: make(chan struct{}, max)}
}

type limitListener struct {
	net.Listener
	sem chan struct{}
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.sem <- struct{}{}:
			return &limitConn{Conn: c, free: func() { <-l.sem }}, nil
		default:
			_ = c.Close()
		}
	}
}

type limitConn struct {
	net.Conn
	once sync.Once
	free func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.free)
	return err
}

// CloseWrite ends the sending half (a tunnel's end goes on to the other side).
func (c *limitConn) CloseWrite() error {
	CloseWrite(c.Conn)
	return nil
}
