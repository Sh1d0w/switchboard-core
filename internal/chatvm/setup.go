package chatvm

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
)

// DocsURL is the how-to page for Docker for agents, with an anchor per cause (Capability.Docs).
const DocsURL = "https://github.com/Sh1d0w/switchboard-core/blob/main/docs/site/how-to/docker-for-agents.md"

// SetupCommand is the root command that fixes a "kvm" or "packages" cause on this computer
// (Capability.Command): this swbctl's own path, so it can be pasted as it is.
func SetupCommand() string {
	exe, err := os.Executable()
	if err != nil {
		exe = "swbctl"
	}
	cmd := "sudo " + exe + " machine setup --kvm"
	if os.Geteuid() != 0 {
		if u, err := user.Current(); err == nil {
			cmd += " --user " + u.Username
		}
	}
	return cmd
}

// vmPackages are the packages the VMs need on a CPU, for a package manager (approved: QEMU,
// virtiofsd, the subordinate id tools).
func vmPackages(pm, arch string) []string {
	arm := arch == "arm64"
	switch {
	case pm == "apt-get" && arm:
		return []string{"qemu-system-arm", "virtiofsd", "uidmap"}
	case pm == "apt-get":
		return []string{"qemu-system-x86", "virtiofsd", "uidmap"}
	case pm == "dnf" && arm:
		return []string{"qemu-system-aarch64-core", "virtiofsd", "shadow-utils"}
	case pm == "dnf":
		return []string{"qemu-system-x86-core", "virtiofsd", "shadow-utils"}
	case pm == "pacman" && arm:
		return []string{"qemu-system-aarch64", "virtiofsd", "shadow"}
	}
	return []string{"qemu-base", "virtiofsd", "shadow"}
}

// qemuProgram is the QEMU that runs a CPU's VMs.
func qemuProgram(arch string) string {
	if arch == "arm64" {
		return "qemu-system-aarch64"
	}
	return "qemu-system-x86_64"
}

// SetupKVM is `swbctl machine setup --kvm [--user U]`, as root: the VM packages, the
// vhost_vsock module (now and at boot), and the service's user in the kvm group, with its own
// systemd running without a login (lingering: the VMs are its user units). The user's systemd
// keeps the groups it started with, so the user owns the devices until the next boot:
// nothing has to restart. Each step says what it did on out.
func SetupKVM(out io.Writer, serviceUser string) error {
	if os.Geteuid() != 0 {
		return errors.New("run it as root (sudo)")
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return errors.New("no /dev/kvm (" + whyNoKVM(runtime.GOARCH, inVM()) + "); nothing to set up")
	}
	installed := false
	for _, pm := range []string{"apt-get", "dnf", "pacman"} {
		if _, err := exec.LookPath(pm); err != nil {
			continue
		}
		pkgs := vmPackages(pm, runtime.GOARCH)
		var args []string
		switch pm {
		case "apt-get":
			if b, err := exec.Command("apt-get", "update", "-qq").CombinedOutput(); err != nil {
				return fmt.Errorf("apt-get update: %v: %s", err, lastLines(b))
			}
			args = append([]string{"install", "-y", "-qq", "--no-install-recommends"}, pkgs...)
		case "dnf":
			args = append([]string{"install", "-y", "-q"}, pkgs...)
		case "pacman":
			args = append([]string{"-S", "--noconfirm", "--needed"}, pkgs...)
		}
		c := exec.Command(pm, args...)
		c.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
		if b, err := c.CombinedOutput(); err != nil {
			return fmt.Errorf("%s %s: %v: %s", pm, strings.Join(args, " "), err, lastLines(b))
		}
		fmt.Fprintf(out, "installed %s\n", strings.Join(pkgs, ", "))
		installed = true
		break
	}
	if !installed {
		return errors.New("no apt-get, dnf or pacman here: install QEMU (" + qemuProgram(runtime.GOARCH) + ") and virtiofsd yourself, then Check again")
	}
	if b, err := exec.Command("modprobe", "vhost_vsock").CombinedOutput(); err != nil {
		return fmt.Errorf("modprobe vhost_vsock: %v: %s", err, lastLines(b))
	}
	if err := os.MkdirAll("/etc/modules-load.d", 0o755); err == nil {
		_ = os.WriteFile(filepath.Join("/etc/modules-load.d", "switchboard-vm.conf"), []byte("# Docker for agents (Switchboard): the VMs' vsock\nvhost_vsock\n"), 0o644)
	}
	fmt.Fprintln(out, "loaded vhost_vsock (and at every boot)")
	if serviceUser != "" && serviceUser != "root" {
		su, err := user.Lookup(serviceUser)
		if err != nil {
			return fmt.Errorf("no user %q", serviceUser)
		}
		for _, g := range []string{"kvm"} {
			if b, err := exec.Command("usermod", "-aG", g, serviceUser).CombinedOutput(); err != nil {
				return fmt.Errorf("usermod -aG %s %s: %v: %s", g, serviceUser, err, lastLines(b))
			}
		}
		if err := ownUntilBoot("/run/udev/rules.d", su.Uid); err != nil {
			fmt.Fprintf(out, "added %s to the kvm group, which counts once this computer restarts (%v)\n", serviceUser, err)
		} else {
			fmt.Fprintf(out, "added %s to the kvm group, and let it use /dev/kvm from now on\n", serviceUser)
		}
		if b, err := exec.Command("loginctl", "enable-linger", serviceUser).CombinedOutput(); err != nil {
			return fmt.Errorf("loginctl enable-linger %s: %v: %s", serviceUser, err, lastLines(b))
		}
		fmt.Fprintf(out, "%s's own systemd runs without a login (it runs the VMs)\n", serviceUser)
	}
	fmt.Fprintln(out, "done: press Check again in Switchboard")
	return nil
}

// kvmRules makes uid the owner of the VMs' devices. An access list wouldn't last: udev resets it
// at each VM's start and stop.
func kvmRules(uid string) string {
	return `KERNEL=="kvm", OWNER="` + uid + `"` + "\n" + `KERNEL=="vhost-vsock", OWNER="` + uid + `"` + "\n"
}

// ownUntilBoot lets uid use the VMs' devices now: its running systemd gets the kvm group only at
// the next boot, which also clears the rules in dir (/run).
func ownUntilBoot(dir, uid string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "99-switchboard-kvm.rules"), []byte(kvmRules(uid)), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{{"control", "--reload"}, {"trigger", "--settle", "--action=change", "/dev/kvm", "/dev/vhost-vsock"}} {
		if b, err := exec.Command("udevadm", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("udevadm %s: %v: %s", args[0], err, lastLines(b))
		}
	}
	return nil
}

func lastLines(b []byte) string {
	l := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.Join(l[max(0, len(l)-3):], " / ")
}
