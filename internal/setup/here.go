package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/hostsvc"
	"github.com/Sh1d0w/switchboard-core/internal/osutil"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// The light path of `setup server --here` (no network flag, or --network local): what the
// first run of the desktop app has always been. No script, no sudo, no installs, no linger:
// swbctl copied to ~/.local/bin, a user unit, `systemctl --user enable --now`, a wait for
// /health, and a check that only warns about what an optdepends would (Docker, git).

// UnitName is the server's user unit.
const UnitName = hostsvc.ServerUnit

// OldUnitName is the server's unit before swbctl (switchboardd): moved over by hand (the
// update runbook), never by the setup. Kept for the migration from pre-1.0 builds.
const OldUnitName = "switchboardd.service"

// OldServerMessage is the refusal when OldUnitName is active or enabled: word for word
// setup-host.sh's (a test keeps the two equal).
const OldServerMessage = "An older Switchboard server (switchboardd.service) is set up here: stop it first (systemctl --user disable --now switchboardd), then run this again. Its data stays."

// DefaultHealthURL is where the server answers once it runs on this computer.
const DefaultHealthURL = "http://127.0.0.1:7777/api/v1/health"

// HostSystem is this computer as the light path sees it; tests give a fake home, a fake
// systemctl and a health URL of their own.
type HostSystem interface {
	Home() string
	ConfigDir() string // $XDG_CONFIG_HOME, or ~/.config
	Executable() (string, error)
	// InstalledVersion runs `<path> version`; "" when there's nothing there.
	InstalledVersion(ctx context.Context, path string) string
	Systemctl(ctx context.Context, args ...string) error
	// Health is one try at the server's /health: the version it runs.
	Health(ctx context.Context) (version string, err error)
	// UnitStarted is when switchboard.service last became active (an error when it isn't).
	UnitStarted(ctx context.Context) (time.Time, error)
	LookPath(name string) (string, error)
	// DockerUsable runs `docker info`.
	DockerUsable(ctx context.Context) error
}

// OSHost is the real computer.
type OSHost struct {
	HealthURL string // DefaultHealthURL when empty
}

func (OSHost) Home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "/"
	}
	return h
}

func (o OSHost) ConfigDir() string {
	return osutil.XDGDir(os.Getenv, "XDG_CONFIG_HOME", filepath.Join(o.Home(), ".config"))
}

func (OSHost) Executable() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

func (OSHost) InstalledVersion(ctx context.Context, path string) string {
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := command(ctx, nil, path, "version").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func (OSHost) Systemctl(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var errb bytes.Buffer
	cmd := command(ctx, nil, "systemctl", append([]string{"--user"}, args...)...)
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if msg := lastLine(errb.String()); msg != "" {
			return errors.New(msg)
		}
		return err
	}
	return nil
}

// UnitStarted reads the unit's ActiveEnterTimestamp, wall-clock time (a monotonic stamp
// would stop while the computer sleeps), in whole seconds: `--timestamp=unix` (systemd 248
// on), else the default form with TZ=UTC and LC_ALL=C. "" or "n/a" is a unit not active.
func (OSHost) UnitStarted(ctx context.Context) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	show := func(extra ...string) (string, error) {
		cmd := command(ctx, nil, "systemctl", append(append([]string{"--user", "show", "-p", "ActiveEnterTimestamp"}, extra...), "--value", UnitName)...)
		cmd.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C")
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	v, err := show("--timestamp=unix")
	if err != nil {
		if ctx.Err() != nil {
			return time.Time{}, ctx.Err()
		}
		if v, err = show(); err != nil {
			return time.Time{}, err
		}
	}
	return parseUnitTime(v)
}

func parseUnitTime(v string) (time.Time, error) {
	if s, ok := strings.CutPrefix(v, "@"); ok {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			return time.Unix(n, 0), nil
		}
	} else if t, err := time.Parse("Mon 2006-01-02 15:04:05 MST", v); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%s isn't active (%q)", UnitName, v)
}

func (o OSHost) Health(ctx context.Context) (string, error) {
	u := o.HealthURL
	if u == "" {
		u = DefaultHealthURL
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("health: %s", resp.Status)
	}
	var h struct {
		Version string `json:"version"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&h)
	return h.Version, nil
}

func (OSHost) LookPath(name string) (string, error) { return exec.LookPath(name) }

func (OSHost) DockerUsable(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return command(ctx, nil, "docker", "info").Run()
}

// ServerUnit is the server's user unit for the light path: this computer only.
func ServerUnit(url string) string {
	return fmt.Sprintf(`[Unit]
Description=Switchboard control plane (%s)
After=network-online.target docker.service

[Service]
ExecStart=%%h/.local/bin/swbctl serve -addr 127.0.0.1:7777 -network local
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
`, url)
}

// runHere is the light path. Steps: install, start, check.
func (e *Engine) runHere(ctx context.Context) error {
	h := e.deps.Host
	const url = "http://127.0.0.1:7777"
	e.plan([]planRow{{"install", "Installing Switchboard"}, {"start", "Starting it"}, {"check", "Checking this computer"}})

	// install: swbctl in ~/.local/bin (atomic), the unit beside the user's others
	e.step("install", "run", "")
	self, err := h.Executable()
	if err != nil {
		return e.fail("install", fmt.Sprintf("Couldn't find this program's own file: %v", err), ui.ExitFailed)
	}
	bin := hostsvc.BinPath(h.Home())
	unit := filepath.Join(h.ConfigDir(), "systemd", "user", UnitName)
	// a server from before the single binary (switchboardd.service), running or only enabled,
	// would hold port 7777 and leave the new unit restarting: moved over by hand (stop it, keep
	// its data), never here. The same check and words as setup-host.sh's install step.
	if h.Systemctl(ctx, "is-active", "--quiet", OldUnitName) == nil || h.Systemctl(ctx, "is-enabled", "--quiet", OldUnitName) == nil {
		return e.fail("install", OldServerMessage, ui.ExitFailed)
	}
	// something else on 7777: the health check below would be answered by it
	unitThere := fileExists(unit)
	if _, err := h.Health(ctx); !unitThere && err == nil {
		return e.fail("install", "Something else answers on 127.0.0.1:7777 (not a Switchboard service), so Switchboard can't start there. "+
			"Stop it first (ss -ltnp 'sport = :7777' shows which program it is), then run this again.", ui.ExitFailed)
	}
	installed := e.opts.Version
	binVersion := e.opts.Version // (what ~/.local/bin/swbctl is once installed)
	replaced := false
	sameFile := false
	if a, err := filepath.EvalSymlinks(bin); err == nil && a == self {
		sameFile = true // (run from there)
	} else if sameContent(self, bin) {
		sameFile = true // (installed already)
	}
	kept := false
	switch have := h.InstalledVersion(ctx, bin); {
	case sameFile:
		installed, binVersion = have, have
	case have != "" && have != "unknown" && newer(have, e.opts.Version):
		installed, binVersion = have+" (newer than this one, so kept)", have
		kept = true
	}
	// its release's signature beside it, for the server's machines (sig.go); a newer install
	// that was kept keeps its own
	var warn []string
	var sig []byte
	if !kept {
		var w string
		sig, w = e.sigFor(ctx, self, e.deps.SelfArch, false, "this computer")
		if ctx.Err() != nil {
			return e.stopped(ctx)
		}
		if w != "" {
			warn = append(warn, w)
		}
	}
	switch {
	case kept:
	case sameFile:
		if err := placeSig(bin, sig); err != nil {
			return e.fail("install", fmt.Sprintf("Couldn't install swbctl.sig: %v", err), ui.ExitFailed)
		}
	default:
		// put in place as every update is (review S8): copied beside it while hashed, renamed
		// over it with its signature, the build there before kept as swbctl.old, one update of
		// the file at a time
		if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			return e.fail("install", fmt.Sprintf("Couldn't install swbctl: %v", err), ui.ExitFailed)
		}
		sum, size, err := release.FileSHA256(self)
		if err == nil {
			err = release.Install(self, bin, sum, size, sig, nil)
		}
		if err != nil {
			return e.fail("install", fmt.Sprintf("Couldn't install swbctl: %v", err), ui.ExitFailed)
		}
		replaced = true
	}
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		return e.fail("install", fmt.Sprintf("Couldn't write %s: %v", UnitName, err), ui.ExitFailed)
	}
	body := ServerUnit(url)
	if old, err := os.ReadFile(unit); err != nil || string(old) != body {
		if err := osutil.WriteFile(unit, strings.NewReader(body), 0o644); err != nil {
			return e.fail("install", fmt.Sprintf("Couldn't write %s: %v", UnitName, err), ui.ExitFailed)
		}
		replaced = true
	}
	e.step("install", "ok", "swbctl "+installed+" in ~/.local/bin")
	if ctx.Err() != nil {
		return e.stopped(ctx)
	}

	// start
	e.step("start", "run", "")
	if err := h.Systemctl(ctx, "daemon-reload"); err != nil {
		if ctx.Err() != nil {
			return e.stopped(ctx)
		}
		return e.fail("start", "systemctl --user daemon-reload failed: "+err.Error(), ui.ExitFailed)
	}
	if err := h.Systemctl(ctx, "enable", "--now", UnitName); err != nil {
		if ctx.Err() != nil {
			return e.stopped(ctx)
		}
		return e.fail("start", "Couldn't start it: "+err.Error()+" (journalctl --user -u switchboard)", ui.ExitFailed)
	}
	// enable --now leaves a running server as it is: restart it when it runs another build
	// than the one installed now (an earlier run may have stopped before its restart), when it
	// started before the binary there was put in place (builds that all say "dev" look alike;
	// the start time is in whole seconds, so is the comparison: the same second isn't before),
	// or when this run replaced its binary or unit under it
	running, err := h.Health(ctx)
	older := false
	if fi, serr := os.Stat(bin); serr == nil {
		if at, uerr := h.UnitStarted(ctx); uerr == nil && at.Before(fi.ModTime().Truncate(time.Second)) {
			older = true
		}
	}
	if err == nil && (running != binVersion || older || replaced && unitThere) {
		if err := h.Systemctl(ctx, "restart", UnitName); err != nil {
			if ctx.Err() != nil {
				return e.stopped(ctx)
			}
			return e.fail("start", "Couldn't restart it: "+err.Error(), ui.ExitFailed)
		}
	}
	// up: /health answers with the build installed, and it is the unit that runs (not something
	// else on 7777)
	deadline := time.Now().Add(e.deps.healthWait())
	for {
		v, err := h.Health(ctx)
		if err == nil && (v == binVersion || binVersion == "" || binVersion == "unknown") {
			break
		}
		if ctx.Err() != nil {
			return e.stopped(ctx)
		}
		if time.Now().After(deadline) {
			if err == nil {
				return e.fail("start", fmt.Sprintf("It still runs %s, not %s: systemctl --user restart switchboard (journalctl --user -u switchboard)", v, binVersion), ui.ExitFailed)
			}
			return e.fail("start", "It didn't start: journalctl --user -u switchboard", ui.ExitFailed)
		}
		sleep(ctx, 200*time.Millisecond)
	}
	if err := h.Systemctl(ctx, "is-active", "--quiet", UnitName); err != nil {
		if ctx.Err() != nil {
			return e.stopped(ctx)
		}
		return e.fail("start", "Something answers on 127.0.0.1:7777, but switchboard.service isn't running: journalctl --user -u switchboard", ui.ExitFailed)
	}
	e.step("start", "ok", "Running on "+url)

	// check: only warnings, each with the command to run
	e.step("check", "run", "")
	pkg := e.packageCommand()
	if _, err := h.LookPath("docker"); err != nil {
		warn = append(warn, "Docker isn't installed: agents' chats need it. "+pkg("docker"))
	} else if err := h.DockerUsable(ctx); err != nil {
		warn = append(warn, "Docker is there but you can't use it yet: sudo usermod -aG docker $USER, then log in again (and: sudo systemctl enable --now docker)")
	}
	if _, err := h.LookPath("git"); err != nil {
		warn = append(warn, "git isn't installed: projects' repositories need it. "+pkg("git"))
	}
	text := "Ready"
	switch len(warn) {
	case 0:
	case 1:
		text = "Ready, with one thing to add"
	default:
		text = fmt.Sprintf("Ready, with %d things to add", len(warn))
	}
	e.emit(ui.Event{Type: ui.EventStep, Step: &ui.Step{ID: "check", State: "ok", Text: text, Warnings: warn}})
	e.markStep("check", "ok")
	e.result = map[string]string{"url": url, "network": "local"}
	return nil
}

// packageCommand is how this computer installs a package, for the check's hints.
func (e *Engine) packageCommand() func(string) string {
	h := e.deps.Host
	return func(p string) string {
		switch {
		case lookOK(h, "pacman"):
			return "Install it: sudo pacman -S " + p
		case lookOK(h, "apt-get"):
			if p == "docker" {
				return "Install it: curl -fsSL https://get.docker.com | sudo sh"
			}
			return "Install it: sudo apt-get install " + p
		case lookOK(h, "dnf"):
			if p == "docker" {
				return "Install it: curl -fsSL https://get.docker.com | sudo sh"
			}
			return "Install it: sudo dnf install " + p
		}
		return "Install it with your system's package manager."
	}
}

func lookOK(h HostSystem, name string) bool { _, err := h.LookPath(name); return err == nil }

// placeSig puts sig beside bin as bin.sig (unless it is there already), or removes a stale one
// when there is none.
func placeSig(bin string, sig []byte) error {
	p := bin + ".sig"
	if sig == nil {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if old, err := os.ReadFile(p); err == nil && bytes.Equal(old, sig) {
		return nil
	}
	return osutil.WriteFile(p, bytes.NewReader(sig), 0o644)
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

func sameContent(a, b string) bool {
	x, errA := os.Stat(a)
	y, errB := os.Stat(b)
	if errA != nil || errB != nil || !x.Mode().IsRegular() || !y.Mode().IsRegular() || x.Size() != y.Size() {
		return false
	}
	sa, _, errA := release.FileSHA256(a)
	sb, _, errB := release.FileSHA256(b)
	return errA == nil && errB == nil && sa == sb
}
