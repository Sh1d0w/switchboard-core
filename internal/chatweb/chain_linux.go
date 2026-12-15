package chatweb

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The chain: where no unit spec can wall a browser in (a non-root install whose user manager
// can't make the unit's namespaces: systemd before 257, or Ubuntu's AppArmor rule), the
// launcher builds the walls itself, as the spike's nr-chain.sh did by hand (spike S1, case 2
// B; case 3 on Ubuntu 24.04 under the AppArmor profile):
//
//  1. a user namespace mapping root to the launcher's user, with network, mount and pid
//     namespaces of its own (the launcher is pid 1 there; the loopback up);
//  2. the root bound onto itself read-only, a fresh /proc, a /dev of six devices, empty
//     /dev/shm, /tmp and /run, the chat's folders, then pivot_root into it;
//  3. Chrome one user namespace further in, as a plain uid (Chrome refuses uid 0), with
//     no_new_privs, in a pid namespace of its own (startChrome).

// chainEnv marks the launcher re-run inside its namespaces.
const chainEnv = "SB_BROWSER_CHAIN"

// enterChain re-runs this launcher in its own namespaces (step 1) and returns its end.
func enterChain(specPath string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "browser", "launch", specPath)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, os.Stdout, os.Stderr
	// (Pdeathsig is sent when the thread that started the child ends: this one stays)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd.Env = append(append([]string(nil), unitEnv...), chainEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS | syscall.CLONE_NEWNET | syscall.CLONE_NEWPID,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
		Pdeathsig:                  syscall.SIGKILL,
	}
	if err := cmd.Start(); err != nil {
		s, _ := readSpec(specPath)
		if s.Chat != "" {
			return writeFailed(filepath.Join(s.Chat, "run"), "the browser's namespaces couldn't be made (user namespaces refused here)", err)
		}
		return err
	}
	go sidecar.ForwardSignals(cmd.Process)
	return cmd.Wait()
}

// setUpChain, inside (step 2).
func setUpChain(s LaunchSpec) error {
	if err := sidecar.LoUp(); err != nil {
		return fmt.Errorf("the loopback: %w", err)
	}
	for _, op := range chainPlan(s.Root, s.Chat) {
		if err := op.run(); err != nil {
			return err
		}
	}
	return nil
}

type opKind int

const (
	opMount opKind = iota
	opRemountRO
	opFile
	opMkdir
	opLink
	opPivot
)

// mountOp is one step of the chain's root.
type mountOp struct {
	kind              opKind
	src, dst, fs, opt string
	flags             uintptr
}

// chainDevices are the devices the root's /dev has (bound from the host's: spike S1).
var chainDevices = []string{"null", "zero", "full", "random", "urandom", "tty"}

// chainPlan builds the root at root itself (bound onto itself, in the launcher's own mount
// namespace: nothing outside it sees a change) from the chat's folder.
func chainPlan(root, chat string) []mountOp {
	in := func(p string) string { return filepath.Join(root, p) }
	ops := []mountOp{
		{kind: opMount, dst: "/", flags: unix.MS_REC | unix.MS_PRIVATE},
		{kind: opMount, src: root, dst: root, flags: unix.MS_BIND | unix.MS_REC},
		{kind: opRemountRO, dst: root},
		{kind: opMount, src: "proc", dst: in("proc"), fs: "proc", flags: unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC},
		{kind: opMount, src: "tmpfs", dst: in("dev"), fs: "tmpfs", opt: "mode=755", flags: unix.MS_NOSUID},
	}
	for _, d := range chainDevices {
		ops = append(ops, mountOp{kind: opFile, dst: in("dev/" + d)},
			mountOp{kind: opMount, src: "/dev/" + d, dst: in("dev/" + d), flags: unix.MS_BIND})
	}
	ops = append(ops,
		mountOp{kind: opMkdir, dst: in("dev/shm")},
		mountOp{kind: opMkdir, dst: in("dev/pts")},
		mountOp{kind: opMount, src: "tmpfs", dst: in("dev/shm"), fs: "tmpfs", opt: "mode=1777", flags: unix.MS_NOSUID | unix.MS_NODEV},
		mountOp{kind: opLink, src: "/proc/self/fd", dst: in("dev/fd")},
		mountOp{kind: opMount, src: "tmpfs", dst: in("tmp"), fs: "tmpfs", opt: "mode=1777", flags: unix.MS_NOSUID | unix.MS_NODEV},
		mountOp{kind: opMount, src: "tmpfs", dst: in("run"), fs: "tmpfs", opt: "mode=755", flags: unix.MS_NOSUID | unix.MS_NODEV},
	)
	for _, b := range chatBinds(chat) {
		ops = append(ops, mountOp{kind: opMount, src: b[0], dst: in(b[1]), flags: unix.MS_BIND})
		if b[1] == viewNet { // (the manager's folder: read-only, as a system unit has it)
			ops = append(ops, mountOp{kind: opRemountRO, dst: in(b[1])})
		}
	}
	return append(ops, mountOp{kind: opPivot, dst: root})
}

// chatBinds are a chat's folders and where the unit sees them (host path, view path).
func chatBinds(chat string) [][2]string {
	return [][2]string{
		{filepath.Join(chat, "profile"), viewProfile},
		{filepath.Join(chat, "cache"), viewCache},
		{filepath.Join(chat, "share"), viewShare},
		{filepath.Join(chat, "run"), viewRun},
		{filepath.Join(chat, "net"), viewNet},
	}
}

func (o mountOp) run() error {
	var err error
	switch o.kind {
	case opMount:
		err = unix.Mount(o.src, o.dst, o.fs, o.flags, o.opt)
	case opRemountRO:
		err = remountRO(o.dst)
	case opFile:
		var f *os.File
		if f, err = os.OpenFile(o.dst, os.O_CREATE|os.O_WRONLY|unix.O_NOFOLLOW, 0o644); err == nil {
			f.Close()
		}
	case opMkdir:
		err = os.Mkdir(o.dst, 0o755)
	case opLink:
		err = os.Symlink(o.src, o.dst)
	case opPivot:
		if err = unix.Chdir(o.dst); err == nil {
			if err = unix.PivotRoot(".", "."); err == nil {
				if err = unix.Unmount(".", unix.MNT_DETACH); err == nil {
					err = unix.Chdir("/")
				}
			}
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", o, err)
	}
	return nil
}

func (o mountOp) String() string {
	switch o.kind {
	case opMount:
		return fmt.Sprintf("mount %s on %s", o.src, o.dst)
	case opRemountRO:
		return "read-only " + o.dst
	case opPivot:
		return "pivot into " + o.dst
	}
	return o.dst
}

// remountRO makes a bind mount read-only and nosuid, keeping the flags it has: in a user
// namespace a mount's flags from outside are locked, and a remount that drops one is refused.
func remountRO(path string) error {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return err
	}
	return unix.Mount("", path, "", roFlags(st.Flags), "")
}

// roFlags are a read-only remount's flags for a mount whose statfs flags are f.
func roFlags(f int64) uintptr {
	fl := uintptr(unix.MS_REMOUNT | unix.MS_BIND | unix.MS_RDONLY | unix.MS_NOSUID)
	for st, ms := range map[int64]uintptr{unix.ST_NODEV: unix.MS_NODEV, unix.ST_NOEXEC: unix.MS_NOEXEC,
		unix.ST_NOATIME: unix.MS_NOATIME, unix.ST_NODIRATIME: unix.MS_NODIRATIME, unix.ST_RELATIME: unix.MS_RELATIME} {
		if f&st != 0 {
			fl |= ms
		}
	}
	return fl
}
