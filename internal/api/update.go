package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// Updating the server from the app (or swbctl): the client uploads its copy of swbctl, the
// whole product in one binary, for this server's CPU, then asks for it to be put in place. The
// server checks the upload runs here and is the version asked for, swaps it in atomically and
// restarts into it (`swbctl serve …` again); chats keep running across the restart, and
// machines follow on their own (they take the control plane's build when they reconnect).

// updateFiles: the files an update may carry, by the name each is uploaded as and the name it's
// kept as: swbctl, and swbctl.sig, the release's manifest.json and its signature in one file
// (internal/release.MarshalUpdateSig), which a release-build server requires. Before the single
// binary, an update carried switchboardd (the server) and swbctl or sbctl (the CLI): an app from
// then uploads those names, and is told to update itself.
var updateFiles = map[string]string{"swbctl": "swbctl", release.UpdateSigName: release.UpdateSigName}

// legacyUploads are the names apps from before the single binary upload. Kept for the
// migration from pre-1.0 builds.
var legacyUploads = map[string]bool{"switchboardd": true, "sbctl": true}

// errAppOlder answers an upload from an app older than this server.
const errAppOlder = "this app is older than the server: update the app"

// The refusal codes of this file (release.Code* are CheckUpdate's and the trial's): stable,
// machine-readable, beside the error's text (docs/site/reference/rest-api.md, "Refusal codes").
const (
	codeAppOlder       = "app_older"       // an upload by an app from before the single binary
	codeUnknownFile    = "unknown_file"    // an upload by a name an update doesn't carry
	codeTooBig         = "too_big"         // the upload is over the limit
	codeNoUpload       = "no_upload"       // POST before any swbctl was uploaded
	codeNotRestartable = "not_restartable" // this server can't restart itself
	codePackage        = "package"         // a package installed this server: update the package
	codeDoesntRun      = "doesnt_run"      // the upload doesn't run here, or says another version
	codeUploadBusy     = "upload_busy"     // another upload is in progress (409)
	codeAlreadyRunning = "already_running" // the upload is the very build the server runs
	codeStagedChanged  = "staged_changed"  // the staged files aren't the ones the POST names
)

const maxUpdateFile = release.MaxBinary

// verifyUpdate checks the staged binary (its SHA-256 and size, as written) against the release
// it claims to be, before it is run: only a development build started with
// -allow-unsigned-updates takes any upload; every other server installs only the binary listed
// for its CPU in a manifest.json signed by a release key that may vouch for it, for the version
// asked, and never older than itself (sig: the swbctl.sig upload, nil when none came;
// release.CheckUpdate; docs/site/concepts/access-decisions.md). A pre-release goes to a server
// that isn't one only when the request asks for it (prerelease).
func (u *updater) verifyUpdate(sum string, size int64, version string, prerelease bool, sig []byte) error {
	p := release.UpdatePolicy{AllowUnsigned: u.allowUnsigned, Prerelease: prerelease}
	return release.CheckUpdate(core.Build, p, sum, size, version, release.Own(), sig)
}

// Updates is how the server takes updates: serve's settings.
type Updates struct {
	// Restart restarts the server into what's installed (an update); nil when it can't.
	Restart func()
	// AllowUnsigned: serve -allow-unsigned-updates. Only a development build honours it
	// (release.TakesUnsigned).
	AllowUnsigned bool
}

type updater struct {
	mu      sync.Mutex
	dir     string // where uploads wait: <data>/update
	restart func() // nil: this server can't restart itself
	exe     string // the binary to replace; "" is the running one (tests set it)
	running string // the program running now, known good; "" is release.RunningBinary() (tests set it)
	staged  *release.Staged
	// stagedBy: the device that staged each file (by name), for a POST that names no SHA-256s
	stagedBy map[string]string
	sigMu    sync.Mutex
	sigKey   string // the stats runningSig's answer was found for
	sig      []byte // that answer: the running build's swbctl.sig, or nil (none)
	runKey   string // the running file's stat its hash was taken for
	runSum   string
	runSize  int64

	// allowUnsigned: serve -allow-unsigned-updates (honoured by a development build only)
	allowUnsigned bool
	// uploading is held while an upload is received: one at a time (review S3), so callers
	// can't fill the disk with parallel ones
	uploading sync.Mutex
}

// newUpdater keeps uploads in dir. What an earlier run left there (an upload never installed, one
// cut off by a crash or a restart) goes now (review S3).
func newUpdater(dir string, up Updates) *updater {
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("update: clearing %s: %v", dir, err)
	}
	return &updater{dir: dir, restart: up.Restart, allowUnsigned: up.AllowUnsigned}
}

// target is the running binary's path, and whether it can be replaced in place (a package
// puts it where only root writes).
func (u *updater) target() (string, bool) {
	exe, err := u.exe, error(nil)
	if exe == "" {
		exe, err = os.Executable()
	}
	if err != nil {
		return "", false
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	return exe, u.restart != nil && syscall.Access(filepath.Dir(exe), 2 /* W_OK */) == nil
}

func (u *updater) runningFile() string {
	if u.running != "" {
		return u.running
	}
	return release.RunningBinary()
}

// runningSig is the swbctl.sig of the build this server runs, kept beside its binary (nil: it
// isn't a signed release, or the signature wasn't kept). Machines that aren't development builds
// take the server's binary only with it (GET /machine/v1/binary.sig).
//
// The answer, none included, is kept until one of the files it was read from changes (their
// size and modification time, and the running file's identity): a request costs a few stats,
// and the running binary is hashed once, not per request (review N3). A signature put beside
// the binary later is found at the next request.
func (u *updater) runningSig() []byte {
	exe, _ := u.target()
	if exe == "" {
		return nil
	}
	run := u.runningFile()
	runKey := statKey(run)
	key := runKey
	for _, f := range release.SigFiles(exe) {
		key += "|" + statKey(f)
	}
	u.sigMu.Lock()
	defer u.sigMu.Unlock()
	if key == u.sigKey {
		return u.sig
	}
	if !u.hashRunning(run, runKey) {
		return nil
	}
	u.sig = release.SigMatching(u.runSum, u.runSize, exe, release.Own())
	u.sigKey = key
	return u.sig
}

// runningSum is the running build's SHA-256 and size (ok false: it can't be read), hashed once
// per change of its file, as runningSig's.
func (u *updater) runningSum() (sum string, size int64, ok bool) {
	run := u.runningFile()
	key := statKey(run)
	u.sigMu.Lock()
	defer u.sigMu.Unlock()
	if !u.hashRunning(run, key) {
		return "", 0, false
	}
	return u.runSum, u.runSize, true
}

// hashRunning hashes the running file run unless its stat, key, is the one hashed last (sigMu
// held). It says whether runSum and runSize are run's.
func (u *updater) hashRunning(run, key string) bool {
	if key != u.runKey {
		sum, size, err := fileSHA256(run)
		if err != nil {
			return false
		}
		u.runKey, u.runSum, u.runSize = key, sum, size
	}
	return true
}

// fileSHA256 hashes a file (tests count the calls).
var fileSHA256 = release.FileSHA256

// statKey identifies a file's version by its stat: device, inode, size, modification time
// ("-" when it doesn't exist).
func statKey(p string) string {
	fi, err := os.Stat(p)
	if err != nil {
		return "-"
	}
	k := fmt.Sprintf("%d.%d", fi.Size(), fi.ModTime().UnixNano())
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		k += fmt.Sprintf(".%d.%d", st.Dev, st.Ino)
	}
	return k
}

func (u *updater) info() map[string]any {
	_, can := u.target()
	// feed: the server has the project's feed (additive: an older one says nothing, and the
	// apps gate the Dashboard's feed card on this, never on a level); log: it serves its own
	// log (GET /log, log.go), gated the same way; pull_preview: a request's preview, media and
	// merge (pullpreview.go), gated the same way; pull_review: its diff, conversation and
	// commenting; usage_report: usage over time (GET /usage/report); chat_usage: a
	// chat's use per model, its agents included (GET /threads/{id}/usage/summary); work: Work cards (work.go);
	// work_all: GET /work; archived: GET /archived, and a bulk delete that keeps held work;
	// export_trajectories: GET /export also writes the training export (training/trajectories.jsonl);
	// clients gate the mention on it (export_training was the single-turn dataset before it).
	return map[string]any{"version": core.Build, "api": core.APIVersion, "api_min": core.APIMin, "arch": runtime.GOARCH,
		"updatable": can, "restartable": u.restart != nil, "feed": true, "work": true, "log": true, "pull_preview": true, "pull_review": true, "usage_report": true, "chat_usage": true, "export_trajectories": true, "chatgpt_plan": true,
		"work_all": true, "archived": true, "update_one_confirm": true} // (the uploads are staging; the POST naming them is confirmed)
}

// put stores one uploaded file. One upload is received at a time (another answers 409
// upload_busy); the body is streamed to a fresh file of its own without the lock (a slow upload
// doesn't hold up an apply), which is taken only to put it in place.
func (u *updater) put(name, by string, body io.Reader) error {
	as, known := updateFiles[name]
	if legacyUploads[name] {
		return release.Refuse(codeAppOlder, errors.New(errAppOlder))
	}
	if !known {
		return release.Refuse(codeUnknownFile, fmt.Errorf("an update carries swbctl (and its release's swbctl.sig) only"))
	}
	if !u.uploading.TryLock() {
		return release.Refuse(codeUploadBusy, fmt.Errorf("another upload to this server is in progress: try again once it's done"))
	}
	defer u.uploading.Unlock()
	if err := os.MkdirAll(u.dir, 0o700); err != nil {
		return err
	}
	if as == release.UpdateSigName {
		b, err := io.ReadAll(io.LimitReader(body, release.MaxUpdateSig+1))
		if err != nil {
			return err
		}
		if len(b) > release.MaxUpdateSig {
			return release.Refuse(codeTooBig, fmt.Errorf("swbctl.sig is over %d KB: not a release's manifest and signature", release.MaxUpdateSig>>10))
		}
		u.mu.Lock()
		defer u.mu.Unlock()
		u.stageBy(as, by)
		return os.WriteFile(filepath.Join(u.dir, as), b, 0o600)
	}
	st, err := release.Stage(u.dir, ".upload-*", body, maxUpdateFile)
	if errors.Is(err, release.ErrTooBig) {
		return release.Refuse(codeTooBig, fmt.Errorf("the file is over %d MB", maxUpdateFile>>20))
	}
	if err != nil {
		return err
	}
	u.mu.Lock()
	old := u.staged
	u.staged = st
	u.stageBy(as, by)
	u.mu.Unlock()
	if old != nil {
		old.Remove()
	}
	return nil
}

// apply checks the uploaded swbctl is the signed release `version` (verifyUpdate, before it is
// run at all) and that it runs here and says so, then puts it in place of the running one and
// restarts. The build running now is kept beside it as swbctl.prev until the new one answers its
// own /health, then as swbctl.old (release.Replace, PassTrial): the last known-good build, to go
// back to by hand. prerelease: the request asks for a pre-release on purpose. want: the SHA-256s
// the confirmed POST named, so its one confirmation covers exactly the staged bytes.
func (u *updater) apply(version string, prerelease bool, want stagedSums) error {
	exe, can := u.target()
	if !can {
		if u.restart == nil {
			return release.Refuse(codeNotRestartable, fmt.Errorf("this server can't restart itself into an update"))
		}
		return release.Refuse(codePackage, fmt.Errorf("this server was installed by a package (%s): update the package there, then restart it", exe))
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	st := u.staged
	if st == nil {
		return release.Refuse(codeNoUpload, fmt.Errorf("upload swbctl first"))
	}
	// installed or not, the upload goes: its own files only, never an upload being received now
	// (review S3)
	sigPath := filepath.Join(u.dir, release.UpdateSigName)
	defer func() { u.staged, u.stagedBy = nil, nil; st.Remove(); os.Remove(sigPath) }()
	// the very build running now: installing it again would put the build it replaced, the last
	// known-good one, out of swbctl.old (review S5)
	if sum, size, ok := u.runningSum(); ok && sum == st.SHA256 && size == st.Size {
		return release.Refuse(codeAlreadyRunning, fmt.Errorf("this server runs this very build already (%s): nothing to install", core.Build))
	}
	runningSig := u.runningSig() // (only with an upload to install: review N3)
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		sig = nil // none uploaded
	}
	if err := want.check(st.SHA256, sig, u.stagedBy); err != nil {
		return err
	}
	if err := u.verifyUpdate(st.SHA256, st.Size, version, prerelease, sig); err != nil {
		return err
	}
	probe := func(bin string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, bin, "version").Output()
		if err != nil {
			return release.Refuse(codeDoesntRun, fmt.Errorf("the uploaded swbctl doesn't run here (is it for %s?): %v", runtime.GOARCH, err))
		}
		if got := strings.TrimSpace(string(out)); got != version {
			return release.Refuse(codeDoesntRun, fmt.Errorf("the uploaded swbctl is %s, not %s", got, version))
		}
		return nil
	}
	// copied beside the target while hashed (the checked bytes, not the file read again), run,
	// renamed over it; its signature beside it, for machines (none for an unsigned upload)
	r := release.Replace{Exe: exe, Running: u.runningFile(), RunningSig: runningSig, Trial: version, Probe: probe}
	if err := r.Do(st.Path, st.SHA256, st.Size, sig); errors.Is(err, release.ErrTrialOpen) {
		return release.Refuse(release.CodeTrialOpen, err)
	} else if err != nil {
		return err
	}
	log.Printf("updated to %s; restarting", version)
	go func() { time.Sleep(300 * time.Millisecond); u.restart() }() // after the reply
	return nil
}

// stagedSums are the SHA-256s (hex) of the files a POST /server/update installs, and the device
// sending it (By). A POST that names none (a client from before them) installs only files its
// own device staged: the uploads aren't confirmed, so another device's could be swapped in.
type stagedSums struct {
	Binary string `json:"binary_sha256"`
	Sig    string `json:"sig_sha256"`
	By     string `json:"-"`
}

func (u *updater) stageBy(name, by string) {
	if u.stagedBy == nil {
		u.stagedBy = map[string]string{}
	}
	u.stagedBy[name] = by
}

func (w stagedSums) check(binary string, sig []byte, stagedBy map[string]string) error {
	if w.Binary == "" {
		for _, by := range stagedBy {
			if by != w.By {
				return release.Refuse(codeStagedChanged, fmt.Errorf("the uploads came from another device: upload them again"))
			}
		}
		return nil
	}
	if !strings.EqualFold(w.Binary, binary) {
		return release.Refuse(codeStagedChanged, fmt.Errorf("the uploaded swbctl isn't the one this update names: upload it again"))
	}
	if w.Sig == "" && sig != nil {
		return release.Refuse(codeStagedChanged, fmt.Errorf("a swbctl.sig is uploaded that this update doesn't name: upload again"))
	}
	if w.Sig != "" {
		got := sha256.Sum256(sig)
		if sig == nil || !strings.EqualFold(w.Sig, hex.EncodeToString(got[:])) {
			return release.Refuse(codeStagedChanged, fmt.Errorf("the uploaded swbctl.sig isn't the one this update names: upload it again"))
		}
	}
	return nil
}

// uploadStall is how long an update's upload may send nothing before it is dropped, and
// uploadMax how long one may take in all: an upload holds the only upload slot (review S3), so
// one that trickles is cut off too.
var (
	uploadStall = 60 * time.Second
	uploadMax   = 30 * time.Minute
)

// stallBody reads an upload, extending the connection's read deadline by uploadStall before
// each read, up to end: a client that stops sending is cut off, one that keeps sending is
// until end.
type stallBody struct {
	r   io.Reader
	rc  *http.ResponseController
	end time.Time
}

func (s stallBody) Read(b []byte) (int, error) {
	d := time.Now().Add(uploadStall)
	if d.After(s.end) {
		d = s.end
	}
	_ = s.rc.SetReadDeadline(d)
	return s.r.Read(b)
}

// refused answers an update's refusal: {"error", "code"} when it has a code, with 400 (409 for
// upload_busy); any other error goes back to h as it is.
func refused(w http.ResponseWriter, err error) error {
	var ue *release.UpdateError
	if errors.As(err, &ue) {
		status := http.StatusBadRequest
		if ue.Code == codeUploadBusy {
			status = http.StatusConflict
		}
		writeJSON(w, status, map[string]string{"error": err.Error(), "code": ue.Code})
		return nil
	}
	return err
}

func (a *API) updateRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("PUT /api/v1/server/update/{file}", func(w http.ResponseWriter, r *http.Request) error {
		rc := http.NewResponseController(w)
		defer rc.SetReadDeadline(time.Time{})
		if err := a.up.put(r.PathValue("file"), deviceID(r), stallBody{r.Body, rc, time.Now().Add(uploadMax)}); err != nil {
			return refused(w, err)
		}
		return ok(w, nil)
	})
	h("POST /api/v1/server/update", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Version    string `json:"version"`
			Prerelease bool   `json:"prerelease"` // a pre-release for a release server, on purpose
			stagedSums
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		req.By = deviceID(r)
		if err := a.up.apply(req.Version, req.Prerelease, req.stagedSums); err != nil {
			return refused(w, err)
		}
		writeJSON(w, 202, map[string]string{"version": req.Version})
		return nil
	})
	// Restarting runs what's installed now: how a server a package updated takes the update.
	h("POST /api/v1/server/restart", func(w http.ResponseWriter, r *http.Request) error {
		if a.up.restart == nil {
			return fmt.Errorf("this server can't restart itself")
		}
		go func() { time.Sleep(300 * time.Millisecond); a.up.restart() }()
		writeJSON(w, 202, map[string]string{})
		return nil
	})
}
