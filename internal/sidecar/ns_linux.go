package sidecar

import (
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

// LoUp brings the loopback up (in a network namespace of the launcher's own).
func LoUp() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}

// ForwardSignals passes a stop (SIGTERM, SIGINT) on to p, a launcher re-run inside
// namespaces of its own.
func ForwardSignals(p *os.Process) {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
	for s := range ch {
		_ = p.Signal(s)
	}
}
