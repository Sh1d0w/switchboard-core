// Package setuptest is a sandbox for running the setup without touching this computer or any
// other: a PATH of fakes (ssh, scp, sudo, systemctl, tailscale, docker, curl…) and a short
// allow-list of real tools, a temporary HOME for "this computer" and one for "the remote", and
// XDG directories inside them. Real ssh, sudo and systemctl are never on the PATH: one leak
// would install a real unit, so the PATH holds nothing else.
package setuptest

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Tools from the system the scripts may use (symlinked into the sandbox's bin).
var Tools = []string{"sh", "awk", "cat", "cp", "mv", "rm", "mkdir", "chmod", "sed", "grep", "tr", "head", "tail",
	"mktemp", "dirname", "basename", "id", "install", "sleep", "env", "sort", "wc", "touch", "ls", "true",
	"false", "cut", "date", "ln", "printf", "readlink", "stat", "kill", "test", "[", "timeout", "sha256sum", "cmp", "setsid", "mkfifo"}

// Sandbox is one test's world.
type Sandbox struct {
	Dir    string // everything is in here
	Bin    string // the only PATH entry
	Home   string // this computer's HOME
	Remote string // the remote's HOME (the fake ssh runs commands there)
	Fake   string // the fakes' logs and switches
	env    map[string]string
}

// New makes a sandbox with every fake in place.
func New(t testing.TB) *Sandbox {
	t.Helper()
	d := t.TempDir()
	// (registered after TempDir: it runs first, while the sandbox is still there)
	t.Cleanup(func() { noSurvivors(t, d) })
	s := &Sandbox{Dir: d, Bin: filepath.Join(d, "bin"), Home: filepath.Join(d, "home"), Remote: filepath.Join(d, "remote"), Fake: filepath.Join(d, "fake")}
	for _, p := range []string{s.Bin, s.Home, s.Remote, s.Fake, filepath.Join(d, "run-local"), filepath.Join(d, "run-remote")} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range Tools {
		p, err := exec.LookPath(tool)
		if err != nil {
			continue // (a builtin in sh, or not needed here)
		}
		if err := os.Symlink(p, filepath.Join(s.Bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range fakes {
		s.WriteBin(t, name, body)
	}
	// the user is "me" in every sandbox, whoever runs the tests (the goldens name it); its
	// groups are "me", and docker once SB_FAKE/docker-group exists
	if p, err := exec.LookPath("id"); err == nil {
		s.WriteBin(t, "id", `#!/bin/sh
case "$1" in
  -un) echo me ;;
  -nG) if [ -f "$SB_FAKE/docker-group" ]; then echo "me docker"; else echo me; fi ;;
  *) exec `+p+` "$@" ;;
esac
`)
	}
	// Docker isn't there until something installs it (InstallDocker, or the fake pacman, or
	// the fake get.docker.com script)
	s.Switch(t, "docker-bin", DockerFake)
	os.MkdirAll(filepath.Join(s.Fake, "serve"), 0o755)
	s.Switch(t, "serve/get-docker.sh", "#!/bin/sh\nprintf 'get-docker %s\\n' \"$*\" >> \"$SB_FAKE/get-docker.log\"\ncp \"$SB_FAKE/docker-bin\" \"$SB_FAKE_BIN/docker\" && chmod 755 \"$SB_FAKE_BIN/docker\"\n")
	// this process too: nothing a test runs can find a real ssh, sudo or systemctl
	t.Setenv("PATH", s.Bin)
	s.env = map[string]string{
		"PATH":            s.Bin,
		"HOME":            s.Home,
		"XDG_CONFIG_HOME": filepath.Join(s.Home, ".config"),
		"XDG_CACHE_HOME":  filepath.Join(s.Home, ".cache"),
		"XDG_RUNTIME_DIR": filepath.Join(d, "run-local"),
		"SB_FAKE":         s.Fake,
		"SB_FAKE_BIN":     s.Bin,
		"SB_FAKE_REMOTE":  s.Remote,
		"SB_FAKE_RUN":     filepath.Join(d, "run-remote"),
		"SB_TEST_ETC":     filepath.Join(d, "etc"), // (setup-host.sh's /etc: Docker's daemon.json)
		"LANG":            "C.UTF-8",
		"TERM":            "dumb",
	}
	for _, run := range []string{"run-local", "run-remote"} { // (the user's message bus is up)
		os.MkdirAll(filepath.Join(d, run), 0o700)
		os.WriteFile(filepath.Join(d, run, "bus"), nil, 0o600)
	}
	return s
}

// WriteBin puts an executable into the sandbox's PATH.
func (s *Sandbox) WriteBin(t testing.TB, name, body string) {
	t.Helper()
	p := filepath.Join(s.Bin, name)
	os.Remove(p)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Set sets an environment variable for everything run in the sandbox ("" removes it).
func (s *Sandbox) Set(k, v string) {
	if v == "" {
		delete(s.env, k)
		return
	}
	s.env[k] = v
}

// Env is the sandbox's environment, for exec.Cmd.Env.
func (s *Sandbox) Env() []string {
	var out []string
	for k, v := range s.env {
		out = append(out, k+"="+v)
	}
	return out
}

// Switch turns a fake's behaviour on (a file in Fake).
func (s *Sandbox) Switch(t testing.TB, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.Fake, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// NativeCPU makes the fake ssh answer with this computer's CPU (default: x86-64), for a test
// that copies a program built here.
func (s *Sandbox) NativeCPU(t testing.TB) {
	t.Helper()
	cpu := "x86_64"
	if runtime.GOARCH == "arm64" {
		cpu = "aarch64"
	}
	s.Switch(t, "arch", cpu+"\n")
}

// DockerFake is a docker: its version is SB_FAKE/docker-version (default 29.1.0); live-restore
// is on when the sandbox's daemon.json says so; SB_FAKE/swarm is its swarm state;
// SB_FAKE/docker-ps the chats' containers running, SB_FAKE/docker-ps-all every running
// container as "<its switchboard label> <name>" lines, SB_FAKE/docker-names their names.
const DockerFake = `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/docker.log"
[ "$1 $2 $3" = "ps --format {{.Names}}" ] && { cat "$SB_FAKE/docker-names" 2>/dev/null; exit 0; }
[ "$1 $2" = "ps --format" ] && { cat "$SB_FAKE/docker-ps-all" 2>/dev/null; exit 0; }
case "$1 $3" in
  "info {{.LiveRestoreEnabled}}") grep -q '"live-restore": true' "$SB_TEST_ETC/docker/daemon.json" 2>/dev/null && echo true || echo false ;;
  "info {{.Swarm.LocalNodeState}}") cat "$SB_FAKE/swarm" 2>/dev/null || echo inactive ;;
  "info {{.SecurityOptions}}") echo "[name=seccomp,profile=builtin]" ;;
  "network bridge") cat "$SB_FAKE/docker-ipv6" 2>/dev/null ;; # (inspect: the default network has IPv6)
  "version {{.Server.Version}}") cat "$SB_FAKE/docker-version" 2>/dev/null || echo 29.1.0 ;;
  "ps "*) cat "$SB_FAKE/docker-ps" 2>/dev/null ;;
esac
exit 0
`

// InstallDocker puts the fake docker on the PATH.
// (with live-restore on already, as the setup leaves it: nothing to do as root)
func (s *Sandbox) InstallDocker(t testing.TB) {
	s.WriteBin(t, "docker", DockerFake)
	s.WriteDaemonJSON(t, "{\n  \"live-restore\": true\n}\n")
}

// WriteDaemonJSON writes the sandbox's /etc/docker/daemon.json.
func (s *Sandbox) WriteDaemonJSON(t testing.TB, body string) {
	t.Helper()
	p := filepath.Join(s.Dir, "etc", "docker", "daemon.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Remove takes a fake off the PATH (pacman, to be a Debian).
func (s *Sandbox) Remove(name string) { os.Remove(filepath.Join(s.Bin, name)) }

// Scenario makes the fake ssh run body (sh) instead of the remote command: canned output.
func (s *Sandbox) Scenario(t testing.TB, body string) { s.Switch(t, "scenario.sh", body) }

// Log is what a fake logged (one line per call), "" when nothing.
func (s *Sandbox) Log(name string) string {
	b, _ := os.ReadFile(filepath.Join(s.Fake, name+".log"))
	return string(b)
}

// Read reads a file in the sandbox (relative to Dir), "" when missing.
func (s *Sandbox) Read(rel string) string {
	b, _ := os.ReadFile(filepath.Join(s.Dir, rel))
	return string(b)
}

// Logs is every fake's log, for a test that checks nothing secret reached a command line.
func (s *Sandbox) Logs() string {
	var b strings.Builder
	files, _ := filepath.Glob(filepath.Join(s.Fake, "*.log"))
	for _, f := range files {
		c, _ := os.ReadFile(f)
		fmt.Fprintf(&b, "== %s\n%s", filepath.Base(f), c)
	}
	return b.String()
}

// The fakes. Each logs its arguments ("$*") to $SB_FAKE/<name>.log. On "the remote" (the
// fake ssh exports SB_FAKE_SIDE=remote) they act as that computer's tools.
var fakes = map[string]string{
	// ssh: `uname -m && mkdir …` answers the CPU (SB_FAKE/arch, default x86_64; SB_FAKE/connect-fail
	// fails like a refused connection; SB_FAKE/new-host: ssh says it remembered the host key),
	// then runs the rest; the stop command ("touch …stopped; …") runs as it is; anything else runs
	// SB_FAKE/scenario.sh when there is one, else the command itself, in the remote's HOME
	"ssh": `#!/bin/sh
for a; do last=$a; done
printf '%s\n' "$*" >> "$SB_FAKE/ssh.log"
if [ -f "$SB_FAKE/connect-fail" ]; then cat "$SB_FAKE/connect-fail" >&2; exit 255; fi
export HOME="$SB_FAKE_REMOTE" XDG_CONFIG_HOME="$SB_FAKE_REMOTE/.config" XDG_RUNTIME_DIR="$SB_FAKE_RUN" SB_FAKE_SIDE=remote
unset XDG_CACHE_HOME
cd "$HOME" || exit 1
case "$last" in
  "uname -m &&"*)
    if [ -f "$SB_FAKE/banner" ]; then cat "$SB_FAKE/banner"; fi
    if [ -f "$SB_FAKE/new-host" ]; then echo "Warning: Permanently added 'box' (ED25519) to the list of known hosts." >&2; fi
    cat "$SB_FAKE/arch" 2>/dev/null || echo x86_64
    exec sh -c "${last#uname -m && }" ;;
  "touch "*) exec sh -c "$last" ;;
esac
echo $$ > "$SB_FAKE/ssh.pid"
if [ -f "$SB_FAKE/scenario.sh" ]; then exec sh "$SB_FAKE/scenario.sh"; fi
# as a connection does: the command's output reaches us through this ssh (relayed), so when
# it is killed our side sees the end, even if the command left its process group (setsid)
o="$SB_FAKE/.ssh-out.$$" e="$SB_FAKE/.ssh-err.$$"
mkfifo "$o" "$e" || exit 255
exec 3<&0
sh -c "$last" <&3 3<&- >"$o" 2>"$e" &
c=$!
exec 3<&-
cat "$e" >&2 &
cat "$o"
rm -f "$o" "$e"
wait "$c"
`,
	// scp -q -o … files… target:dir/
	"scp": `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/scp.log"
[ -f "$SB_FAKE/scp-fail" ] && { echo "scp: connection lost" >&2; exit 1; }
n=$#; i=0; files=""
for a; do
  i=$((i + 1))
  if [ $i -eq $n ]; then dest=$a; fi
done
dir="$SB_FAKE_REMOTE/${dest#*:}"
mkdir -p "$dir"
skip=""
i=0
for a; do
  i=$((i + 1))
  [ $i -eq $n ] && break
  if [ -n "$skip" ]; then skip=""; continue; fi
  case "$a" in -q) ;; -o) skip=1 ;; *) cp -L "$a" "$dir/" || exit 1 ;; esac
done
`,
	"uname": `#!/bin/sh
case "$1" in
  -s) echo Linux ;;
  -m) if [ "$SB_FAKE_SIDE" = remote ]; then cat "$SB_FAKE/arch-name" 2>/dev/null || echo x86_64; else echo x86_64; fi ;;
  *) echo Linux ;;
esac
`,
	// sudo: -n true fails unless SB_FAKE/nopasswd; -S reads the password from stdin and checks
	// it against SB_FAKE/password; then runs the command
	"sudo": `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/sudo.log"
if [ "$1" = -n ]; then shift; [ -f "$SB_FAKE/nopasswd" ] || exit 1; exec "$@"; fi
if [ "$1" = -S ]; then
  shift; [ "$1" = -p ] && shift 2
  IFS= read -r pw || true
  [ "$pw" = "$(cat "$SB_FAKE/password" 2>/dev/null)" ] || { echo "sudo: incorrect password" >&2; exit 1; }
  echo ok >> "$SB_FAKE/sudo-accepted.log"
fi
exec "$@"
`,
	// systemctl: the machine's service comes online unless SB_FAKE/offline; SB_FAKE/no-user-systemd: the
	// user's systemd doesn't answer until it is started; everything succeeds, except is-active and is-enabled, which say yes only for
	// a unit switched on (Switch "unit-switchboardd": an older server set up here)
	"systemctl": `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/systemctl.log"
case " $* " in *" is-active "*|*" is-enabled "*)
  for a; do last=$a; done
  [ -f "$SB_FAKE/unit-${last%.service}" ] && exit 0
  exit 3 ;;
esac
case " $* " in *" is-failed "*) [ -f "$SB_FAKE/service-failed" ]; exit ;; esac
case "$*" in "--user start switchboard-machine"|"--user restart switchboard-machine")
  [ -f "$SB_FAKE/offline" ] || { mkdir -p "$XDG_RUNTIME_DIR/sbm" && echo pool-1 > "$XDG_RUNTIME_DIR/sbm/online"; } ;;
"--user show-environment") [ ! -f "$SB_FAKE/no-user-systemd" ] || { echo "Failed to connect to user scope bus via local transport: Operation not permitted" >&2; exit 1; } ;;
"start user@"*) rm -f "$SB_FAKE/no-user-systemd" ;;
esac
exit 0
`,
	// systemd-run --user … swbctl machine setup --kvm --check: SB_FAKE/kvm-check (none: no
	// /dev/kvm); SB_FAKE/manager-no-docker: the user's systemd started without the docker group
	"systemd-run": `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/systemd-run.log"
case "$*" in *" docker info") [ ! -f "$SB_FAKE/manager-no-docker" ]; exit $? ;; *" --kvm --check") cat "$SB_FAKE/kvm-check" 2>/dev/null || echo "none no KVM: no /dev/kvm"; exit 0 ;; esac
exit 1
`,
	"loginctl": `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/loginctl.log"
case "$1" in show-user) [ -f "$SB_FAKE/linger" ] && echo Linger=yes || echo Linger=no ;; esac
exit 0
`,
	"journalctl": "#!/bin/sh\nexit 0\n",
	"git":        "#!/bin/sh\necho 'git version 2.50.0'\n",
	"sg": `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/sg.log"
[ "$2" = -c ] && exec sh -c "$3"
exit 1
`,
	"usermod": "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$SB_FAKE/usermod.log\"\n",
	// pacman -S … docker: Docker is then there
	"pacman": `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/pacman.log"
case " $* " in *" docker "*) cp "$SB_FAKE/docker-bin" "$SB_FAKE_BIN/docker" && chmod 755 "$SB_FAKE_BIN/docker" ;; esac
exit 0
`,
	// curl: health answers (SB_FAKE/health-down: not), downloads come from SB_FAKE/serve/<name>;
	// -K - reads its config (the token's header) from stdin and checks it
	"curl": `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/curl.log"
out="" url="" cfg="" w=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift ;;
    -K) cfg=$2; shift ;;
    -w) w=$2; shift ;;
    --retry|--retry-delay|--connect-timeout|--interface|--noproxy|-H) shift ;;
    --version) echo "curl 8.0.0"; exit 0 ;;
    http*) url=$1 ;;
  esac
  shift
done
if [ "$cfg" = - ]; then IFS= read -r line; printf '%s\n' "$line" > "$SB_FAKE/curl-config"; fi
case "$url" in
  */api/v1/health) [ -f "$SB_FAKE/health-down" ] && exit 7; exit 0 ;;
  https://get.docker.com) name=get-docker.sh ;;
  https://download.docker.com/*) [ -f "$SB_FAKE/docker-repo-down" ] && exit 7; exit 0 ;; # (Docker's repository answers)
  https://tailscale.com/install.sh) name=ts-install.sh ;;
  */machine/install.sh) name=install-machine.sh ;;
  */machine/v1/binary\?arch=*) name=swbctl; printf '%s' "${w:+200}" ;;
  */machine/v1/binary.sig\?arch=*) # (the installer asks without -f and reads the code: 404, none)
    if [ -f "$SB_FAKE/refused" ] && grep -qF "$(cat "$SB_FAKE/refused")" "$SB_FAKE/curl-config"; then printf 401; exit 0; fi
    if [ -f "$SB_FAKE/serve/swbctl.sig" ]; then cp "$SB_FAKE/serve/swbctl.sig" "$out"; printf 200; else printf 404; fi
    exit 0 ;;
  *) exit 22 ;;
esac
[ -f "$SB_FAKE/serve/$name" ] || exit 22
if [ -n "$out" ]; then cp "$SB_FAKE/serve/$name" "$out"; else cat "$SB_FAKE/serve/$name"; fi
`,
	"xdg-open": "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$SB_FAKE/xdg-open.log\"\n",
	"wl-copy":  "#!/bin/sh\ncat > \"$SB_FAKE/clipboard\"\n",
}

// FakeTailscale is a tailscale for this computer (lock status, lock sign) with the node key of
// the one being set up: SB_FAKE/peer says how this computer sees it ("box": held back, "other":
// another name behind that key, "signed", none), SB_FAKE/signing-device makes it one.
func FakeTailscale(nodeKey string) string {
	return `#!/bin/sh
printf '%s\n' "$*" >> "$SB_FAKE/tailscale.log"
[ "$SB_FAKE_SIDE" = remote ] && exit 1
case "$1 $2" in
  "lock status")
    [ -f "$SB_FAKE/slow" ] && sleep 1
    trusted='"TrustedKeys": [{"Public": "tlpub:11"}]'
    mine='"tlpub:99"'; [ -f "$SB_FAKE/signing-device" ] && mine='"tlpub:11"'
    p="$(cat "$SB_FAKE/peer" 2>/dev/null)"
    peer='{"NodeKey": "` + nodeKey + `", "DNSName": "box.tail1234.ts.net.", "TailscaleIPs": ["100.64.0.7"]}'
    case "$p" in
      box) printf '{"Enabled": true, "PublicKey": %s, %s, "FilteredPeers": [%s]}' "$mine" "$trusted" "$peer" ;;
      other) printf '{"Enabled": true, "PublicKey": %s, %s, "FilteredPeers": [{"NodeKey": "` + nodeKey + `", "DNSName": "other.tail1234.ts.net.", "TailscaleIPs": ["100.64.0.9"]}]}' "$mine" "$trusted" ;;
      signed) printf '{"Enabled": true, "PublicKey": %s, %s, "VisiblePeers": [%s]}' "$mine" "$trusted" "$peer" ;;
      *) printf '{"Enabled": true, "PublicKey": %s, %s}' "$mine" "$trusted" ;;
    esac ;;
  "lock sign") shift 2; echo "$*" > "$SB_FAKE/signed"; echo signed > "$SB_FAKE/peer" ;;
  *) exit 1 ;;
esac
`
}

// noSurvivors fails the test if a process from its sandbox still runs a moment after the test
// (the setup runs the script under setsid, out of reach of the test's own process group): one
// whose working directory or command line is in dir, or whose environment is the sandbox's
// (SB_FAKE). What is found is killed, so a failure leaks nothing.
func noSurvivors(t testing.TB, dir string) {
	var left []string
	for i := 0; ; i++ {
		left = Survivors(dir)
		if len(left) == 0 {
			return
		}
		if i >= 100 { // (5 s: a stopped run may take a moment to go)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("processes from the test's sandbox still ran after it (killed now):\n%s", strings.Join(left, "\n"))
	for n := 0; n < 10 && len(left) > 0; n++ { // (again: one may have started another meanwhile)
		for _, l := range left {
			pid, _ := strconv.Atoi(strings.Fields(l)[0])
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		time.Sleep(20 * time.Millisecond)
		left = Survivors(dir)
	}
}

// Survivors lists the live processes of the sandbox in dir (not zombies), one line each: the
// pid, its command line and its working directory.
func Survivors(dir string) []string {
	var out []string
	ents, _ := os.ReadDir("/proc")
	self := os.Getpid()
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		p := filepath.Join("/proc", e.Name())
		st, err := os.ReadFile(filepath.Join(p, "stat"))
		i := bytes.LastIndexByte(st, ')')
		if err != nil || i < 0 || i+2 >= len(st) || st[i+2] == 'Z' || st[i+2] == 'X' { // (gone meanwhile, or a zombie)
			continue
		}
		cwd, _ := os.Readlink(filepath.Join(p, "cwd"))
		cmd, _ := os.ReadFile(filepath.Join(p, "cmdline"))
		env, _ := os.ReadFile(filepath.Join(p, "environ"))
		in := cwd == dir || strings.HasPrefix(cwd, dir+"/") || bytes.Contains(cmd, []byte(dir+"/")) ||
			bytes.Contains(append([]byte{0}, env...), []byte("\x00SB_FAKE="+filepath.Join(dir, "fake")+"\x00"))
		if in {
			out = append(out, fmt.Sprintf("%d %s (in %s)", pid, strings.TrimSpace(string(bytes.ReplaceAll(cmd, []byte{0}, []byte{' '}))), cwd))
		}
	}
	return out
}
