package core

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The Tailscale a machine runs: its agent reports the installed version with every hello,
// and the control plane reads its own for the Control Plane (which never says hello).

func TestTailscaleVersionReadsTheBinary(t *testing.T) {
	fake := t.TempDir()
	script := filepath.Join(fake, "tailscale")
	write := func(body string) {
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The client half of `tailscale version` prints the installed version, one line, and
	// works without the daemon's socket (any user can run it).
	write("#!/bin/sh\necho 1.82.5\n")
	t.Setenv("PATH", fake+":"+os.Getenv("PATH"))
	if v := TailscaleVersion(); v != "1.82.5" {
		t.Errorf("version %q", v)
	}
	// A tailscale that can't answer (a broken install, or one that refuses) reports nothing
	// rather than failing the handshake.
	write("#!/bin/sh\nexit 1\n")
	if v := TailscaleVersion(); v != "" {
		t.Errorf("broken tailscale: %q", v)
	}
	write("#!/bin/sh\n")
	if v := TailscaleVersion(); v != "" {
		t.Errorf("silent tailscale: %q", v)
	}
	// No Tailscale on this computer: nothing on the PATH and nothing in the usual places
	// reports nothing. (Where one is installed for real, the check above covers it.)
	if _, err := os.Stat("/usr/bin/tailscale"); err != nil {
		if _, err := os.Stat("/usr/local/bin/tailscale"); err != nil {
			t.Setenv("PATH", t.TempDir())
			if v := TailscaleVersion(); v != "" {
				t.Errorf("no tailscale: %q", v)
			}
		}
	}
}

// A machine's hello carries its Tailscale version; the control plane keeps it and serves it
// with the machine (the app's Machines list reads it from there). A hello without one — an
// older agent, or a machine not on Tailscale — leaves it empty.
func TestMachineHelloCarriesItsTailscaleVersion(t *testing.T) {
	e := newTestEngine(t)
	m, tok, err := e.st.CreateMachine("box", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	hello := func(info string) int {
		m := map[string]any{"info": map[string]any{"version": Version, "hostname": "box"}, "boot": "b"}
		if info != "" {
			m["info"].(map[string]any)["tailscale_version"] = info
		}
		body, _ := json.Marshal(m)
		req := httptest.NewRequest("POST", "/machine/v1/hello", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		e.MachineAPI().ServeHTTP(w, req)
		return w.Code
	}
	if c := hello("1.82.5"); c != 200 {
		t.Fatalf("hello: %d", c)
	}
	served := func() string {
		t.Helper()
		ms, err := e.Machines()
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range ms {
			if v.ID == m.ID {
				return v.Info.TailscaleVersion
			}
		}
		t.Fatal("the machine is not in the pool")
		return ""
	}
	if v := served(); v != "1.82.5" {
		t.Errorf("served %q", v)
	}
	// The stored row keeps it too (a restored backup carries what machines reported).
	stored, err := e.st.Machine(m.ID)
	if err != nil || stored.Info.TailscaleVersion != "1.82.5" {
		t.Fatalf("stored %+v: %v", stored, err)
	}
	// An older agent's hello (no such field) clears it: what a machine reports is what it runs.
	if c := hello(""); c != 200 {
		t.Fatalf("hello: %d", c)
	}
	if v := served(); v != "" {
		t.Errorf("after a hello without one: %q", v)
	}
	// The JSON keeps the field's name and drops it when empty.
	b, _ := json.Marshal(store.MachineInfo{TailscaleVersion: "1.82.5"})
	if !strings.Contains(string(b), `"tailscale_version":"1.82.5"`) {
		t.Errorf("json: %s", b)
	}
	b, _ = json.Marshal(store.MachineInfo{})
	if strings.Contains(string(b), "tailscale_version") {
		t.Errorf("json: %s", b)
	}
}

// "Control Plane" never says hello: the control plane reads the Tailscale installed on its
// own computer for it, so the Machines list shows a version for every machine.
func TestLocalMachineShowsItsTailscaleVersion(t *testing.T) {
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "tailscale"), []byte("#!/bin/sh\necho 1.80.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fake+":"+os.Getenv("PATH"))
	e := newTestEngine(t)
	ms, err := e.Machines()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range ms {
		if v.ID == store.LocalMachine {
			found = true
			if v.Info.TailscaleVersion != "1.80.0" {
				t.Errorf("local machine: %q", v.Info.TailscaleVersion)
			}
		}
	}
	if !found {
		t.Error("the local machine is not in the pool")
	}
}

// A tailscale that leaves its stdout open through a child (a wrapper script, a stuck child)
// must not hold the caller past the timeout: the wait is bounded whether the direct child
// exits at once with a child keeping the pipe open, or is killed while one does. The bounds
// are shortened for the test (the package's defaults are seconds): the test stays quick and
// leaves no long-lived stub child behind.
func TestTailscaleVersionIsBoundedWhenAChildHoldsThePipe(t *testing.T) {
	oldTO, oldWD := tailscaleReadTimeout, tailscaleReadWait
	tailscaleReadTimeout, tailscaleReadWait = 250*time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() { tailscaleReadTimeout, tailscaleReadWait = oldTO, oldWD })
	cases := map[string]string{
		"parent exits, child holds the pipe": "#!/bin/sh\nsleep 5 &\nexit 0\n",
		"killed parent, child holds it":      "#!/bin/sh\nsleep 5\n",
	}
	for name, body := range cases {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "tailscale"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		start := time.Now()
		if v := TailscaleVersion(); v != "" {
			t.Errorf("%s: version %q", name, v)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("%s: took %s, past the bound", name, d)
		}
	}
}
