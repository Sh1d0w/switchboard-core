package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// prepareDockerHost fits the Docker tests to an agent's Docker VM, which shares only the
// workspace, with root as this user, its own device numbers and a lookup cache: their temporary
// directories go in the workspace (dockerTmp) and containers see the files as here (dockerShift).
// A host's own Docker changes nothing.

const dockerProbeImage = "busybox:1.37"

// dockerTmp is where needDocker puts a Docker test's temporary directories ("": TMPDIR); only
// theirs, as its longer paths would take other tests' unix sockets over their length limit.
var dockerTmp string

func prepareDockerHost() (cleanup func()) {
	cleanup = func() {}
	if _, err := exec.LookPath("docker"); err != nil {
		return
	}
	if _, err := probeDocker("info", "--format", "{{.ServerVersion}}"); err != nil {
		return
	}
	if _, err := probeDocker("image", "inspect", dockerProbeImage); err != nil {
		if out, err := probeDocker("pull", "-q", dockerProbeImage); err != nil {
			fmt.Fprintf(os.Stderr, "docker test host: no %s to probe Docker with (%v: %s); tests use it as it is\n", dockerProbeImage, err, out)
			return
		}
	}
	base, err := os.MkdirTemp("", "sb-docker-probe-")
	if err != nil {
		return
	}
	defer os.RemoveAll(base)
	if !dockerSees(base) {
		root, err := moduleRoot()
		if err != nil {
			fmt.Fprintf(os.Stderr, "docker test host: Docker can't see %s, and %v\n", os.TempDir(), err)
			return
		}
		top := filepath.Join(root, ".testtmp")
		if err := os.MkdirAll(top, 0o700); err != nil {
			return
		}
		cleanup = func() { _ = os.Remove(top) } // (once empty: another run may use it too)
		probe, err := os.MkdirTemp(top, "probe-")
		if err != nil {
			return
		}
		defer os.RemoveAll(probe)
		if !dockerSees(probe) {
			fmt.Fprintf(os.Stderr, "docker test host: Docker sees neither %s nor %s\n", os.TempDir(), top)
			return
		}
		dockerTmp, base = top, probe
	}
	if v, ok := dockerShows(base); ok && (v.owner != procOwner() || v.devs[devOf(base)] != devOf(base)) {
		if fresh, stop, err := vmCacheDropper(); err == nil {
			prev := cleanup
			v.fresh, cleanup = fresh, func() { stop(); prev() }
		} else {
			fmt.Fprintf(os.Stderr, "docker test host: can't drop the Docker VM's cache of the shared files (%v): a container may see a file changed here as it was\n", err)
		}
		dockerShift.Store(v)
	}
	return cleanup
}

// vmCacheDropper: the VM keeps a lookup of a shared file for about a second (a ref git just
// replaced here, a directory it removed); dropping its dentry cache before each container
// makes it see them as they are.
func vmCacheDropper() (fresh, stop func(), err error) {
	name := fmt.Sprintf("sb-test-vmcache-%d", os.Getpid())
	if out, err := probeDocker("run", "-d", "--rm", "--name", name, "--privileged", "--pull=never", "--network", "none",
		dockerProbeImage, "sleep", "10800"); err != nil {
		return nil, nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(out))
	}
	fresh = func() {
		if out, err := probeDocker("exec", name, "sh", "-c", "echo 2 > /proc/sys/vm/drop_caches"); err != nil {
			fmt.Fprintf(os.Stderr, "docker test host: dropping the VM's cache: %v: %s\n", err, out)
		}
	}
	return fresh, func() { _, _ = probeDocker("rm", "-f", name) }, nil
}

// dockerSees: a container that mounts dir finds the file put in it here.
func dockerSees(dir string) bool {
	if err := os.WriteFile(filepath.Join(dir, "probe"), []byte("here\n"), 0o644); err != nil {
		return false
	}
	out, err := probeDocker("run", "--rm", "--pull=never", "--network", "none", "-v", dir+":/p:ro", dockerProbeImage, "cat", "/p/probe")
	return err == nil && strings.TrimSpace(out) == "here"
}

// dockerShows is how a container sees a directory this process made under base (0700, as a
// project's mirrors are): its owner, when a container running as that uid can enter it with
// no capabilities and what it writes there is this process's user's here, and its device.
func dockerShows(base string) (*dockerView, bool) {
	d, err := os.MkdirTemp(base, "owner-")
	if err != nil {
		return nil, false
	}
	defer os.RemoveAll(d)
	fi, err := os.Lstat(d)
	if err != nil {
		return nil, false
	}
	here := fi.Sys().(*syscall.Stat_t)
	out, err := probeDocker("run", "--rm", "--pull=never", "--network", "none", "-v", d+":/p:ro", dockerProbeImage, "stat", "-c", "%u:%g:%d:%i", "/p")
	if err != nil {
		return nil, false
	}
	var o Owner
	var dev, ino uint64
	if _, err := fmt.Sscanf(strings.TrimSpace(out), "%d:%d:%d:%d", &o.UID, &o.GID, &dev, &ino); err != nil || ino != here.Ino {
		return nil, false
	}
	if _, err := probeDocker("run", "--rm", "--pull=never", "--network", "none", "--user", o.Flag(), "--cap-drop", "ALL",
		"-v", d+":/p", dockerProbeImage, "touch", "/p/made"); err != nil {
		return nil, false
	}
	made, err := os.Lstat(filepath.Join(d, "made"))
	if err != nil {
		return nil, false
	}
	if st := made.Sys().(*syscall.Stat_t); (Owner{int(st.Uid), int(st.Gid)}) != procOwner() {
		return nil, false
	}
	return &dockerView{owner: o, devs: map[uint64]uint64{uint64(here.Dev): dev}}, true
}

func devOf(path string) uint64 {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	return uint64(fi.Sys().(*syscall.Stat_t).Dev)
}

func probeDocker(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return string(out), err
}

func moduleRoot() (string, error) {
	d, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d, nil
		}
		if filepath.Dir(d) == d {
			return "", errors.New("no go.mod above the working directory")
		}
		d = filepath.Dir(d)
	}
}
