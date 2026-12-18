package chatweb

import (
	"bufio"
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

// The root: built on each machine once per change of images/browser or of the pinned Chrome.
// Docker builds the folder tree (Debian, libraries, fonts, policy); the manager adds the
// pinned Chrome for Testing, fetched and checked here, then makes the tree safe to be a
// unit's whole filesystem. shared/images/<ImageID>/ holds root/; .complete marks a finished one.

// BuildSpec is one build of the root's tree: Context is images/browser, Out the folder the
// tree goes to.
type BuildSpec struct {
	Context, Out string
	NoCache      bool
}

// ImageID names this build's root: its definition's files, the CPU and the pinned Chrome.
var ImageID = imageID(runtime.GOARCH)

func imageID(goarch string) string {
	h := sha256.New()
	h.Write([]byte(goarch + "\x00"))
	if a, ok := Pins().ForArch(goarch); ok {
		h.Write([]byte(Pins().Chrome.Version + "\x00" + a.SHA256 + "\x00"))
	}
	var names []string
	_ = fs.WalkDir(images.Browser, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, p)
		}
		return nil
	})
	sort.Strings(names)
	for _, n := range names {
		b, _ := fs.ReadFile(images.Browser, n)
		h.Write([]byte(n + "\x00"))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

func (m *Manager) imagesDir() string { return filepath.Join(m.cfg.Dir, "shared", "images") }
func (m *Manager) imageDir() string  { return filepath.Join(m.imagesDir(), ImageID) }
func (m *Manager) rootDir() string   { return filepath.Join(m.imageDir(), "root") }

// RootReady: this machine has the browser's root.
func (m *Manager) RootReady() bool {
	_, err := os.Stat(filepath.Join(m.imageDir(), ".complete"))
	return err == nil
}

// RootSize is what the root and the pinned Chrome's download take here.
func (m *Manager) RootSize() int64 {
	return sidecar.SizeBeneath(m.cfg.Dir, "shared", "images") + sidecar.SizeBeneath(m.cfg.Dir, "shared", "downloads")
}

type prepJob struct {
	done  chan struct{}
	err   error
	ended time.Time
	mu    sync.Mutex
	p     Progress
}

func (j *prepJob) set(p Progress) {
	j.mu.Lock()
	j.p = p
	j.mu.Unlock()
}

func (j *prepJob) progress() Progress {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.p
}

// prepRetry: how long a failed build's failure stands before a call builds again (a chat
// can't keep a build going); buildTimeout bounds one.
const (
	prepRetry    = 30 * time.Second
	buildTimeout = 45 * time.Minute
)

// Prepare builds the root if it's missing (one build at a time; callers share it) and waits
// for it, telling progress what it does.
func (m *Manager) Prepare(ctx context.Context, progress func(Progress)) error {
	if m.RootReady() {
		return nil
	}
	if c := m.Capability(); !c.Runs {
		return errors.New(c.Reason)
	}
	j := m.prepare()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-j.done:
			return j.err
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if progress != nil {
				progress(j.progress())
			}
		}
	}
}

// Preparing is the build in progress (nil: none).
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

func (m *Manager) prepare() *prepJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j := m.prep; j != nil {
		select {
		case <-j.done:
			if j.err == nil || time.Since(j.ended) < prepRetry {
				return j
			}
		default:
			return j
		}
	}
	noCache := m.prep != nil && m.prep.err != nil // (built from scratch: the build before it failed)
	j := &prepJob{done: make(chan struct{})}
	j.set(Progress{Step: "root", Text: "Building the browser on " + m.machine()})
	m.prep = j
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
		j.err = m.build(ctx, j, noCache)
		cancel()
		if j.err != nil {
			log.Printf("browsers: the root's build failed: %v", j.err)
		}
		j.ended = time.Now()
		close(j.done)
	}()
	return j
}

// build fetches the pinned Chrome, builds the tree and puts the root in place.
func (m *Manager) build(ctx context.Context, j *prepJob, noCache bool) error {
	if m.cfg.Build == nil {
		return errors.New("this machine can't build the browser (no Docker)")
	}
	a, ok := chromePin()
	if !ok {
		return fmt.Errorf("no Chrome is pinned for %s", runtime.GOARCH)
	}
	zip := filepath.Join(m.cfg.Dir, "shared", "downloads", "chrome-"+Pins().Chrome.Version+"-"+platforms[runtime.GOARCH]+".zip")
	if ok, _ := sidecar.Verify(zip, a.download()); !ok {
		err := sidecar.Fetch(ctx, a.download(), zip, allowedURL, func(done, total int64) {
			j.set(Progress{Step: "chrome", Text: "Downloading Chrome " + Pins().Chrome.Version + " on " + m.machine(), Done: done, Total: total, Unit: "bytes"})
		})
		if err != nil {
			return fmt.Errorf("Chrome's download: %w", err)
		}
	}
	m.pruneDownloads(filepath.Base(zip))
	tmp, err := os.MkdirTemp(m.imagesDir(), ".build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	ctxDir, out := filepath.Join(tmp, "context"), filepath.Join(tmp, "image")
	root := filepath.Join(out, "root")
	if err := copyFS(images.Browser, "browser", ctxDir); err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	steps, what := 0, "Building the browser on "+m.machine()
	err = m.cfg.Build(ctx, BuildSpec{Context: ctxDir, Out: root, NoCache: noCache}, func(line string) {
		if strings.HasPrefix(line, "#") && strings.Contains(line, " DONE ") {
			steps++
		}
		j.set(Progress{Step: "root", Text: fmt.Sprintf("%s (%d steps done)", what, steps), Done: int64(steps), Unit: "steps"})
	})
	if err != nil {
		return fmt.Errorf("the browser's build failed: %w", err)
	}
	j.set(Progress{Step: "root", Text: "Putting Chrome in place on " + m.machine()})
	if err := placeChrome(zip, tmp, root); err != nil {
		return err
	}
	if err := tidyRoot(root); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, ".complete"), nil, 0o644); err != nil {
		return err
	}
	final := m.imageDir()
	_ = os.RemoveAll(final)
	if err := os.Rename(out, final); err != nil {
		return err
	}
	m.pruneImages()
	return nil
}

// chromePin is this CPU's pinned Chrome (tests serve their own).
var chromePin = func() (Archive, bool) { return Pins().ForArch(runtime.GOARCH) }

// placeChrome unpacks the checked zip (its one folder, chrome-<platform>/) into root/opt/chrome.
func placeChrome(zip, tmp, root string) error {
	dest := filepath.Join(tmp, "chrome")
	if err := sidecar.Unpack(zip, dest); err != nil {
		return fmt.Errorf("Chrome's archive: %w", err)
	}
	ents, err := os.ReadDir(dest)
	if err != nil {
		return err
	}
	if len(ents) != 1 || !ents[0].IsDir() || !strings.HasPrefix(ents[0].Name(), "chrome-") {
		return errors.New("Chrome's archive isn't one chrome-<platform> folder")
	}
	opt := filepath.Join(root, "opt", "chrome")
	if err := os.Remove(opt); err != nil && !errors.Is(err, os.ErrNotExist) { // (the build's empty mount point)
		return fmt.Errorf("the root's /opt/chrome: %w", err)
	}
	return os.Rename(filepath.Join(dest, ents[0].Name()), opt)
}

// rootNeeds are files a whole root has.
var rootNeeds = []string{"opt/chrome/chrome", "etc/sb-browser-root", "sb/spec.json", "sb/swbctl", "usr/bin/env",
	"etc/opt/chrome_for_testing/policies/managed/switchboard.json", "etc/fonts/conf.d/61-switchboard-system-ui.conf"}

// tidyRoot makes the built tree fit to be a unit's whole filesystem: files, folders and links
// only (no device, pipe or socket), all of them this process's user's, no setuid or setgid
// program (nothing in a unit may gain privileges: NoNewPrivileges= says so too), nothing
// writable but by its owner, every folder readable by the units' user; the marker the
// launcher checks, and what it needs.
func tidyRoot(root string) error {
	uid, gid := os.Geteuid(), os.Getegid()
	err := filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		t := e.Type()
		switch {
		case t&fs.ModeSymlink != 0:
			// (read inside the root: RootDirectory= and the chain's pivot resolve it there)
			return os.Lchown(p, uid, gid)
		case !t.IsDir() && !t.IsRegular():
			return fmt.Errorf("the browser's root has %s, not a file", strings.TrimPrefix(p, root))
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		// (its builder's, whoever the image says: a user of this machine who happens to have
		// an id the image uses, apt's for one, owns nothing in it)
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && (int(st.Uid) != uid || int(st.Gid) != gid) {
			if err := os.Lchown(p, uid, gid); err != nil {
				return err
			}
		}
		mode := fi.Mode() &^ (fs.ModeSetuid | fs.ModeSetgid | 0o022)
		if t.IsDir() {
			mode |= 0o755
		} else {
			mode |= 0o444
		}
		if mode != fi.Mode() {
			return os.Chmod(p, mode)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := os.Chmod(root, 0o755); err != nil {
		return err
	}
	for _, f := range rootNeeds {
		fi, err := os.Lstat(filepath.Join(root, f))
		if err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("the browser's root lacks %s", f)
		}
	}
	if fi, _ := os.Lstat(filepath.Join(root, "opt/chrome/chrome")); fi.Size() == 0 || fi.Mode()&0o111 == 0 {
		return errors.New("the browser's root has no Chrome to run")
	}
	if b, err := os.ReadFile(filepath.Join(root, rootMarker)); err != nil || string(b) != rootMarkerText {
		return errors.New("the browser's root has no marker")
	}
	return nil
}

// pruneImages removes other versions' roots no browser runs from.
func (m *Manager) pruneImages() {
	ents, _ := os.ReadDir(m.imagesDir())
	for _, e := range ents {
		if e.Name() == ImageID || strings.HasPrefix(e.Name(), ".build-") {
			continue
		}
		if len(m.Running()) > 0 {
			return // (a browser may run from an older one: the next build takes it)
		}
		_ = os.RemoveAll(filepath.Join(m.imagesDir(), e.Name()))
	}
}

// pruneDownloads removes Chrome zips but keep (a pin that moved).
func (m *Manager) pruneDownloads(keep string) {
	dir := filepath.Join(m.cfg.Dir, "shared", "downloads")
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if n := e.Name(); n != keep && n != keep+".part" {
			_ = os.RemoveAll(filepath.Join(dir, n))
		}
	}
}

// RemoveRoot removes the root (refused while a browser runs); the next start builds it again.
func (m *Manager) RemoveRoot() error {
	// One step under the lock: a start takes its place (Preparing) under the same lock, so
	// none begins between the look and the root's going, and none finds half a root (one
	// whose policy file is gone and whose Chrome is still there). The root goes by one
	// rename; what it held is removed after.
	m.mu.Lock()
	for _, d := range m.webs {
		if d.state != Stopped && d.state != Failed {
			m.mu.Unlock()
			return ErrRunning
		}
	}
	if j := m.prep; j != nil {
		select {
		case <-j.done:
			m.prep = nil
		default:
			m.mu.Unlock()
			return errors.New("the browser is being built")
		}
	}
	gone := filepath.Join(m.imagesDir(), ".gone-"+sidecar.RandomHex(6))
	err := os.Rename(m.imageDir(), gone)
	m.mu.Unlock()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.RemoveAll(gone)
}

func copyFS(src fs.FS, sub, dst string) error {
	return fs.WalkDir(src, sub, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(sub, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := fs.ReadFile(src, p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
}

// DockerBuild is Config.Build on this machine's Docker: `docker build --output type=local`
// of images/browser, its plain progress lines to progress.
func DockerBuild(ctx context.Context, spec BuildSpec, progress func(string)) error {
	args := []string{"build", "--progress=plain", "--output", "type=local,dest=" + spec.Out}
	if spec.NoCache {
		args = append(args, "--no-cache")
	}
	cmd := exec.CommandContext(ctx, "docker", append(args, spec.Context)...)
	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	var tail []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			if progress != nil {
				progress(line)
			}
			if tail = append(tail, line); len(tail) > 8 {
				tail = tail[1:]
			}
		}
		_, _ = io.Copy(io.Discard, pr)
	}()
	err := cmd.Run()
	pw.Close()
	<-done
	if err != nil {
		return fmt.Errorf("%v: %s", err, clip(strings.Join(tail, " | "), 600))
	}
	return nil
}
