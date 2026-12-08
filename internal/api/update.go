package api

import (
	"context"
	"debug/buildinfo"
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

	"switchboard/internal/core"
)

// Updating the server from the app: the app uploads its own copy of the server
// (switchboardd, and swbctl beside it) for this server's CPU, then asks for it to be put in
// place. The server checks the upload runs here and is the version asked for, swaps it in
// atomically and restarts into it; chats keep running across the restart, and machines
// follow on their own (they take the control plane's build when they reconnect).

// files an update may carry, by the name each is uploaded as and the name it's installed as.
// The CLI was called sbctl until it clashed with Arch's Secure Boot sbctl (/usr/bin/sbctl).
// Servers from before the rename only take an upload named sbctl, so the app still sends
// the CLI under that name. This server takes either name and installs the CLI as swbctl.
var updateFiles = map[string]string{"switchboardd": "switchboardd", "swbctl": "swbctl", "sbctl": "swbctl"}

// legacyCLI is the CLI's name from before the rename. A server from before the rename that
// takes an update installs the new CLI under this name; retireLegacyCLI renames it.
const legacyCLI = "sbctl"

// ourCLI says whether path is this project's CLI (under either name), so retiring the old
// name never touches another program called sbctl. Tests replace it.
var ourCLI = func(path string) bool {
	bi, err := buildinfo.ReadFile(path)
	return err == nil && (bi.Path == "switchboard/cmd/swbctl" || bi.Path == "switchboard/cmd/sbctl")
}

const maxUpdateFile = 512 << 20

type updater struct {
	mu      sync.Mutex
	dir     string // where uploads wait: <data>/update
	restart func() // nil: this server can't restart itself
	exe     string // the binary to replace; "" is the running one (tests set it)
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

func (u *updater) info() map[string]any {
	_, can := u.target()
	return map[string]any{"version": core.Build, "api": core.APIVersion, "arch": runtime.GOARCH, "updatable": can, "restartable": u.restart != nil}
}

// put stores one uploaded file.
func (u *updater) put(name string, body io.Reader) error {
	as, known := updateFiles[name]
	if !known {
		return fmt.Errorf("an update carries switchboardd and swbctl only")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := os.MkdirAll(u.dir, 0o700); err != nil {
		return err
	}
	return writeExecutable(filepath.Join(u.dir, as), io.LimitReader(body, maxUpdateFile+1))
}

// retireLegacyCLI renames this project's sbctl beside the running server to swbctl. A
// server from before the rename that took an update has the new CLI under the old name.
// When a swbctl is there too, the newer of the two is kept: after a rollback to a server
// from before the rename (switchboardd.old) and another update, sbctl is the fresh one;
// after this server's own update, swbctl is. It runs at startup and after an update. It
// does nothing when the server can't replace itself (the package installs only swbctl).
func (u *updater) retireLegacyCLI() {
	exe, can := u.target()
	if !can {
		return
	}
	dir := filepath.Dir(exe)
	old, cur := filepath.Join(dir, legacyCLI), filepath.Join(dir, "swbctl")
	if !ourCLI(old) {
		return
	}
	var err error
	if o, c := modTime(old), modTime(cur); !c.IsZero() && !o.After(c) {
		err = os.Remove(old)
	} else {
		err = os.Rename(old, cur)
	}
	if err != nil {
		log.Printf("retiring %s: %v", old, err)
		return
	}
	log.Printf("the CLI is %s now (it was %s)", cur, old)
}

// modTime is path's modification time, zero when it can't be read.
func modTime(path string) time.Time {
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

// apply checks the uploaded server is `version` and runs here, then puts it (and swbctl, when
// uploaded) in place of the running one and restarts.
func (u *updater) apply(version string) error {
	exe, can := u.target()
	if !can {
		if u.restart == nil {
			return fmt.Errorf("this server can't restart itself into an update")
		}
		return fmt.Errorf("this server was installed by a package (%s): update the package there, then restart it", exe)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	staged := filepath.Join(u.dir, "switchboardd")
	if _, err := os.Stat(staged); err != nil {
		return fmt.Errorf("upload switchboardd first")
	}
	defer os.RemoveAll(u.dir) // installed or not, the upload goes
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, staged, "version").Output()
	if err != nil {
		return fmt.Errorf("the uploaded server doesn't run here (is it for %s?): %v", runtime.GOARCH, err)
	}
	if got := strings.TrimSpace(string(out)); got != version {
		return fmt.Errorf("the uploaded server is %s, not %s", got, version)
	}
	// Each is written beside its target and renamed over it, never half-written. swbctl goes
	// first, so a failure leaves the server as it was; the previous server stays beside the
	// new one as switchboardd.old, to go back by hand.
	var moves [][2]string
	if _, err := os.Stat(filepath.Join(u.dir, "swbctl")); err == nil {
		moves = append(moves, [2]string{filepath.Join(u.dir, "swbctl"), filepath.Join(filepath.Dir(exe), "swbctl")})
	}
	moves = append(moves, [2]string{staged, exe})
	if err := copyFile(exe, exe+".old"); err != nil {
		return fmt.Errorf("keeping the current server: %v", err)
	}
	for _, m := range moves {
		f, err := os.Open(m[0])
		if err != nil {
			return err
		}
		err = writeExecutable(m[1], f)
		f.Close()
		if err != nil {
			return fmt.Errorf("installing %s: %v", filepath.Base(m[1]), err)
		}
	}
	u.retireLegacyCLI()
	log.Printf("updated to %s; restarting", version)
	go func() { time.Sleep(300 * time.Millisecond); u.restart() }() // after the reply
	return nil
}

// writeExecutable writes r to path through a temporary file beside it. More than
// maxUpdateFile bytes is refused.
func writeExecutable(path string, r io.Reader) error {
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, r)
	if err == nil {
		err = f.Sync() // on disk before it replaces anything
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxUpdateFile {
		err = fmt.Errorf("the file is over %d MB", maxUpdateFile>>20)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func copyFile(from, to string) error {
	f, err := os.Open(from)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeExecutable(to, f)
}

func (a *API) updateRoutes(h func(string, func(http.ResponseWriter, *http.Request) error)) {
	h("PUT /api/v1/server/update/{file}", func(w http.ResponseWriter, r *http.Request) error {
		return ok(w, a.up.put(r.PathValue("file"), r.Body))
	})
	h("POST /api/v1/server/update", func(w http.ResponseWriter, r *http.Request) error {
		var req struct {
			Version string `json:"version"`
		}
		if err := decode(r, &req); err != nil {
			return err
		}
		if err := a.up.apply(req.Version); err != nil {
			return err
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
