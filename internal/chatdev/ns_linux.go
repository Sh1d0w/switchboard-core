package chatdev

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

// Where the machine agent doesn't run as root, its user manager can't give a unit an empty
// network namespace that can bind port 53, so the launcher makes its own (spike S4b): a user
// namespace mapping its user to root there, with a network namespace of its own. Its
// supplementary groups stay in force (unmapped), so /dev/kvm stays usable; as that
// namespace's root it sets the port start to 0 and brings the loopback up. Nothing in there
// is root outside it.

const nsEnv = "SB_DEVICE_NS"

// enterOwnNS re-runs this launcher in its own user and network namespace (it returns only
// in the parent, with the child's end).
func enterOwnNS(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), nsEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
		Pdeathsig:                  syscall.SIGKILL,
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("the device's namespaces: %w", err)
	}
	go forwardSignals(cmd.Process)
	return cmd.Wait()
}

// setUpOwnNS, inside: port 53 for the relay, and the loopback up.
func setUpOwnNS() error {
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_unprivileged_port_start", []byte("0"), 0); err != nil {
		return fmt.Errorf("port 53: %w", err)
	}
	return loUp()
}

func loUp() error {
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

// forwardSignals passes a stop on to the launcher inside.
func forwardSignals(p *os.Process) {
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
	for s := range ch {
		_ = p.Signal(s)
	}
}
