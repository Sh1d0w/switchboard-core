package setup_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

const (
	poolServer = "https://box.tail1234.ts.net"
	installed  = "#!/bin/sh\necho 0.2.0\n" // the server's swbctl
)

var token1, token2 = "sbm_" + strings.Repeat("1", 64), "sbm_" + strings.Repeat("2", 64)

// newMachine is a harness for a machine of poolServer: its installer is the real one.
func newMachine(t *testing.T) *harness {
	h := newHarness(t)
	h.sb.InstallDocker(t)
	h.sb.Switch(t, "nopasswd", "")
	inst, err := os.ReadFile("../api/assets/install-machine.sh")
	if err != nil {
		t.Fatal(err)
	}
	h.sb.Switch(t, "serve/install-machine.sh", string(inst))
	h.sb.Switch(t, "serve/swbctl", installed)
	h.sb.WriteBin(t, "sleep", "#!/bin/sh\nexit 0\n") // (nothing here waits for time to pass)
	return h
}

func (h *harness) joinOverSSH() ([]ui.Event, error) {
	return h.run(setup.Options{Mode: "machine", Target: "pool-1", Network: "none", ServerURL: poolServer}, &setup.Secrets{Token: []byte(token1)})
}

func lastErr(ev []ui.Event) string {
	if e := ev[len(ev)-1].Err; e != nil {
		return e.Step + ": " + e.Message
	}
	return ""
}

func TestScriptMachineArm64(t *testing.T) {
	h := newMachine(t)
	h.sb.Switch(t, "arch", "aarch64\n")
	h.sb.Switch(t, "arch-name", "aarch64\n")
	if _, err := h.joinOverSSH(); err != nil {
		t.Fatalf("%v\n%s", err, h.sb.Logs())
	}
	if !strings.Contains(h.sb.Log("curl"), "/machine/v1/binary?arch=arm64 ") {
		t.Errorf("curl:\n%s", h.sb.Log("curl"))
	}
}

// A user whose own systemd isn't up yet ("Failed to connect to user scope bus"): the setup
// starts it before the machine's service needs it.
func TestScriptMachineStartsTheUsersSystemd(t *testing.T) {
	h := newMachine(t)
	h.sb.Switch(t, "no-user-systemd", "")
	if ev, err := h.joinOverSSH(); err != nil {
		t.Fatalf("%v %s\n%s", err, lastErr(ev), h.sb.Logs())
	}
	log := h.sb.Log("systemctl")
	if i, j := strings.Index(log, "start user@"), strings.Index(log, "--user enable switchboard-machine"); i < 0 || j < i {
		t.Errorf("systemctl:\n%s", log)
	}
}

// Another user's runtime folder (su without the dash) is never used.
func TestScriptIgnoresAnotherUsersRuntimeFolder(t *testing.T) {
	h := newMachine(t)
	p, err := exec.LookPath("stat")
	if err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	h.sb.WriteBin(t, "stat", "#!/bin/sh\ncase \"$1 $2 $3\" in \"-c %u \"*) echo 4242; exit 0 ;; esac\nexec "+real+" \"$@\"\n")
	h.sb.WriteBin(t, "systemctl", "#!/bin/sh\ncase \"$*\" in \"--user show-environment\") echo \"$XDG_RUNTIME_DIR ${DBUS_SESSION_BUS_ADDRESS-unset}\" >> \"$SB_FAKE/runtime.log\"; exit 1 ;; esac\n")
	h.sb.Set("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/user/0/bus")
	h.deps.Env = h.sb.Env()
	if ev, err := h.joinOverSSH(); err == nil || !strings.Contains(lastErr(ev), "linger: me's own systemd doesn't answer") {
		t.Fatalf("%v %s", err, lastErr(ev))
	}
	if first, _, _ := strings.Cut(h.sb.Log("runtime"), "\n"); !strings.HasPrefix(first, "/run/user/") || !strings.HasSuffix(first, " unset") {
		t.Errorf("systemctl --user ran with %q", first)
	}
}

// A Debian whose user has no message bus yet (the chats' VMs start over it): it is installed and
// started, with nothing left to restart.
func TestScriptUserBus(t *testing.T) {
	h := newMachine(t)
	if err := os.Remove(filepath.Join(h.sb.Dir, "run-remote/bus")); err != nil {
		t.Fatal(err)
	}
	h.sb.WriteBin(t, "apt-get", "#!/bin/sh\necho \"$*\" >> \"$SB_FAKE/apt-get.log\"\n")
	h.sb.WriteBin(t, "dpkg-query", "#!/bin/sh\nexit 1\n")
	h.sb.WriteBin(t, "dpkg", "#!/bin/sh\nexit 0\n")
	if ev, err := h.joinOverSSH(); err != nil {
		t.Fatalf("%v %s\n%s", err, lastErr(ev), h.sb.Logs())
	}
	if !strings.Contains(h.sb.Log("apt-get"), "install -y -qq dbus-user-session\n") || !strings.Contains(h.sb.Log("systemctl"), "--user start dbus.socket\n") {
		t.Errorf("apt-get:\n%s\nsystemctl:\n%s", h.sb.Log("apt-get"), h.sb.Log("systemctl"))
	}
}

// dhcpcd hands over DNS servers per protocol, systemd-resolved keeps the last list of an
// interface: a router advert without any must leave the ones DHCP gave.
func TestDhcpcdHookKeepsEveryProtocolsServers(t *testing.T) {
	src, err := os.ReadFile("setup-host.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, hook, ok := strings.Cut(string(src), "dhcpcd-hook\" <<'EOF'\n")
	hook, _, ok2 := strings.Cut(hook, "\nEOF\n")
	if !ok || !ok2 {
		t.Fatal("no hook in setup-host.sh")
	}
	d := t.TempDir()
	for name, body := range map[string]string{
		"hook":       hook + "\n",
		"resolvectl": "#!/bin/sh\necho \"$1 $2 $([ \"$1\" = -d ] || tr '\\n' ' ')\" >> \"" + d + "/calls\"\n",
		"run": `PATH="` + d + `:$PATH" SB_RESOLVCONF_DIR="` + d + `/state"
. "` + d + `/hook"
"$resolvconf" -d ens3.ra
echo "nameserver 10.0.0.1" | "$resolvconf" -a ens3.dhcp
"$resolvconf" -d ens3.ra
echo "nameserver fd00::1" | "$resolvconf" -a ens3.ra
"$resolvconf" -d ens3.dhcp
`} {
		if err := os.WriteFile(filepath.Join(d, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("resolvectl", filepath.Join(d, "resolvconf")); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", filepath.Join(d, "run")).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got, _ := os.ReadFile(filepath.Join(d, "calls"))
	const want = "-d ens3 \n-a ens3 nameserver 10.0.0.1 \n-a ens3 nameserver 10.0.0.1 \n-a ens3 nameserver 10.0.0.1 nameserver fd00::1 \n-a ens3 nameserver fd00::1 \n"
	if string(got) != want {
		t.Errorf("resolvconf got:\n%swant:\n%s", got, want)
	}
}

func TestScriptMachineNeverOnline(t *testing.T) {
	h := newMachine(t)
	h.sb.Switch(t, "offline", "")
	if ev, err := h.joinOverSSH(); code(err) != ui.ExitFailed || !strings.Contains(lastErr(ev), "agent: ") || !strings.Contains(lastErr(ev), "didn't take this machine") {
		t.Fatalf("%v %s", err, lastErr(ev))
	}
}

// A local run that is stopped cleans up after itself, as one over SSH does.
func TestLocalStopIsASignalTheScriptSees(t *testing.T) {
	l := &setup.Local{Home: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := l.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(l.Home, "cleaned")
	script := "trap ': >" + mark + "; exit 143' TERM\nsleep 60 &\necho started\nwait\n"
	if err := os.WriteFile(filepath.Join(l.Home, setup.RemoteDir, "setup-host.sh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	lines, done := make(chan string), make(chan error, 1)
	go func() { _, _, err := l.Run(ctx, nil, nil, lines); done <- err }()
	<-lines
	cancel()
	for range lines {
	}
	if err := <-done; err != context.Canceled {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(mark); err != nil {
		t.Error("the script was killed before it could clean up")
	}
}

// Run again from a login that has the docker group, while the user's systemd started without it.
func TestScriptServiceThroughSg(t *testing.T) {
	h := newMachine(t)
	h.sb.Switch(t, "manager-no-docker", "")
	if ev, err := h.joinOverSSH(); err != nil {
		t.Fatalf("%v %s\n%s", err, lastErr(ev), h.sb.Logs())
	}
	if os.Getuid() != 0 && !strings.Contains(h.sb.Read("remote/.config/systemd/user/switchboard-machine.service"), "/sg docker -c 'exec ") {
		t.Errorf("unit:\n%s", h.sb.Read("remote/.config/systemd/user/switchboard-machine.service"))
	}
}

func TestScriptMachineDockerForAgents(t *testing.T) {
	const missing = "fix no KVM access"
	for _, c := range []struct {
		name         string
		check, after string // what the check says, and once the setup of KVM ran
		setupFails   bool
		want, result string
		next         string // the closing words' extra step
		ran          bool
	}{
		{name: "no KVM", check: "none no KVM: no /dev/kvm (x)", want: "skip Not here: no KVM: no /dev/kvm (x)", result: "none", next: "without Docker for agents: no KVM: no /dev/kvm (x). Once"},
		{name: "there already", check: "ready", want: "ok Ready", result: "ready"},
		{name: "installed", check: missing, after: "ready", want: "ok Ready", result: "ready", ran: true},
		{name: "installed, but only the group helps", check: missing, want: "skip Installed, and it counts once this computer restarts (no KVM access)", result: "restart", next: "Restart that computer", ran: true},
		{name: "installed, and the service stops", check: missing, after: "ready; touch \"$SB_FAKE/offline\" \"$SB_FAKE/service-failed\"; echo ready", want: "skip Installed, but the machine isn't back online yet", result: "offline", ran: true},
		{name: "it can't be installed", check: missing, setupFails: true, want: "skip Not ready: no package virtiofsd", result: "none", next: "without Docker for agents: no package virtiofsd. Once", ran: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newMachine(t)
			h.sb.Switch(t, "kvm-check", c.check+"\n")
			setup := ""
			if c.setupFails {
				setup = "echo 'error: no package virtiofsd' >&2; exit 1"
			} else if c.after != "" {
				setup = "echo " + c.after + " > \"$SB_FAKE/kvm-check\""
			}
			h.sb.Switch(t, "serve/swbctl", "#!/bin/sh\ncase \"$1 $2 $3\" in \"machine setup --limits\") echo \"$*\" >> \"$SB_FAKE/limits.log\"; echo 'error: no cgroup v2' >&2; exit 1 ;; \"machine setup --kvm\") echo \"$*\" >> \"$SB_FAKE/kvm-setup.log\"; "+setup+" ;; version*) echo 0.2.0 ;; esac\n")
			ev, err := h.joinOverSSH()
			if err != nil { // (the machine is in the pool whatever becomes of this)
				t.Fatalf("%v %s\n%s", err, lastErr(ev), h.sb.Logs())
			}
			if got := stepTexts(ev)["kvm"]; !strings.HasPrefix(got, c.want) {
				t.Errorf("kvm: %q, want %q", got, c.want)
			}
			if ran := h.sb.Log("kvm-setup") == "machine setup --kvm --user me\n"; ran != c.ran {
				t.Errorf("setup --kvm: %q", h.sb.Log("kvm-setup"))
			}
			if ran := h.sb.Log("limits"); ran != "machine setup --limits\n" { // (and its failure, above, stops nothing)
				t.Errorf("setup --limits: %q", ran)
			}
			if strings.Contains(h.sb.Log("systemctl"), "restart user@") {
				t.Error("restarted everything the user runs")
			}
			for _, e := range ev {
				if e.Type == ui.EventResult {
					if got := e.Result.Values["docker"]; got != c.result {
						t.Errorf("docker=%q, want %q", got, c.result)
					}
					if n := e.Result.Next; (len(n) > 1) != (c.next != "") || !strings.Contains(n[len(n)-1].Title, c.next) {
						t.Errorf("next: %+v", n)
					}
				}
			}
		})
	}
}

// Automatic updates that take apt's lock just as the VM packages install: tried again.
func TestScriptDockerForAgentsAptLocked(t *testing.T) {
	h := newMachine(t)
	h.sb.Switch(t, "kvm-check", "fix no KVM access\n")
	h.sb.Switch(t, "serve/swbctl", `#!/bin/sh
case "$1 $2 $3" in
"machine setup --kvm")
  echo "$*" >> "$SB_FAKE/kvm-setup.log"
  [ "$(wc -l < "$SB_FAKE/kvm-setup.log")" -gt 1 ] || { echo "error: apt-get update: exit status 100: E: Could not get lock /var/lib/apt/lists/lock" >&2; exit 1; }
  echo ready > "$SB_FAKE/kvm-check" ;;
version*) echo 0.2.0 ;;
esac
`)
	ev, err := h.joinOverSSH()
	if got := stepTexts(ev)["kvm"]; err != nil || got != "ok Ready" {
		t.Fatalf("%v, kvm: %q\n%s", err, got, h.sb.Logs())
	}
}

// ---- this computer: setup machine --here ----

type homeHost struct {
	selfHost
	home string
}

func (h homeHost) Home() string      { return h.home }
func (h homeHost) ConfigDir() string { return filepath.Join(h.home, ".config") }

func newHereMachine(t *testing.T) *harness {
	h := newMachine(t)
	h.deps.Host = homeHost{h.deps.Host.(selfHost), h.sb.Home}
	h.reply = func(p ui.Prompt) ui.Answer { return ui.Answer{ID: p.ID, None: true} }
	return h
}

func (h *harness) joinHere(token string) ([]ui.Event, error) {
	return h.run(setup.Options{Mode: "machine", Here: true, Network: "none", ServerURL: poolServer}, &setup.Secrets{Token: []byte(token)})
}

func (h *harness) conf(name string) string {
	return h.sb.Read("home/.config/switchboard-machine/" + name)
}

// answerToken answers the token's prompt, once per token.
func (h *harness) answerToken(tokens ...string) *int {
	n := new(int)
	h.reply = func(p ui.Prompt) ui.Answer {
		if p.ID != setup.PromptToken || *n >= len(tokens) {
			return ui.Answer{ID: p.ID, None: true}
		}
		*n++
		return ui.Answer{ID: p.ID, Secret: []byte(tokens[*n-1])}
	}
	return n
}

// One run joins this computer; the token is asked for once, even when that run stops on the
// way: the next continues with it, and nothing of it is left behind once the machine joined.
func TestMachineHereContinues(t *testing.T) {
	h := newHereMachine(t)
	asked := h.answerToken(" " + token1[:30] + "\n" + token1[30:]) // (as a terminal wraps it)
	h.sb.Switch(t, "offline", "")
	h.sb.Switch(t, "serve/swbctl", "") // (stops before the installer kept the token itself)
	os.Remove(filepath.Join(h.sb.Fake, "serve/swbctl"))
	ev, err := h.joinHere("")
	if code(err) != ui.ExitFailed || *asked != 1 {
		t.Fatalf("%v, asked %d times: %s", err, *asked, lastErr(ev))
	}
	if e := ev[len(ev)-1].Err; !e.Resumable || e.Command != "" {
		t.Errorf("a stopped run: %+v", e)
	}
	if h.conf("token.setup") != poolServer+"\n"+token1+"\n" {
		t.Fatalf("not kept: %q", h.conf("token.setup"))
	}
	if st, err := os.Stat(filepath.Join(h.sb.Home, ".config/switchboard-machine/token.setup")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", st, err)
	}
	os.Remove(filepath.Join(h.sb.Fake, "offline"))
	h.sb.Switch(t, "serve/swbctl", installed)
	if ev, err = h.joinHere(""); err != nil || *asked != 1 {
		t.Fatalf("%v, asked %d times: %s\n%s", err, *asked, lastErr(ev), h.sb.Logs())
	}
	if h.conf("token.setup") != "" || h.conf("token") != token1+"\n" {
		t.Errorf("token.setup %q, token %q", h.conf("token.setup"), h.conf("token"))
	}
	// the machine rotated its token since: a third run asks for none and leaves that one
	if err := os.WriteFile(filepath.Join(h.sb.Home, ".config/switchboard-machine/token"), []byte(token2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ev, err = h.joinHere(""); err != nil || *asked != 1 || h.conf("token") != token2+"\n" {
		t.Fatalf("%v, asked %d times, token %q: %s", err, *asked, h.conf("token"), lastErr(ev))
	}
	if strings.Contains(h.sb.Logs(), token1) || strings.Contains(h.sb.Logs(), token2) {
		t.Error("a token reached a command line")
	}
}

// A kept token the server refuses (the machine was removed and added again) is asked for again
// in the same run.
func TestMachineHereAsksAgainForARefusedToken(t *testing.T) {
	h := newHereMachine(t)
	if ev, err := h.joinHere(token1); err != nil {
		t.Fatalf("%v %s\n%s", err, lastErr(ev), h.sb.Logs())
	}
	h.sb.Switch(t, "refused", token1)
	asked := h.answerToken("not a token", token2)
	if ev, err := h.joinHere(""); err != nil || *asked != 2 || h.conf("token") != token2+"\n" {
		t.Fatalf("%v, asked %d times, token %q: %s", err, *asked, h.conf("token"), lastErr(ev))
	}
	// with nobody to ask
	h.sb.Switch(t, "refused", token2)
	h.answerToken()
	if _, err := h.joinHere(""); err == nil {
		t.Fatal("joined with a refused token")
	}
}

// Over SSH the token is the caller's: a refused one ends the setup, saying so.
func TestScriptMachineRefusedToken(t *testing.T) {
	h := newMachine(t)
	h.sb.Switch(t, "refused", token1)
	if ev, err := h.joinOverSSH(); code(err) != ui.ExitFailed || !strings.Contains(lastErr(ev), "agent: The server refuses this machine token") {
		t.Fatalf("%v %s", err, lastErr(ev))
	}
}

// ---- sudo ----

func TestScriptChecksSudoFirst(t *testing.T) {
	h := newMachine(t)
	os.Remove(filepath.Join(h.sb.Fake, "nopasswd"))
	h.sb.Switch(t, "password", "right")
	asked := 0
	h.reply = func(p ui.Prompt) ui.Answer {
		if p.ID != setup.PromptSudo {
			return ui.Answer{ID: p.ID, None: true}
		}
		asked++
		if said := strings.Contains(p.Help, "didn't take that password"); said != (asked > 1) {
			t.Errorf("prompt %d: %s", asked, p.Help)
		}
		return ui.Answer{ID: p.ID, Secret: []byte([]string{"wrong", "right"}[asked-1])}
	}
	if ev, err := h.joinOverSSH(); err != nil || asked != 2 {
		t.Fatalf("%v, asked %d times: %s\n%s", err, asked, lastErr(ev), h.sb.Logs())
	}

	h = newMachine(t)
	h.sb.WriteBin(t, "sudo", "#!/bin/sh\n[ \"$1\" != -n ] || exit 1\necho 'me is not in the sudoers file.' >&2\nexit 1\n")
	if ev, err := h.run(setup.Options{Mode: "machine", Target: "pool-1", Network: "none", ServerURL: poolServer}, &setup.Secrets{Token: []byte(token1), Sudo: []byte("right")}); err == nil || !strings.Contains(lastErr(ev), "os: me may not use sudo. Run this") {
		t.Fatalf("not a sudoer: %v %s", err, lastErr(ev))
	}

	h = newMachine(t)
	h.sb.Remove("sudo")
	if ev, err := h.joinOverSSH(); err == nil || !strings.Contains(lastErr(ev), "sudo isn't installed. Run this") {
		t.Fatalf("no sudo: %v %s", err, lastErr(ev))
	}
}

func TestScriptWrongSudoPasswords(t *testing.T) {
	h := newMachine(t)
	os.Remove(filepath.Join(h.sb.Fake, "nopasswd"))
	h.sb.Switch(t, "password", "right")
	h.reply = func(p ui.Prompt) ui.Answer { return ui.Answer{ID: p.ID, Secret: []byte("wrong")} }
	if ev, err := h.joinOverSSH(); code(err) != ui.ExitFailed || !strings.Contains(lastErr(ev), "os: sudo didn't take the password") {
		t.Fatalf("%v %s", err, lastErr(ev))
	}
}

func TestMachineHereSudoWithoutATerminal(t *testing.T) {
	h := newHereMachine(t)
	os.Remove(filepath.Join(h.sb.Fake, "nopasswd"))
	h.sb.Switch(t, "password", "right")
	if ev, err := h.joinHere(token1); code(err) != ui.ExitNeedsSudo || strings.Contains(lastErr(ev), "--sudo-stdin") || !strings.Contains(lastErr(ev), "run the command in a terminal") {
		t.Fatalf("%v %s", err, lastErr(ev))
	}
}

// A second setup on this computer, while the first waits for an answer, is refused and leaves the
// first's files alone; the first then goes on.
func TestMachineHereTwice(t *testing.T) {
	h := newHereMachine(t)
	os.Remove(filepath.Join(h.sb.Fake, "nopasswd"))
	h.sb.Switch(t, "password", "right")
	second := newHereMachine(t)
	second.sb, second.deps = h.sb, h.deps
	h.reply = func(p ui.Prompt) ui.Answer {
		if ev, err := second.joinHere(token1); code(err) != ui.ExitFailed || !strings.Contains(lastErr(ev), "Another setup is running on this computer") {
			t.Errorf("the second: %v %s", err, lastErr(ev))
		}
		return ui.Answer{ID: p.ID, Secret: []byte("right")}
	}
	if ev, err := h.joinHere(token1); err != nil {
		t.Fatalf("the first: %v %s\n%s", err, lastErr(ev), h.sb.Logs())
	}
}

// ---- apt ----

// While the computer's own updates hold apt's locks the setup waits, saying so once, and an
// installer that met one after all is run again.
func TestScriptWaitsForApt(t *testing.T) {
	h := newMachine(t)
	h.sb.Remove("docker")
	h.sb.Remove("pacman")
	h.sb.WriteBin(t, "apt-get", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$SB_FAKE/apt.log\"\n")
	lock := filepath.Join(h.sb.Dir, "var-lib/dpkg/lock-frontend")
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ino, err := exec.Command("stat", "-c", "%i", lock).Output()
	if err != nil {
		t.Fatal(err)
	}
	locks := filepath.Join(h.sb.Dir, "locks")
	if err := os.WriteFile(locks, []byte("1: POSIX  ADVISORY  WRITE 812 08:01:"+strings.TrimSpace(string(ino))+" 0 EOF\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// the third look finds it free
	h.sb.WriteBin(t, "sleep", "#!/bin/sh\necho x >> \"$SB_FAKE/sleep.log\"\n[ \"$(wc -l < \"$SB_FAKE/sleep.log\")\" -lt 2 ] || : > "+locks+"\n")
	h.sb.Switch(t, "serve/get-docker.sh", `#!/bin/sh
echo "$(cat "$APT_CONFIG")" >> "$SB_FAKE/get-docker.log"
[ "$(wc -l < "$SB_FAKE/get-docker.log")" -gt 1 ] || { echo "E: Could not get lock /var/lib/dpkg/lock-frontend"; exit 100; }
cp "$SB_FAKE/docker-bin" "$SB_FAKE_BIN/docker" && chmod 755 "$SB_FAKE_BIN/docker"
`)
	ev, err := h.joinOverSSH()
	if err != nil {
		t.Fatalf("%v %s\n%s", err, lastErr(ev), h.sb.Logs())
	}
	said := 0
	for _, e := range ev {
		if e.Type == ui.EventStep && strings.Contains(e.Step.Text, "automatic updates") {
			said++
		}
	}
	if said != 1 {
		t.Errorf("said %d times that it waits", said)
	}
	if got := h.sb.Read("fake/get-docker.log"); got != strings.Repeat("DPkg::Lock::Timeout \"300\";\n", 2) {
		t.Errorf("Docker's installer ran with %q", got)
	}
}

// ---- DNS ----

// The move to systemd-resolved that runs out of time in the middle of the install is undone:
// the package, the file, and Tailscale running again.
func TestScriptDNSMoveOutOfTimeIsUndone(t *testing.T) {
	h := newHarness(t)
	for name, body := range map[string]string{
		"pgrep": "[ \"$*\" = \"-x dhcpcd\" ]",
		// (as systemd does when RuntimeMaxSec is over: TERM to the whole unit)
		"apt-get": `echo "$*" >> "$SB_FAKE/apt.log"
case " $* " in *" --download-only "*) ;; *" install "*) kill -TERM "$PPID" ;; esac`,
		"dpkg":   `echo "$*" >> "$SB_FAKE/dpkg.log"`,
		"getent": "exit 0",
		"systemd-run": `echo "$*" >> "$SB_FAKE/systemd-run.log"
while [ "$1" != sh ]; do shift; done
exec "$@"`,
	} {
		h.sb.WriteBin(t, name, "#!/bin/sh\n"+body+"\n")
	}
	h.sb.Switch(t, "nopasswd", "")
	h.sb.Switch(t, "unit-tailscaled", "")
	const dns = "nameserver 192.168.64.1\n"
	for p, body := range map[string]string{"etc/resolv.conf": dns, "run/x": ""} {
		f := filepath.Join(h.sb.Dir, p)
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(filepath.Join(h.sb.Bin, "sh"), "setup-host.sh", "dns")
	cmd.Env = h.sb.Env()
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "@step dns fail DNS left as it is") || !strings.Contains(string(out), "it took too long") {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := h.sb.Read("etc/resolv.conf"); got != dns {
		t.Errorf("resolv.conf: %q", got)
	}
	if !strings.Contains(h.sb.Log("systemd-run"), "RuntimeMaxSec=600") || !strings.Contains(h.sb.Log("dpkg"), "--configure -a") || !strings.Contains(h.sb.Log("apt"), "remove -y -qq systemd-resolved") {
		t.Errorf("not undone:\n%s", h.sb.Logs())
	}
	if s := h.sb.Log("systemctl"); strings.LastIndex(s, "start tailscaled") < strings.LastIndex(s, "stop tailscaled") {
		t.Errorf("Tailscale was left stopped:\n%s", s)
	}
}
