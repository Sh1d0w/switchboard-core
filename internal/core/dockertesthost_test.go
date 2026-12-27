package core

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const dockerProbeImage = "busybox:1.37"

// dockerTmp is where needDocker puts a Docker test's temporary directories ("": TMPDIR); only
// theirs, as its longer paths would take other tests' unix sockets over their length limit.
var dockerTmp string

var (
	dockerHostOnce    sync.Once
	dockerHostErr     error // why needDocker fails every Docker test
	dockerHostCleanup = func() {}
	startTmp          = os.TempDir() // (the probe runs in a test, which may have set TMPDIR)
)

// pullProbeImage gets the image prepareDockerHost probes with. Its error fails the Docker tests:
// without the setup they'd fail in an agent's Docker VM with unrelated permission errors, and
// a skip would pass a run that tested nothing.
func pullProbeImage() error {
	if _, err := probeDocker("image", "inspect", dockerProbeImage); err == nil {
		return nil
	}
	if out, err := probeDocker("pull", "-q", dockerProbeImage); err != nil {
		return fmt.Errorf("docker pull %s: %w: %s", dockerProbeImage, err, strings.TrimSpace(out))
	}
	return nil
}

// prepareDockerHost fits the Docker tests to an agent's Docker VM, which shares only the
// workspace, with root as this user, its own device numbers and a lookup cache: their temporary
// directories go in the workspace (dockerTmp) and containers see the files as here (dockerShift).
// A host's own Docker changes nothing. needDocker runs it once, after pullProbeImage; TestMain
// undoes it.
func prepareDockerHost() (cleanup func()) {
	cleanup = func() {}
	if _, err := exec.LookPath("docker"); err != nil {
		return
	}
	if _, err := probeDocker("info", "--format", "{{.ServerVersion}}"); err != nil {
		return
	}
	base, err := os.MkdirTemp(startTmp, "sb-docker-probe-")
	if err != nil {
		return
	}
	defer os.RemoveAll(base)
	if !dockerSees(base) {
		root, err := moduleRoot()
		if err != nil {
			fmt.Fprintf(os.Stderr, "docker test host: Docker can't see %s, and %v\n", startTmp, err)
			return
		}
		top := filepath.Join(root, ".testtmp")
		if err := os.MkdirAll(top, 0o700); err != nil {
			return
		}
		run, err := os.MkdirTemp(top, "r") // (a run's own: another run may share top)
		if err != nil {
			return
		}
		cleanup = func() { _ = os.RemoveAll(run); _ = os.Remove(top) }
		probe, err := os.MkdirTemp(run, "probe-")
		if err != nil {
			return
		}
		defer os.RemoveAll(probe)
		if !dockerSees(probe) {
			fmt.Fprintf(os.Stderr, "docker test host: Docker sees neither %s nor %s\n", startTmp, top)
			return
		}
		dockerTmp, base = run, probe
	}
	v, err := dockerShows(base)
	if err != nil {
		fmt.Fprintf(os.Stderr, "docker test host: couldn't tell how a container sees %s (%v); tests use Docker as it is\n", base, err)
		return cleanup
	}
	if v.owner != procOwner() || v.devs[devOf(base)] != devOf(base) {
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
		dockerProbeImage, "sleep", "infinity"); err != nil {
		return nil, nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(out))
	}
	stop = func() { _, _ = probeDocker("rm", "-f", name) }
	drop := func() error {
		if out, err := probeDocker("exec", name, "sh", "-c", "echo 2 > /proc/sys/vm/drop_caches"); err != nil {
			return fmt.Errorf("%v: %s", err, strings.TrimSpace(out))
		}
		return nil
	}
	if err := drop(); err != nil { // (rootless Docker: no VM cache to drop)
		stop()
		return nil, nil, err
	}
	fresh = func() {
		if err := drop(); err != nil { // (stale files from here on: the run can't be trusted)
			panic("docker test host: dropping the VM's cache: " + err.Error())
		}
	}
	return fresh, stop, nil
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
func dockerShows(base string) (*dockerView, error) {
	d, err := os.MkdirTemp(base, "owner-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(d)
	fi, err := os.Lstat(d)
	if err != nil {
		return nil, err
	}
	here := fi.Sys().(*syscall.Stat_t)
	out, err := probeDocker("run", "--rm", "--pull=never", "--network", "none", "-v", d+":/p:ro", dockerProbeImage, "stat", "-c", "%u:%g:%d:%i", "/p")
	if err != nil {
		return nil, fmt.Errorf("stat: %v: %s", err, strings.TrimSpace(out))
	}
	var o Owner
	var dev, ino uint64
	if _, err := fmt.Sscanf(strings.TrimSpace(out), "%d:%d:%d:%d", &o.UID, &o.GID, &dev, &ino); err != nil || ino != here.Ino {
		return nil, fmt.Errorf("stat gave %q for inode %d", strings.TrimSpace(out), here.Ino)
	}
	if out, err := probeDocker("run", "--rm", "--pull=never", "--network", "none", "--user", o.Flag(), "--cap-drop", "ALL",
		"-v", d+":/p", dockerProbeImage, "touch", "/p/made"); err != nil {
		return nil, fmt.Errorf("writing as %s: %v: %s", o.Flag(), err, strings.TrimSpace(out))
	}
	made, err := os.Lstat(filepath.Join(d, "made"))
	if err != nil {
		return nil, err
	}
	if st := made.Sys().(*syscall.Stat_t); (Owner{int(st.Uid), int(st.Gid)}) != procOwner() {
		return nil, fmt.Errorf("a file written as %s is %d:%d here", o.Flag(), st.Uid, st.Gid)
	}
	return &dockerView{owner: o, devs: map[uint64]uint64{uint64(here.Dev): dev}}, nil
}

// noDockerShift has this test see --user values as this host's, whatever Docker it runs on.
func noDockerShift(t *testing.T) {
	t.Helper()
	if v := dockerShift.Swap(nil); v != nil {
		t.Cleanup(func() { dockerShift.Store(v) })
	}
}

func devOf(path string) uint64 {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	return uint64(fi.Sys().(*syscall.Stat_t).Dev)
}

func probeDocker(args ...string) (string, error) {
	const limit = 2 * time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil && ctx.Err() != nil { // (otherwise only "signal: killed")
		err = fmt.Errorf("no answer within %s", limit)
	}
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

// prebuildBase builds the base image before m.Run starts the -timeout alarm: a cold build takes
// minutes and would otherwise count against whichever Docker test needs it first. go test still
// kills the binary at -timeout + 1 minute from its start, so the build gets 15 minutes, not more.
// Only for a full run (no -run, not -short), or when scripts/shardtest asks before its shards,
// where Docker answers; otherwise that test builds it.
func prebuildBase() {
	if os.Getenv("SB_TEST_PREBUILD") == "" && (testing.Short() || flag.Lookup("test.run").Value.String() != "") {
		return
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return
	}
	if _, err := probeDocker("info", "--format", "{{.ServerVersion}}"); err != nil {
		return
	}
	images, err := filepath.Abs("../../images")
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	start, last := time.Now(), ""
	_, _, err = (&ImageBuilder{ImagesDir: images}).Base(ctx, func(s string) {
		if strings.HasPrefix(s, "building base image") {
			fmt.Fprintf(os.Stderr, "docker test host: %s (before the tests, within 15 minutes)\n", s)
		}
		last = s
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "docker test host: %v after %s; the tests that need it try again\n%s\n", err, time.Since(start).Round(time.Second), last)
	}
}
