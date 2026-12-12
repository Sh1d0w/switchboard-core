package chatdev

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

// A Unix socket's path is at most 107 bytes (sun_path), and a device's folders sit deep in a
// data directory (…/android/shared/bases/e37.3.10-35-r9-phone.build/run/adb.sock is 80
// bytes past it): one in a home with a long path can't be bound or reached by name. So a
// long path is reached through its folder, opened for the call: /proc/self/fd/<n>/<name>.

const maxSockPath = 100

// shortSock is path, or the way to it through its opened folder (done closes that).
func shortSock(path string) (string, func(), error) {
	if len(path) < maxSockPath {
		return path, func() {}, nil
	}
	f, err := os.Open(filepath.Dir(path))
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("/proc/self/fd/%d/%s", f.Fd(), filepath.Base(path)), func() { f.Close() }, nil
}

// listenUnix listens on the socket at path (made anew), whatever its length. Closing the
// listener removes the socket by its real path.
func listenUnix(path string) (net.Listener, error) {
	p, done, err := shortSock(path)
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
	return &unixListener{Listener: ln, path: path}, nil
}

type unixListener struct {
	net.Listener
	path string
}

func (l *unixListener) Close() error {
	err := l.Listener.Close()
	_ = os.Remove(l.path)
	return err
}

// dialUnix connects to the socket at path, whatever its length.
func dialUnix(ctx context.Context, path string) (net.Conn, error) {
	p, done, err := shortSock(path)
	if err != nil {
		return nil, err
	}
	defer done()
	var d net.Dialer
	return d.DialContext(ctx, "unix", p)
}
