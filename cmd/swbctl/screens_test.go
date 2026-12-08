package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/setup/setuptest"
	"github.com/Sh1d0w/switchboard-core/internal/ui/tui/tuitest"
)

// Screenshots of the terminal UI, from the real swbctl on a pseudo-terminal with the fake ssh:
// SB_SCREENS=<dir> go test -run TestScreens ./cmd/swbctl writes <dir>/*.svg (rsvg-convert makes
// PNGs of them). Skipped otherwise.

func (tm *term) shot(t *testing.T, dir, name string) {
	t.Helper()
	time.Sleep(250 * time.Millisecond) // (the spinner and the last redraw)
	tm.mu.Lock()
	svg := tm.scr.SVG(tuitest.Dark, "swbctl setup")
	text := tm.scr.Text()
	tm.mu.Unlock()
	os.WriteFile(filepath.Join(dir, name+".svg"), []byte(svg), 0o644)
	os.WriteFile(filepath.Join(dir, name+".txt"), []byte(text+"\n"), 0o644)
}

const fullScenario = `w() { i=0; while [ ! -f "$SB_FAKE/$1" ]; do sleep 0.05; i=$((i+1)); [ $i -gt 1200 ] && exit 1; done; }
IFS= read -r pw
echo "@step os ok Linux, x86_64"
echo "@step git run git"
if [ -z "$pw" ] && [ ! -f "$SB_FAKE/nopasswd" ]; then echo "@need sudo"; exit 10; fi
echo "@step git ok Installed git and curl"
echo "@step docker run Installing Docker"
w go1
if [ -f "$SB_FAKE/fail" ]; then
  echo "@step docker fail Docker's installer failed (see: curl -fsSL https://get.docker.com | sudo sh)."
  exit 1
fi
echo "@step docker ok Installed Docker"
echo "@step docker-access ok me can use Docker"
echo "@step tailscale run Sign this computer into your tailnet (a browser tab opens)"
echo "@auth https://login.tailscale.com/a/1a2b3c4d5e6f"
w go2
echo "@step tailscale ok On the tailnet as box"
echo "@step linger ok On"
echo "@step install run Installing Switchboard"
sleep 0.3
echo "@step install ok Running 0.2.0"
echo "@step publish run Publishing it on your tailnet"
echo "@step publish ok https://box.tail1234.ts.net (tailnet only)"
echo "@result url=https://box.tail1234.ts.net"
echo "@result network=tailscale"
echo "@step tailscale-autoupdate ok On: tailscaled keeps itself up to date"
`

func TestScreens(t *testing.T) {
	dir := os.Getenv("SB_SCREENS")
	if dir == "" {
		t.Skip("SB_SCREENS isn't set")
	}
	os.MkdirAll(dir, 0o755)

	t.Run("wizard", func(t *testing.T) {
		sb := setuptest.New(t)
		os.MkdirAll(filepath.Join(sb.Home, ".ssh"), 0o700)
		os.WriteFile(filepath.Join(sb.Home, ".ssh/config"), []byte("Host box\n  HostName 10.0.0.2\nHost pi nas\n"), 0o600)
		sb.Scenario(t, fullScenario)
		tm := start(t, sb, 80, 24, "setup", "--no-open")
		tm.waitFor("What would you like to set up?")
		tm.typ("\x1b[B")
		tm.shot(t, dir, "01-wizard-where")
		tm.typ("\r")
		tm.waitFor("From your SSH config")
		tm.shot(t, dir, "02-wizard-target")
		tm.typ("me@box;")
		tm.waitFor("✗ Enter")
		tm.shot(t, dir, "03-wizard-target-invalid")
		tm.typ("\x7f")
		tm.waitFor("Looks right")
		tm.typ("\r")
		tm.waitFor("Who should be able to reach it?")
		tm.shot(t, dir, "04-wizard-network")
		tm.typ("\r")
		tm.waitFor("Ready to set it up?")
		tm.shot(t, dir, "05-wizard-review")
		tm.typ("\r")
		tm.waitFor("Password for sudo on me@box")
		tm.typ("correct horse")
		tm.shot(t, dir, "06-sudo")
		tm.typ("\r")
		tm.waitFor("Installing Docker")
		time.Sleep(2200 * time.Millisecond) // (the clocks move)
		tm.shot(t, dir, "07-checklist")
		sb.Switch(t, "go1", "")
		tm.waitFor("Approve this computer")
		tm.shot(t, dir, "08-approve-qr")
		sb.Switch(t, "go2", "")
		tm.waitFor("Switchboard is ready")
		tm.shot(t, dir, "09-result")
		tm.typ("\r")
		tm.wait()
		tm.shot(t, dir, "10-after-result")
	})

	t.Run("failed", func(t *testing.T) {
		sb := setuptest.New(t)
		sb.Scenario(t, fullScenario)
		sb.Switch(t, "nopasswd", "")
		sb.Switch(t, "fail", "")
		tm := start(t, sb, 80, 24, "setup", "server", "me@box", "--network", "tailscale")
		tm.waitFor("Installing Docker")
		time.Sleep(1200 * time.Millisecond)
		sb.Switch(t, "go1", "")
		tm.waitFor("It stopped at Docker")
		tm.shot(t, dir, "11-failed")
		tm.typ("\r")
		tm.wait()
	})

	t.Run("stopped", func(t *testing.T) {
		sb := setuptest.New(t)
		sb.Scenario(t, fullScenario)
		sb.Switch(t, "nopasswd", "")
		tm := start(t, sb, 80, 24, "setup", "server", "me@box", "--network", "tailscale")
		tm.waitFor("Installing Docker")
		time.Sleep(1200 * time.Millisecond)
		tm.typ("\x03")
		tm.wait()
		tm.shot(t, dir, "12-stopped-ctrl-c")
	})

	t.Run("narrow", func(t *testing.T) {
		sb := setuptest.New(t)
		sb.Scenario(t, fullScenario)
		sb.Switch(t, "nopasswd", "")
		tm := start(t, sb, 46, 16, "setup", "server", "me@box", "--network", "tailscale", "--no-open")
		tm.waitFor("Installing")
		time.Sleep(1200 * time.Millisecond)
		tm.shot(t, dir, "13-narrow-checklist")
		sb.Switch(t, "go1", "")
		tm.waitFor("Approve this computer")
		tm.shot(t, dir, "14-narrow-approve")
		sb.Switch(t, "go2", "")
		tm.waitFor("ready")
		tm.shot(t, dir, "15-narrow-result")
		tm.typ("\r")
		tm.wait()
	})

	t.Run("nocolor", func(t *testing.T) {
		sb := setuptest.New(t)
		sb.Scenario(t, fullScenario)
		sb.Switch(t, "nopasswd", "")
		sb.Set("NO_COLOR", "1")
		tm := start(t, sb, 80, 24, "setup", "server", "me@box", "--network", "tailscale", "--no-open")
		tm.waitFor("Installing Docker")
		time.Sleep(1200 * time.Millisecond)
		tm.shot(t, dir, "16-nocolor-checklist")
		sb.Switch(t, "go1", "")
		tm.waitFor("Approve this computer")
		tm.shot(t, dir, "17-nocolor-approve-qr")
		sb.Switch(t, "go2", "")
		tm.waitFor("Switchboard is ready")
		tm.shot(t, dir, "18-nocolor-result")
		if tm.scr.Coloured() {
			t.Error("colour with NO_COLOR")
		}
		tm.typ("\r")
		tm.wait()
	})

	t.Run("sign", func(t *testing.T) {
		sb := setuptest.New(t)
		nk := "nodekey:" + strings.Repeat("ab", 32)
		tl := "tlpub:" + strings.Repeat("cd", 32)
		sb.WriteBin(t, "tailscale", setuptest.FakeTailscale(nk))
		sb.Switch(t, "signing-device", "")
		sb.Switch(t, "peer", "box")
		sb.Switch(t, "nopasswd", "")
		sb.Scenario(t, `IFS= read -r pw
echo "@step os ok Linux, x86_64"
echo "@step tailscale run Tailnet Lock is on: waiting for one of your signing devices"
echo "@sign `+nk+` `+tl+`"
i=0; while [ ! -f "$SB_FAKE/signed" ]; do sleep 0.05; i=$((i+1)); [ $i -gt 1200 ] && exit 1; done
echo "@step tailscale ok On the tailnet as box"
echo "@step agent run Joining your server"
sleep 0.3
echo "@step agent ok Connected to https://box.tail1234.ts.net"
`)
		tm := start(t, sb, 80, 24, "setup", "machine", "box", "--network", "tailscale", "--server", "https://box.tail1234.ts.net")
		tm.waitFor("Machine token")
		tm.typ("sbm_" + strings.Repeat("x", 30))
		tm.shot(t, dir, "19-machine-token")
		tm.typ("\r")
		tm.waitFor("Ready to set it up?")
		tm.typ("\r")
		tm.waitFor("sign from here")
		tm.shot(t, dir, "20-tailnet-lock-sign")
		tm.typ("s")
		tm.waitFor("ready")
		tm.shot(t, dir, "21-machine-result")
		tm.typ("\r")
		tm.wait()
	})

	t.Run("home", func(t *testing.T) {
		sb := setuptest.New(t)
		sb.Set("SB_ADDR", "http://127.0.0.1:9")
		tm := start(t, sb, 80, 24)
		tm.waitFor("Set up a server")
		tm.shot(t, dir, "24-home-menu")
		tm.typ("\x03")
		tm.wait()
	})

	t.Run("tiny", func(t *testing.T) {
		sb := setuptest.New(t)
		tm := start(t, sb, 38, 9, "setup", "server", "me@box")
		tm.waitFor("Choose 1-4 [1]:")
		tm.shot(t, dir, "22-too-small-line-prompts")
		tm.typ("\x03")
		tm.wait()
	})
}
