package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// The machine installer checks its first download against the release's signature the control
// plane serves (GET /machine/v1/binary.sig): the binary must be the signed manifest's (SHA-256
// and size) before it runs, and verify itself against the signature (by its own built-in keys)
// before it is put in place. With no signature, a development build installs quietly and a
// release build with a warning. Run in a sandbox: a fake HOME, docker, systemctl and loginctl,
// and a control plane on 127.0.0.1.
func TestInstallMachineChecksTheBinary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the installer is for Linux")
	}
	for _, tool := range []string{"curl", "base64", "sh"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs %s", tool)
		}
	}
	script, err := filepath.Abs("assets/install-machine.sh")
	if err != nil {
		t.Fatal(err)
	}
	// a swbctl: prints its version; `release verify` records its arguments and passes (or fails,
	// with VERIFY_FAIL) as the real one would check the signature with its built-in keys
	fake := func(version string) string {
		return "#!/bin/sh\ncase \"$1\" in\nversion) echo " + version + " ;;\nrelease) echo \"$*\" > \"$HOME/verified\"; [ -z \"${VERIFY_FAIL:-}\" ] ;;\nesac\n"
	}
	// swbctl.sig as a server serves it: the manifest (indented, as release.yml's jq writes it)
	sigFor := func(bin, arch string) string {
		sum := sha256.Sum256([]byte(bin))
		other := "swbctl-linux-arm64"
		if arch == "arm64" {
			other = "swbctl-linux-amd64"
		}
		type asset struct {
			SHA256 string `json:"sha256"`
			Size   int    `json:"size"`
		}
		m, _ := json.MarshalIndent(map[string]any{"version": "0.2.0", "assets": map[string]asset{
			"swbctl-linux-" + arch: {hex.EncodeToString(sum[:]), len(bin)},
			other:                  {strings.Repeat("0", 64), 1},
		}}, "", "  ")
		return string(release.MarshalUpdateSig(m, []byte("c2lnbmF0dXJl")))
	}
	for _, c := range []struct {
		name, version, served, sig string
		machine                    string // uname -m ("": x86_64)
		verifyFail                 bool
		ok, warned, verified       bool
		unsignedDev                bool // says it installs an unsigned development build (review S7)
	}{
		// the manifest's entry for this CPU is the one compared: amd64's here, not arm64's
		{name: "only the arm64 entry matches", version: "0.2.0", sig: "arm64", ok: false},
		{name: "an arm64 machine", version: "0.2.0", sig: "arm64", machine: "aarch64", ok: true, verified: true},
		{name: "an arm64 machine, only the amd64 entry matches", version: "0.2.0", sig: "match", machine: "aarch64", ok: false},
		{name: "another CPU", version: "0.2.0", sig: "match", machine: "riscv64", ok: false},
		{name: "a matching signature", version: "0.2.0", sig: "match", ok: true, verified: true},
		{name: "a mismatched binary", version: "0.2.0", sig: "other", ok: false},
		{name: "a signature that doesn't verify", version: "0.2.0", sig: "match", verifyFail: true, ok: false, verified: true},
		{name: "no signature, a development build", version: "0.2.1-dev.3+gabcdef0", ok: true, unsignedDev: true},
		{name: "no signature, dev", version: "dev", ok: true, unsignedDev: true},
		{name: "no signature, a release build", version: "0.2.0", ok: true, warned: true},
		{name: "no signature, another stamp", version: "0.2.0+local", ok: true, warned: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			fakebin := t.TempDir()
			run := installerFakes(t, fakebin)
			m := c.machine
			if m == "" {
				m = "x86_64"
			}
			os.WriteFile(filepath.Join(fakebin, "uname"), []byte("#!/bin/sh\ncase \"$1\" in -m) echo "+m+" ;; *) echo Linux ;; esac\n"), 0o755)
			bin := fake(c.version)
			sig := ""
			switch c.sig {
			case "match":
				sig = sigFor(bin, "amd64")
			case "other":
				sig = sigFor(bin+"# another build\n", "amd64")
			case "arm64":
				sig = sigFor(bin, "arm64")
			}
			downloaded, arch := false, map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[m]
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer sbm_test" {
					http.Error(w, "unknown machine", 401)
					return
				}
				if got := r.URL.Query().Get("arch"); got != arch {
					t.Errorf("%s asked for %q, want %q", r.URL.Path, got, arch)
				}
				switch r.URL.Path {
				case "/machine/v1/binary":
					downloaded = true
					w.Write([]byte(bin))
				case "/machine/v1/binary.sig":
					if sig == "" {
						http.NotFound(w, r)
						return
					}
					w.Write([]byte(sig))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cmd := exec.Command("sh", script, srv.URL)
			cmd.Env = []string{"HOME=" + home, "PATH=" + fakebin + ":/usr/bin:/bin", "SB_TOKEN=sbm_test", "XDG_RUNTIME_DIR=" + run}
			if c.verifyFail {
				cmd.Env = append(cmd.Env, "VERIFY_FAIL=1")
			}
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.ok {
				t.Fatalf("%v: %s", err, out)
			}
			installed, ierr := os.ReadFile(filepath.Join(home, ".local", "bin", "swbctl"))
			if c.ok != (ierr == nil && string(installed) == bin) {
				t.Errorf("installed %v %q", ierr, installed)
			}
			kept, kerr := os.ReadFile(filepath.Join(home, ".local", "bin", "swbctl.sig"))
			if wantSig := c.ok && sig != ""; wantSig != (kerr == nil && string(kept) == sig) {
				t.Errorf("swbctl.sig kept: %v", kerr)
			}
			if strings.Contains(string(out), "Warning: ") != c.warned {
				t.Errorf("warning %v: %s", !c.warned, out)
			}
			if said := strings.Contains(string(out), "an unsigned development build from "+srv.URL); said != c.unsignedDev {
				t.Errorf("said it installs an unsigned development build: %v: %s", said, out)
			}
			v, verr := os.ReadFile(filepath.Join(home, "verified"))
			if (verr == nil) != c.verified || (c.verified && !strings.Contains(string(v), "verify --update-sig")) {
				t.Errorf("self-check ran: %v %q", verr, v)
			}
			if arch == "" && downloaded {
				t.Error("downloaded on a machine it refuses")
			}
			ents, _ := os.ReadDir(filepath.Join(home, ".local", "bin"))
			for _, e := range ents {
				if strings.HasPrefix(e.Name(), ".swbctl") {
					t.Errorf("left %s", e.Name())
				}
			}
		})
	}
}

// installerFakes puts what the installer runs besides curl into bin, and returns the user's
// runtime folder: starting the service there brings the machine online unless run/offline is
// there, and a second of waiting takes no time.
func installerFakes(t *testing.T, bin string) (run string) {
	t.Helper()
	run = t.TempDir()
	for tool, body := range map[string]string{
		"docker":   "exit 0",
		"loginctl": "exit 0",
		"sleep":    "exit 0",
		"systemctl": `echo "$*" >> "$XDG_RUNTIME_DIR/systemctl.log"
[ "$2" != is-failed ] || [ -e "$XDG_RUNTIME_DIR/failed" ] || exit 1
[ "$*" != "--user start switchboard-machine" ] || [ -e "$XDG_RUNTIME_DIR/offline" ] || { mkdir -p "$XDG_RUNTIME_DIR/sbm" && : > "$XDG_RUNTIME_DIR/sbm/online"; }`,
		"systemd-run": `[ ! -e "$XDG_RUNTIME_DIR/no-docker" ]`,
		"sg":          `[ "$1 $2 $3" = "docker -c docker info" ]`,
		"journalctl":  "echo 'the server is not reachable'",
	} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return run
}

// Run again, the installer repairs a machine: it keeps the token the machine rotated to, over
// the one the command was first given, and takes a new one when it gets one. It ends only once
// the machine is online, and says apart that its token is refused.
func TestInstallMachineAgain(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the installer is for Linux")
	}
	home, bin := t.TempDir(), t.TempDir()
	run := installerFakes(t, bin)
	good, busy := "sbm_first", 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("Authorization") != "Bearer "+good:
			http.Error(w, "unknown machine", 401)
		case strings.HasSuffix(r.URL.Path, ".sig"):
			http.NotFound(w, r)
		case busy > 0: // (still downloading the release for this CPU)
			busy--
			w.Header().Set("Retry-After", "0")
			http.Error(w, "in a moment", 503)
		default:
			w.Write([]byte("#!/bin/sh\necho dev\n"))
		}
	}))
	defer srv.Close()
	install := func(token string) (string, int) {
		cmd := exec.Command("setsid", "-w", "sh", "assets/install-machine.sh", srv.URL) // (no terminal to ask on)
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin", "XDG_RUNTIME_DIR=" + run, "SB_TOKEN=" + token}
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	conf := filepath.Join(home, ".config/switchboard-machine")
	token := func() string {
		b, _ := os.ReadFile(filepath.Join(conf, "token"))
		return strings.TrimSpace(string(b))
	}

	if out, code := install(""); code != 4 || !strings.Contains(out, "token is needed") {
		t.Fatalf("no token: exit %d: %s", code, out)
	}
	busy = 1
	if out, code := install("sbm_first"); code != 0 || token() != "sbm_first" {
		t.Fatalf("exit %d, token %q: %s", code, token(), out)
	}
	// the machine rotated it
	good = "sbm_second"
	if err := os.WriteFile(filepath.Join(conf, "token"), []byte(good+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, given := range []string{"sbm_first", ""} {
		if out, code := install(given); code != 0 || token() != "sbm_second" {
			t.Fatalf("again with %q: exit %d, token %q: %s", given, code, token(), out)
		}
	}
	// removed on the server and added again
	good = "sbm_third"
	if out, code := install(""); code != 4 || !strings.Contains(out, "refuses this machine token") {
		t.Fatalf("a refused token: exit %d: %s", code, out)
	}
	if out, code := install("sbm_third"); code != 0 || token() != "sbm_third" {
		t.Fatalf("a new token: exit %d, token %q: %s", code, token(), out)
	}
	// a login since has the docker group, but the user's systemd started without it
	unit := func() string {
		b, _ := os.ReadFile(filepath.Join(home, ".config/systemd/user/switchboard-machine.service"))
		return string(b)
	}
	if strings.Contains(unit(), "sg docker") {
		t.Errorf("through sg:\n%s", unit())
	}
	if err := os.WriteFile(filepath.Join(run, "no-docker"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := install(""); code != 0 || os.Getuid() != 0 && !strings.Contains(unit(), "sg docker -c 'exec ") {
		t.Fatalf("no docker group: exit %d: %s\n%s", code, out, unit())
	}
	if err := os.WriteFile(filepath.Join(run, "offline"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := install(""); code != 1 || !strings.Contains(out, "the server is not reachable") || strings.Contains(out, "Done") {
		t.Fatalf("never online: exit %d: %s", code, out)
	}
	if err := os.WriteFile(filepath.Join(run, "failed"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := install(""); code != 1 || !strings.Contains(out, "The machine's service stopped") {
		t.Fatalf("stopped for good: exit %d: %s", code, out)
	}
}
