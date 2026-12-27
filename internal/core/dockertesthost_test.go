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

// pullProbeImage gets the image prepareDockerHost probes with.
func pullProbeImage() error {
	if _, err := probeDocker("image", "inspect", dockerProbeImage); err == nil {
		return nil
	}
	if _, err := probeDocker("pull", "-q", dockerProbeImage); err != nil {
		return fmt.Errorf("docker pull %s: %w", dockerProbeImage, err)
	}
	return nil
}

// prepareDockerHost fits the Docker tests to an agent's Docker VM, which shares only the
// workspace, with root as this user, its own device numbers and a lookup cache: their temporary
// directories go in the workspace (dockerTmp) and containers see the files as here (dockerShift).
// A host's own Docker changes nothing. needDocker runs it once; TestMain undoes it, after an
// error too.
func prepareDockerHost() (cleanup func(), err error) {
	cleanup = func() {}
	if err := pullProbeImage(); err != nil {
		return cleanup, err
	}
	base, err := os.MkdirTemp(startTmp, "sb-docker-probe-")
	if err != nil {
		return cleanup, err
	}
	defer os.RemoveAll(base)
	if unseen := dockerSees(base); unseen != nil { // (some Dockers refuse the mount, others show an empty directory)
		root, err := moduleRoot()
		if err != nil {
			return cleanup, fmt.Errorf("%w; and %w", unseen, err)
		}
		top := filepath.Join(root, ".testtmp")
		if err := os.MkdirAll(top, 0o700); err != nil {
			return cleanup, err
		}
		run, err := os.MkdirTemp(top, "r") // (a run's own: another run may share top)
		if err != nil {
			return cleanup, err
		}
		cleanup = func() { _ = os.RemoveAll(run); _ = os.Remove(top) }
		probe, err := os.MkdirTemp(run, "probe-")
		if err != nil {
			return cleanup, err
		}
		defer os.RemoveAll(probe)
		if err := dockerSees(probe); err != nil {
			return cleanup, fmt.Errorf("%w; and %w", unseen, err)
		}
		dockerTmp, base = run, probe
	}
	v, err := dockerShows(base)
	if err != nil {
		err = fmt.Errorf("couldn't tell how a container sees %s: %w", base, err)
		if dockerTmp != "" {
			return cleanup, err
		}
		fmt.Fprintf(os.Stderr, "docker test host: %v; tests use Docker as it is\n", err)
		return cleanup, nil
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
	return cleanup, nil
}

// vmCacheDropper: the VM keeps a lookup of a shared file for about a second (a ref git just
// replaced here, a directory it removed); dropping its dentry cache before each container
// makes it see them as they are.
func vmCacheDropper() (fresh, stop func(), err error) {
	name := fmt.Sprintf("sb-test-vmcache-%d", os.Getpid())
	if _, err := probeDocker("run", "-d", "--rm", "--name", name, "--privileged", "--pull=never", "--network", "none",
		dockerProbeImage, "sleep", "infinity"); err != nil {
		return nil, nil, err
	}
	stop = func() { _, _ = probeDocker("rm", "-f", name) }
	drop := func() error {
		_, err := probeDocker("exec", name, "sh", "-c", "echo 2 > /proc/sys/vm/drop_caches")
		return err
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

// dockerSees: nil when a container that mounts dir finds the file put in it here.
func dockerSees(dir string) error {
	if err := os.WriteFile(filepath.Join(dir, "probe"), []byte("here\n"), 0o644); err != nil {
		return err
	}
	out, err := probeDocker("run", "--rm", "--pull=never", "--network", "none", "-v", dir+":/p:ro", dockerProbeImage, "cat", "/p/probe")
	if err == nil && strings.TrimSpace(out) != "here" {
		err = fmt.Errorf("read %q", out)
	}
	if err != nil {
		return fmt.Errorf("a container can't see %s: %w", dir, err)
	}
	return nil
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
		return nil, fmt.Errorf("stat: %w", err)
	}
	var o Owner
	var dev, ino uint64
	if _, err := fmt.Sscanf(strings.TrimSpace(out), "%d:%d:%d:%d", &o.UID, &o.GID, &dev, &ino); err != nil || ino != here.Ino {
		return nil, fmt.Errorf("stat gave %q for inode %d", strings.TrimSpace(out), here.Ino)
	}
	if _, err := probeDocker("run", "--rm", "--pull=never", "--network", "none", "--user", o.Flag(), "--cap-drop", "ALL",
		"-v", d+":/p", dockerProbeImage, "touch", "/p/made"); err != nil {
		return nil, fmt.Errorf("writing as %s: %w", o.Flag(), err)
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
	if msg := strings.TrimSpace(string(out)); err != nil && msg != "" {
		err = fmt.Errorf("%w: %s", err, msg)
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
