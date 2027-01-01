package macagent

import (
	"bytes"
	"context"
	"encoding/xml"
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

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/hostsvc"
	"github.com/Sh1d0w/switchboard-core/internal/machine/upstream"
	"github.com/Sh1d0w/switchboard-core/internal/osutil"
)

// Label is the LaunchAgent's.
const Label = "dev.switchboard.machine"

// Notice is what whoever enrols a Mac accepts.
const Notice = `Chats on a Mac run in the one Linux VM of your Docker app, which is weaker isolation than on a
Linux machine with KVM:
  - Every chat shares that VM's kernel, and an agent's own Docker and browser are containers in
    it, not VMs of their own. An agent that breaks out of a container reaches the other chats
    there and this machine's work, and whatever else you run in that Docker app.
  - None of your Mac's folders are given to chats, and this machine's token stays on the Mac.
  - Resetting, purging or uninstalling the Docker app deletes the chats' work that isn't pushed.
  - Android emulators, k3d/kind (privileged containers) and Xcode projects can't run there.`

// Folders are where an install keeps things, under a user's home.
type Folders struct{ Home string }

// Data holds the token, the service's settings and the helper's program.
func (f Folders) Data() string {
	return filepath.Join(f.Home, "Library", "Application Support", "Switchboard Machine")
}
func (f Folders) Token() string { return filepath.Join(f.Data(), "token") }
func (f Folders) Log() string {
	return filepath.Join(f.Home, "Library", "Logs", "switchboard-machine.log")
}
func (f Folders) env() string { return filepath.Join(f.Data(), "env") }
func (f Folders) plist() string {
	return filepath.Join(f.Home, "Library", "LaunchAgents", Label+".plist")
}

// Setup installs and removes this Mac as a machine.
type Setup struct {
	Folders
	Provider Provider
	Out      io.Writer
	// Launchctl runs launchctl.
	Launchctl func(ctx context.Context, args ...string) error
}

// NewSetup is this user's, on Docker Desktop.
func NewSetup(out io.Writer) (*Setup, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return &Setup{Folders: Folders{home}, Provider: DockerDesktop{}, Out: out, Launchctl: launchctl}, nil
}

func launchctl(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s: %v: %s", args[0], err, bytes.TrimSpace(out))
	}
	return nil
}

func domain() string { return "gui/" + strconv.Itoa(os.Getuid()) }

// onlineMax is how long a new machine may take to come online: its helper's image is built first.
var onlineMax = 15 * time.Minute

// Join is what a Mac joins a control plane with.
type Join struct {
	Server    string
	Token     string // "": it keeps the one it has for Server
	PlainOK   bool   // as upstream.New's
	UpdateSig string // the file of this program's release's signature ("": none, or not there)
	// Agree asks for the yes to Notice, at the first install only
	Agree func(notice string) error
}

// Install has this Mac join a control plane's machines, or repairs it.
func (s *Setup) Install(ctx context.Context, j Join) error {
	server, token := strings.TrimRight(j.Server, "/"), j.Token
	kept, given := s.kept(server)
	if kept != "" && (token == "" || token == given) {
		token = kept
		fmt.Fprintln(s.Out, "Keeping this machine's token.")
	}
	up, err := upstream.New(server, token, "", j.PlainOK)
	if err != nil {
		return err
	}
	if err := tokenTaken(ctx, up); err != nil {
		return err
	}
	a := &Agent{Provider: s.Provider}
	docker, err := exec.LookPath(s.Provider.Command(ctx).Path)
	if err != nil {
		return fmt.Errorf("Docker Desktop is required: https://docs.docker.com/desktop/setup/install/mac-install/ (%v)", err)
	}
	if err := s.Launchctl(ctx, "print", domain()); err != nil {
		return fmt.Errorf("sign in at this Mac's own screen first, as this user: the machine runs in that session (%w)", err)
	}
	if kept == "" {
		if err := j.Agree(Notice); err != nil {
			return err
		}
	}
	fmt.Fprintln(s.Out, "Waiting for Docker to answer …")
	if _, err := a.waitProvider(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(s.Data(), 0o700); err != nil {
		return err
	}
	if token != kept {
		_ = os.Remove(s.Token() + ".rotating") // (a rotation of the token before)
		for path, text := range map[string]string{
			s.Token(): token + "\n",
			s.env():   "SB_SERVER=" + server + "\nSB_TOKEN=" + token + "\n",
		} {
			if err := osutil.WriteFile(path, strings.NewReader(text), 0o600); err != nil {
				return err
			}
		}
	}
	bin, err := s.installSelf(j.UpdateSig)
	if err != nil {
		return err
	}
	env := [][2]string{{"SB_SERVER", server}, {"SB_TOKEN_FILE", s.Token()},
		{"PATH", filepath.Dir(docker) + ":/usr/bin:/bin:/usr/sbin:/sbin"}} // (launchd's own has no docker)
	if j.PlainOK {
		env = append(env, [2]string{"SB_PLAIN_OK", "1"})
	}
	for _, d := range []string{s.plist(), s.Log()} {
		if err := os.MkdirAll(filepath.Dir(d), 0o755); err != nil {
			return err
		}
	}
	if err := osutil.WriteFile(s.plist(), bytes.NewReader(launchAgent([]string{bin, "machine", "serve"}, env, s.Log())), 0o644); err != nil {
		return err
	}
	_ = s.Unload(ctx) // (none runs at a first install)
	_ = os.Remove(onlinePath(s.Data()))
	from := size(s.Log())
	if err := s.start(ctx); err != nil {
		return err
	}
	return s.waitOnline(ctx, server, from)
}

// start loads the service. (One booted out may still be ending, which launchd answers with an
// error for a moment.)
func (s *Setup) start(ctx context.Context) error {
	for n := 0; ; n++ {
		err := s.Launchctl(ctx, "bootstrap", domain(), s.plist())
		if err == nil || n == 20 {
			return err
		}
		if err := sleep(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
}

// kept is this machine's own token for server, and the one it was first given.
func (s *Setup) kept(server string) (token, given string) {
	b, _ := os.ReadFile(s.env())
	mine := false
	for _, l := range strings.Split(string(b), "\n") {
		mine = mine || l == "SB_SERVER="+server
		if t, ok := strings.CutPrefix(l, "SB_TOKEN="); ok {
			given = t
		}
	}
	if !mine {
		return "", ""
	}
	t, _ := os.ReadFile(s.Token())
	if token = strings.TrimSpace(string(t)); !core.ValidMachineToken(token) {
		return "", given
	}
	return token, given
}

// probe asks the control plane for something any of its machines may have: what its answer says of
// this one's token (the body is closed).
func probe(ctx context.Context, up *upstream.Server) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, up.URL()+"/machine/v1/binary.sig", nil)
	if err != nil {
		return nil, err
	}
	resp, err := up.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("couldn't reach %s: %w", up.URL(), err)
	}
	resp.Body.Close()
	return resp, nil
}

// tokenTaken: the control plane takes this machine's token.
func tokenTaken(ctx context.Context, up *upstream.Server) error {
	resp, err := probe(ctx, up)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%s refuses this machine token (HTTP %d): was the machine removed? Add it again for a new one", up.URL(), resp.StatusCode)
	}
	return nil
}

// installSelf puts this program, with its release's signature, where the service runs it from.
func (s *Setup) installSelf(sig string) (string, error) {
	exe, err := selfExe()
	if err != nil {
		return "", err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}
	bin := hostsvc.BinPath(s.Home)
	if same, err := filepath.EvalSymlinks(bin); err == nil && same == exe {
		return bin, nil
	}
	f, err := os.Open(exe)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return "", err
	}
	_ = os.Remove(bin + ".sig") // (the one before's)
	if err := osutil.WriteFile(bin, f, 0o755); err != nil {
		return "", err
	}
	if b, err := os.ReadFile(sig); err == nil {
		return bin, osutil.WriteFile(bin+".sig", bytes.NewReader(b), 0o644)
	}
	return bin, nil
}

// waitOnline shows the service's log from byte from on, until the control plane took the machine.
func (s *Setup) waitOnline(ctx context.Context, server string, from int64) error {
	fmt.Fprintf(s.Out, "Waiting for %s to take this machine (the first time, its Linux part is built: a few minutes) …\n", server)
	ctx, cancel := context.WithTimeout(ctx, onlineMax)
	defer cancel()
	for {
		from = s.showLog(from)
		if _, err := os.Stat(onlinePath(s.Data())); err == nil {
			fmt.Fprintln(s.Out, "Done: this machine is online in Switchboard's Settings > Machines.")
			fmt.Fprintln(s.Out, "Remove it there: it finishes its running work, then uninstalls itself (Docker stays).")
			fmt.Fprintf(s.Out, "If the server is gone: %s machine uninstall\n", hostsvc.BinPath(s.Home))
			return nil
		}
		if err := sleep(ctx, time.Second); err != nil {
			return fmt.Errorf("%s didn't take this machine yet; it goes on trying (its log: %s)", server, s.Log())
		}
	}
}

func (s *Setup) showLog(from int64) int64 {
	f, err := os.Open(s.Log())
	if err != nil {
		return from
	}
	defer f.Close()
	if size(s.Log()) < from { // (a long log is emptied as the service starts)
		from = 0
	}
	n, _ := io.Copy(s.Out, io.NewSectionReader(f, from, 1<<20))
	return from + n
}

// Uninstall removes this Mac as a machine, for one whose control plane is gone: the chats and
// everything in Docker first, so a failure leaves something that can run it again.
func (s *Setup) Uninstall(ctx context.Context) error {
	if _, err := os.Stat(s.Data()); err != nil {
		return fmt.Errorf("this Mac isn't a machine of this user's: %w", err)
	}
	a := &Agent{Provider: s.Provider, Name: Name, DataDir: s.Data()}
	if _, err := a.docker(ctx, "version", "--format", "{{.Server.Arch}}"); err != nil {
		return fmt.Errorf("Docker doesn't answer, so nothing was removed yet: %w", err)
	}
	_ = s.Unload(ctx) // (it may not be loaded)
	if err := a.clearHelper(ctx); err != nil {
		return fmt.Errorf("the chats: %w", err)
	}
	if err := a.RemoveHelper(ctx); err != nil {
		return err
	}
	return s.RemoveFiles()
}

// RemoveFiles removes the token, the service and the program: what is left on the Mac once the
// helper is gone. The service itself goes with the process launchd runs (Unload).
func (s *Setup) RemoveFiles() error {
	bin := hostsvc.BinPath(s.Home)
	var errs []error
	for _, p := range []string{s.plist(), s.Log(), bin + ".sig", bin + ".old", bin + ".old.sig", bin} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, os.RemoveAll(s.Data()))...)
}

// Unload ends the service: this process, when launchd runs it.
func (s *Setup) Unload(ctx context.Context) error {
	return s.Launchctl(ctx, "bootout", domain()+"/"+Label)
}

// launchAgent is the service's property list: started at login, and again whenever it fails.
func launchAgent(argv []string, env [][2]string, log string) []byte {
	var b bytes.Buffer
	b.WriteString(xml.Header + `<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n<plist version=\"1.0\">\n<dict>\n")
	text := func(tag, s string) {
		b.WriteString("<" + tag + ">")
		_ = xml.EscapeText(&b, []byte(s))
		b.WriteString("</" + tag + ">\n")
	}
	text("key", "Label")
	text("string", Label)
	text("key", "ProgramArguments")
	b.WriteString("<array>\n")
	for _, a := range argv {
		text("string", a)
	}
	b.WriteString("</array>\n")
	text("key", "EnvironmentVariables")
	b.WriteString("<dict>\n")
	for _, kv := range env {
		text("key", kv[0])
		text("string", kv[1])
	}
	b.WriteString("</dict>\n")
	text("key", "RunAtLoad")
	b.WriteString("<true/>\n")
	text("key", "KeepAlive")
	b.WriteString("<dict><key>SuccessfulExit</key><false/></dict>\n")
	for _, k := range []string{"StandardOutPath", "StandardErrorPath"} {
		text("key", k)
		text("string", log)
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}

func size(p string) int64 {
	if fi, err := os.Stat(p); err == nil {
		return fi.Size()
	}
	return 0
}
