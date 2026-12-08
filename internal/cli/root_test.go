package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/daemon"
	"github.com/Sh1d0w/switchboard-core/internal/machine"
)

// run runs swbctl with args and returns its exit code, stdout and stderr.
func runMain(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	dir := t.TempDir()
	out, _ := os.Create(filepath.Join(dir, "out"))
	errf, _ := os.Create(filepath.Join(dir, "err"))
	in, _ := os.Open(os.DevNull)
	defer out.Close()
	defer errf.Close()
	defer in.Close()
	code := Main(args, in, out, errf)
	o, _ := os.ReadFile(out.Name())
	e, _ := os.ReadFile(errf.Name())
	return code, string(o), string(e)
}

// Every registered command is in the usage text (unless it's a hidden alias), in a known group,
// and the usage names nothing that isn't registered.
func TestUsageFromRegistry(t *testing.T) {
	u := Usage()
	known := map[string]bool{}
	for _, g := range groups {
		known[g] = true
	}
	names := map[string]bool{}
	for _, c := range commands {
		if names[c.Name] {
			t.Errorf("%s registered twice", c.Name)
		}
		names[c.Name] = true
		if !known[c.Group] {
			t.Errorf("%s: unknown group %q", c.Name, c.Group)
		}
		if c.Usage != "" && !strings.Contains(u, "swbctl "+c.Name) {
			t.Errorf("%s missing from the usage", c.Name)
		}
		if c.Run == nil {
			t.Errorf("%s has no Run", c.Name)
		}
	}
	for _, line := range strings.Split(u, "\n") {
		f := strings.Fields(line)
		if len(f) > 1 && f[0] == "swbctl" && f[1] != "—" && !names[f[1]] {
			t.Errorf("the usage names %q, which isn't a command", f[1])
		}
	}
	for _, want := range []string{"swbctl serve", "swbctl machine serve", "swbctl machine check", "swbctl machine uninstall",
		"swbctl restore", "swbctl backup-reset", "swbctl network check", "swbctl version [--json | --compare A B]"} {
		if !strings.Contains(u, want) {
			t.Errorf("usage lacks %q", want)
		}
	}
	if strings.Contains(u, "switchboardd") || strings.Contains(u, "sbctl ") {
		t.Error("the usage names the old binaries")
	}
}

func TestMainHelpAndUnknown(t *testing.T) {
	for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}} {
		if code, out, _ := runMain(t, args...); code != 0 || !strings.Contains(out, "swbctl serve") {
			t.Errorf("%v: %d %q", args, code, out)
		}
	}
	if code, _, errs := runMain(t, "frobnicate"); code != ExitUsage || !strings.Contains(errs, "unknown command") {
		t.Errorf("unknown: %d %q", code, errs)
	}
}

func TestVersion(t *testing.T) {
	if code, out, _ := runMain(t, "version"); code != 0 || out != core.Build+"\n" {
		t.Errorf("version: %d %q", code, out) // the updaters compare exactly this line
	}
	if code, out, _ := runMain(t, "--version"); code != 0 || out != core.Build+"\n" {
		t.Errorf("--version: %d %q", code, out)
	}
	code, out, _ := runMain(t, "version", "--json")
	want := fmt.Sprintf(`{"version":%q,"api":%d,"api_min":%d,"protocol":%d,"setup_schema":%d,`, core.Build, core.APIVersion, core.APIMin, core.ProtocolVersion, core.SetupSchema)
	if code != 0 || !strings.HasPrefix(out, want) {
		t.Errorf("--json: %d %q, want it to start %q", code, out, want)
	}
	for _, c := range []struct{ a, b, want string }{
		{"0.2.0", "0.2.1", "older"}, {"0.2.0", "0.2.0", "same"}, {"0.3.0", "0.2.9", "newer"},
		{"0.1.0.r976.gabc1234", "0.2.0", "older"}, {"dev", "0.2.0", "unknown"}, {"none", "0.2.0", "unknown"},
	} {
		if code, out, _ := runMain(t, "version", "--compare", c.a, c.b); code != 0 || strings.TrimSpace(out) != c.want {
			t.Errorf("--compare %s %s: %d %q, want %s", c.a, c.b, code, out, c.want)
		}
	}
	for _, args := range [][]string{{"version", "--compare"}, {"version", "--compare", "1"}, {"version", "--compare", "1", "2", "3"}, {"version", "x"}, {"version", "--json", "x"}} {
		if code, _, _ := runMain(t, args...); code != ExitUsage {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

func TestExitCodes(t *testing.T) {
	for _, c := range []struct {
		err  error
		want int
	}{
		{nil, 0},
		{errors.New("boom"), 1},
		{usagef("usage: x"), 2},
		{fmt.Errorf("wrapped: %w", usagef("usage: x")), 2},
		{&daemon.UsageError{}, 2},
		{machine.ErrRemoved, 3},
		{fmt.Errorf("run: %w", machine.ErrRemoved), 3},
		{&ExitError{Code: 10}, 10},
	} {
		if got := exitCode(c.err, io.Discard); got != c.want {
			t.Errorf("%v: %d, want %d", c.err, got, c.want)
		}
	}
	// a client command's missing argument is a usage error
	if code, _, _ := runMain(t, "log"); code != ExitUsage {
		t.Errorf("log without a chat: exit %d, want 2", code)
	}
	if code, _, _ := runMain(t, "machine", "check", "extra"); code != ExitUsage {
		t.Errorf("machine check extra: exit %d, want 2", code)
	}
	if code, _, _ := runMain(t, "network", "check", "stray"); code != ExitUsage {
		t.Errorf("network check stray: exit %d, want 2", code)
	}
}

// A machine set up before the single binary re-execs `switchboardd machine` (its unit's
// command line) after taking the new binary over ~/.local/bin/switchboardd: that is machine
// serve, not a usage error. The old server's forms map too; swbctl's own names are untouched.
func TestLegacyArgs(t *testing.T) {
	for _, c := range []struct {
		name string
		in   []string
		want string
	}{
		{"switchboardd", []string{"machine"}, "machine serve"},
		{"switchboardd", []string{"machine", "-data", "/d"}, "machine serve -data /d"},
		{"switchboardd", []string{"machine", "check"}, "machine check"},
		{"switchboardd", []string{"machine", "uninstall"}, "machine uninstall"},
		{"switchboardd", nil, "serve"},
		{"switchboardd", []string{"-addr", "127.0.0.1:7777"}, "serve -addr 127.0.0.1:7777"},
		{"switchboardd", []string{"check-network", "-network", "local"}, "network check -network local"},
		{"switchboardd", []string{"version"}, "version"},
		{"switchboardd", []string{"--version"}, "--version"},
		{"switchboardd", []string{"restore", "-list"}, "restore -list"},
		{"swbctl", []string{"machine"}, "machine"},
		{"swbctl", []string{"-addr", "x"}, "-addr x"},
	} {
		if got := strings.Join(legacyArgs(c.name, c.in), " "); got != c.want {
			t.Errorf("%s %v → %q, want %q", c.name, c.in, got, c.want)
		}
	}
	// through Main: a switchboardd `machine` reaches machine serve (which needs SB_SERVER)
	old := progName
	t.Cleanup(func() { progName = old })
	progName = func() string { return "switchboardd" }
	t.Setenv("SB_SERVER", "")
	t.Setenv("SB_TOKEN", "")
	code, _, errs := runMain(t, "machine")
	if code == ExitUsage || !strings.Contains(errs, "set SB_SERVER and SB_TOKEN") {
		t.Errorf("switchboardd machine: exit %d %q", code, errs)
	}
}

// An API command writes to the stdout Main was given, not to the process's.
func TestMainWritesToItsStdout(t *testing.T) {
	fakeServer(t, "1-2", `{}`, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":"p1","name":"openai","kind":"openai","base_url":"https://x/v1"}]`)
	})
	old := cmdOut
	t.Cleanup(func() { cmdOut = old })
	out, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	if code := Main([]string{"provider", "list"}, os.Stdin, out, os.Stderr); code != 0 {
		t.Fatalf("exit %d", code)
	}
	b, _ := os.ReadFile(out.Name())
	if !strings.Contains(string(b), "p1") {
		t.Errorf("stdout got %q", b)
	}
}
