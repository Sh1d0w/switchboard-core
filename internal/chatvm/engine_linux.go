package chatvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The compose tier's engine (machines without KVM, when their owner turns it on): a rootless
// Docker of the chat's own, in a systemd unit as the chats' user, inside RootlessKit's user,
// mount, network and process namespaces. Its network namespace has only loopback and the
// proxy's dummy address (--net=none): it reaches the world through the chat's egress proxy
// alone, relayed to a unix socket of the host's, as a VM does over vsock. The same guest
// agent (guest_linux.go) answers the host, on a unix socket in the chat's run/ folder.
//
// `swbctl vm engine <spec>` is the unit's program: it runs RootlessKit around
// `swbctl vm engine-inner <spec>`, which sets up the namespaces' insides, starts dockerd and
// serves the host.

// EngineSpec is an engine's settings, written by the host (engine.json in the chat's folder),
// with the paths as the unit sees them.
type EngineSpec struct {
	Token   string `json:"token"`   // asked of every connection to the agent
	Bin     string `json:"bin"`     // the engine's programs (dockerd, rootlesskit, …)
	Program string `json:"program"` // swbctl
	Chat    string `json:"chat"`    // the chat's folder: data/ (Docker's), run/ (the engine's own)
	Egress  string `json:"egress"`  // the host's socket for the egress proxy
	Mirror  string `json:"mirror"`  // the host's socket for the registry cache ("": none)
}

func readEngineSpec(path string) (EngineSpec, error) {
	var s EngineSpec
	b, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, err
	}
	if s.Token == "" || s.Bin == "" || s.Program == "" || s.Chat == "" || s.Egress == "" {
		return s, errors.New("incomplete engine spec")
	}
	return s, nil
}

// engineEnv is the engine's environment: its own home and runtime folder in run/.
func engineEnv(s EngineSpec) []string {
	run := filepath.Join(s.Chat, "run")
	return []string{"HOME=" + filepath.Join(run, "home"), "XDG_RUNTIME_DIR=" + run,
		"XDG_CONFIG_HOME=" + filepath.Join(run, "config"), "PATH=" + s.Bin + ":/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8"}
}

// Engine is the unit's program: RootlessKit, with no network of its own (--net=none), its
// own process ids (--pidns), and a writable /etc and /run of its own, around the inner part.
func Engine(specPath string) error {
	log.SetFlags(0)
	log.SetPrefix("sb-guest: ")
	s, err := readEngineSpec(specPath)
	if err != nil {
		return err
	}
	run := filepath.Join(s.Chat, "run")
	for _, d := range []string{filepath.Join(run, "home"), filepath.Join(run, "config")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	// its output (and RootlessKit's, and the inner part's) to run/console.log, as a VM's
	// console: the host reads its last "sb-guest:" line for a failed start's reason
	// (each start's own: what writes here is short, Docker's log has its own bounded file)
	if f, err := os.OpenFile(filepath.Join(run, "console.log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600); err == nil {
		_ = unix.Dup2(int(f.Fd()), 1)
		_ = unix.Dup2(int(f.Fd()), 2)
		f.Close()
	}
	state := filepath.Join(run, "rk")
	_ = os.RemoveAll(state) // (a stopped engine's)
	argv := []string{filepath.Join(s.Bin, "rootlesskit"), "--net=none", "--pidns", "--copy-up=/etc", "--copy-up=/run",
		"--state-dir=" + state, "--propagation=rslave", s.Program, "vm", "engine-inner", specPath}
	return syscall.Exec(argv[0], argv, engineEnv(s))
}

// EngineInner runs inside RootlessKit's namespaces (as their root): the proxy's network,
// Docker's settings, dockerd, and the agent the host talks to.
func EngineInner(specPath string) error {
	log.SetFlags(0)
	log.SetPrefix("sb-guest: ")
	s, err := readEngineSpec(specPath)
	if err != nil {
		return err
	}
	run := filepath.Join(s.Chat, "run")
	// /run is this namespace's copy: the host's Docker and containerd links go (dockerd-rootless.sh does the same)
	for _, p := range []string{"/run/docker", "/run/containerd", "/run/xtables.lock"} {
		_ = os.Remove(p)
	}
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o644); err != nil {
		return fmt.Errorf("ip forwarding: %v", err)
	}
	// AppArmor can't be read or loaded from a user namespace: dockerd would refuse every
	// container on a host that has it. Hidden here; the containers keep the user namespace
	// and seccomp (an access decision: no AppArmor profile in the compose tier).
	if _, err := os.Stat("/sys/kernel/security/apparmor"); err == nil {
		if err := unix.Mount("none", "/sys/kernel/security", "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "size=4k,mode=755"); err != nil {
			return fmt.Errorf("hiding AppArmor from the engine: %v", err)
		}
	}
	cg := engineCgroup()
	if cg != "" { // (the unit's delegated cgroup: its controllers for the containers below it)
		_ = os.WriteFile(filepath.Join("/sys/fs/cgroup", cg, "cgroup.subtree_control"), []byte("+memory +pids +cpu"), 0o644)
	}
	hostSocks := map[uint32]string{1: s.Egress}
	seed := Seed{Token: s.Token, EgressPort: 1}
	if s.Mirror != "" {
		hostSocks[2], seed.MirrorPort = s.Mirror, 2
	}
	dialHost = func(ctx context.Context, port uint32) (net.Conn, error) {
		p, ok := hostSocks[port]
		if !ok {
			return nil, errors.New("no such host socket")
		}
		return (&net.Dialer{}).DialContext(ctx, "unix", p)
	}
	if err := guestNetwork(seed); err != nil {
		return err
	}
	if err := engineConfig(s); err != nil {
		return err
	}
	guestDocker = filepath.Join(run, "docker.sock")
	args := []string{"--rootless", "--data-root", filepath.Join(s.Chat, "data"), "--exec-root", filepath.Join(run, "exec"),
		"-H", "unix://" + guestDocker, "--pidfile", filepath.Join(run, "docker.pid"),
		"--config-file", "/etc/docker/daemon.json", "--userland-proxy-path", filepath.Join(s.Bin, "docker-proxy"),
		"--exec-opt", "native.cgroupdriver=cgroupfs"}
	if cg != "" {
		args = append(args, "--cgroup-parent", cg+"/containers")
	}
	d := exec.Command(filepath.Join(s.Bin, "dockerd"), args...)
	d.Env = append(engineEnv(s), "HTTP_PROXY=http://127.0.0.1:3128", "HTTPS_PROXY=http://127.0.0.1:3128", "NO_PROXY=localhost,127.0.0.0/8")
	for _, e := range os.Environ() { // (RootlessKit's own: its state folder, for dockerd's port driver)
		if strings.HasPrefix(e, "ROOTLESSKIT_") {
			d.Env = append(d.Env, e)
		}
	}
	pr, pw, err := os.Pipe() // (its log within consoleMax, the previous half in dockerd.log.1)
	if err != nil {
		return err
	}
	d.Stdout, d.Stderr = pw, pw
	if err := d.Start(); err != nil {
		return err
	}
	pw.Close()
	logged := make(chan struct{})
	go func() { keepConsole(pr, filepath.Join(run, "dockerd.log")); close(logged) }()
	exited := make(chan struct{}) // (closed once dockerd is gone; waitErr is why)
	var waitErr error
	go func() { waitErr = d.Wait(); close(exited) }()
	var stopping atomic.Bool
	guestOff = func() { // the host's shutdown: dockerd stops its containers, then this ends
		if stopping.Swap(true) {
			return
		}
		_ = d.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			_ = d.Process.Kill()
		}
		os.Exit(0)
	}
	// (a stop by signal, the unit's: the same)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-sig; guestOff() }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	go func() { // (dockerd gone: no waiting out the two minutes)
		select {
		case <-exited:
			cancel()
		case <-ctx.Done():
		}
	}()
	err = waitDocker(ctx, 2*time.Minute)
	cancel()
	if err != nil {
		select { // (its last lines)
		case <-logged:
		case <-time.After(2 * time.Second):
		}
		return fmt.Errorf("Docker didn't start (%s)", lastLog(filepath.Join(run, "dockerd.log")))
	}
	agent := filepath.Join(run, "agent.sock")
	_ = os.Remove(agent)
	ln, err := net.Listen("unix", agent)
	if err != nil {
		return err
	}
	_ = os.Chmod(agent, 0o600)
	go func() {
		<-exited
		if stopping.Load() {
			return // (guestOff ends it)
		}
		select { // (its last lines)
		case <-logged:
		case <-time.After(2 * time.Second):
		}
		log.Printf("Docker stopped (%v; %s)", waitErr, lastLog(filepath.Join(run, "dockerd.log")))
		os.Exit(1)
	}()
	log.Printf("ready")
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go serveHost(c, seed)
	}
}

// engineCgroup is this process's cgroup without the unit's "supervisor" leaf (systemd's
// DelegateSubgroup): the delegated part of the tree the containers go below.
func engineCgroup() string {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if p, ok := strings.CutPrefix(l, "0::"); ok {
			return strings.TrimSuffix(p, "/supervisor")
		}
	}
	return ""
}

// engineConfig writes Docker's settings in this namespace's own /etc (the VM's: the local
// log driver, the containerd image store, the registry cache for Docker Hub and, through
// hosts.toml, every other registry).
func engineConfig(s EngineSpec) error {
	daemon := `{"log-driver": "local", "features": {"containerd-snapshotter": true}}`
	if s.Mirror != "" {
		daemon = `{"log-driver": "local", "features": {"containerd-snapshotter": true}, "registry-mirrors": ["http://` + MirrorAddr + `"]}`
	}
	// (RootlessKit's copy of /etc links each of its entries to the host's, read-only: a host
	// with Docker has /etc/docker, which this namespace replaces with its own)
	if fi, err := os.Lstat("/etc/docker"); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove("/etc/docker"); err != nil {
			return err
		}
	}
	if err := os.MkdirAll("/etc/docker", 0o755); err != nil {
		return err
	}
	if err := os.WriteFile("/etc/docker/daemon.json", []byte(daemon+"\n"), 0o644); err != nil {
		return err
	}
	if s.Mirror == "" {
		return nil
	}
	hosts := "[host.\"http://" + MirrorAddr + "\"]\n  capabilities = [\"pull\", \"resolve\"]\n"
	for _, d := range []string{"/etc/docker/certs.d/_default", filepath.Join(s.Chat, "run", "config", "docker", "certs.d", "_default")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(d, "hosts.toml"), []byte(hosts), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// lastLog is the last line of a log that says something (an error, preferably).
func lastLog(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "no log"
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-40; i-- {
		if strings.Contains(lines[i], "level=error") || strings.Contains(lines[i], "level=fatal") || strings.Contains(lines[i], "failed") {
			return clipLine(lines[i])
		}
	}
	if len(lines) > 0 {
		return clipLine(lines[len(lines)-1])
	}
	return "no log"
}
