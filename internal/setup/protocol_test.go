package setup_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release/releasetest"
	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/setup/setuptest"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
	"github.com/Sh1d0w/switchboard-core/internal/ui/jsonui"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// The engine against a scripted fake ssh/scp/tailscale on PATH (setuptest): each scenario's
// event stream is checked against its golden NDJSON transcript in testdata/protocol/v1 (the
// transcripts the app replays: docs/site/reference/setup-protocol.md). The plain and terminal views are fed the same
// transcripts in their own tests.

// fakeSwbctl stands in for the swbctl the setup copies (the real one in the pty test).
const fakeSwbctl = `#!/bin/sh
case "$1 $2" in
  "version --compare") case "$3" in 9.*) echo newer ;; *) echo older ;; esac ;;
  "version ") echo 0.2.0 ;;
  "docker-config live-restore") # (SB_FAKE/merged: the merged settings; none: not JSON)
    if [ -f "$SB_FAKE/merged" ]; then cat "$SB_FAKE/merged"; else echo "error: $3 isn't readable: it isn't a JSON object" >&2; exit 1; fi ;;
  "docker-config dns") # (SB_FAKE/merged-dns; none: a swbctl from before it)
    if [ -f "$SB_FAKE/merged-dns" ]; then cat "$SB_FAKE/merged-dns"; else exit 2; fi ;;
  "install-self "*)
    printf '%s\n' "$*" >> "$SB_FAKE/install-self.log"
    cp "$0" "$2.new" && mv "$2.new" "$2" || exit 1
    case "${3:-}" in --sig=*) cp "${3#--sig=}" "$2.sig" ;; *) rm -f "$2.sig" ;; esac ;;
  *) exit 1 ;;
esac
`

type harness struct {
	priv  ed25519.PrivateKey // the release key, trusted while the test runs
	t     *testing.T
	sb    *setuptest.Sandbox
	deps  setup.Deps
	reply func(p ui.Prompt) ui.Answer // answers needs; nil: none
	ctx   context.Context
	// onEvent sees each event as it comes (to act at a point of the run, not after a delay)
	onEvent func(ui.Event)
}

func newHarness(t *testing.T) *harness {
	sb := setuptest.New(t)
	self := filepath.Join(sb.Dir, "swbctl-self")
	if err := os.WriteFile(self, []byte(fakeSwbctl), 0o755); err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, sb: sb, ctx: context.Background()}
	h.deps = setup.Deps{Env: sb.Env(), Host: selfHost{self}, SelfArch: "amd64", PollEvery: time.Hour}
	// this program is release 0.2.0 (h.run's default), signed by a key of the test's own: the
	// release's swbctl.sig is found for it
	_, h.priv, _ = ed25519.GenerateKey(rand.Reader)
	releasetest.UseKeys(t, h.priv.Public().(ed25519.PublicKey))
	h.deps.Releases = &fakeReleases{sig: func(v string) []byte {
		exe, _ := h.deps.Host.Executable()
		b, _ := os.ReadFile(exe)
		return signedSig(h.priv, v, string(b))
	}}
	return h
}

// selfHost is this computer for the remote paths: only its own file matters there.
type selfHost struct{ path string }

func (s selfHost) Home() string                                    { return "/nonexistent" }
func (s selfHost) ConfigDir() string                               { return "/nonexistent" }
func (s selfHost) Executable() (string, error)                     { return s.path, nil }
func (s selfHost) InstalledVersion(context.Context, string) string { return "" }
func (s selfHost) Systemctl(context.Context, ...string) error      { panic("systemctl here") }
func (s selfHost) Health(context.Context) (string, error)          { panic("health here") }
func (s selfHost) UnitStarted(context.Context) (time.Time, error)  { panic("unit here") }
func (s selfHost) LookPath(string) (string, error)                 { panic("lookpath here") }
func (s selfHost) DockerUsable(context.Context) error              { panic("docker here") }

func (h *harness) run(o setup.Options, sec *setup.Secrets) ([]ui.Event, error) {
	h.t.Helper()
	if o.Version == "" {
		o.Version = "0.2.0"
	}
	events := make(chan ui.Event, 256)
	answers := make(chan ui.Answer, 4)
	var got []ui.Event
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ev := range events {
			got = append(got, ev)
			if h.onEvent != nil {
				h.onEvent(ev)
			}
			if ev.Type == ui.EventNeed {
				a := ui.Answer{ID: ev.Need.ID, None: true}
				if h.reply != nil {
					a = h.reply(*ev.Need)
				}
				if ev.Need.Optional && a.None {
					continue
				}
				answers <- a
			}
		}
	}()
	command := "setup " + o.Mode
	events <- ui.Event{Type: ui.EventHello, Hello: &ui.Hello{Schema: core.SetupSchema, Version: "0.2.0", Command: strings.TrimSpace(command)}}
	ctx := h.ctx
	if _, ok := ctx.Deadline(); !ok { // (a run that hangs ends here, stopped, not in go test's timeout, which runs no cleanup)
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
	}
	err := setup.Run(ctx, o, sec, h.deps, events, answers)
	close(events)
	wg.Wait()
	return got, err
}

// golden compares the stream, as NDJSON, with testdata/protocol/v1/name.ndjson.
func golden(t *testing.T, name string, events []ui.Event) {
	t.Helper()
	var b bytes.Buffer
	r := &jsonui.Renderer{Out: &b}
	ch := make(chan ui.Event, len(events))
	for _, e := range events {
		ch <- e
	}
	close(ch)
	if err := r.Run(context.Background(), ch, make(chan ui.Answer, 8)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("testdata", "protocol", "v1", name+".ndjson")
	if *update {
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	}
	if !bytes.Equal(want, b.Bytes()) {
		t.Fatalf("%s differs from the golden:\n--- got\n%s\n--- want\n%s", name, b.String(), want)
	}
}

func code(err error) int { return ui.Code(err) }

const happyServer = `IFS= read -r pw
echo "@step os run Checking the system"
echo "@step os ok Linux, x86_64"
echo "some apt noise that isn't a progress line"
echo "@step git skip git and curl are there"
echo "@step docker skip Docker is there"
echo "@step docker-access skip me can use Docker"
echo "@step tailscale run Tailscale"
echo "@step tailscale run Sign this computer into your tailnet (a browser tab opens)"
echo "@auth https://evil.example/a/phish"
echo "@auth https://login.tailscale.com/a/1a2b3c4d5e6f"
echo "@step tailscale ok On the tailnet as box"
echo "@step linger ok On"
echo "@step install run Installing Switchboard"
echo "@step install ok Running 0.2.0"
echo "@step publish run Publishing it on your tailnet"
echo "@step publish ok https://box.tail1234.ts.net (tailnet only)"
echo "@result url=https://box.tail1234.ts.net"
echo "@result network=tailscale"
echo "@step tailscale-autoupdate run Keeping Tailscale up to date"
echo "@step tailscale-autoupdate ok On: tailscaled keeps itself up to date"
`

func TestServerOverSSH(t *testing.T) {
	h := newHarness(t)
	h.sb.Scenario(t, happyServer)
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "tailscale"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "server-tailscale", ev)
	// ssh with exactly today's options, the network on the remote command line, nothing else
	log := h.sb.Log("ssh")
	for _, want := range []string{
		"-o BatchMode=yes -o ConnectTimeout=15 -o StrictHostKeyChecking=accept-new -o ServerAliveInterval=15 me@box uname -m && mkdir -p .cache/switchboard-setup && chmod 700 .cache/switchboard-setup && rm -f .cache/switchboard-setup/swbctl.sig .cache/switchboard-setup/run.pid .cache/switchboard-setup/stopped",
		`-o BatchMode=yes -o ConnectTimeout=15 -o StrictHostKeyChecking=accept-new -o ServerAliveInterval=15 me@box w='d=.cache/switchboard-setup; echo $$ > "$d/run.pid"; if [ -e "$d/stopped" ]; then rm -f "$d/run.pid"; exit 143; fi; exec sh "$d/setup-host.sh" "$@"'; if setsid -w true >/dev/null 2>&1; then exec setsid -w sh -c "$w" sh server tailscale; else exec sh -c "$w" sh server tailscale; fi`,
	} {
		if !strings.Contains(log, want+"\n") {
			t.Errorf("ssh wasn't run as %q:\n%s", want, log)
		}
	}
	// the script and this computer's swbctl, as "swbctl"
	if got := h.sb.Read("remote/.cache/switchboard-setup/setup-host.sh"); got != string(setup.Script) {
		t.Errorf("the copied script isn't the embedded one")
	}
	if got := h.sb.Read("remote/.cache/switchboard-setup/swbctl"); got != fakeSwbctl {
		t.Errorf("swbctl wasn't copied: %q", got)
	}
	if !strings.Contains(h.sb.Log("scp"), "-q -o BatchMode=yes -o ConnectTimeout=15 -o StrictHostKeyChecking=accept-new -o ServerAliveInterval=15 ") {
		t.Errorf("scp options: %s", h.sb.Log("scp"))
	}
}

// exit 10: the script needs the sudo password; it is asked for, sent on stdin (never argv)
// and the script runs again in the same process.
func TestSudoAskedThenRerun(t *testing.T) {
	h := newHarness(t)
	h.sb.Scenario(t, `IFS= read -r pw
echo "@step os ok Linux, x86_64"
echo "@step git run git"
if [ -z "$pw" ]; then echo "@need sudo"; exit 10; fi
printf '%s' "$pw" > "$SB_FAKE/got-password"
echo "@step git ok Installed git and curl"
echo "@step install ok Running 0.2.0"
echo "@step publish skip This computer only (127.0.0.1:7777): connect through an SSH tunnel"
echo "@result url=http://127.0.0.1:7777"
echo "@result network=local"
`)
	secret := []byte("hunter2 with spaces")
	var given []byte
	h.reply = func(p ui.Prompt) ui.Answer {
		if p.ID != "sudo" || p.Flag != "--sudo-stdin" || !p.Secret() {
			t.Errorf("unexpected need %+v", p)
		}
		given = append([]byte{}, secret...)
		return ui.Answer{ID: "sudo", Secret: given}
	}
	defer func() {
		if !bytes.Equal(given, make([]byte, len(given))) {
			t.Errorf("the answered password wasn't zeroed when done: %q", given)
		}
	}()
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "local"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "server-sudo", ev)
	if got := h.sb.Read("fake/got-password"); got != string(secret) {
		t.Fatalf("the script got %q on stdin", got)
	}
	if strings.Contains(h.sb.Logs(), "hunter2") {
		t.Fatalf("the password reached a command line:\n%s", h.sb.Logs())
	}
	if n := strings.Count(h.sb.Log("ssh"), "then exec setsid -w sh -c \"$w\" sh "); n != 2 {
		t.Fatalf("the script ran %d times, want 2", n)
	}
}

// with nobody to ask (stdin closed): exit 10, naming --sudo-stdin
func TestSudoWithoutAnswer(t *testing.T) {
	h := newHarness(t)
	h.sb.Scenario(t, "IFS= read -r pw\necho '@step os ok Linux'\necho '@need sudo'\nexit 10\n")
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "tailscale"}, nil)
	if code(err) != ui.ExitNeedsSudo {
		t.Fatalf("exit %d (%v), want 10", code(err), err)
	}
	last := ev[len(ev)-1]
	if last.Type != ui.EventError || !strings.Contains(last.Err.Message, "--sudo-stdin") {
		t.Fatalf("last event %+v", last.Err)
	}
	golden(t, "server-sudo-missing", ev)
}

func TestFailureNamesTheStep(t *testing.T) {
	h := newHarness(t)
	h.sb.Scenario(t, `IFS= read -r pw
echo "@step os ok Linux, x86_64"
echo "@step git skip git and curl are there"
echo "@step docker run Docker"
echo "@step docker fail Docker's installer failed (see: curl -fsSL https://get.docker.com | sudo sh)."
exit 1
`)
	pw := []byte("sudo-pw")
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "tailscale"}, &setup.Secrets{Sudo: pw})
	if code(err) != ui.ExitFailed {
		t.Fatalf("exit %d", code(err))
	}
	if !bytes.Equal(pw, make([]byte, len(pw))) {
		t.Fatalf("the password wasn't zeroed on failure: %q", pw)
	}
	golden(t, "server-fail", ev)
	f := ev[len(ev)-1].Err
	if f.Step != "docker" || !f.Resumable || f.Command != "swbctl setup server me@box --network tailscale" {
		t.Fatalf("failure %+v", f)
	}
}

func TestConnectFails(t *testing.T) {
	h := newHarness(t)
	h.sb.Switch(t, "connect-fail", "ssh: connect to host box port 22: Connection refused\n")
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "tailscale"}, nil)
	if code(err) != ui.ExitFailed {
		t.Fatalf("exit %d", code(err))
	}
	golden(t, "connect-fail", ev)
}

func TestUnsupportedCPUAndBanner(t *testing.T) {
	h := newHarness(t)
	h.sb.Switch(t, "banner", "Welcome to box!\nLast login: yesterday\n")
	h.sb.Switch(t, "arch", "riscv64\n")
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "tailscale"}, nil)
	if code(err) != ui.ExitFailed || !strings.Contains(ev[len(ev)-1].Err.Message, "(riscv64)") {
		t.Fatalf("exit %d %+v", code(err), ev[len(ev)-1].Err)
	}
}

// another CPU and no swbctl for it: --binary is named; a wrong --binary is refused
func TestOtherCPUNeedsBinary(t *testing.T) {
	h := newHarness(t)
	h.sb.Switch(t, "arch", "aarch64\n")
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "tailscale"}, nil)
	if code(err) != ui.ExitFailed || !strings.Contains(ev[len(ev)-1].Err.Message, "--binary") { // (none could be fetched)
		t.Fatalf("exit %d %+v", code(err), ev[len(ev)-1].Err)
	}
	ev, err = h.run(setup.Options{Mode: "server", Target: "me@box", Network: "tailscale", Binary: filepath.Join(h.sb.Dir, "swbctl-self")}, nil)
	if code(err) != ui.ExitUsage || !strings.Contains(ev[len(ev)-1].Err.Message, "isn't a Linux program") {
		t.Fatalf("exit %d %+v", code(err), ev[len(ev)-1].Err)
	}
}

func TestMachine(t *testing.T) {
	h := newHarness(t)
	h.sb.Scenario(t, `IFS= read -r pw; IFS= read -r server; IFS= read -r token; IFS= read -r plain
printf '%s|%s|%s|%s' "$pw" "$server" "$token" "$plain" > "$SB_FAKE/got-stdin"
echo "@step os ok Linux, x86_64"
echo "@step tailscale ok On the tailnet as pool-1"
echo "@step agent run Joining your server"
echo "@step agent ok Connected to $server"
echo "@step tailscale-autoupdate skip Not here (no permission): update it from the tailnet console, or by hand: sudo tailscale update --yes"
`)
	tok := []byte("sbm_secret_token")
	sec := &setup.Secrets{Token: tok}
	ev, err := h.run(setup.Options{Mode: "machine", Target: "pool-1", Network: "tailscale", ServerURL: "https://box.tail1234.ts.net/"}, sec)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "machine", ev)
	if got := h.sb.Read("fake/got-stdin"); got != "|https://box.tail1234.ts.net|sbm_secret_token|" {
		t.Fatalf("stdin %q", got)
	}
	if strings.Contains(h.sb.Logs(), "sbm_") {
		t.Fatalf("the token reached a command line")
	}
	if !bytes.Equal(tok, make([]byte, len(tok))) {
		t.Fatalf("the token wasn't zeroed: %q", tok)
	}
	if _, err := os.Stat(filepath.Join(h.sb.Remote, ".cache/switchboard-setup/swbctl")); err == nil {
		t.Fatalf("a machine gets its binary from its server, not a copy")
	}
}

// Ctrl+C: the SSH child is killed, the stream says where it stopped and that the same
// command continues, exit 130.
func TestCancelKillsTheChild(t *testing.T) {
	h := newHarness(t)
	h.sb.Scenario(t, `IFS= read -r pw
echo "@step os ok Linux, x86_64"
echo "@step docker run Docker"
sleep 30
echo "@step docker ok Installed Docker"
`)
	ctx, cancel := context.WithCancel(context.Background())
	h.ctx = ctx
	h.onEvent = cancelAt("docker", cancel)
	start := time.Now()
	pw := []byte("sudo-pw")
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box", Network: "tailscale"}, &setup.Secrets{Sudo: pw})
	if !bytes.Equal(pw, make([]byte, len(pw))) {
		t.Fatalf("the password wasn't zeroed on cancel: %q", pw)
	}
	if code(err) != ui.ExitInterrupted {
		t.Fatalf("exit %d", code(err))
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("took %v: the child wasn't killed", time.Since(start))
	}
	golden(t, "cancelled", ev)
	f := ev[len(ev)-1].Err
	if f.Step != "docker" || !f.Resumable || !strings.Contains(f.Message, "Stopped at Docker") {
		t.Fatalf("%+v", f)
	}
	pid := strings.TrimSpace(h.sb.Read("fake/ssh.pid"))
	if _, err := os.Stat("/proc/" + pid); err == nil {
		if st, _ := os.ReadFile("/proc/" + pid + "/stat"); !strings.Contains(string(st), ") Z") {
			t.Fatalf("the ssh child %s still runs", pid)
		}
	}
}

// Tailnet Lock with --sign-here: this computer is a signing device and sees the new one held
// back; it checks again and signs; the script goes on.
func TestSignHere(t *testing.T) {
	h := newHarness(t)
	nk := "nodekey:" + strings.Repeat("ab", 32)
	tl := "tlpub:" + strings.Repeat("cd", 32)
	h.sb.WriteBin(t, "tailscale", setuptest.FakeTailscale(nk))
	h.sb.Switch(t, "signing-device", "")
	h.sb.Switch(t, "peer", "box")
	h.sb.Scenario(t, `IFS= read -r pw
echo "@step os ok Linux, x86_64"
echo "@step tailscale run Tailnet Lock is on: waiting for one of your signing devices to sign this computer"
echo "@sign `+nk+` `+tl+`"
echo "@sign `+nk+` `+tl+`"
i=0; while [ ! -f "$SB_FAKE/signed" ]; do sleep 0.05; i=$((i+1)); [ $i -gt 400 ] && { echo "@step tailscale fail not signed"; exit 1; }; done
sleep 0.5
echo "@step tailscale ok On the tailnet as box"
echo "@step agent ok Connected"
`)
	ev, err := h.run(setup.Options{Mode: "machine", Target: "box", Network: "tailscale", ServerURL: "https://sb.example.com", SignHere: true}, &setup.Secrets{Token: []byte("sbm_x")})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(h.sb.Read("fake/signed")); got != nk+" "+tl {
		t.Fatalf("signed %q", got)
	}
	var sawPeer, sawSigning, cleared bool
	for _, e := range ev {
		if e.Type == ui.EventSign {
			sawPeer = sawPeer || (e.Sign.Peer == "box (100.64.0.7)" && e.Sign.CanSignHere)
			sawSigning = sawSigning || e.Sign.Signing
			cleared = e.Sign.NodeKey == ""
		}
		if e.Type == ui.EventNeed && e.Need.ID == "sign" {
			t.Fatalf("--sign-here given, but it asked")
		}
	}
	if !sawPeer || !sawSigning || !cleared {
		t.Fatalf("peer %v signing %v cleared %v", sawPeer, sawSigning, cleared)
	}
	// the status was checked again just before signing
	if n := strings.Count(h.sb.Log("tailscale"), "lock status --json"); n < 2 {
		t.Fatalf("lock status asked %d times", n)
	}
}

// Asked rather than told: without --sign-here the engine asks (an optional need); a "no"
// leaves it waiting for another device; the device behind the key changes before the click:
// nothing is signed.
func TestSignAskedAndRefusedWhenTheDeviceChanges(t *testing.T) {
	h := newHarness(t)
	nk := "nodekey:" + strings.Repeat("ab", 32)
	h.sb.WriteBin(t, "tailscale", setuptest.FakeTailscale(nk))
	h.sb.Switch(t, "signing-device", "")
	h.sb.Switch(t, "peer", "box")
	h.sb.Scenario(t, `IFS= read -r pw
echo "@step tailscale run Tailnet Lock is on"
echo "@sign `+nk+`"
i=0; while [ ! -f "$SB_FAKE/give-up" ]; do sleep 0.05; i=$((i+1)); [ $i -gt 400 ] && break; done
echo "@step tailscale fail This computer wasn't signed within 30 minutes."
exit 1
`)
	h.reply = func(p ui.Prompt) ui.Answer {
		if p.ID == "sign" {
			if !p.Optional || p.Flag != "--sign-here" || !strings.Contains(p.Title, "box (100.64.0.7)") {
				t.Errorf("sign prompt %+v", p)
			}
			// another device behind that key by the time of the answer
			h.sb.Switch(t, "peer", "other")
			return ui.Answer{ID: "sign", Value: "yes"}
		}
		return ui.Answer{ID: p.ID, None: true}
	}
	h.onEvent = func(e ui.Event) { // (once the refusal is out, the script gives up waiting)
		if e.Type == ui.EventSign && strings.Contains(e.Sign.Error, "no longer sees") {
			h.sb.Switch(t, "give-up", "")
		}
	}
	ev, err := h.run(setup.Options{Mode: "machine", Target: "box", Network: "tailscale", ServerURL: "https://sb.example.com"}, &setup.Secrets{Token: []byte("sbm_x")})
	if code(err) != ui.ExitFailed {
		t.Fatalf("exit %d", code(err))
	}
	if h.sb.Read("fake/signed") != "" {
		t.Fatalf("signed another device")
	}
	refused := false
	for _, e := range ev {
		if e.Type == ui.EventSign && strings.Contains(e.Sign.Error, "no longer sees box (100.64.0.7)") {
			refused = true
		}
	}
	if !refused {
		t.Fatalf("no refusal in the stream")
	}
	golden(t, "machine-sign", ev)
}

// Asked on the way (no flags but the target): the network as a choice with its options and
// default, then the summary to confirm.
func TestServerAsked(t *testing.T) {
	h := newHarness(t)
	h.sb.Switch(t, "nopasswd", "")
	h.sb.InstallDocker(t)
	h.reply = func(p ui.Prompt) ui.Answer {
		switch p.ID {
		case setup.PromptNetwork:
			return ui.Answer{ID: p.ID, Value: "local"}
		case setup.PromptConfirm:
			return ui.Answer{ID: p.ID, Value: "yes"}
		}
		return ui.Answer{ID: p.ID, None: true}
	}
	ev, err := h.run(setup.Options{Mode: "server", Target: "me@box"}, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	golden(t, "server-asked", ev)
}

// Every prompt the engine can emit names a flag, and with that flag (and no terminal) the
// prompt isn't asked.
func TestEveryPromptHasAFlag(t *testing.T) {
	args := map[string]func(*setup.Options, *setup.Secrets){
		"where":   func(o *setup.Options, _ *setup.Secrets) { o.Mode = "server"; o.Target = "me@box"; o.Network = "local" },
		"target":  func(o *setup.Options, _ *setup.Secrets) { o.Target = "me@box" },
		"network": func(o *setup.Options, _ *setup.Secrets) { o.Network = "tailscale" },
		"login-server": func(o *setup.Options, _ *setup.Secrets) {
			o.Network = "headscale"
			o.LoginServer = "https://hs.example.com"
		},
		"iface":   func(o *setup.Options, _ *setup.Secrets) { o.Network = "mesh"; o.Iface = "wg0" },
		"cidr":    func(o *setup.Options, _ *setup.Secrets) { o.Network = "mesh"; o.Iface = "wg0"; o.CIDR = "10.8.0.0/24" },
		"server":  func(o *setup.Options, _ *setup.Secrets) { o.ServerURL = "https://box.tail1234.ts.net" },
		"token":   func(_ *setup.Options, s *setup.Secrets) { s.Token = []byte("sbm_x") },
		"confirm": func(o *setup.Options, _ *setup.Secrets) { o.Yes = true },
		"sudo":    func(_ *setup.Options, s *setup.Secrets) { s.Sudo = []byte("pw") },
		"sign":    func(o *setup.Options, _ *setup.Secrets) { o.SignHere = true },
	}
	for _, p := range setup.AllPrompts() {
		if p.Flag == "" || p.Missing == "" {
			t.Errorf("prompt %s: flag %q, missing %q", p.ID, p.Flag, p.Missing)
		}
		if _, ok := args[p.ID]; !ok {
			t.Errorf("prompt %s: no flag in this test's table", p.ID)
		}
	}
	// each prompt, reached with nothing given, then given its flag: no need is left for it
	cases := []struct {
		id   string
		base setup.Options
		sec  setup.Secrets
	}{
		{"where", setup.Options{}, setup.Secrets{}},
		{"target", setup.Options{Mode: "machine"}, setup.Secrets{}},
		{"network", setup.Options{Mode: "server", Target: "me@box"}, setup.Secrets{}},
		{"login-server", setup.Options{Mode: "server", Target: "me@box", Network: "headscale"}, setup.Secrets{}},
		{"iface", setup.Options{Mode: "server", Target: "me@box", Network: "mesh"}, setup.Secrets{}},
		{"server", setup.Options{Mode: "machine", Target: "box", Network: "tailscale"}, setup.Secrets{}},
		{"token", setup.Options{Mode: "machine", Target: "box", Network: "tailscale", ServerURL: "https://sb.example.com"}, setup.Secrets{}},
	}
	for _, c := range cases {
		t.Run(c.id, func(t *testing.T) {
			h := newHarness(t)
			h.sb.Scenario(t, "IFS= read -r pw\necho '@step os ok Linux'\n")
			o, s := c.base, c.sec
			ev, err := h.run(o, &s)
			if code(err) != ui.ExitUsage {
				t.Fatalf("without its flag: exit %d", code(err))
			}
			if last := ev[len(ev)-1]; last.Type != ui.EventError || !strings.Contains(last.Err.Message, "no terminal to ask on: pass") {
				t.Fatalf("%+v", last.Err)
			}
			o, s = c.base, c.sec
			args[c.id](&o, &s)
			ev, _ = h.run(o, &s)
			for _, e := range ev {
				if e.Type == ui.EventNeed && e.Need.ID == c.id {
					t.Fatalf("asked %s although %s was given", c.id, e.Need.Flag)
				}
			}
		})
	}
}

// The checks before anything runs: the same expressions as the desktop's.
func TestRefusedBeforeAnythingRuns(t *testing.T) {
	for _, o := range []setup.Options{
		{Mode: "server", Target: "-oProxyCommand=id", Network: "tailscale"},
		{Mode: "server", Target: "me@box;id", Network: "tailscale"},
		{Mode: "server", Target: "me@box", Network: "mesh", Iface: "wg0;id"},
		{Mode: "server", Target: "me@box", Network: "headscale", LoginServer: "http://hs.example.com"},
		{Mode: "server", Target: "me@box", Network: "wireguard"},
		{Mode: "machine", Target: "box", Network: "local"},
		{Mode: "machine", Here: true},
		{Mode: "server", Here: true, Target: "me@box"},
	} {
		h := newHarness(t)
		_, err := h.run(o, nil)
		if code(err) != ui.ExitUsage {
			t.Errorf("%+v: exit %d", o, code(err))
		}
		if h.sb.Log("ssh") != "" {
			t.Errorf("%+v: ssh ran", o)
		}
	}
}

// The server's address answered with plain_ok (the app's secrets line): the script is told
// plain http to the mesh address is allowed.
func TestServerAnswerWithPlainOK(t *testing.T) {
	h := newHarness(t)
	h.sb.Scenario(t, `IFS= read -r pw; IFS= read -r server; IFS= read -r token; IFS= read -r plain
printf '%s|%s' "$server" "$plain" > "$SB_FAKE/got-stdin"
echo "@step agent ok Connected"
`)
	h.reply = func(p ui.Prompt) ui.Answer {
		if p.ID == "server" {
			return ui.Answer{ID: "server", Value: "http://10.8.0.1:7777", PlainOK: true}
		}
		if p.ID == "confirm" {
			return ui.Answer{ID: "confirm", Value: "yes"}
		}
		return ui.Answer{ID: p.ID, None: true}
	}
	if _, err := h.run(setup.Options{Mode: "machine", Target: "pool-1", Network: "none"}, &setup.Secrets{Token: []byte("sbm_x")}); err != nil {
		t.Fatal(err)
	}
	if got := h.sb.Read("fake/got-stdin"); got != "http://10.8.0.1:7777|1" {
		t.Fatalf("stdin %q", got)
	}
}

// cancelAt cancels the run once step id is running.
func cancelAt(id string, cancel context.CancelFunc) func(ui.Event) {
	return func(e ui.Event) {
		if e.Type == ui.EventStep && e.Step.ID == id && e.Step.State == ui.StateRun {
			cancel()
		}
	}
}
