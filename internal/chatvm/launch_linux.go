package chatvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The launcher (`swbctl vm launch <spec>`), the main process of a chat's VM unit, as the
// chat's user: it starts virtiofsd for the workspace, then becomes QEMU. Everything it
// starts lives in the unit's control group, so stopping the unit ends them all.

// LaunchSpec is what the manager hands the launcher (spec.json in the VM's run folder), with
// paths as the unit sees them.
type LaunchSpec struct {
	Kernel, Initrd, Root string // the guest image (read-only)
	Data                 string // the chat's disk (qcow2)
	Backing              string `json:",omitempty"` // its backing disk (raw), if any
	Seed                 string // the seed disk
	Work                 string // the chat's workspace (shared over virtiofs)
	Run                  string // the run folder: virtiofsd's socket, the console log, QEMU's temporary files
	CID                  uint32
	MemMB, CPUs          int
	UID, GID             int // the chat's user: guest root's files are its
	SubUID, SubGID       int // the first of 65535 subordinate ids for the guest's other users (0: none)
}

// virtiofsdPath finds virtiofsd (Debian and Ubuntu put it in /usr/libexec; others in PATH).
func virtiofsdPath() string {
	for _, p := range []string{"/usr/libexec/virtiofsd", "/usr/lib/qemu/virtiofsd", "/usr/lib/virtiofsd"} {
		if fi, err := os.Stat(p); err == nil && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	if p, err := exec.LookPath("virtiofsd"); err == nil {
		return p
	}
	return ""
}

func qemuPath() string {
	name := "qemu-system-x86_64"
	if runtime.GOARCH == "arm64" {
		name = "qemu-system-aarch64"
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	for _, d := range []string{"/usr/bin", "/usr/local/bin"} {
		if _, err := os.Stat(filepath.Join(d, name)); err == nil {
			return filepath.Join(d, name)
		}
	}
	return ""
}

// qemuArgs is the VM: a microvm with no network device, its disks named by serial, the
// workspace over virtiofs, a vsock device and free page reporting (memory the guest frees
// goes back to the host). QEMU's own seccomp sandbox denies it new privileges, processes and
// obsolete calls.
func qemuArgs(s LaunchSpec) []string {
	data := fmt.Sprintf(`{"driver":"qcow2","node-name":"data","discard":"unmap","file":{"driver":"file","filename":%s}`, jsonString(s.Data))
	if s.Backing != "" {
		data += fmt.Sprintf(`,"backing":{"driver":"raw","read-only":true,"file":{"driver":"file","filename":%s,"read-only":true}}`, jsonString(s.Backing))
	}
	data += "}"
	return []string{
		"-M", "microvm,isa-serial=on,rtc=on,pit=off,pic=off,acpi=on,pcie=off",
		"-enable-kvm", "-cpu", "host", "-smp", strconv.Itoa(s.CPUs), "-m", strconv.Itoa(s.MemMB),
		"-nodefaults", "-no-user-config", "-nographic", "-display", "none",
		"-object", fmt.Sprintf("memory-backend-memfd,id=mem,size=%dM,share=on", s.MemMB), "-numa", "node,memdev=mem",
		"-kernel", s.Kernel, "-initrd", s.Initrd,
		"-append", "console=ttyS0 root=LABEL=sbroot rw rootfstype=ext4 noresume quiet systemd.show_status=0 panic=-1",
		"-serial", "file:" + filepath.Join(s.Run, "console.log"),
		"-drive", "id=root,file=" + s.Root + ",format=raw,if=none,snapshot=on",
		"-device", "virtio-blk-device,drive=root,serial=sbroot",
		"-blockdev", data,
		"-device", "virtio-blk-device,drive=data,serial=sbdata",
		"-drive", "id=seed,file=" + s.Seed + ",format=raw,if=none,readonly=on",
		"-device", "virtio-blk-device,drive=seed,serial=sbseed",
		"-chardev", "socket,id=fs,path=" + filepath.Join(s.Run, "fs.sock"),
		"-device", "vhost-user-fs-device,chardev=fs,tag=work",
		"-device", fmt.Sprintf("vhost-vsock-device,guest-cid=%d", s.CID),
		"-device", "virtio-balloon-device,free-page-reporting=on",
		"-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny",
		"-no-reboot",
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func virtiofsdArgs(s LaunchSpec) []string {
	a := []string{"--shared-dir", s.Work, "--socket-path", filepath.Join(s.Run, "fs.sock"),
		"--cache", "auto", "--log-level", "warn", "--sandbox", "namespace"}
	if s.SubUID > 0 && s.SubGID > 0 {
		a = append(a,
			"--uid-map", fmt.Sprintf(":0:%d:1:", s.UID), "--uid-map", fmt.Sprintf(":1:%d:65535:", s.SubUID),
			"--gid-map", fmt.Sprintf(":0:%d:1:", s.GID), "--gid-map", fmt.Sprintf(":1:%d:65535:", s.SubGID))
	}
	return a
}

// Launch runs a VM from its spec file: virtiofsd in the background, then QEMU in this
// process's place.
func Launch(specPath string) error {
	b, err := os.ReadFile(specPath)
	if err != nil {
		return err
	}
	var s LaunchSpec
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	vfs, qemu := virtiofsdPath(), qemuPath()
	if vfs == "" || qemu == "" {
		return errors.New("qemu or virtiofsd isn't installed")
	}
	sock := filepath.Join(s.Run, "fs.sock")
	_ = os.Remove(sock)
	cmd := exec.Command(vfs, virtiofsdArgs(s)...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	// (no parent-death signal: QEMU takes this process's place, and the unit's control group
	// ends virtiofsd with it)
	if err := cmd.Start(); err != nil {
		return err
	}
	for range 200 {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := os.Stat(sock); err != nil {
		_ = cmd.Process.Kill()
		return errors.New("virtiofsd didn't start")
	}
	env := slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "TMPDIR=") })
	env = append(env, "TMPDIR="+s.Run) // (the root disk's snapshot file)
	return syscall.Exec(qemu, append([]string{filepath.Base(qemu)}, qemuArgs(s)...), env)
}
