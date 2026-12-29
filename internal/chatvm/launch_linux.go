package chatvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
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
	name := qemuProgram(runtime.GOARCH)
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

// qemuArgs is the VM: a microvm (arm64, which has none: QEMU's virt board, with the interrupt
// controller this machine's KVM offers) with no network device, its disks named by serial, the
// workspace over virtiofs, a vsock device and free page reporting (memory the guest frees
// goes back to the host). QEMU's own seccomp sandbox denies it new privileges, processes and
// obsolete calls.
func qemuArgs(s LaunchSpec, arch string) []string {
	board, console := "microvm,isa-serial=on,rtc=on,pit=off,pic=off,acpi=on,pcie=off", "ttyS0"
	if arch == "arm64" {
		board, console = "virt,gic-version=max,its=off", "ttyAMA0"
	}
	data := fmt.Sprintf(`{"driver":"qcow2","node-name":"data","discard":"unmap","file":{"driver":"file","filename":%s}`, jsonString(s.Data))
	if s.Backing != "" {
		data += fmt.Sprintf(`,"backing":{"driver":"raw","read-only":true,"file":{"driver":"file","filename":%s,"read-only":true}}`, jsonString(s.Backing))
	} else { // (whatever its header says: the disk has no backing file)
		data += `,"backing":null`
	}
	data += "}"
	return []string{
		"-M", board,
		"-enable-kvm", "-cpu", "host", "-smp", strconv.Itoa(s.CPUs), "-m", strconv.Itoa(s.MemMB),
		"-nodefaults", "-no-user-config", "-nographic", "-display", "none",
		"-object", fmt.Sprintf("memory-backend-memfd,id=mem,size=%dM,share=on", s.MemMB), "-numa", "node,memdev=mem",
		"-kernel", s.Kernel, "-initrd", s.Initrd,
		"-append", "console=" + console + " root=LABEL=sbroot rw rootfstype=ext4 noresume quiet systemd.show_status=0 panic=-1",
		"-chardev", "stdio,id=con,signal=off", "-serial", "chardev:con",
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

// Launch runs a VM from its spec file: virtiofsd, then QEMU, as this process's children.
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
	// QEMU as a child, its console (the guest's serial port) kept in run/console.log within
	// consoleMax (the guest writes it: it mustn't fill the disk), the previous half in
	// console.log.1. The unit's control group ends virtiofsd and QEMU with this process.
	q := exec.Command(qemu, qemuArgs(s, runtime.GOARCH)...)
	q.Env = append(slices.DeleteFunc(os.Environ(), func(e string) bool { return strings.HasPrefix(e, "TMPDIR=") }),
		"TMPDIR="+s.Run) // (the root disk's snapshot file: on disk, not in memory)
	out, err := q.StdoutPipe()
	if err != nil {
		return err
	}
	q.Stderr = os.Stderr
	if err := q.Start(); err != nil {
		return err
	}
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		_ = q.Process.Signal(syscall.SIGTERM)
	}()
	keepConsole(out, filepath.Join(s.Run, "console.log"))
	err = q.Wait()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return err
}

const consoleMax = 256 << 10

func keepConsole(r io.Reader, path string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		_, _ = io.Copy(io.Discard, r)
		return
	}
	var n int64
	buf := make([]byte, 32<<10)
	for {
		k, err := r.Read(buf)
		if k > 0 {
			if n+int64(k) > consoleMax {
				f.Close()
				_ = os.Rename(path, path+".1")
				if f, err = os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600); err != nil {
					_, _ = io.Copy(io.Discard, r)
					return
				}
				n = 0
			}
			w, _ := f.Write(buf[:k])
			n += int64(w)
		}
		if err != nil {
			f.Close()
			return
		}
	}
}
