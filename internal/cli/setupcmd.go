package cli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/api"
	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
	"github.com/Sh1d0w/switchboard-core/internal/ui/jsonui"
	plainui "github.com/Sh1d0w/switchboard-core/internal/ui/plain"
)

// `swbctl setup …`: the setup engine (internal/setup) seen through one of three views
// (internal/ui: --json, plain lines, or the terminal UI): docs/site/reference/swbctl.md,
// "Setting up"; docs/site/reference/setup-protocol.md for --json.

const setupUsage = `usage:
  swbctl setup                                         the wizard (on a terminal)
  swbctl setup server <ssh-target> [--network tailscale|headscale|mesh|local]
                      [--login-server URL] [--iface IF] [--cidr CIDR] [--binary PATH]
  swbctl setup server --here [--network local|tailscale|headscale|mesh]
  swbctl setup machine <ssh-target> [--network tailscale|none] [--server URL]
                       [--name N | --token-stdin] [--plain-ok]
  swbctl setup machine --here [--server URL] [--token-stdin] [--plain-ok]
answers:  --yes --sudo-stdin --token-stdin --sign-here --no-open
docker:   --move-docker-anyway   move to (or update) Docker CE though containers that
                                 aren't Switchboard's run (Docker's restart may stop them)
output:   --json [--schema 1] | --plain | --no-input | --no-color
`

// setupHooks replace the setup's ways into the world (tests): the engine's dependencies and
// the signals.
type setupHooks struct {
	deps    *setup.Deps
	signals chan os.Signal
}

func setupEntry(ctx context.Context, env *Env, args []string) error {
	if code := runSetup(ctx, env, args, setupHooks{}); code != ui.ExitOK {
		return &ExitError{Code: code} // (the view said why)
	}
	return nil
}

// runSetup runs `swbctl setup args…` and returns its exit code. Whatever went wrong has been
// said by then: on stdout as an error event with --json, else on the terminal or stderr.
func runSetup(ctx context.Context, env *Env, args []string, hooks setupHooks) int {
	getenv := env.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var o setup.Options
	var jsonOut, noInput, plainOut, noColor, sudoStdin, tokenStdin, noOpen, help bool
	var schema int
	fs.BoolVar(&o.Here, "here", false, "")
	fs.StringVar(&o.Network, "network", "", "")
	fs.StringVar(&o.LoginServer, "login-server", "", "")
	fs.StringVar(&o.Iface, "iface", "", "")
	fs.StringVar(&o.CIDR, "cidr", "", "")
	fs.StringVar(&o.ServerURL, "server", "", "")
	fs.StringVar(&o.Name, "name", "", "")
	fs.BoolVar(&o.PlainOK, "plain-ok", false, "")
	fs.BoolVar(&o.Yes, "yes", false, "")
	fs.BoolVar(&o.SignHere, "sign-here", false, "")
	fs.BoolVar(&o.MoveDocker, "move-docker-anyway", false, "")
	fs.StringVar(&o.Binary, "binary", "", "")
	fs.BoolVar(&jsonOut, "json", false, "")
	fs.IntVar(&schema, "schema", core.SetupSchema, "")
	fs.BoolVar(&noInput, "no-input", false, "")
	fs.BoolVar(&plainOut, "plain", false, "")
	fs.BoolVar(&noColor, "no-color", false, "")
	fs.BoolVar(&sudoStdin, "sudo-stdin", false, "")
	fs.BoolVar(&tokenStdin, "token-stdin", false, "")
	fs.BoolVar(&noOpen, "no-open", false, "")
	fs.BoolVar(&help, "help", false, "")
	fs.BoolVar(&help, "h", false, "")
	// flags and positionals in any order
	var pos []string
	rest := args
	var perr error
	for {
		if perr = fs.Parse(rest); perr != nil || fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if help {
		fmt.Fprint(env.Stdout, setupUsage)
		return ui.ExitOK
	}
	if len(pos) > 0 {
		o.Mode = pos[0]
	}
	if len(pos) > 1 {
		o.Target = pos[1]
	}
	o.Version = core.Build
	o.JSON, o.SudoStdin, o.TokenStdin = jsonOut, sudoStdin, tokenStdin
	command := strings.TrimSpace("setup " + o.Mode)

	usageErr := ""
	switch {
	case perr != nil:
		usageErr = "swbctl setup: " + perr.Error()
	case len(pos) > 2:
		usageErr = "swbctl setup: too many arguments: " + strings.Join(pos[2:], " ")
	case jsonOut && schema != core.SetupSchema:
		usageErr = fmt.Sprintf("swbctl setup: this swbctl speaks setup schema %d, not %d: use the swbctl your app pins", core.SetupSchema, schema)
	case jsonOut && (sudoStdin || tokenStdin):
		usageErr = "swbctl setup: with --json, secrets come as NDJSON lines on stdin, not --sudo-stdin or --token-stdin"
	case o.Here && runtime.GOOS == "darwin":
		usageErr = "swbctl setup: --here needs Linux. A Mac can only be a machine: swbctl machine install, which the command in Settings → Machines → Add a machine runs"
	}

	// secrets: one line each on stdin, in that order (never a flag value or the environment);
	// typed on a terminal, without echo
	sec := &setup.Secrets{}
	stdinUsed := false
	if usageErr == "" && sudoStdin {
		sec.Sudo, stdinUsed = readSecretLine(env.Stdin, "sudo password for the computer being set up"), true
	}
	if usageErr == "" && tokenStdin {
		sec.Token, stdinUsed = readSecretLine(env.Stdin, "machine token"), true
	}

	stdinTTY, stdoutTTY := ui.IsTerminal(env.Stdin), ui.IsTerminal(env.Stdout)
	w, h := ui.TermSize(env.Stdout)
	view := ui.ChooseView(ui.Conditions{JSON: jsonOut, NoInput: noInput || stdinUsed, Yes: o.Yes, Plain: plainOut,
		StdinTTY: stdinTTY, StdoutTTY: stdoutTTY, Getenv: getenv, Width: w, Height: h})
	colorOff := ui.NoColor(noColor, getenv)

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	events := make(chan ui.Event, 256)
	answers := make(chan ui.Answer, 16)
	events <- ui.Event{Type: ui.EventHello, Hello: &ui.Hello{Schema: core.SetupSchema, Version: core.Build, Command: command}}

	r := setupView(env, view, colorOff, noOpen, w, h, func() { cancel(context.Canceled) })

	// Ctrl+C (outside the terminal UI, which reads it as a key) and SIGTERM: the first
	// cancels (the SSH child is killed, the stream says where it stopped); a second leaves at
	// once. SIGQUIT leaves at once too (exit 131), the terminal given back first. SIGHUP (the
	// terminal is gone) cancels, and leaves once the script has cleaned up: no one closes the view.
	sigs := hooks.signals
	if sigs == nil {
		sigs = make(chan os.Signal, 2)
		signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGHUP)
		defer signal.Stop(sigs)
	}
	runEnded := make(chan struct{})
	defer close(runEnded)
	engineOver := make(chan struct{})
	var quit atomic.Bool
	go func() {
		defer ui.Recover()
		n := 0
		for {
			var sig os.Signal
			select {
			case sig = <-sigs:
			case <-runEnded:
				return
			}
			n++
			if n == 1 && sig != syscall.SIGQUIT {
				cancel(context.Canceled)
				if sig != syscall.SIGHUP {
					continue
				}
				select {
				case <-engineOver:
				case <-time.After(10 * time.Second):
				}
			}
			// the second (or SIGQUIT): out now, through the view (the terminal given back),
			// and if the view doesn't leave within a second, out anyway
			code := ui.ExitInterrupted
			switch sig {
			case syscall.SIGQUIT:
				quit.Store(true)
				code = 128 + int(syscall.SIGQUIT)
			case syscall.SIGHUP:
				code = 128 + int(syscall.SIGHUP)
			}
			cancel(context.Canceled)
			if in, ok := r.(interface{ Interrupt() }); ok {
				in.Interrupt()
			}
			time.AfterFunc(time.Second, func() {
				select {
				case <-runEnded: // (it left in time)
				default:
					ui.RestoreTerminal()
					os.Exit(code)
				}
			})
		}
	}()

	var deps setup.Deps
	if hooks.deps != nil {
		deps = *hooks.deps
	} else {
		deps = setupDeps(env)
	}
	engineDone := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			// a bug in the engine: said, and the stream ended, so the view gives the terminal back
			if rec := recover(); rec != nil {
				events <- ui.Event{Type: ui.EventError, Err: &ui.Failure{Message: fmt.Sprintf("swbctl setup stopped on an internal error: %v. Nothing was removed; please report it.", rec), Code: ui.ExitFailed}}
				err = ui.Exit(ui.ExitFailed, fmt.Errorf("internal error: %v", rec))
				sec.Zero()
			}
			close(events)
			close(engineOver)
			engineDone <- err
		}()
		if usageErr != "" {
			events <- ui.Event{Type: ui.EventError, Err: &ui.Failure{Message: usageErr, Code: ui.ExitUsage}}
			err = ui.Exit(ui.ExitUsage, errors.New(usageErr))
			sec.Zero()
		} else {
			err = setup.Run(ctx, o, sec, deps, events, answers)
		}
	}()
	rerr := r.Run(ctx, events, answers)
	if quit.Load() {
		return 128 + int(syscall.SIGQUIT)
	}
	if errors.Is(rerr, ui.ErrInterrupted) { // a second Ctrl+C in the terminal UI: at once
		cancel(context.Canceled)
		return ui.ExitInterrupted
	}
	if rerr != nil { // (the view gave up: stop, and drain what's left)
		cancel(rerr)
		go func() {
			defer ui.Recover()
			for range events {
			}
		}()
		fmt.Fprintln(env.Stderr, "swbctl setup:", rerr)
	}
	err := <-engineDone
	if usageErr != "" { // (after the view: stdout keeps its one error line with --json)
		fmt.Fprint(env.Stderr, setupUsage)
	}
	if rerr != nil { // (the view failed: whatever the engine said as it was stopped)
		return ui.ExitFailed
	}
	return ui.Code(err)
}

// setupView is the renderer for view.
func setupView(env *Env, view ui.View, noColor, noOpen bool, w, h int, cancel func()) ui.Renderer {
	switch view {
	case ui.ViewJSON:
		return &jsonui.Renderer{Out: env.Stdout, In: env.Stdin, Cancel: cancel}
	case ui.ViewPlain, ui.ViewPlainPrompts:
		return &plainui.Renderer{Out: env.Stdout, Err: env.Stderr, In: env.Stdin, Prompts: view == ui.ViewPlainPrompts,
			NoOpen: noOpen, Open: openURL, Compact: w > 0 && h > 0 && (w < ui.MinWidth || h < ui.MinHeight)}
	}
	return terminalUI(env, noColor, noOpen, cancel)
}

// setupDeps are the engine's real dependencies: this computer, the release cache and its
// verified downloads (for a server on another CPU), and the server at SB_ADDR for a machine's
// token (--name).
func setupDeps(env *Env) setup.Deps {
	d := setup.DefaultDeps()
	d.ServerAddr = env.Getenv("SB_ADDR")
	if f, err := newFetcher(env, ""); err == nil {
		d.Releases = f
	}
	d.Tokens = apiTokens{}
	return d
}

// apiTokens is the server at SB_ADDR for --name: its address for machines (GET /whoami),
// the machine made (POST /machines, as `swbctl machine add`) with its one-time token, and
// removed again (DELETE /machines/{id}?force=1, as `swbctl machine rm --now`).
type apiTokens struct{}

func (apiTokens) ServerURL(ctx context.Context) (string, error) {
	var r struct {
		URL string `json:"url"`
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := callCtx(ctx, "GET", "/whoami", nil, &r); err != nil {
		return "", err
	}
	if r.URL == "" {
		return "", fmt.Errorf("the server at %s doesn't say its address", base)
	}
	return r.URL, nil
}

func (apiTokens) MachineToken(ctx context.Context, name, approval string) (setup.NewMachine, error) {
	var r struct {
		Machine struct {
			ID string `json:"id"`
		} `json:"machine"`
		Token   string `json:"token"`
		Server  string `json:"server"`
		PlainOK bool   `json:"plain_ok"`
	}
	out, err := sendOnce(ctx, "POST", "/machines", newMachineBody(name), approval)
	if err != nil {
		if approval == "" && err.Error() == "confirm_required" {
			err = setup.ErrNeedsApproval
		}
		return setup.NewMachine{}, err
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return setup.NewMachine{}, err
	}
	if r.Token == "" || r.Server == "" || r.Machine.ID == "" {
		return setup.NewMachine{}, fmt.Errorf("the server at %s gave no machine token", base)
	}
	return setup.NewMachine{ID: r.Machine.ID, Server: r.Server, Token: []byte(r.Token), PlainOK: r.PlainOK}, nil
}

// ApproveMachine gets the confirmation the server wants before it makes the machine: from the
// bootstrap secret in SWB_CONFIRM_SECRET at once, else from another Owner device's answer.
func (apiTokens) ApproveMachine(ctx context.Context, name string, say func(string)) (string, error) {
	sum := sha256.Sum256(newMachineBody(name))
	cred, err := confirmCredential("POST", "/api/v1/machines", hex.EncodeToString(sum[:]), "Add the machine "+name, say)
	if err == nil && isCard(cred) {
		// (the card's text says what to do, and stays up while it waits)
		err = awaitCard(ctx, cred, func(string) {})
		if ctx.Err() != nil { // stopped here: take the card off the other devices
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			_ = callCtx(cctx, "DELETE", "/auth/confirmations/"+url.PathEscape(cred), nil, nil)
		}
	}
	return cred, err
}

func newMachineBody(name string) []byte {
	b, _ := json.Marshal(map[string]any{"name": name})
	return b
}

func (apiTokens) RemoveMachine(ctx context.Context, id string) error {
	path := "/machines/" + url.PathEscape(id) + "?force=1"
	_, err := sendOnce(ctx, "DELETE", path, nil, "")
	if err == nil || err.Error() != "confirm_required" {
		return err
	}
	secret := strings.TrimSpace(os.Getenv("SWB_CONFIRM_SECRET"))
	if secret == "" { // (no time here to wait for a card's answer)
		return errors.New("removing it needs another Owner device's approval")
	}
	none := sha256.Sum256(nil)
	cred, err := issueConfirm(secret, "DELETE", api.CanonicalTarget("/api/v1"+path), hex.EncodeToString(none[:]), "Remove a machine whose setup failed", "", sayOut)
	if err != nil {
		return err
	}
	_, err = sendOnce(ctx, "DELETE", path, nil, cred)
	return err
}

// readSecretLine reads one line of f into bytes only, byte by byte (nothing more is taken from
// stdin: the next secret may follow). On a terminal it isn't echoed, and what is asked shows
// on stderr when stderr is a terminal too.
func readSecretLine(f *os.File, what string) []byte {
	if f == nil {
		return nil
	}
	if ui.IsTerminal(f) {
		if ui.IsTerminal(secretErrFile()) {
			fmt.Fprintf(secretOut, "%s (not shown as you type): ", ui.Capital(what))
			defer fmt.Fprintln(secretOut)
		}
		b, _ := readNoEchoBytes(f)
		return b
	}
	b, _ := ui.ReadLine(f)
	return b
}

// secretErrFile is secretOut as a file (nil when it isn't one).
func secretErrFile() *os.File {
	f, _ := secretOut.(*os.File)
	return f
}

// openURL opens a link in the browser (xdg-open), detached; nothing of it reaches our terminal.
func openURL(url string) error {
	if !strings.HasPrefix(url, "https://") {
		return errors.New("not an https link")
	}
	cmd := exec.Command("xdg-open", url)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// copyText puts text on the clipboard: wl-copy, xclip or xsel, whichever is there.
func copyText(text string) error {
	for _, c := range [][]string{{"wl-copy"}, {"xclip", "-selection", "clipboard"}, {"xsel", "--clipboard", "--input"}} {
		if _, err := exec.LookPath(c[0]); err != nil {
			continue
		}
		cmd := exec.Command(c[0], c[1:]...)
		cmd.Stdin = strings.NewReader(text)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		return cmd.Run()
	}
	return errors.New("no clipboard tool (wl-copy, xclip or xsel)")
}

// dockerDNS is what Docker itself gives containers on a computer with no DNS server they can use.
var dockerDNS = []string{"8.8.8.8", "8.8.4.4"}

// dockerConfigEntry is `swbctl docker-config live-restore|dns [<daemon.json>]`: the file (default
// /etc/docker/daemon.json; none is an empty one) with live-restore on, or dns set to dockerDNS, on stdout, every other
// key kept as it is; nothing is written (setup-host.sh puts it in place as root). A file that
// isn't a JSON object is an error: the setup leaves it alone and says so.
// `swbctl docker-config update`, as root: the setup's Docker step on this computer (Docker
// CE, kept up to date, live-restore on; what the machines' Docker notices give to copy).
func dockerConfigEntry(ctx context.Context, env *Env, args []string) error {
	fs := flag.NewFlagSet("docker-config", flag.ContinueOnError)
	moveAnyway := fs.Bool("move-docker-anyway", false, "")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 1 && pos[0] == "update" {
		return dockerUpdate(ctx, env, *moveAnyway)
	}
	var value any = true
	if len(pos) > 0 && pos[0] == "dns" {
		value = dockerDNS
	}
	if len(pos) < 1 || len(pos) > 2 || (pos[0] != "live-restore" && pos[0] != "dns") {
		return usagef("usage: swbctl docker-config live-restore|dns [<daemon.json>] | swbctl docker-config update [--move-docker-anyway]")
	}
	path := "/etc/docker/daemon.json"
	if len(pos) == 2 {
		path = pos[1]
	}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(b) > 1<<20 {
		return fmt.Errorf("%s is too big to be Docker's settings", path)
	}
	out, _, err := setup.SetDaemonKey(b, pos[0], value)
	if err != nil {
		return fmt.Errorf("%s isn't readable: %v", path, err)
	}
	_, err = env.Stdout.Write(out)
	return err
}

// dockerUpdate runs setup-host.sh's Docker step here, saying each step as it goes.
// moveAnyway: the move or an update that restarts Docker goes ahead though containers that
// aren't Switchboard's run.
func dockerUpdate(ctx context.Context, env *Env, moveAnyway bool) error {
	if os.Geteuid() != 0 {
		return errors.New("run it as root: sudo swbctl docker-config update")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "sb-docker-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	script := filepath.Join(dir, "setup-host.sh")
	if err := os.WriteFile(script, setup.Script, 0o700); err != nil {
		return err
	}
	sargs := []string{script, "docker"}
	if moveAnyway {
		sargs = append(sargs, "--move-docker-anyway")
	}
	cmd := exec.CommandContext(ctx, "sh", sargs...)
	cmd.Env = append(os.Environ(), "SB_SWBCTL="+exe)
	cmd.Stderr = env.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		f := strings.SplitN(sc.Text(), " ", 4)
		if len(f) == 4 && f[0] == "@step" && f[2] != "run" {
			fmt.Fprintf(env.Stdout, "%s: %s\n", f[2], f[3])
		}
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("the Docker step failed (%v)", err)
	}
	return nil
}
