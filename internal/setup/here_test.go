package setup_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// fakeHost is this computer for the light --here path: a home in a temp folder, a systemctl
// that records, and a server that starts answering when enabled.
type fakeHost struct {
	mu        sync.Mutex
	home, exe string
	calls     []string
	running   bool   // something answers on 7777
	version   string // what it says it runs (/health)
	foreign   bool   // what answers isn't switchboard.service
	tools     map[string]bool
	docker    error
	installed string
	neverUp   bool
	oldUnit   string // switchboardd.service is "active" or (only) "enabled"
	onEnable  func() error
	since     time.Time // when the unit became active (started)
}

func (f *fakeHost) Home() string                { return f.home }
func (f *fakeHost) ConfigDir() string           { return filepath.Join(f.home, ".config") }
func (f *fakeHost) Executable() (string, error) { return f.exe, nil }
func (f *fakeHost) InstalledVersion(_ context.Context, p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	if f.installed != "" {
		return f.installed
	}
	if _, v, ok := strings.Cut(string(b), "echo "); ok {
		return strings.TrimSpace(v)
	}
	return "unknown"
}

// started is the server started from what's installed now.
func (f *fakeHost) started() {
	f.running, f.version = true, f.InstalledVersion(context.Background(), filepath.Join(f.home, ".local/bin/swbctl"))
	f.since = time.Now()
}
func (f *fakeHost) UnitStarted(context.Context) (time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.running || f.foreign {
		return time.Time{}, errors.New("inactive")
	}
	return f.since, nil
}
func (f *fakeHost) Systemctl(_ context.Context, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.Join(args, " "))
	if args[0] == "is-active" || args[0] == "is-enabled" {
		if args[len(args)-1] == "switchboardd.service" && (f.oldUnit == "enabled" && args[0] == "is-enabled" || f.oldUnit == "active") {
			return nil
		}
		if args[0] == "is-active" && args[len(args)-1] == "switchboard.service" && f.running && !f.foreign {
			return nil
		}
		return errors.New("inactive")
	}
	if args[0] == "enable" && f.onEnable != nil {
		return f.onEnable()
	}
	switch {
	case f.neverUp:
	case args[0] == "enable" && !f.running, args[0] == "restart":
		f.started()
	}
	return nil
}
func (f *fakeHost) Health(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running {
		return f.version, nil
	}
	return "", errors.New("connection refused")
}
func (f *fakeHost) LookPath(n string) (string, error) {
	if f.tools[n] {
		return "/usr/bin/" + n, nil
	}
	return "", errors.New("not found")
}
func (f *fakeHost) DockerUsable(context.Context) error { return f.docker }

func newFakeHost(t *testing.T) *fakeHost {
	d := t.TempDir()
	exe := filepath.Join(d, "swbctl-build")
	os.WriteFile(exe, []byte("#!/bin/sh\necho 0.2.0\n"), 0o755)
	home := filepath.Join(d, "home")
	os.MkdirAll(home, 0o755)
	return &fakeHost{home: home, exe: exe, tools: map[string]bool{"docker": true, "git": true, "pacman": true}}
}

func runHere(t *testing.T, f *fakeHost, o setup.Options) ([]ui.Event, error) {
	h := newHarness(t)
	h.deps.Host = f
	h.deps.HealthWait = 2 * time.Second
	o.Mode, o.Here = "server", true
	return h.run(o, nil)
}

func TestHereLight(t *testing.T) {
	f := newFakeHost(t)
	f.tools["docker"] = false
	ev, err := runHere(t, f, setup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "here", ev)
	bin, _ := os.ReadFile(filepath.Join(f.home, ".local/bin/swbctl"))
	if string(bin) != "#!/bin/sh\necho 0.2.0\n" {
		t.Fatalf("swbctl: %q", bin)
	}
	if fi, _ := os.Stat(filepath.Join(f.home, ".local/bin/swbctl")); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
	unit, _ := os.ReadFile(filepath.Join(f.home, ".config/systemd/user/switchboard.service"))
	if !strings.Contains(string(unit), "ExecStart=%h/.local/bin/swbctl serve -addr 127.0.0.1:7777 -network local\n") {
		t.Fatalf("unit:\n%s", unit)
	}
	if got := strings.Join(f.calls, "; "); got != "is-active --quiet switchboardd.service; is-enabled --quiet switchboardd.service; daemon-reload; enable --now switchboard.service; is-active --quiet switchboard.service" {
		t.Fatalf("systemctl: %s", got)
	}
	var check *ui.Step
	for _, e := range ev {
		if e.Type == ui.EventStep && e.Step.ID == "check" && e.Step.State == "ok" {
			check = e.Step
		}
	}
	if check == nil || len(check.Warnings) != 1 || !strings.Contains(check.Warnings[0], "sudo pacman -S docker") {
		t.Fatalf("check: %+v", check)
	}
}

// a second run: the same file, nothing replaced; the running service isn't restarted
func TestHereAgainAndDockerNotUsable(t *testing.T) {
	f := newFakeHost(t)
	f.docker = errors.New("permission denied")
	if _, err := runHere(t, f, setup.Options{}); err != nil {
		t.Fatal(err)
	}
	f.calls, f.installed = nil, "0.2.0"
	ev, err := runHere(t, f, setup.Options{Version: "0.2.0"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "restart") {
			t.Fatalf("restarted although nothing changed: %v", f.calls)
		}
	}
	warned := false
	for _, e := range ev {
		if e.Type == ui.EventStep && e.Step.ID == "check" && len(e.Step.Warnings) == 1 && strings.Contains(e.Step.Warnings[0], "usermod -aG docker") {
			warned = true
		}
	}
	if !warned {
		t.Fatal("no Docker access warning")
	}
}

// an older server (switchboardd.service, running or only enabled) or something else on 7777:
// refused, saying what it is and what to do; nothing changed
func TestHereSomethingElseOn7777(t *testing.T) {
	for _, c := range []struct {
		old     string
		running bool
	}{{"active", true}, {"enabled", false}, {"", true}} {
		f := newFakeHost(t)
		f.running, f.oldUnit = c.running, c.old
		ev, err := runHere(t, f, setup.Options{})
		msg := ev[len(ev)-1].Err.Message
		want := "Something else answers on 127.0.0.1:7777 (not a Switchboard service)"
		if c.old != "" {
			want = setup.OldServerMessage
		}
		if ui.Code(err) != ui.ExitFailed || msg != want && !strings.Contains(msg, want) {
			t.Fatalf("%s: %v %s", c.old, err, msg)
		}
		for _, call := range f.calls {
			if !strings.HasPrefix(call, "is-active") && !strings.HasPrefix(call, "is-enabled") {
				t.Fatalf("systemctl changed something: %v", f.calls)
			}
		}
	}
}

// the light path and setup-host.sh refuse an older server with the same words
func TestOldServerMessageMatchesTheScript(t *testing.T) {
	if !strings.Contains(string(setup.Script), `fail os "`+setup.OldServerMessage+`"`) {
		t.Fatal("setup-host.sh's refusal of switchboardd.service differs from setup.OldServerMessage")
	}
}

func TestHereNeverStarts(t *testing.T) {
	f := newFakeHost(t)
	f.neverUp = true
	ev, err := runHere(t, f, setup.Options{})
	if ui.Code(err) != ui.ExitFailed || !strings.Contains(ev[len(ev)-1].Err.Message, "journalctl --user -u switchboard") {
		t.Fatalf("%v %+v", err, ev[len(ev)-1].Err)
	}
}

// a newer swbctl already installed is kept
func TestHereKeepsNewer(t *testing.T) {
	f := newFakeHost(t)
	os.MkdirAll(filepath.Join(f.home, ".local/bin"), 0o755)
	os.WriteFile(filepath.Join(f.home, ".local/bin/swbctl"), []byte("newer"), 0o755)
	f.installed = "0.3.0"
	ev, err := runHere(t, f, setup.Options{Version: "0.2.0"})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(f.home, ".local/bin/swbctl")); string(b) != "newer" {
		t.Fatal("replaced a newer swbctl")
	}
	for _, e := range ev {
		if e.Type == ui.EventStep && e.Step.ID == "install" && e.Step.State == "ok" && !strings.Contains(e.Step.Text, "0.3.0 (newer than this one, so kept)") {
			t.Fatalf("%q", e.Step.Text)
		}
	}
}

// An earlier run installed the new swbctl but stopped before its restart: the old build still
// runs. Run 2 has nothing to replace, and restarts it all the same (/health's version isn't the
// one installed).
func TestHereRestartsAnOldBuildStillRunning(t *testing.T) {
	f := newFakeHost(t)
	if _, err := runHere(t, f, setup.Options{}); err != nil {
		t.Fatal(err)
	}
	f.version, f.calls = "0.1.0", nil // (run 1 "stopped" before the restart: the old one runs)
	ev, err := runHere(t, f, setup.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(f.calls, "; "), "restart switchboard.service") || f.version != "0.2.0" {
		t.Fatalf("not restarted: %v (runs %s)", f.calls, f.version)
	}
	if s := stepTexts(ev)["start"]; s != "ok Running on http://127.0.0.1:7777" {
		t.Fatalf("start: %q", s)
	}
}

// Unstamped builds all say "dev": run 1 of a new build put it in place and stopped before its
// restart, so the old "dev" still runs; run 2 finds the binary as it should be, and the same
// version answering. It restarts because the unit started before that binary was put there.
func TestHereRestartsAnOlderDevBuild(t *testing.T) {
	f := newFakeHost(t)
	os.WriteFile(f.exe, []byte("#!/bin/sh\n# build A\necho dev\n"), 0o755)
	if _, err := runHere(t, f, setup.Options{Version: "dev"}); err != nil {
		t.Fatal(err)
	}
	f.since = time.Now().Add(-time.Hour) // (build A has run for an hour)
	// run 1 of build B: in place, not restarted
	os.WriteFile(f.exe, []byte("#!/bin/sh\n# build B\necho dev\n"), 0o755)
	b, _ := os.ReadFile(f.exe)
	os.WriteFile(filepath.Join(f.home, ".local/bin/swbctl"), b, 0o755)
	f.calls = nil
	if _, err := runHere(t, f, setup.Options{Version: "dev"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(f.calls, "; "), "restart switchboard.service") {
		t.Fatalf("not restarted: %v", f.calls)
	}
	// and a third run, with build B running since after it was put there: left alone
	f.calls = nil
	if _, err := runHere(t, f, setup.Options{Version: "dev"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(f.calls, "; "), "restart") {
		t.Fatalf("restarted again: %v", f.calls)
	}
}

// A start time in whole seconds: a binary written later in the second the unit started
// doesn't make it older (no restart on every run).
func TestHereSameSecondIsntOlder(t *testing.T) {
	f := newFakeHost(t)
	if _, err := runHere(t, f, setup.Options{Version: "0.2.0"}); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(f.home, ".local/bin/swbctl")
	sec := time.Now().Truncate(time.Second).Add(-time.Minute)
	f.since = sec
	os.Chtimes(bin, sec.Add(600*time.Millisecond), sec.Add(600*time.Millisecond))
	f.calls = nil
	if _, err := runHere(t, f, setup.Options{Version: "0.2.0"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(f.calls, "; "), "restart") {
		t.Fatalf("restarted: %v", f.calls)
	}
}

// What answers on 7777 after the start isn't the unit: said, not reported as running.
func TestHereSomethingElseAnswersAfterTheStart(t *testing.T) {
	f := newFakeHost(t)
	f.foreign = true
	ev, err := runHere(t, f, setup.Options{})
	if ui.Code(err) != ui.ExitFailed || !strings.Contains(ev[len(ev)-1].Err.Message, "switchboard.service isn't running") {
		t.Fatalf("%v %+v", err, ev[len(ev)-1].Err)
	}
}

// A restart that never brings the new build: said with what still runs.
func TestHereOldBuildWontGo(t *testing.T) {
	f := newFakeHost(t)
	if _, err := runHere(t, f, setup.Options{}); err != nil {
		t.Fatal(err)
	}
	f.version, f.neverUp = "0.1.0", true
	ev, err := runHere(t, f, setup.Options{})
	if ui.Code(err) != ui.ExitFailed || !strings.Contains(ev[len(ev)-1].Err.Message, "It still runs 0.1.0, not 0.2.0") {
		t.Fatalf("%v %+v", err, ev[len(ev)-1].Err)
	}
}

// Ctrl+C while systemctl runs: stopped (130), not a failure.
func TestHereStoppedDuringSystemctl(t *testing.T) {
	f := newFakeHost(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.onEnable = func() error { cancel(); return errors.New("signal: killed") }
	h := newHarness(t)
	h.deps.Host = f
	h.deps.HealthWait = 2 * time.Second
	h.ctx = ctx
	ev, err := h.run(setup.Options{Mode: "server", Here: true}, nil)
	if ui.Code(err) != ui.ExitInterrupted || !strings.Contains(ev[len(ev)-1].Err.Message, "Stopped at Starting it") {
		t.Fatalf("%v %+v", err, ev[len(ev)-1].Err)
	}
}

// OSHost.UnitStarted: systemd's ActiveEnterTimestamp as `@<unix seconds>`, or, on a systemd
// without --timestamp=unix, its default form in UTC; empty (not active) is an error.
func TestOSHostUnitStarted(t *testing.T) {
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "systemctl"), []byte(`#!/bin/sh
case "$*" in
"--user show -p ActiveEnterTimestamp --timestamp=unix --value switchboard.service")
  [ -e "$D/old" ] && { echo "Unknown option" >&2; exit 1; }
  cat "$D/unix" ;;
"--user show -p ActiveEnterTimestamp --value switchboard.service")
  [ "$TZ" = UTC ] && [ "$LC_ALL" = C ] || exit 2
  cat "$D/utc" ;;
*) exit 3 ;;
esac
`), 0o755)
	cat, _ := exec.LookPath("cat")
	os.Symlink(cat, filepath.Join(d, "cat"))
	t.Setenv("PATH", d)
	t.Setenv("D", d)
	want := time.Date(2026, 12, 8, 8, 45, 23, 0, time.UTC)
	os.WriteFile(filepath.Join(d, "unix"), []byte("@"+strconv.FormatInt(want.Unix(), 10)+"\n"), 0o644)
	os.WriteFile(filepath.Join(d, "utc"), []byte("Tue 2026-12-08 08:45:23 UTC\n"), 0o644)
	for _, old := range []bool{false, true} {
		if old {
			os.WriteFile(filepath.Join(d, "old"), nil, 0o644)
		}
		at, err := setup.OSHost{}.UnitStarted(context.Background())
		if err != nil || !at.Equal(want) {
			t.Fatalf("old systemd %v: %v %v, want %v", old, at, err, want)
		}
	}
	os.WriteFile(filepath.Join(d, "utc"), []byte("\n"), 0o644)
	if _, err := (setup.OSHost{}).UnitStarted(context.Background()); err == nil {
		t.Fatal("an inactive unit has a start time")
	}
	os.Remove(filepath.Join(d, "old"))
	os.WriteFile(filepath.Join(d, "unix"), []byte("\n"), 0o644)
	if _, err := (setup.OSHost{}).UnitStarted(context.Background()); err == nil {
		t.Fatal("an inactive unit has a start time")
	}
}

// Review S8: the light path replaces an installed swbctl as every update does: the build there
// before is kept as swbctl.old.
func TestHereKeepsTheBuildItReplaces(t *testing.T) {
	f := newFakeHost(t)
	bin := filepath.Join(f.home, ".local/bin/swbctl")
	os.MkdirAll(filepath.Dir(bin), 0o755)
	os.WriteFile(bin, []byte("#!/bin/sh\necho 0.1.9\n"), 0o755)
	if _, err := runHere(t, f, setup.Options{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(bin); string(b) != "#!/bin/sh\necho 0.2.0\n" {
		t.Fatalf("swbctl: %q", b)
	}
	if b, _ := os.ReadFile(bin + ".old"); string(b) != "#!/bin/sh\necho 0.1.9\n" {
		t.Fatalf("swbctl.old: %q", b)
	}
}
