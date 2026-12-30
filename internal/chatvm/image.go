package chatvm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/images"
	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The guest image: built on each machine from images/vm (Docker's build, as the base image
// is), once per change of that folder. <Dir>/images/<ImageID>/ holds vmlinuz, initrd.img,
// root.img (a sparse 2 GB ext4) and client/ (the Docker command and its compose and buildx
// plugins, for the chats); .complete marks a finished one.

// ImageID names this build's guest image: its definition's files and the CPU.
var ImageID = func() string {
	h := sha256.New()
	h.Write([]byte(runtime.GOARCH + "\x00"))
	var names []string
	_ = fs.WalkDir(images.VM, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, p)
		}
		return nil
	})
	sort.Strings(names)
	for _, n := range names {
		b, _ := fs.ReadFile(images.VM, n)
		h.Write([]byte(n + "\x00"))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}()

// imageDir is this tier's: the VM's, or the compose tier's engine (<ImageID>-engine).
func (m *Manager) imageDir() string {
	if m.compose.Load() {
		return filepath.Join(m.cfg.Dir, "images", ImageID+engineSuffix)
	}
	return filepath.Join(m.cfg.Dir, "images", ImageID)
}

const engineSuffix = "-engine"

// imageFiles are what a built image must hold: the VM's kernel, initrd and root disk, or the
// engine's programs; and the client.
func (m *Manager) imageFiles() []string {
	if m.compose.Load() {
		return []string{"engine/dockerd", "engine/containerd", "engine/containerd-shim-runc-v2", "engine/runc",
			"engine/docker-init", "engine/docker-proxy", "engine/rootlesskit", "client/docker"}
	}
	return []string{"vmlinuz", "initrd.img", "root.img", "client/docker"}
}

// image is the guest image's folder, "" while it isn't built.
func (m *Manager) image() (string, error) {
	d := m.imageDir()
	if _, err := os.Stat(filepath.Join(d, ".complete")); err == nil {
		return d, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return "", nil
}

// ImageReady: this machine has the guest image.
func (m *Manager) ImageReady() bool {
	d, _ := m.image()
	return d != ""
}

// ImageSize is what the guest image takes here (0: not built).
func (m *Manager) ImageSize() int64 {
	d, _ := m.image()
	if d == "" {
		return 0
	}
	var n int64
	_ = filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			n += allocated(p)
		}
		return nil
	})
	return n
}

type prepJob struct {
	done    chan struct{}
	err     error
	noCache bool      // (built from scratch: the build before it failed)
	ended   time.Time // (when done)
	mu      sync.Mutex
	text    string
	n       int64
	at      time.Time
}

func (j *prepJob) progress() Progress {
	j.mu.Lock()
	defer j.mu.Unlock()
	return Progress{Step: "image", Text: j.text, Done: j.n, Unit: "steps"}
}

// Prepare builds the guest image if it's missing (one build at a time; callers share it),
// and waits for it.
func (m *Manager) Prepare(ctx context.Context) error {
	if m.ImageReady() {
		return nil
	}
	if c := m.Capability(); !Runs(c.Tier) {
		return errors.New(c.Reason)
	}
	j := m.prepare()
	select {
	case <-j.done:
		return j.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Preparing is the build in progress (nil: none).
// PrepareFailed is why the last build of the VM image failed ("" when it didn't, or the
// image is there): shown as a failed shared item, with Try again.
func (m *Manager) PrepareFailed() string {
	m.mu.Lock()
	j := m.prep
	m.mu.Unlock()
	if j == nil || m.ImageReady() {
		return ""
	}
	select {
	case <-j.done:
		if j.err != nil {
			return j.err.Error()
		}
	default:
	}
	return ""
}

// RetryPrepare lets the next preparation start at once after a failed one (the user asked:
// Set up again, Prepare now), not after the pause a chat's start keeps to.
func (m *Manager) RetryPrepare() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.prep == nil {
		return
	}
	select {
	case <-m.prep.done:
		if m.prep.err != nil {
			m.prep = nil
		}
	default:
	}
}

func (m *Manager) Preparing() *Progress {
	m.mu.Lock()
	j := m.prep
	m.mu.Unlock()
	if j == nil {
		return nil
	}
	select {
	case <-j.done:
		return nil
	default:
	}
	p := j.progress()
	return &p
}

// prepRetry: how long a failed build's failure stands before a call builds again.
// buildTimeout: how long a build may take (measured: 69 s cold; a build that hangs would hold
// every chat's first Docker call on the machine).
const (
	prepRetry    = 30 * time.Second
	buildTimeout = 45 * time.Minute
)

func (m *Manager) prepare() *prepJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.prep != nil {
		select {
		case <-m.prep.done:
			if m.prep.err == nil || time.Since(m.prep.ended) < prepRetry {
				return m.prep // (a failure stands for a while: a chat can't keep a build going)
			}
		default:
			return m.prep
		}
	}
	j := &prepJob{done: make(chan struct{}), text: m.buildText(), at: time.Now()}
	if m.scratch { // (Try again, or a chat's call after the pause: from scratch)
		j.noCache, j.text = true, j.text+" from scratch"
	}
	m.prep = j
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
		j.err = m.build(ctx, j)
		cancel()
		m.mu.Lock()
		m.scratch = j.err != nil
		m.mu.Unlock()
		j.ended = time.Now()
		close(j.done)
	}()
	return j
}

// build builds the guest image into its folder. A build from the cache whose result is
// damaged (a cache record a disk's write failure zeroed: measured, every later build failed in
// seconds) is built again once from scratch. Its error says what failed and that Try again
// builds from scratch.
func (m *Manager) build(ctx context.Context, j *prepJob) error {
	if m.cfg.Build == nil {
		return errors.New("this machine can't build images")
	}
	if d, _ := m.image(); d != "" {
		return nil
	}
	err := m.buildOnce(ctx, j, j.noCache)
	var bad damagedImage
	if errors.As(err, &bad) && !j.noCache {
		log.Printf("docker for agents: %s built from the cache is damaged (%v): building it again from scratch", m.imageWord(), err)
		j.mu.Lock()
		j.n, j.text = 0, fmt.Sprintf("%s built from the cache was damaged (%v): building it again from scratch on %s", upperFirst(m.imageWord()), err, m.machine())
		j.mu.Unlock()
		err = m.buildOnce(ctx, j, true)
	}
	if err != nil {
		return fmt.Errorf("%s build failed: %v. Try again builds it from scratch", m.imageWord(), err)
	}
	return nil
}

// damagedImage: a build's result that isn't a whole image (it can't be unpacked, it is empty
// or zeros, a file is missing).
type damagedImage struct{ error }

func (e damagedImage) Unwrap() error { return e.error }

// buildOnce runs one build (from scratch: noCache) and puts its image in place.
func (m *Manager) buildOnce(ctx context.Context, j *prepJob, noCache bool) error {
	target, files, final := "", m.imageFiles(), m.imageDir()
	if m.compose.Load() {
		target = "sbvm-engine"
	}
	root := filepath.Join(m.cfg.Dir, "images")
	tmp, err := os.MkdirTemp(root, ".build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	ctxDir, out, img := filepath.Join(tmp, "context"), filepath.Join(tmp, "out"), filepath.Join(tmp, "image")
	if err := copyFS(images.VM, "vm", ctxDir); err != nil {
		return err
	}
	for _, d := range []string{out, img} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	steps := 0
	what := m.buildText()
	if noCache {
		what += " from scratch"
	}
	err = m.cfg.Build(ctx, BuildSpec{Context: ctxDir, Target: target, Out: out, NoCache: noCache}, func(line string) {
		j.mu.Lock()
		defer j.mu.Unlock()
		if strings.HasPrefix(line, "#") && strings.Contains(line, " DONE ") {
			steps++
			j.n = int64(steps)
		}
		j.text = fmt.Sprintf("%s (%d steps done)", what, steps)
	})
	if err != nil {
		return err
	}
	tarPath := filepath.Join(out, "guest.tar")
	if err := wholeArchive(tarPath); err != nil {
		return damagedImage{err}
	}
	// (GNU tar keeps root.img sparse: it is stored that way)
	cmd := exec.CommandContext(ctx, "tar", "--no-same-owner", "--no-same-permissions", "-xSf", tarPath, "-C", img)
	if b, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		first, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n") // (tar's first words say what)
		return damagedImage{fmt.Errorf("unpacking the image: %v: %s", err, first)}
	}
	for _, f := range files {
		if st, err := os.Lstat(filepath.Join(img, f)); err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
			return damagedImage{fmt.Errorf("the image lacks %s", f)}
		}
	}
	// readable by the chats' user (the VM's unit reads it; the folders above are ours)
	if err := filepath.WalkDir(img, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() && !e.Type().IsRegular() { // (only files and folders: no links followed)
			return fmt.Errorf("the VM image has %s, not a file", p)
		}
		mode := os.FileMode(0o644)
		if e.IsDir() || strings.Contains(p, "/client/") || strings.Contains(p, "/engine/") {
			mode = 0o755
		}
		return os.Chmod(p, mode)
	}); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(img, ".complete"), nil, 0o644); err != nil {
		return err
	}
	_ = os.RemoveAll(final)
	if err := os.Rename(img, final); err != nil {
		return err
	}
	if err := m.publishClient(final); err != nil {
		return err
	}
	m.pruneImages()
	return nil
}

// wholeArchive: the build's guest.tar is there and isn't empty or zeros (its first block is a
// tar header).
func wholeArchive(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("the build gave no image: %v", err)
	}
	defer f.Close()
	head := make([]byte, 512)
	if _, err := io.ReadFull(f, head); err != nil {
		return fmt.Errorf("the image's archive is empty or cut short")
	}
	if bytes.Count(head, []byte{0}) == len(head) {
		return fmt.Errorf("the image's archive is zeros")
	}
	return nil
}

// buildText is what a build of this tier's image says.
func (m *Manager) buildText() string {
	if m.compose.Load() {
		return "Getting Docker ready on " + m.machine()
	}
	return "Building the VM image on " + m.machine()
}

// pruneImages removes other versions' guest images no VM runs from.
func (m *Manager) pruneImages() {
	ents, _ := os.ReadDir(filepath.Join(m.cfg.Dir, "images"))
	for _, e := range ents {
		if e.Name() == ImageID || e.Name() == ImageID+engineSuffix || strings.HasPrefix(e.Name(), ".build-") {
			continue
		}
		if m.anyRunning() {
			return // (a VM may be reading an older one: the next build or Sweep takes it)
		}
		_ = os.RemoveAll(filepath.Join(m.cfg.Dir, "images", e.Name()))
	}
}

func (m *Manager) anyRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, v := range m.vms {
		if v.state != Stopped && v.state != Failed {
			return true
		}
	}
	return false
}

// RemoveImage removes the guest image (refused while a VM runs).
func (m *Manager) RemoveImage() error {
	if m.anyRunning() {
		return ErrRunning
	}
	m.mu.Lock()
	if m.prep != nil {
		select {
		case <-m.prep.done: // (a build that ended: the next use builds again)
			m.prep = nil
		default:
		}
	}
	m.mu.Unlock()
	_ = os.RemoveAll(filepath.Join(m.PubDir(), "clients", ImageID))
	_ = os.Remove(filepath.Join(m.PubDir(), "cli"))
	return os.RemoveAll(m.imageDir())
}

func copyFS(src fs.FS, sub, dst string) error {
	return fs.WalkDir(src, sub, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(sub, p)
		out := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0o755)
		}
		b, err := fs.ReadFile(src, p)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(p, "-start") {
			mode = 0o755
		}
		return os.WriteFile(out, b, mode)
	})
}

// ---------- what the chats mount: /sb/docker ----------

// The shims: `docker` and `docker-compose` in a chat run the real Docker command once this
// machine has it; before that, they ask Switchboard (the chat's docker.sock) to get Docker
// ready, print its steps, and go on. Node is in every chat's image (the runner's).
var dockerShim = `#!/bin/sh
# Docker for agents (Switchboard): the chat's Docker runs in a small VM of its own, started
# by the first call. This runs the Docker command once it is there, with the chat's own
# configuration (DOCKER_CONFIG, in its home: its logins stay with it) set up for the VM.
cli=/sb/docker/cli/docker
cfg="${DOCKER_CONFIG:-$HOME/.docker}/config.json"
if ` + configCheck() + `; then
  /sb/docker/bin/sb-docker-ready --config || exit 1
fi
if [ ! -x "$cli" ] || [ ! -S /sb/sock/docker.sock ]; then
  /sb/docker/bin/sb-docker-ready || exit 1
fi
exec "$cli" "$@"
`

// configMarks are what the docker shim looks for in a chat's Docker configuration, each a
// part of clientConfig: one missing (a configuration set by an older Switchboard) has
// sb-docker-ready --config set the VM's settings again. The last one: the registry cache's
// address in NO_PROXY.
var configMarks = []string{"198.18.0.1:3128", "localhost,127.0.0.1,", "/sb/docker/cli/plugins", "::1,198.18.0.1"}

// configCheck is the shim's test: a mark is missing.
func configCheck() string {
	var parts []string
	for _, m := range configMarks {
		parts = append(parts, "! grep -qsF '"+m+"' \"$cfg\"")
	}
	return strings.Join(parts, " || ")
}

const composeShim = `#!/bin/sh
exec /sb/docker/bin/docker compose "$@"
`

const readyShim = `#!/usr/bin/env node
// Asks Switchboard to get this chat's Docker ready (its first call on this machine
// builds the VM's image: minutes, once), printing the steps; exits 0 once it is.
// With --config: sets the VM's settings (its proxy, the plugins) in the chat's own Docker
// configuration, keeping everything else there (its logins).
const http = require("http");
const fs = require("fs");
const path = require("path");
if (process.argv[2] === "--config") {
  const dir = process.env.DOCKER_CONFIG || path.join(process.env.HOME || "/home/sb", ".docker");
  const file = path.join(dir, "config.json");
  let cfg = {};
  try {
    cfg = JSON.parse(fs.readFileSync(file, "utf8"));
  } catch (e) {
    if (e.code !== "ENOENT") {
      console.error("Docker for agents: " + file + " isn't readable JSON (" + e.message + "): fix or remove it");
      process.exit(1);
    }
  }
  if (cfg === null || typeof cfg !== "object" || Array.isArray(cfg)) cfg = {};
  const ours = JSON.parse(fs.readFileSync(path.join(process.env.SB_DOCKER_PUB || "/sb/docker", "config", "config.json"), "utf8"));
  Object.assign(cfg, ours);
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  const tmp = file + "." + process.pid;
  fs.writeFileSync(tmp, JSON.stringify(cfg, null, 2) + "\n", { mode: 0o600 });
  fs.renameSync(tmp, file);
  process.exit(0);
}
if (!fs.existsSync("/sb/sock/docker.sock")) {
  console.error("Docker for agents is off for this project (or this chat started before it was turned on).");
  process.exit(1);
}
const req = http.get({ socketPath: "/sb/sock/docker.sock", path: "/_switchboard/prepare" }, (res) => {
  let buf = "", ok = false;
  res.setEncoding("utf8");
  res.on("data", (d) => {
    buf += d;
    let i;
    while ((i = buf.indexOf("\n")) >= 0) {
      const line = buf.slice(0, i); buf = buf.slice(i + 1);
      if (line === "ready") ok = true;
      else if (line.startsWith("failed: ") || line.startsWith("waiting: ")) console.error(line.replace(/^\w+: /, ""));
      else if (line) console.error(line);
    }
  });
  res.on("end", () => process.exit(ok ? 0 : 1));
});
req.on("error", (e) => { console.error("Docker for agents: " + e.message); process.exit(1); });
`

// writePub writes the shims (each start of the manager: they belong to this build) and
// points cli at the guest image's client when there is one.
func (m *Manager) writePub() error {
	bin := filepath.Join(m.PubDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return err
	}
	_ = os.Chmod(m.PubDir(), 0o755)
	for name, body := range map[string]string{"docker": dockerShim, "docker-compose": composeShim, "sb-docker-ready": readyShim} {
		if err := writeAtomic(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			return err
		}
	}
	cfg := filepath.Join(m.PubDir(), "config")
	if err := os.MkdirAll(cfg, 0o755); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(cfg, "config.json"), []byte(clientConfig), 0o644); err != nil {
		return err
	}
	reg := filepath.Join(m.PubDir(), "registry")
	if err := os.MkdirAll(reg, 0o755); err != nil {
		return err
	}
	for name, body := range registryConfigs() {
		if err := writeAtomic(filepath.Join(reg, name), []byte(body), 0o644); err != nil {
			return err
		}
	}
	if d, _ := m.image(); d != "" {
		return m.publishClient(d)
	}
	return nil
}

// clientConfig is the Docker command's configuration in the chats: the containers it creates
// and builds it runs get the VM's proxy (their only way out), with the registry cache's
// address (ContainerMirrorAddr) reached directly, and the compose and buildx plugins are
// found.
const clientConfig = `{
  "proxies": {"default": {"httpProxy": "http://198.18.0.1:3128", "httpsProxy": "http://198.18.0.1:3128", "noProxy": "localhost,127.0.0.1,127.0.0.0/8,::1,198.18.0.1"}},
  "cliPluginsExtraDirs": ["/sb/docker/cli/plugins"]
}
`

// publishClient copies the image's client into pub/clients/<id> and points pub/cli at it
// (a link swapped at once: running chats see the new one).
func (m *Manager) publishClient(img string) error {
	dst := filepath.Join(m.PubDir(), "clients", ImageID)
	if _, err := os.Stat(filepath.Join(dst, ".complete")); err != nil {
		tmp := dst + ".new"
		_ = os.RemoveAll(tmp)
		if err := copyDir(filepath.Join(img, "client"), tmp); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(tmp, ".complete"), nil, 0o644); err != nil {
			return err
		}
		_ = os.RemoveAll(dst)
		if err := os.Rename(tmp, dst); err != nil {
			return err
		}
	}
	link := filepath.Join(m.PubDir(), "cli")
	tmpLink := link + ".new"
	_ = os.Remove(tmpLink)
	if err := os.Symlink(filepath.Join("clients", ImageID), tmpLink); err != nil {
		return err
	}
	if err := os.Rename(tmpLink, link); err != nil {
		return err
	}
	ents, _ := os.ReadDir(filepath.Join(m.PubDir(), "clients"))
	for _, e := range ents {
		if e.Name() != ImageID {
			_ = os.RemoveAll(filepath.Join(m.PubDir(), "clients", e.Name()))
		}
	}
	return nil
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		out := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, in); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	})
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".new"
	_ = os.Remove(tmp) // (a new file, never through what was there)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// DockerBuild is Config.Build on this machine's Docker: `docker build --output` of the
// guest image's definition (--target: spec.Target; --no-cache: spec.NoCache), its plain
// progress lines to progress.
func DockerBuild(ctx context.Context, spec BuildSpec, progress func(string)) error {
	args := []string{"build", "--progress=plain", "--output", "type=local,dest=" + spec.Out}
	if spec.Target != "" {
		args = append(args, "--target", spec.Target)
	}
	if spec.NoCache {
		args = append(args, "--no-cache")
	}
	cmd := exec.CommandContext(ctx, "docker", append(args, spec.Context)...)
	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	out := sidecar.BuildLog{Keep: 15}
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			l := sc.Text()
			progress(l)
			out.Add(l)
		}
		_, _ = io.Copy(io.Discard, pr) // (a line too long ended the scan: the build still writes)
	}()
	err := cmd.Run()
	pw.Close()
	<-done
	if err != nil {
		return fmt.Errorf("%v: %s", err, out.Join("\n"))
	}
	return nil
}

// upperFirst is s with its first letter capital (s starts with ASCII).
func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
