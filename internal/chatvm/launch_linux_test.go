package chatvm

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The two CPUs' VMs differ in the board and the console's name, nothing else.
func TestQEMUArgsPerCPU(t *testing.T) {
	s := LaunchSpec{Kernel: "/i/vmlinuz", Initrd: "/i/initrd.img", Root: "/i/root.img", Data: "/c/disk.qcow2", Seed: "/c/seed.img", Run: "/c/run", CID: 12345, MemMB: 4096, CPUs: 2}
	amd, arm := qemuArgs(s, "amd64"), qemuArgs(s, "arm64")
	if len(amd) != len(arm) {
		t.Fatalf("%d and %d arguments", len(amd), len(arm))
	}
	var diff []string
	for i := range amd {
		if amd[i] != arm[i] {
			diff = append(diff, amd[i], arm[i])
		}
	}
	const kernel = " root=LABEL=sbroot rw rootfstype=ext4 noresume quiet systemd.show_status=0 panic=-1"
	if want := []string{
		"microvm,isa-serial=on,rtc=on,pit=off,pic=off,acpi=on,pcie=off", "virt,gic-version=max,its=off",
		"console=ttyS0" + kernel, "console=ttyAMA0" + kernel,
	}; !slices.Equal(diff, want) {
		t.Fatalf("differences:\n%s", strings.Join(diff, "\n"))
	}
}

func TestKVMProbePerCPU(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		if c, ok := kvmProbe(arch, true, false); !ok {
			t.Errorf("%s with KVM: %+v", arch, c)
		}
	}
	if c, ok := kvmProbe("amd64", false, false); ok || !c.noKVM {
		t.Errorf("amd64 without KVM isn't offered Docker without a VM: %+v", c)
	}
	if c, ok := kvmProbe("arm64", false, true); ok || c.noKVM || !strings.Contains(c.Reason, "/dev/kvm") || !strings.Contains(c.Reason, "M3 or later") {
		t.Errorf("arm64 without KVM: %+v", c)
	}
	for _, c := range []struct {
		vm   bool
		want string
	}{{true, "a setting of the VM"}, {false, "firmware settings"}} {
		if p, _ := kvmProbe("amd64", false, c.vm); !strings.Contains(p.Reason, c.want) {
			t.Errorf("vm %v: %s", c.vm, p.Reason)
		}
	}
	if c, ok := kvmProbe("riscv64", true, false); ok || c.noKVM || !strings.Contains(c.Reason, "x86-64 or arm64") {
		t.Errorf("riscv64: %+v", c)
	}
}

func TestVMPackagesPerCPU(t *testing.T) {
	for _, c := range []struct{ pm, arch, qemu string }{
		{"apt-get", "amd64", "qemu-system-x86"}, {"apt-get", "arm64", "qemu-system-arm"},
		{"dnf", "amd64", "qemu-system-x86-core"}, {"dnf", "arm64", "qemu-system-aarch64-core"},
		{"pacman", "amd64", "qemu-base"}, {"pacman", "arm64", "qemu-system-aarch64"},
	} {
		if p := vmPackages(c.pm, c.arch); len(p) != 3 || p[0] != c.qemu || p[1] != "virtiofsd" {
			t.Errorf("%s on %s: %v", c.pm, c.arch, p)
		}
	}
}

// The service's user owns the VMs' devices until the next boot, by a rule udev keeps to.
func TestOwnUntilBoot(t *testing.T) {
	d := t.TempDir()
	t.Setenv("PATH", d+":"+os.Getenv("PATH"))
	udevadm := func(exit string) {
		if err := os.WriteFile(filepath.Join(d, "udevadm"), []byte("#!/bin/sh\necho \"$*\" >> "+d+"/log\nexit "+exit+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	udevadm("0")
	rules := filepath.Join(d, "rules.d")
	if err := ownUntilBoot(rules, "1000"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(rules, "99-switchboard-kvm.rules"))
	if want := "KERNEL==\"kvm\", OWNER=\"1000\"\nKERNEL==\"vhost-vsock\", OWNER=\"1000\"\n"; string(got) != want {
		t.Errorf("rules: %s", got)
	}
	log, _ := os.ReadFile(filepath.Join(d, "log"))
	if want := "control --reload\ntrigger --settle --action=change /dev/kvm /dev/vhost-vsock\n"; string(log) != want {
		t.Errorf("udevadm ran with:\n%s", log)
	}
	udevadm("1")
	if ownUntilBoot(rules, "1000") == nil {
		t.Error("a udevadm that fails says nothing")
	}
}
