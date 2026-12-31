package setup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/osutil"
)

// RemoteDir is where the setup's files go on the computer being set up (relative to its
// home), as today: kept for a re-run, removed by the script on success.
const RemoteDir = ".cache/switchboard-setup"

// SSHOptions are exactly today's: keys only (the agent may ask to approve), no prompts the
// setup can't answer, a host seen for the first time is remembered.
var SSHOptions = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=15", "-o", "StrictHostKeyChecking=accept-new", "-o", "ServerAliveInterval=15"}

// File is one file to copy: Path here, Name there (in RemoteDir).
type File struct{ Name, Path string }

// Transport reaches the computer being set up: over SSH, or this computer itself (--here with
// a network, which runs the same script locally).
type Transport interface {
	// Where names it for messages: "me@box", "this computer".
	Where() string
	// Connect reaches it and prepares RemoteDir; it returns its CPU as Go names it (amd64,
	// arm64) or the machine name uname gave for one Switchboard doesn't support.
	Connect(ctx context.Context) (arch string, err error)
	// Copy puts files into RemoteDir.
	Copy(ctx context.Context, files []File) error
	// Run runs setup-host.sh there with args, feeding stdin, sending each stdout line to lines
	// (closed when the output ends). It returns the script's exit code; stderr's tail is kept
	// for a failure without a reason.
	Run(ctx context.Context, args []string, stdin []byte, lines chan<- string) (code int, stderr string, err error)
}

// remoteStopper is a Transport whose script may run on after its connection is gone (ssh
// without a terminal): Stop ends it there.
type remoteStopper interface {
	Stop(ctx context.Context) error
}

// noter is a Transport with something to say about its connection (a host key remembered for
// the first time).
type noter interface {
	Notes() []string
}

// RunPID is the file in RemoteDir where setup-host.sh keeps its process id while it runs (its
// process group: it runs under setsid when there is one).
const RunPID = "run.pid"

// ErrNoSSH is a missing ssh or scp.
var ErrNoSSH = errors.New("is OpenSSH installed?")

// command makes a child that never inherits our terminal: its own process group (a Ctrl+C on
// the terminal is ours to handle), killed when the context ends or when we die.
func command(ctx context.Context, env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	if env != nil && !strings.Contains(name, "/") {
		// (exec looks a name up in our own PATH: with an environment of its own, the child is
		// found in that one's PATH, and only there)
		cmd.Path, cmd.Err = lookPathIn(name, env)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // its children too
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = 3 * time.Second
	cmd.Stdin = bytes.NewReader(nil)
	if env != nil {
		cmd.Env = env
	}
	return cmd
}

// SSH is the system ssh/scp, honouring ~/.ssh/config, ProxyJump, the agent, hardware keys,
// known_hosts and Tailscale SSH.
type SSH struct {
	Target string
	Env    []string // nil: ours
	notes  []string
}

func (s *SSH) Notes() []string { return s.notes }

func (s *SSH) Where() string { return s.Target }

func (s *SSH) Connect(ctx context.Context) (string, error) {
	// (a swbctl.sig left by an earlier run that stopped goes: one is copied when there is one;
	// and its run.pid, so a stop before this run's script starts can't signal a reused pid, and
	// its stop mark, so this run isn't taken for the one stopped)
	args := append(append([]string{}, SSHOptions...), s.Target, fmt.Sprintf("uname -m && mkdir -p %[1]s && chmod 700 %[1]s && rm -f %[1]s/%[2]s %[1]s/%[3]s %[1]s/%[4]s",
		RemoteDir, SigName, RunPID, Stopped))
	cmd := command(ctx, s.Env, "ssh", args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) {
			return "", fmt.Errorf("couldn't run ssh: %w", ErrNoSSH)
		}
		msg := lastLine(errb.String())
		if msg == "" {
			msg = "ssh failed"
		}
		return "", fmt.Errorf("couldn't connect to %s: %s", s.Target, msg)
	}
	// StrictHostKeyChecking=accept-new: a host seen for the first time is remembered, which ssh
	// says on stderr; the user should know which key was trusted
	for _, l := range strings.Split(errb.String(), "\n") {
		if strings.Contains(l, "Permanently added") {
			s.notes = append(s.notes, "This computer's SSH hadn't seen "+s.Target+" before and now trusts its key ("+
				strings.TrimSpace(Clean(l))+"). If you didn't expect that, check the key: ssh-keygen -F "+s.Target)
		}
	}
	return archOf(lastLine(out.String())), nil // (the last line: a login banner may come first)
}

func (s *SSH) Copy(ctx context.Context, files []File) error {
	// scp names the copies by their names here: a folder of links named as they must be there
	// (scp copies what a link points at)
	dir, err := os.MkdirTemp("", "swbctl-setup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	args := append([]string{"-q"}, SSHOptions...)
	for _, f := range files {
		abs, err := filepath.Abs(f.Path)
		if err != nil {
			return err
		}
		if _, err := os.Stat(abs); err != nil {
			return fmt.Errorf("%s is missing: %w", f.Name, err)
		}
		link := filepath.Join(dir, f.Name)
		if err := os.Symlink(abs, link); err != nil {
			return err
		}
		args = append(args, link)
	}
	args = append(args, s.Target+":"+RemoteDir+"/")
	cmd := command(ctx, s.Env, "scp", args...)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("couldn't run scp: %w", ErrNoSSH)
		}
		return fmt.Errorf("couldn't copy the setup: %s", strings.TrimSpace(errb.String()))
	}
	return nil
}

func (s *SSH) Run(ctx context.Context, args []string, stdin []byte, lines chan<- string) (int, string, error) {
	sargs := append(append([]string{}, SSHOptions...), s.Target, RunCommand(args))
	return runLines(ctx, command(ctx, s.Env, "ssh", sargs...), stdin, lines)
}

// Stopped is the mark StopCommand leaves in RemoteDir: a run that starts after it (its
// connection still on its way when the stop came) ends before the script does anything.
const Stopped = "stopped"

// RunCommand is the command that runs setup-host.sh there with args (each one has passed
// NetworkArgs: no shell text can get in). Under setsid -w the script and what it runs are a
// process group of their own, which Stop can end: ssh without a terminal doesn't end them when
// the connection goes. Its process id is in RunPID before the script's first line runs (the
// same process: sh execs the script), so a stop at any point finds it; a run that finds the
// stop mark there was stopped before it started, and ends.
func RunCommand(args []string) string {
	w := fmt.Sprintf(`d=%s; echo $$ > "$d/%s"; if [ -e "$d/%s" ]; then rm -f "$d/%[2]s"; exit 143; fi; exec sh "$d/setup-host.sh" "$@"`, RemoteDir, RunPID, Stopped)
	a := strings.Join(args, " ")
	return "w='" + w + "'; if setsid -w true >/dev/null 2>&1; then exec setsid -w sh -c \"$w\" sh " + a + "; else exec sh -c \"$w\" sh " + a + "; fi"
}

// StopCommand ends the script's process group there (RunPID), if it still runs (the script
// alone where there was no setsid -w: it isn't a group leader then). The stop mark goes first,
// so a run whose process id isn't there yet ends as it starts (RunCommand); a mark that can't be
// written doesn't stop the rest (touch, not a redirection, which would end the shell there).
// (digits only, never 0 or 1: a damaged file can't make it signal something else. No "--"
// before the group: dash's and busybox's kill take it for a pid and signal nothing.)
var StopCommand = fmt.Sprintf(`touch %[1]s/%[3]s 2>/dev/null; p=$(cat %[1]s/%[2]s 2>/dev/null); rm -f %[1]s/%[2]s; case "$p" in ''|*[!0-9]*|0|1|0*) exit 0 ;; esac; kill -TERM "-$p" 2>/dev/null || kill -TERM "$p" 2>/dev/null; exit 0`, RemoteDir, RunPID, Stopped)

// Stop ends what a stopped run left running there (a new connection: the old one is gone).
func (s *SSH) Stop(ctx context.Context) error {
	sargs := append(append([]string{}, SSHOptions...), s.Target, StopCommand)
	return command(ctx, s.Env, "ssh", sargs...).Run()
}

// Local runs the script on this computer (setup machine --here, setup server --here --network …).
type Local struct {
	Home string
	Env  []string
}

func (l *Local) Where() string { return "this computer" }

func (l *Local) dir() string { return filepath.Join(l.Home, RemoteDir) }

// lock keeps a second setup on this computer out: they share dir, and would install side by
// side. It waits a little, as one that was just stopped is still cleaning up. The lock goes with
// this process.
func (l *Local) lock(ctx context.Context, wait time.Duration, waiting func()) (func(), error) {
	p := l.dir() + ".lock"
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	said := false
	for end := time.Now().Add(wait); ; {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(end) {
			f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				err = errors.New("another setup is running on this computer: finish or stop that one, then run this again")
			}
			return nil, err
		}
		if !said {
			said = true
			waiting()
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (l *Local) Connect(ctx context.Context) (string, error) {
	cmd := command(ctx, l.Env, "uname", "-m")
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("couldn't read this computer's processor: %v", err)
	}
	if err := os.MkdirAll(l.dir(), 0o700); err != nil {
		return "", err
	}
	for _, n := range []string{SigName, RunPID} {
		if err := os.Remove(filepath.Join(l.dir(), n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return archOf(lastLine(string(out))), os.Chmod(l.dir(), 0o700)
}

func (l *Local) Copy(ctx context.Context, files []File) error {
	for _, f := range files {
		if err := copyFile(f.Path, filepath.Join(l.dir(), f.Name), 0o755); err != nil {
			return fmt.Errorf("couldn't copy the setup: %v", err)
		}
	}
	return nil
}

func (l *Local) Run(ctx context.Context, args []string, stdin []byte, lines chan<- string) (int, string, error) {
	cargs := append([]string{filepath.Join(l.dir(), "setup-host.sh")}, args...)
	cmd := command(ctx, l.Env, "sh", cargs...)
	// a session of its own, as over SSH: sudo with a terminal it isn't in the foreground of would
	// be stopped by it (and its remembered password runs out during a long sign-in)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
	// (as StopCommand: the script removes its temporary folder; killed after WaitDelay)
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	return runLines(ctx, cmd, stdin, lines)
}

// runLines runs cmd with stdin, sending its stdout line by line; lines is closed at the end.
func runLines(ctx context.Context, cmd *exec.Cmd, stdin []byte, lines chan<- string) (int, string, error) {
	defer close(lines)
	cmd.Stdin = bytes.NewReader(stdin)
	tail := &tailBuffer{max: 4096}
	cmd.Stderr = tail
	out, err := cmd.StdoutPipe()
	if err != nil {
		return -1, "", err
	}
	if err := cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return -1, "", fmt.Errorf("couldn't run %s: %w", filepath.Base(cmd.Path), ErrNoSSH)
		}
		return -1, "", err
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		select {
		case lines <- sc.Text():
		case <-ctx.Done():
		}
	}
	_, _ = io.Copy(io.Discard, out)
	err = cmd.Wait()
	if ctx.Err() != nil {
		return -1, tail.String(), ctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), tail.String(), nil
	}
	if err != nil {
		return -1, tail.String(), err
	}
	return 0, tail.String(), nil
}

// archOf maps uname -m to Go's names; anything else is returned as it is (unsupported).
func archOf(machine string) string {
	switch strings.TrimSpace(machine) {
	case "x86_64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	}
	return strings.TrimSpace(machine)
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
}

// tailBuffer keeps the last max bytes written.
type tailBuffer struct {
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte{}, t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return strings.TrimSpace(string(t.b)) }

// copyFile copies src to dst through osutil.WriteFile.
func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return osutil.WriteFile(dst, in, mode)
}

// lookPathIn finds name in the PATH of env.
func lookPathIn(name string, env []string) (string, error) {
	path := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			path = kv[len("PATH="):]
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return name, &exec.Error{Name: name, Err: exec.ErrNotFound}
}
