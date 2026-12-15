package chatweb

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
)

// The start gate's /proc check (browser-sidecar plan §2.1, §5.1 "Chat to chat"): every
// browser's unit runs as the same user, and where one sees another's processes, that
// process's /proc/<pid>/root is a door into its root, another chat's profile included (spike
// S2: cookies read over CDP as a file input). The unit's pid namespace (PrivatePIDs=yes), the
// chain's, or Chrome's own one user namespace further in (systemd before 257) close it; the
// gate checks it from where Chrome stands, as the plan words it: no process outside the unit
// is in sight, or none of their roots can be opened.

// procViewEnv marks the launcher re-run as the check's probe, in Chrome's namespaces.
const procViewEnv = "SB_BROWSER_PROCVIEW"

// procClosed checks proc as a process of the unit sees it: a process in another cgroup than
// own's (another unit's, the host's) whose root opens is a door.
func procClosed(proc string, own []byte) error {
	ents, err := os.ReadDir(proc)
	if err != nil {
		return fmt.Errorf("/proc can't be read: %v", err)
	}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		cg, err := os.ReadFile(filepath.Join(proc, e.Name(), "cgroup"))
		if err == nil && bytes.Equal(cg, own) {
			continue // (the unit's own)
		}
		if errors.Is(err, os.ErrNotExist) {
			continue // (gone meanwhile)
		}
		if f, err := os.Open(filepath.Join(proc, e.Name(), "root")); err == nil {
			f.Close()
			return fmt.Errorf("a process outside the browser's unit (pid %d) is in its sight, and its files with it", pid)
		}
	}
	return nil
}

// procView is the probe's side: it checks /proc from where it stands and says "ok".
func procView() error {
	own, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	if err := procClosed("/proc", own); err != nil {
		return err
	}
	_, err = os.Stdout.WriteString("ok\n")
	return err
}

// procCheck is the gate's /proc check. Where the launcher is pid 1 of the unit's or the
// chain's pid namespace, what it sees is at least what Chrome sees, and it checks from there.
// Where Chrome gets its own user and pid namespace instead (systemd before 257), the launcher
// sees the other units by design, so a probe started in the very namespaces Chrome gets
// (chromeNS) checks from Chrome's place. It runs before Chrome starts: the launcher must still
// be able to map the probe's user (mapsChrome).
func (l *launcher) procCheck() error {
	if !l.mapsChrome() {
		own, err := os.ReadFile("/proc/self/cgroup")
		if err != nil {
			return fmt.Errorf("its cgroup can't be read: %v", err)
		}
		return procClosed("/proc", own)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "browser", "launch", "-")
	cmd.Dir = "/"
	cmd.Env = append(append([]string(nil), unitEnv...), procViewEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	l.chromeNS(cmd.SysProcAttr)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	// (the probe's end is this Wait's, not the reaper's, should it run here)
	done, err := l.reaper.start(func() (int, error) {
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		return cmd.Process.Pid, nil
	})
	if err == nil {
		err = cmd.Wait()
		done()
	}
	if text := string(bytes.TrimSpace(clipBytes(out.Bytes(), 400))); err != nil || text != "ok" {
		if text == "" && err != nil {
			text = err.Error()
		}
		return errors.New(text)
	}
	return nil
}
