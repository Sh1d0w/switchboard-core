// Package claudecode puts the official Claude Code binary on a machine, for the chats whose
// model is a Claude subscription's (internal/core/claudesub.go). It isn't in the agent image:
// it is 402 MB, and only a server with a subscription provider needs it. Each machine that
// runs such chats downloads the pinned release once (claude-code.lock, compiled in: one exact
// version, each CPU's npm platform package by URL, size and SHA-256; only scripts/bump-claude-code
// moves it), checks it, and keeps the binary alone in <data>/claude-code/<version>/claude. Chat
// containers mount that folder read-only at /sb/claude. Claude Code never updates itself there
// (DISABLE_AUTOUPDATER, DISABLE_UPDATES, and the folder is read-only); a new pin comes with a
// Switchboard release.
package claudecode

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed claude-code.lock
var lockJSON []byte

// Archive is one CPU's npm platform package of the pinned release.
type Archive struct {
	URL    string `json:"url"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Lock is claude-code.lock: the pinned version and its archives by Go's CPU name.
type Lock struct {
	Version  string             `json:"version"`
	Archives map[string]Archive `json:"archives"`
}

var pin = func() Lock {
	var l Lock
	if err := json.Unmarshal(lockJSON, &l); err != nil {
		panic("claudecode: claude-code.lock: " + err.Error())
	}
	if l.Version == "" || len(l.Archives) == 0 {
		panic("claudecode: claude-code.lock: no version or archives")
	}
	return l
}()

// Pin is the pinned release.
func Pin() Lock { return pin }

// Version is the pinned version.
func Version() string { return pin.Version }

// MountPath is where chat containers see the folder, and Binary the program in it (OpenCode
// runs it: OPENCODE_CLAUDE_PATH).
const (
	MountPath = "/sb/claude"
	Binary    = MountPath + "/claude"
)

// ErrChecksum: a download isn't the pinned archive.
var ErrChecksum = errors.New("the download doesn't match its pinned checksum")

// ErrNoBuild: the pin has no Claude Code for this machine's CPU. It doesn't change until a new
// Switchboard release, so it's remembered for good (not only failPause).
var ErrNoBuild = errors.New("Claude Code isn't available for this machine's CPU")

// errRefused: the registry answered 4xx (no such file, or not allowed): not tried again.
var errRefused = errors.New("refused by the registry")

// fetchClient is the HTTP client downloads use: no limit on the whole download (186 MB), but
// a connection or an answer that doesn't come fails the attempt.
var fetchClient = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	DialContext:           (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
	TLSHandshakeTimeout:   30 * time.Second,
	ResponseHeaderTimeout: time.Minute,
}}

// retryPause is the pause before a download's next attempt (tests set none); readIdle how
// long a download may go without a byte before the attempt fails (a peer that stays connected
// but stops sending); failPause how long a failed install is answered from memory, without
// another download (chat starts don't each wait for one that can't work now).
var (
	retryPause = 2 * time.Second
	readIdle   = time.Minute
	failPause  = 15 * time.Minute
)

// allowedHost: the pins only ever point at npm's registry (tests add theirs).
var allowedHost = func(u string) bool {
	return strings.HasPrefix(u, "https://registry.npmjs.org/@anthropic-ai/claude-code-linux-")
}

// Installer keeps the pinned binary in one folder of a machine's data directory.
type Installer struct {
	root string // <data>/claude-code
	arch string // Go's CPU name (runtime.GOARCH)
	lock Lock   // the pin (tests set another)
	// life: what an install runs under (its owner's lifetime: Bind), never a caller's, so one
	// caller giving up (a chat stopped) doesn't end it for the others waiting
	life context.Context
	mu   sync.Mutex
	run  *install // the install under way (nil: none)
	// the last install's failure (not its owner stopping), answered for failPause
	failMu  sync.Mutex
	failAt  time.Time
	failErr error
}

// install is one download and unpacking, shared by every caller waiting for it.
type install struct {
	done chan struct{}
	err  error
}

// installLimit bounds one install, retries included.
const installLimit = 30 * time.Minute

// New is the installer for dataDir.
func New(dataDir string) *Installer {
	return &Installer{root: filepath.Join(dataDir, "claude-code"), arch: runtime.GOARCH, lock: pin, life: context.Background()}
}

// Bind ties installs to ctx (the server's or machine agent's lifetime): when it ends, an
// install under way stops. Call it before the first Ensure.
func (i *Installer) Bind(ctx context.Context) { i.life = ctx }

// Dir is the folder chats mount: the pinned version's.
func (i *Installer) Dir() string { return filepath.Join(i.root, i.lock.Version) }

// Ready: the pinned binary is in place.
func (i *Installer) Ready() bool {
	fi, err := os.Stat(filepath.Join(i.Dir(), "claude"))
	return err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
}

// Ensure downloads, checks and unpacks the pinned binary unless it's there, reporting bytes
// downloaded. One at a time: a second caller waits (until its context ends) and then finds it
// ready. An install that failed is answered with its error for failPause, without trying
// again. Folders of older pins are removed after a new one is in place, except the one before
// it (a chat started on it may still be running: it moves to the new one when it next starts).
func (i *Installer) Ensure(ctx context.Context, progress func(done, total int64)) error {
	if i.Ready() {
		return nil
	}
	if err := i.lastFailure(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil { // (a caller already gone starts nothing)
		return err
	}
	i.mu.Lock()
	run := i.run
	if run == nil {
		if i.Ready() { // (one just finished)
			i.mu.Unlock()
			return nil
		}
		if err := i.lastFailure(); err != nil {
			i.mu.Unlock()
			return err
		}
		run = &install{done: make(chan struct{})}
		i.run = run
		go i.installOnce(run, progress)
	}
	i.mu.Unlock()
	select {
	case <-run.done:
		return run.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// installOnce runs one install under the installer's own lifetime and hands its result to
// every caller waiting for it.
func (i *Installer) installOnce(run *install, progress func(done, total int64)) {
	ctx, cancel := context.WithTimeout(i.life, installLimit)
	err := i.install(ctx, progress)
	cancel()
	i.failMu.Lock()
	if err == nil {
		i.failAt, i.failErr = time.Time{}, nil
	} else if i.life.Err() == nil { // (its owner stopping isn't the install failing)
		i.failAt, i.failErr = time.Now(), err
	}
	i.failMu.Unlock()
	i.mu.Lock()
	run.err = err
	i.run = nil
	i.mu.Unlock()
	close(run.done)
}

// ForgetFailure drops a remembered failure: the next Ensure tries again at once.
func (i *Installer) ForgetFailure() {
	i.failMu.Lock()
	i.failAt, i.failErr = time.Time{}, nil
	i.failMu.Unlock()
}

// lastFailure is the last install's error while it's recent (failPause), else nil.
func (i *Installer) lastFailure() error {
	i.failMu.Lock()
	defer i.failMu.Unlock()
	if i.failErr != nil && (time.Since(i.failAt) < failPause || errors.Is(i.failErr, ErrNoBuild)) {
		return i.failErr
	}
	return nil
}

func (i *Installer) install(ctx context.Context, progress func(done, total int64)) error {
	a, ok := i.lock.Archives[i.arch]
	if !ok {
		return fmt.Errorf("%w (%s)", ErrNoBuild, i.arch)
	}
	if !allowedHost(a.URL) {
		return fmt.Errorf("refusing to download Claude Code from %s", a.URL)
	}
	if err := os.MkdirAll(i.root, 0o755); err != nil {
		return err
	}
	// Its own work folder (private to this user, a name no other install shares): another
	// installer on this data directory (an agent process that hasn't ended yet) can't write
	// into the archive this one checked, or into the folder it renames into place.
	work, err := os.MkdirTemp(i.root, workPrefix)
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	tgz := filepath.Join(work, "package.tgz")
	if err := fetch(ctx, a, tgz, progress); err != nil {
		return fmt.Errorf("downloading Claude Code %s: %w", i.lock.Version, err)
	}
	tmp := filepath.Join(work, i.lock.Version)
	if err := os.Mkdir(tmp, 0o755); err != nil {
		return err
	}
	if err := extractBinary(tgz, filepath.Join(tmp, "claude")); err != nil {
		return fmt.Errorf("unpacking Claude Code %s: %w", i.lock.Version, err)
	}
	// (chats run as their project's user, not this one: readable and runnable by all,
	// whatever this process's umask)
	for _, p := range []string{i.root, tmp, filepath.Join(tmp, "claude")} {
		if err := os.Chmod(p, 0o755); err != nil {
			return err
		}
	}
	_ = os.RemoveAll(i.Dir())
	if err := os.Rename(tmp, i.Dir()); err != nil {
		return err
	}
	i.prune()
	return nil
}

// workPrefix starts an install's work folder in the root (the download and the unpacked
// program before it moves into place); staleWork is the age past which one is a crashed
// install's leftovers (an install takes at most installLimit).
const (
	workPrefix = ".install-"
	staleWork  = 2 * installLimit
)

// prune removes the folders of pins older than the one before the current pin, and what
// interrupted installs left: their work folders, and the archives and half-made folders of
// installers before work folders (<version>.tgz, <version>.tmp).
func (i *Installer) prune() {
	ents, err := os.ReadDir(i.root)
	if err != nil {
		return
	}
	type dir struct {
		name string
		at   time.Time
	}
	var old []dir
	for _, e := range ents {
		name := e.Name()
		fi, err := e.Info()
		if err != nil || name == i.lock.Version {
			continue
		}
		switch {
		case strings.HasPrefix(name, workPrefix): // (another install's under way: only a stale one goes)
			if time.Since(fi.ModTime()) > staleWork {
				_ = os.RemoveAll(filepath.Join(i.root, name))
			}
		case !e.IsDir() || strings.HasSuffix(name, ".tmp"):
			_ = os.RemoveAll(filepath.Join(i.root, name))
		default:
			old = append(old, dir{name, fi.ModTime()})
		}
	}
	sort.Slice(old, func(a, b int) bool { return old[a].at.After(old[b].at) }) // (newest first: kept)
	for _, d := range old[min(1, len(old)):] {
		_ = os.RemoveAll(filepath.Join(i.root, d.name))
	}
}

// fetch downloads a to path, then checks its size and SHA-256 (a file that fails is removed).
func fetch(ctx context.Context, a Archive, path string, progress func(done, total int64)) error {
	var err error
	for attempt := 1; ; attempt++ {
		if err = fetchOnce(ctx, a, path, progress); err == nil || ctx.Err() != nil || errors.Is(err, ErrChecksum) || errors.Is(err, errRefused) || attempt == 3 {
			break
		}
		select { // (a dropped connection: once more after a pause)
		case <-time.After(time.Duration(attempt) * retryPause):
		case <-ctx.Done():
			_ = os.Remove(path)
			return ctx.Err()
		}
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

func fetchOnce(ctx context.Context, a Archive, path string, progress func(done, total int64)) error {
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return err
	}
	resp, err := fetchClient.Do(req) // (until its headers: fetchClient's own timeouts)
	if err != nil {
		return err
	}
	stalled := time.AfterFunc(readIdle, cancel) // (the body: reset at every byte that comes)
	defer stalled.Stop()
	defer resp.Body.Close()
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return fmt.Errorf("%s: %s: %w", filepath.Base(a.URL), resp.Status, errRefused)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", filepath.Base(a.URL), resp.Status)
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	var done int64
	buf := make([]byte, 256<<10)
	last := time.Time{}
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			stalled.Reset(readIdle)
			if done+int64(n) > a.Size {
				return fmt.Errorf("%s: %w (longer than pinned)", filepath.Base(a.URL), ErrChecksum)
			}
			if _, err := f.Write(buf[:n]); err != nil {
				return err
			}
			h.Write(buf[:n])
			done += int64(n)
			if progress != nil && time.Since(last) > 500*time.Millisecond {
				progress(done, a.Size)
				last = time.Now()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if ctx.Err() != nil && parent.Err() == nil {
				return fmt.Errorf("%s: nothing came for %s", filepath.Base(a.URL), readIdle)
			}
			return rerr
		}
	}
	if progress != nil {
		progress(done, a.Size)
	}
	if done != a.Size {
		return fmt.Errorf("%s: the download stopped at %d of %d bytes", filepath.Base(a.URL), done, a.Size)
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), a.SHA256) {
		return fmt.Errorf("%s: %w", filepath.Base(a.URL), ErrChecksum)
	}
	return f.Sync()
}

// extractBinary writes the package's one program (package/claude, a regular file) to dst,
// executable. Nothing else in the archive is written.
func extractBinary(tgz, dst string) error {
	f, err := os.Open(tgz)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return errors.New("the archive has no package/claude")
		}
		if err != nil {
			return err
		}
		if h.Name != "package/claude" {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return errors.New("package/claude isn't a regular file")
		}
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil {
			out.Close()
			return err
		}
		if err := out.Sync(); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	}
}
