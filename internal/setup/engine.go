// Package setup is the setup engine: it sets up Switchboard on this computer or another one
// over SSH (the control plane, or a machine for a control plane's pool). It is a port of the
// desktop app's HostSetup (Sh1d0w/switchboard:src/hostsetup.cpp), function for function, and it
// prints nothing: everything it has to say is a ui.Event, everything it lacks a ui.Prompt
// (a `need`), answered on the answers channel. The views (internal/ui/…) show the stream.
package setup

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/osutil"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// Script is setup-host.sh, copied to the computer being set up and run there.
//
//go:embed setup-host.sh
var Script []byte

// Options are the command's flags. Anything missing is asked for (a `need`), or fails
// naming its flag when nobody can answer.
type Options struct {
	Mode        string // "server" | "machine" | "" (ask)
	Here        bool   // --here: this computer
	Target      string // the SSH target
	Network     string
	LoginServer string // headscale
	Iface       string // mesh
	CIDR        string // mesh, optional
	ServerURL   string // machine: the control plane's address
	Name        string // machine: --name (a token from the server's API, through Deps.Tokens)
	PlainOK     bool   // machine: the server allows plain http to its mesh address
	Yes         bool   // accept the summary and the safe defaults
	SignHere    bool   // Tailnet Lock: sign from this computer when it can
	MoveDocker  bool   // --move-docker-anyway: move or update Docker though containers not Switchboard's run (they stop)
	Binary      string // --binary PATH: the swbctl to install, for another CPU
	Version     string // this swbctl's version (core.Build)
	JSON        bool   // the --json protocol: secrets come as NDJSON lines, never --*-stdin
	SudoStdin   bool   // the sudo password came with --sudo-stdin (for the command to run again)
	TokenStdin  bool   // the machine token came with --token-stdin (likewise)
}

// Secrets are given up front (--sudo-stdin, --token-stdin, the --json secrets line) or asked
// for. They are only ever bytes, written to the script's stdin, and zeroed when the setup
// ends, however it ends.
type Secrets struct {
	Sudo  []byte
	Token []byte
}

// Zero forgets them.
func (s *Secrets) Zero() {
	if s == nil {
		return
	}
	ui.Zero(s.Sudo)
	ui.Zero(s.Token)
	s.Sudo, s.Token = nil, nil
}

// ReleaseFetcher downloads a verified swbctl of a version for linux/arch into the release
// cache (release.Fetcher: the signed release manifest). progress reports bytes. UpdateSig is
// the release's swbctl.sig (its manifest and signature), from the cache or downloaded.
type ReleaseFetcher interface {
	Fetch(ctx context.Context, version string, p release.Platform, progress func(done, total int64)) (path string, err error)
	UpdateSig(ctx context.Context, version string) ([]byte, error)
}

// TokenSource is the server's API for `--name N`: ServerURL is the address the server gives
// its machines (nothing is made: for the review); MachineToken makes the machine and hands out
// its one-time token, once the review is confirmed (ErrNeedsApproval: the server wants it
// approved first; ApproveMachine asks for that, says who has to, and waits for the credential
// MachineToken then takes); RemoveMachine removes it again, at once,
// when the setup fails after it was made. Each honours its ctx. MachineToken's isn't the run's:
// a stop (Ctrl+C) never cuts its request short, since the machine may already be made and only
// the answer has its id (to remove it); it has 30 seconds (MachineTokenTimeout). RemoveMachine
// has 15 (RemoveMachineTimeout).
type TokenSource interface {
	ServerURL(ctx context.Context) (string, error)
	MachineToken(ctx context.Context, name, approval string) (NewMachine, error)
	ApproveMachine(ctx context.Context, name string, say func(string)) (approval string, err error)
	RemoveMachine(ctx context.Context, id string) error
}

// ErrNeedsApproval: the server made no machine; another Owner device has to approve it.
var ErrNeedsApproval = errors.New("another Owner device has to approve the new machine")

// How long --name's calls may take (TokenSource).
const (
	MachineTokenTimeout  = 30 * time.Second
	RemoveMachineTimeout = 15 * time.Second
)

// NewMachine is a machine just made on the server, and its one-time token.
type NewMachine struct {
	ID      string
	Server  string // the server's address for its machines
	Token   []byte
	PlainOK bool
}

// Deps are the engine's ways into the world; tests replace them.
type Deps struct {
	Env        []string // the children's environment (nil: ours)
	Host       HostSystem
	SelfArch   string // runtime.GOARCH
	CacheDir   string // ~/.cache/switchboard/releases
	Releases   ReleaseFetcher
	Tokens     TokenSource
	SSHHosts   func() []string // offered for the target
	ServerAddr string          // SB_ADDR, the default for --server
	PollEvery  time.Duration   // Tailnet Lock's look at this computer (3 s)
	HealthWait time.Duration   // how long the light path waits for /health (15 s)
	LockWait   time.Duration   // how long --here waits for another setup on this computer to end
	// NewTransport reaches the target; nil: system ssh/scp, or this computer for --here.
	NewTransport func(target string) Transport
}

func (d Deps) healthWait() time.Duration {
	if d.HealthWait > 0 {
		return d.HealthWait
	}
	return 15 * time.Second
}

// DefaultDeps are the real ones.
func DefaultDeps() Deps {
	home, _ := os.UserHomeDir()
	return Deps{
		Host:       OSHost{},
		SelfArch:   runtime.GOARCH,
		CacheDir:   release.DefaultCacheDir(os.Getenv),
		SSHHosts:   func() []string { return SSHHosts(home) },
		ServerAddr: os.Getenv("SB_ADDR"),
		PollEvery:  3 * time.Second,
		LockWait:   15 * time.Second, // (one just stopped cleans up in less)
	}
}

// Engine is one run of the setup.
type Engine struct {
	opts    Options
	sec     *Secrets
	deps    Deps
	out     chan<- ui.Event
	in      <-chan ui.Answer
	asked   bool
	netArgs []string
	login   string
	rows    []planRow
	states  map[string]string
	texts   map[string]string
	result  map[string]string
	auth    string
	command string
	made    *NewMachine // --name: the machine made on the server for this run, until it succeeds
}

type planRow struct{ id, title string }

// Run runs the setup, sending what happens on events and taking answers; it returns when the
// setup has finished, failed or been cancelled (ctx), with an error whose ui.Code is the
// command's exit code. It never closes events. Secrets are zeroed before it returns.
func Run(ctx context.Context, opts Options, sec *Secrets, deps Deps, events chan<- ui.Event, answers <-chan ui.Answer) error {
	if sec == nil {
		sec = &Secrets{}
	}
	defer sec.Zero()
	if deps.Host == nil {
		deps.Host = OSHost{}
	}
	if deps.SelfArch == "" {
		deps.SelfArch = runtime.GOARCH
	}
	if deps.PollEvery <= 0 {
		deps.PollEvery = 3 * time.Second
	}
	e := &Engine{opts: opts, sec: sec, deps: deps, out: events, in: answers,
		states: map[string]string{}, texts: map[string]string{}, result: map[string]string{}}
	if err := e.resolve(ctx); err != nil {
		return err
	}
	if !e.hereMachine() { // (started by add-machine.sh from a temporary folder: its command is the one to run again)
		e.command = CommandLine(e.opts)
	}
	var err error
	if e.opts.Mode == "server" && e.opts.Here && e.opts.Network == "local" {
		err = e.runHere(ctx)
	} else {
		err = e.runScript(ctx)
	}
	if err != nil {
		return err
	}
	e.made = nil // (it joined: it stays)
	if e.hereMachine() {
		_ = os.Remove(e.pendingToken())
	}
	if ctx.Err() != nil {
		return e.stopped(ctx)
	}
	e.emit(ui.Event{Type: ui.EventResult, Result: &ui.Result{Values: e.result, Next: e.nextSteps()}})
	e.emit(ui.Event{Type: ui.EventDone})
	return nil
}

func (e *Engine) emit(ev ui.Event) { e.out <- ev }

// ---- questions ----

// MissingError is a prompt nobody could answer.
type MissingError struct {
	Command string
	Prompt  ui.Prompt
	JSON    bool // under --json: the stdin lines that answer, not the --*-stdin flags
}

// jsonAnswers are the answers that come on stdin under --json (setup-protocol.md).
var jsonAnswers = map[string]string{
	PromptToken:     `machine_token in a {"type":"secrets"} line on stdin`,
	PromptServerURL: `--server, or server_url in a {"type":"secrets"} line on stdin`,
	PromptSudo:      `a {"type":"sudo","password":"…"} line on stdin`,
}

func (m *MissingError) Error() string {
	pass := m.Prompt.Flag
	if m.Prompt.Choices != "" {
		pass += " " + m.Prompt.Choices
	}
	if j, ok := jsonAnswers[m.Prompt.ID]; ok && m.JSON {
		pass = j
	}
	return fmt.Sprintf("%s: %s and there is no terminal to ask on: pass %s", m.Command, m.Prompt.Missing, pass)
}

func (e *Engine) commandName() string {
	if e.opts.Mode == "" {
		return "swbctl setup"
	}
	return "swbctl setup " + e.opts.Mode
}

// ask sends a need and waits for its answer.
func (e *Engine) ask(ctx context.Context, p ui.Prompt) (ui.Answer, error) {
	e.emit(ui.Event{Type: ui.EventNeed, Need: &p})
	for {
		select {
		case a, ok := <-e.in:
			if !ok {
				a = ui.Answer{ID: p.ID, None: true}
			}
			if a.ID != p.ID {
				ui.Zero(a.Secret)
				continue // (a late answer to something else)
			}
			if a.None && p.Optional {
				return a, nil
			}
			if a.None {
				ui.Zero(a.Secret)
				code := ui.ExitUsage
				if p.ID == PromptSudo {
					code = ui.ExitNeedsSudo
				}
				if e.hereMachine() && p.ID == PromptSudo && !e.opts.JSON { // (add-machine.sh takes no --sudo-stdin)
					return a, e.failCode("", "This computer needs the sudo password and there is no terminal to ask on: run the command in a terminal, or as a user whose sudo asks for none", code, true)
				}
				m := &MissingError{Command: e.commandName(), Prompt: p, JSON: e.opts.JSON}
				return a, e.failCode("", m.Error(), code, p.ID == PromptSudo)
			}
			if p.Validate != nil && !p.Secret() {
				if err := p.Validate(a.Value); err != nil {
					return a, e.usage(sentence(err.Error()))
				}
			}
			return a, nil
		case <-ctx.Done():
			return ui.Answer{}, e.stopped(ctx)
		}
	}
}

// resolve fills in what the command line didn't give: by asking, or by the safe defaults
// (--yes), and checks it all before anything runs.
func (e *Engine) resolve(ctx context.Context) error {
	o := &e.opts
	o.Target = strings.TrimSpace(o.Target)
	if o.Mode != "" && o.Mode != "server" && o.Mode != "machine" {
		return e.usage("Set up a server or a machine: swbctl setup server|machine.")
	}
	if o.Here && o.Target != "" {
		return e.usage("Give either --here or an SSH target, not both.")
	}
	if o.Name != "" && (o.TokenStdin || len(e.sec.Token) > 0) {
		return e.usage("Give either --name (swbctl adds the machine on your server) or --token-stdin (a token you made), not both.")
	}
	if o.Name != "" && (o.Mode == "server" || o.Here) {
		return e.usage("--name goes with setup machine <ssh-target>: it names the machine added to your server.")
	}
	if o.Mode == "" || (o.Mode == "server" && !o.Here && o.Target == "") {
		e.asked = true
		a, err := e.ask(ctx, promptWhere(o.Mode == "server"))
		if err != nil {
			return err
		}
		switch a.Value {
		case "here":
			o.Mode, o.Here = "server", true
		case "server", "machine":
			o.Mode = a.Value
		default:
			return e.usage("Choose a server here, a server over SSH or a machine.")
		}
	}
	if o.Name != "" && o.Mode != "machine" { // (chosen in the wizard)
		return e.usage("--name goes with setup machine: it names the machine added to your server.")
	}
	if !o.Here {
		if o.Target == "" {
			e.asked = true
			var hosts []string
			if e.deps.SSHHosts != nil {
				hosts = e.deps.SSHHosts()
			}
			a, err := e.ask(ctx, promptTarget(o.Mode, hosts))
			if err != nil {
				return err
			}
			o.Target = strings.TrimSpace(a.Value)
		}
		if ValidateTarget(o.Target) != nil {
			return e.usage("Enter the computer's SSH address, like user@host or a name from your SSH config.")
		}
	}
	if e.hereMachine() {
		if strings.TrimSpace(o.ServerURL) == "" {
			a, err := e.ask(ctx, promptServerURL(e.deps.ServerAddr))
			if err != nil {
				return err
			}
			o.ServerURL, o.PlainOK = a.Value, o.PlainOK || a.PlainOK
		}
		if o.Network == "" {
			o.Network = networkFor(strings.TrimSpace(o.ServerURL))
		}
	}
	if o.Network == "" {
		p := promptNetwork(o.Mode, o.Here)
		if o.Yes || (o.Here && !e.asked) { // (setup server --here: the light path)
			o.Network = p.Default
		} else {
			e.asked = true
			a, err := e.ask(ctx, p)
			if err != nil {
				return err
			}
			o.Network = a.Value
		}
	}
	arg := ""
	switch {
	case o.Mode == "server" && o.Network == "headscale":
		if strings.TrimSpace(o.LoginServer) == "" {
			e.asked = true
			a, err := e.ask(ctx, promptLoginServer())
			if err != nil {
				return err
			}
			o.LoginServer = a.Value
		}
		o.LoginServer = strings.TrimSuffix(strings.TrimSpace(o.LoginServer), "/")
		arg = o.LoginServer
	case o.Mode == "server" && o.Network == "mesh":
		if strings.TrimSpace(o.Iface) == "" {
			wizard := e.asked
			e.asked = true
			a, err := e.ask(ctx, promptIface())
			if err != nil {
				return err
			}
			o.Iface = a.Value
			if wizard && o.CIDR == "" { // (only in the wizard: on a command line it's optional)
				a, err := e.ask(ctx, promptCIDR())
				if err != nil {
					return err
				}
				o.CIDR = a.Value
			}
		}
		o.Iface = strings.TrimSpace(o.Iface)
		arg = o.Iface
	}
	if (o.LoginServer != "" && o.Network != "headscale") || (o.Iface != "" && o.Network != "mesh") {
		return e.usage("--login-server goes with --network headscale, --iface and --cidr with --network mesh.")
	}
	e.netArgs = NetworkArgs(o.Mode, o.Network, arg, o.CIDR)
	if e.netArgs == nil {
		if o.Mode == "server" && (o.Network == "headscale" || o.Network == "mesh") {
			return e.usage("Check the network's details: a Headscale server like https://headscale.example.com, or an interface name like wg0.")
		}
		return e.usage(fmt.Sprintf("Unknown network for a %s: %s (choose %s).", o.Mode, o.Network, promptNetwork(o.Mode, o.Here).Choices))
	}
	if o.Network == "headscale" {
		e.login = e.netArgs[1]
	}
	// --name N: the machine is made on the server only once the review is confirmed (below);
	// the review shows the server's own address for its machines
	makeMachine := o.Mode == "machine" && o.Name != "" && len(e.sec.Token) == 0
	serverFromAPI := false
	if o.Mode == "machine" {
		if makeMachine && e.deps.Tokens == nil {
			return e.usage("--name needs the server's API, which this build doesn't have yet: give the token on stdin (--token-stdin).")
		}
		if makeMachine && strings.TrimSpace(o.ServerURL) == "" {
			url, err := e.deps.Tokens.ServerURL(ctx)
			if err != nil {
				return e.failCode("", "Couldn't reach the server to add the machine: "+err.Error(), ui.ExitFailed, false)
			}
			o.ServerURL, serverFromAPI = url, true
		}
		if strings.TrimSpace(o.ServerURL) == "" {
			e.asked = true
			a, err := e.ask(ctx, promptServerURL(e.deps.ServerAddr))
			if err != nil {
				return err
			}
			o.ServerURL = a.Value
			o.PlainOK = o.PlainOK || a.PlainOK
		}
		o.ServerURL = strings.TrimSuffix(strings.TrimSpace(o.ServerURL), "/")
		if !strings.HasPrefix(o.ServerURL, "https://") && !strings.HasPrefix(o.ServerURL, "http://") || strings.ContainsAny(o.ServerURL, " \n\r\t") {
			return e.usage("The server's address is a URL: https://… (or http:// to its mesh address).")
		}
		if o.Here {
			if err := e.resolveHereToken(ctx); err != nil {
				return err
			}
		} else if len(e.sec.Token) == 0 && !makeMachine {
			e.asked = true
			a, err := e.ask(ctx, promptToken())
			if err != nil {
				return err
			}
			e.sec.Token = a.Secret
		}
	}
	if err := e.checkSecrets(); err != nil {
		return err
	}
	if e.asked && !o.Yes {
		a, err := e.ask(ctx, promptConfirm(e.summary(), CommandLine(*o)))
		if err != nil {
			return err
		}
		if a.Value != "yes" {
			return e.failCode("", "Nothing was set up.", ui.ExitInterrupted, false)
		}
	}
	if makeMachine {
		m, err := e.makeMachine(ctx, "")
		if errors.Is(err, ErrNeedsApproval) && ctx.Err() == nil {
			var approval string
			approval, err = e.deps.Tokens.ApproveMachine(ctx, o.Name, func(text string) {
				e.emit(ui.Event{Type: ui.EventNotice, Notice: &ui.Notice{Text: text}})
			})
			if err == nil {
				err = ctx.Err() // (stopped just as it was approved: nothing is made)
			}
			if err == nil {
				m, err = e.makeMachine(ctx, approval)
			}
		}
		if err == nil {
			e.made = &m // (before anything else: a stop now removes it again)
		}
		if ctx.Err() != nil {
			return e.stopped(ctx)
		}
		if err != nil {
			return e.failCode("", "Couldn't add the machine on the server: "+err.Error(), ui.ExitFailed, false)
		}
		e.sec.Token = m.Token
		if serverFromAPI {
			o.ServerURL, o.PlainOK = strings.TrimSuffix(strings.TrimSpace(m.Server), "/"), o.PlainOK || m.PlainOK
		}
		if err := e.checkSecrets(); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) makeMachine(ctx context.Context, approval string) (NewMachine, error) {
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), MachineTokenTimeout)
	defer cancel()
	return e.deps.Tokens.MachineToken(mctx, e.opts.Name, approval)
}

// forgetMachine removes the machine made for this run (--name) once the setup has failed or
// stopped, so no machine that never joined is left on the server; it says what happened, as a
// sentence to add to the failure ("" when nothing was made). One that already joined (the
// agent step went through) stays: removing it would make it uninstall itself.
func (e *Engine) forgetMachine() string {
	m := e.made
	if m == nil {
		return ""
	}
	e.made = nil
	if e.states["agent"] == ui.StateOK {
		return fmt.Sprintf(" The machine %q joined the server before this, and stays.", e.opts.Name)
	}
	// (the run's own context may be the cancelled one)
	ctx, cancel := context.WithTimeout(context.Background(), RemoveMachineTimeout)
	defer cancel()
	if err := e.deps.Tokens.RemoveMachine(ctx, m.ID); err != nil {
		return fmt.Sprintf(" On the server, the machine %q added for this setup is left over (%v): remove it with swbctl machine rm %s --now.", e.opts.Name, err, m.ID)
	}
	return fmt.Sprintf(" On the server, the machine %q added for this setup was removed again.", e.opts.Name)
}

// checkSecrets: one line each (the script reads them line by line).
func (e *Engine) checkSecrets() error {
	for _, s := range [][]byte{e.sec.Sudo, e.sec.Token} {
		for _, c := range s {
			if c == '\n' || c == '\r' || c == 0 {
				return e.usage("A password or token can't contain a line break.")
			}
		}
	}
	return nil
}

// summary is the review's rows.
func (e *Engine) summary() [][2]string {
	o := e.opts
	var rows [][2]string
	switch {
	case o.Mode == "machine":
		rows = append(rows, [2]string{"Set up", "a machine for your server"}, [2]string{"Computer", o.Target}, [2]string{"Server", o.ServerURL})
		if o.Name != "" && len(e.sec.Token) == 0 { // (made once this is confirmed)
			rows = append(rows, [2]string{"Name", o.Name + " (added to the server)"})
		}
	case o.Here:
		rows = append(rows, [2]string{"Set up", "Switchboard on this computer"})
	default:
		rows = append(rows, [2]string{"Set up", "Switchboard on another computer"}, [2]string{"Computer", o.Target})
	}
	net := o.Network
	for _, opt := range append(append(append([]ui.Option{}, serverNetworks...), machineNetworks...), hereNetworks...) {
		if opt.Value == o.Network {
			net = opt.Label
			break
		}
	}
	switch o.Network {
	case "headscale":
		net += " (" + o.LoginServer + ")"
	case "mesh":
		net += " (" + o.Iface
		if o.CIDR != "" {
			net += ", " + o.CIDR
		}
		net += ")"
	}
	rows = append(rows, [2]string{"Network", net})
	return rows
}

// CommandLine is the command that does the same without questions ("next time").
func CommandLine(o Options) string {
	parts := []string{"swbctl", "setup", o.Mode}
	if o.Here {
		parts = append(parts, "--here")
	} else if o.Target != "" {
		parts = append(parts, osutil.ShellQuote(o.Target))
	}
	if o.Network != "" && !(o.Here && o.Network == "local") {
		parts = append(parts, "--network", o.Network)
	}
	switch o.Network {
	case "headscale":
		parts = append(parts, "--login-server", o.LoginServer)
	case "mesh":
		parts = append(parts, "--iface", o.Iface)
		if o.CIDR != "" {
			parts = append(parts, "--cidr", o.CIDR)
		}
	}
	if o.Mode == "machine" && o.ServerURL != "" {
		parts = append(parts, "--server", osutil.ShellQuote(o.ServerURL))
	}
	if o.Mode == "machine" && o.PlainOK {
		parts = append(parts, "--plain-ok")
	}
	if o.Mode == "machine" && o.Name != "" {
		parts = append(parts, "--name", osutil.ShellQuote(o.Name))
	}
	if o.Binary != "" {
		parts = append(parts, "--binary", osutil.ShellQuote(o.Binary))
	}
	if o.SignHere {
		parts = append(parts, "--sign-here")
	}
	if o.MoveDocker {
		parts = append(parts, "--move-docker-anyway")
	}
	// (secrets given on stdin: the same flags, so it reads them again; asked for, asked again)
	if o.SudoStdin && !o.JSON {
		parts = append(parts, "--sudo-stdin")
	}
	if o.TokenStdin && !o.JSON && o.Mode == "machine" {
		parts = append(parts, "--token-stdin")
	}
	return strings.Join(parts, " ")
}

// ---- the checklist ----

func (e *Engine) plan(rows []planRow) {
	e.rows = rows
	steps := make([]ui.PlanStep, len(rows))
	for i, r := range rows {
		steps[i] = ui.PlanStep{ID: r.id, Title: r.title}
		if r.id == "tailscale" && len(e.netArgs) > 0 {
			steps[i].Network = e.netArgs[0]
		}
	}
	e.emit(ui.Event{Type: ui.EventPlan, Plan: steps})
}

func (e *Engine) markStep(id, state string) { e.states[id] = state }

func (e *Engine) step(id, state, text string) {
	e.states[id] = state
	if text != "" {
		e.texts[id] = text
	}
	e.emit(ui.Event{Type: ui.EventStep, Step: &ui.Step{ID: id, State: state, Text: text}})
}

func (e *Engine) title(id string) string {
	for _, r := range e.rows {
		if r.id == id {
			return r.title
		}
	}
	return id
}

// running is the step running now (the last one that is).
func (e *Engine) running() string {
	id := ""
	for _, r := range e.rows {
		if e.states[r.id] == "run" {
			id = r.id
		}
	}
	return id
}

func (e *Engine) usage(msg string) error {
	return e.failCode("", msg, ui.ExitUsage, false)
}

func (e *Engine) fail(step, msg string, code int) error {
	return e.failCode(step, msg, code, true)
}

// failCode ends the stream with an error. The steps still running are marked failed.
func (e *Engine) failCode(step, msg string, code int, resumable bool) error {
	if step == "" {
		step = e.running()
	}
	msg = Clean(msg) + e.forgetMachine()
	for _, r := range e.rows {
		if e.states[r.id] == "run" {
			e.step(r.id, "fail", "")
		}
	}
	ui.Zero(e.sec.Sudo) // (asked for again)
	e.sec.Sudo = nil
	f := &ui.Failure{Message: msg, Code: code, Resumable: resumable && len(e.rows) > 0}
	if step != "" {
		f.Step, f.Title = step, e.title(step)
	}
	if f.Resumable {
		f.Command = e.command
	}
	e.emit(ui.Event{Type: ui.EventError, Err: f})
	return ui.Exit(code, errors.New(msg))
}

// stopped ends a cancelled run: where it stopped, and that the same command continues.
func (e *Engine) stopped(ctx context.Context) error {
	step := e.running()
	f := &ui.Failure{Code: ui.ExitInterrupted, Step: step}
	switch {
	case len(e.rows) == 0:
		f.Message = "Stopped. Nothing was set up."
	case step == "":
		f.Message = "Stopped. Nothing was removed."
		f.Resumable, f.Command = true, e.command
	default:
		f.Title = e.title(step)
		f.Message = "Stopped at " + f.Title + ". Nothing was removed."
		f.Resumable, f.Command = true, e.command
	}
	f.Message += e.forgetMachine()
	e.emit(ui.Event{Type: ui.EventError, Err: f})
	return ui.Exit(ui.ExitInterrupted, context.Cause(ctx))
}

// ---- setup-host.sh, over SSH or here ----

func (e *Engine) scriptRows(local bool) []planRow {
	net := e.netArgs[0]
	netTitle := map[string]string{"tailscale": "Tailscale", "headscale": "Headscale", "mesh": "The mesh"}[net]
	if netTitle == "" {
		netTitle = "Network"
	}
	connect := "Connecting over SSH"
	if local {
		connect = "Getting ready"
	}
	rows := []planRow{{"connect", connect}, {"copy", "Copying the setup"}, {"os", "Checking the system"},
		{"git", "git"}, {"docker", "Docker"}, {"docker-access", "Docker access"}, {"tailscale", netTitle},
		{"linger", "Staying up after logout"}}
	if e.opts.Mode == "server" {
		publish := "Making it reachable"
		if net == "local" {
			publish = "This computer only"
		}
		rows = append(rows, planRow{"install", "Installing Switchboard"}, planRow{"publish", publish})
	} else {
		// (the step id stays "agent", the script's; the text says what it is)
		rows = append(rows, planRow{"agent", "Joining your server"}, planRow{"kvm", "Docker for agents"})
	}
	// Tailscale's auto-update is turned on last wherever Tailscale is in play: the rows
	// mirror setup-host.sh's case list, so no network shows "Not a Tailscale network".
	if net == "tailscale" || net == "headscale" || (e.opts.Mode == "machine" && net == "none") {
		rows = append(rows, planRow{"tailscale-autoupdate", "Keeping Tailscale up to date"})
	}
	return rows
}

func (e *Engine) transport() Transport {
	if e.deps.NewTransport != nil {
		return e.deps.NewTransport(e.opts.Target)
	}
	if e.opts.Here {
		return &Local{Home: e.deps.Host.Home(), Env: e.deps.Env}
	}
	return &SSH{Target: e.opts.Target, Env: e.deps.Env}
}

func (e *Engine) runScript(ctx context.Context) error {
	tr := e.transport()
	e.plan(e.scriptRows(e.opts.Here))

	e.step("connect", "run", "")
	if l, ok := tr.(*Local); ok {
		unlock, err := l.lock(ctx, e.deps.LockWait, func() {
			e.step("connect", "run", "Another setup is running on this computer: waiting for it to end")
		})
		if ctx.Err() != nil {
			return e.stopped(ctx)
		}
		if err != nil {
			return e.fail("connect", sentence(err.Error()), ui.ExitFailed)
		}
		defer unlock()
	}
	arch, err := tr.Connect(ctx)
	if ctx.Err() != nil {
		return e.stopped(ctx)
	}
	if err != nil {
		return e.fail("connect", sentence(err.Error()), ui.ExitFailed)
	}
	if arch != "amd64" && arch != "arm64" {
		return e.fail("connect", fmt.Sprintf("%s has a processor Switchboard doesn't support (%s).", ui.Capital(tr.Where()), arch), ui.ExitFailed)
	}
	if n, ok := tr.(noter); ok && len(n.Notes()) > 0 {
		e.markStep("connect", "ok")
		e.texts["connect"] = tr.Where()
		e.emit(ui.Event{Type: ui.EventStep, Step: &ui.Step{ID: "connect", State: ui.StateOK, Text: tr.Where(), Warnings: n.Notes()}})
	} else {
		e.step("connect", "ok", tr.Where())
	}

	e.step("copy", "run", "")
	dir, err := os.MkdirTemp("", "swbctl-script-")
	if err != nil {
		return e.fail("copy", err.Error(), ui.ExitFailed)
	}
	defer os.RemoveAll(dir)
	script := filepath.Join(dir, "setup-host.sh")
	if err := os.WriteFile(script, Script, 0o755); err != nil {
		return e.fail("copy", err.Error(), ui.ExitFailed)
	}
	files := []File{{Name: "setup-host.sh", Path: script}}
	sigWarn := ""
	if e.opts.Mode == "server" { // (the server also checks a mesh interface before it's installed)
		bin, err := e.binaryFor(ctx, arch, tr.Where())
		if ctx.Err() != nil {
			return e.stopped(ctx)
		}
		if err != nil { // (a wrong --binary or none to fetch: 2; a failed download or a self that can't be read: 1)
			return e.fail("copy", err.Error(), ui.Code(err))
		}
		files = append(files, File{Name: "swbctl", Path: bin})
		// its release's signature beside it, for the server's machines (sig.go); the script
		// installs it with the binary, or removes a stale one when there is none
		sig, w := e.sigFor(ctx, bin, arch, e.opts.Binary != "", tr.Where())
		if ctx.Err() != nil {
			return e.stopped(ctx)
		}
		if sig != nil {
			p := filepath.Join(dir, SigName)
			if err := os.WriteFile(p, sig, 0o644); err != nil {
				return e.fail("copy", err.Error(), ui.ExitFailed)
			}
			files = append(files, File{Name: SigName, Path: p})
		}
		sigWarn = w
	}
	if err := tr.Copy(ctx, files); err != nil {
		if ctx.Err() != nil {
			return e.stopped(ctx)
		}
		return e.fail("copy", sentence(err.Error()), ui.ExitFailed)
	}
	e.step("copy", "ok", "")

	tokens := 0
	for attempt := 0; ; attempt++ {
		code, stderr, err := e.runOnce(ctx, tr)
		if ctx.Err() != nil {
			if st, ok := tr.(remoteStopper); ok { // (what runs there may outlive the connection)
				sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_ = st.Stop(sctx)
				cancel()
			}
			return e.stopped(ctx)
		}
		if err != nil {
			return e.fail("", sentence(err.Error()), ui.ExitFailed)
		}
		if code == ui.ExitNeedsSudo { // it needs the sudo password
			why := ""
			if len(e.sec.Sudo) > 0 {
				why = "sudo didn't take that password: try again."
			}
			if attempt >= 3 {
				return e.fail("os", "sudo didn't take the password", ui.ExitFailed)
			}
			for _, r := range e.rows {
				if e.states[r.id] == "run" {
					e.states[r.id] = "wait"
				}
			}
			a, err := e.ask(ctx, promptSudo(tr.Where(), why))
			if err != nil {
				return err
			}
			e.sec.Sudo = a.Secret
			if err := e.checkSecrets(); err != nil {
				return err
			}
			continue // (the copied files are still there)
		}
		if code == exitNeedsToken {
			const refused = "The server refuses this machine token: was the machine removed, or its token replaced?"
			if tokens++; !e.opts.Here || tokens > 3 {
				return e.fail("agent", refused+" Add the machine again for a new token.", ui.ExitFailed)
			}
			_ = os.Remove(e.pendingToken())
			if err := e.askHereToken(ctx, refused); err != nil {
				return err
			}
			attempt--
			continue
		}
		if code != 0 {
			why, at := "", ""
			for _, r := range e.rows {
				if e.states[r.id] == "fail" {
					at = r.id
					if e.texts[r.id] != "" {
						why = e.texts[r.id]
					}
				}
			}
			if why == "" {
				why = "The setup stopped: " + tailOf(stderr, 300)
			}
			return e.fail(at, why, ui.ExitFailed)
		}
		// no signature for the swbctl copied: said on the install step, unless the script kept
		// a newer install there (which has its own)
		if sigWarn != "" && e.states["install"] == ui.StateOK && !strings.HasSuffix(e.texts["install"], ", so kept)") {
			e.emit(ui.Event{Type: ui.EventStep, Step: &ui.Step{ID: "install", State: ui.StateOK, Text: e.texts["install"], Warnings: []string{sigWarn}}})
		}
		return nil
	}
}

func tailOf(s string, n int) string {
	s = strings.TrimSpace(Clean(s))
	if len(s) > n {
		s = "…" + s[len(s)-n:]
	}
	if s == "" {
		s = "no reason given"
	}
	return s
}

// stdin is what the script reads first: the sudo password (maybe none), then a machine's
// server, token and plain-http flag. Never arguments, files or the environment.
func (e *Engine) stdin() []byte {
	b := make([]byte, 0, len(e.sec.Sudo)+len(e.sec.Token)+len(e.opts.ServerURL)+8)
	b = append(append(b, e.sec.Sudo...), '\n')
	if e.opts.Mode == "machine" {
		b = append(append(b, e.opts.ServerURL...), '\n')
		b = append(append(b, e.sec.Token...), '\n')
		if e.opts.PlainOK {
			b = append(b, '1')
		}
		b = append(b, '\n')
	}
	return b
}

func (e *Engine) runOnce(ctx context.Context, tr Transport) (int, string, error) {
	type done struct {
		code   int
		stderr string
		err    error
	}
	lines := make(chan string, 64)
	fin := make(chan done, 1)
	in := e.stdin()
	defer ui.Zero(in)
	args := append([]string{e.opts.Mode}, e.netArgs...)
	if e.opts.MoveDocker {
		args = append(args, "--move-docker-anyway")
	}
	go func() {
		defer ui.Recover()
		c, s, err := tr.Run(ctx, args, in, lines)
		fin <- done{c, s, err}
	}()
	sg := newSigner(e.deps.Env, e.deps.PollEvery, e.opts.SignHere)
	defer sg.clear()
	answers := e.in
	for lines != nil {
		select {
		case raw, ok := <-lines:
			if !ok {
				lines = nil
				continue
			}
			e.handleLine(raw, sg, ctx)
		case r := <-sg.results:
			changed, ask := sg.handle(r)
			if changed {
				e.emitSign(sg)
			}
			if ask {
				p := promptSign(Clean(sg.state.Peer))
				e.emit(ui.Event{Type: ui.EventNeed, Need: &p})
			}
		case a, ok := <-answers:
			if !ok {
				answers = nil
				continue
			}
			if a.ID == PromptSign {
				if a.Value == "yes" && sg.signHere() {
					e.emitSign(sg)
				} else if a.Value != "yes" {
					sg.declined = true
				}
			}
			ui.Zero(a.Secret)
		}
	}
	r := <-fin
	if e.auth != "" {
		e.auth = ""
		e.emit(ui.Event{Type: ui.EventAuth, Auth: &ui.Auth{}})
	}
	if sg.active() {
		sg.clear()
		e.emitSign(sg)
	}
	return r.code, r.stderr, r.err
}

func (e *Engine) emitSign(sg *signer) {
	s := sg.state
	e.emit(ui.Event{Type: ui.EventSign, Sign: &ui.Sign{NodeKey: s.NodeKey, TLPub: s.TLPub, Peer: Clean(s.Peer),
		CanSignHere: s.CanSignHere, Signing: s.Signing, Error: s.Error}})
}

func (e *Engine) handleLine(raw string, sg *signer, ctx context.Context) {
	l := ParseLine(strings.TrimSpace(raw), e.login)
	switch l.Kind {
	case "step":
		e.step(l.ID, l.State, l.Text)
		if (l.ID == "tailscale" || l.ID == "publish") && l.State != "run" && e.auth != "" {
			e.auth = ""
			e.emit(ui.Event{Type: ui.EventAuth, Auth: &ui.Auth{}})
		}
		if l.ID == "tailscale" && l.State != "run" && sg.active() { // (signed, or given up)
			sg.clear()
			e.emitSign(sg)
		}
	case "sign":
		if sg.start(ctx, l.NodeKey, l.TLPub) {
			if e.auth != "" { // (signed in: what's left is the signature)
				e.auth = ""
				e.emit(ui.Event{Type: ui.EventAuth, Auth: &ui.Auth{}})
			}
			e.emitSign(sg)
		}
	case "auth":
		if l.URL != e.auth {
			e.auth = l.URL
			e.emit(ui.Event{Type: ui.EventAuth, Auth: &ui.Auth{URL: l.URL}})
		}
	case "result":
		e.result[l.Key] = l.Value
	}
}

// ---- the binary for the target ----

// binaryFor is the swbctl to install on a computer with arch (docs/site/reference/swbctl.md,
// "Setting up"). --binary, when
// given, is the user's choice and is taken as it is (checked only for the CPU). Otherwise, in
// order: this program, when the CPU is the same (no download at all); the release cache's copy
// of this very version, re-verified (its manifest's signature and the binary's hash, never its
// name or CPU alone); a verified download of this very version. A build that isn't a release
// (1.0.1-dev.5+g…, dev) has nothing to download: it needs --binary for another CPU.
func (e *Engine) binaryFor(ctx context.Context, arch, where string) (string, error) {
	if e.opts.Binary != "" {
		if fi, err := os.Stat(e.opts.Binary); err != nil || !fi.Mode().IsRegular() {
			return "", ui.Exit(ui.ExitUsage, fmt.Errorf("%s isn't a file (--binary)", e.opts.Binary))
		}
		if got := elfArch(e.opts.Binary); got != arch {
			if got == "" {
				return "", ui.Exit(ui.ExitUsage, fmt.Errorf("%s isn't a Linux program (--binary)", e.opts.Binary))
			}
			return "", ui.Exit(ui.ExitUsage, fmt.Errorf("%s is for %s, and %s is %s (--binary)", e.opts.Binary, got, where, arch))
		}
		return e.opts.Binary, nil
	}
	if arch == e.deps.SelfArch && runtime.GOOS == "linux" {
		return e.deps.Host.Executable()
	}
	v := e.opts.Version
	if !release.IsRelease(v) {
		return "", ui.Exit(ui.ExitUsage, fmt.Errorf("%s has a %s processor and this swbctl (%s, not a release) is for %s: pass --binary with a swbctl built for linux/%s", ui.Capital(where), arch, v, e.deps.SelfArch, arch))
	}
	if e.deps.CacheDir != "" {
		if p, ok := release.CachedBinary(e.deps.CacheDir, v, release.Linux(arch)); ok {
			return p, nil
		}
	}
	if e.deps.Releases == nil {
		return "", ui.Exit(ui.ExitUsage, fmt.Errorf("%s has a %s processor and this swbctl is for %s: pass --binary with a swbctl %s built for linux/%s", ui.Capital(where), arch, e.deps.SelfArch, v, arch))
	}
	p, err := e.deps.Releases.Fetch(ctx, v, release.Linux(arch), func(done, total int64) {
		e.emit(ui.Event{Type: ui.EventProgress, Progress: &ui.Progress{ID: "download", Done: done, Total: total}})
	})
	if err != nil {
		return "", ui.Exit(ui.ExitFailed, fmt.Errorf("%s has a %s processor, and release %s's swbctl for it couldn't be fetched (%v): pass --binary with a swbctl %s built for linux/%s", ui.Capital(where), arch, v, err, v, arch))
	}
	return p, nil
}

// ---- the result ----

func (e *Engine) nextSteps() []ui.NextStep {
	o := e.opts
	url := e.result["url"]
	var n []ui.NextStep
	if o.Mode == "machine" {
		n = []ui.NextStep{{Title: "It is online in your server's Settings > Machines", Command: "swbctl machine list"}}
		if o.Here { // (that command is for a paired computer)
			n[0].Command = ""
		}
		// (the steps' own lines may be cut to the screen's width)
		if t := e.texts["docker"]; strings.Contains(strings.ToLower(t), "set up again") {
			if o.Here {
				t = strings.Replace(t, "with --move-docker-anyway", "with --move-docker-anyway at the end of the command", 1)
			}
			n = append(n, ui.NextStep{Title: t})
		}
		if _, gone, ok := strings.Cut(e.texts["docker"], "stopped by the restart: "); ok {
			gone, _, _ = strings.Cut(gone, ";")
			n = append(n, ui.NextStep{Title: "Docker's restart stopped these containers, start them again if you need them: " + gone})
		}
		switch e.result["docker"] {
		case "offline":
			n[0] = ui.NextStep{Title: "The machine isn't back online yet: if it stays offline in Settings > Machines, look at its log there", Command: "journalctl --user -u switchboard-machine -n 50"}
		case "restart":
			n = append(n, ui.NextStep{Title: "Restart that computer when you can, to finish Docker for agents", Command: "sudo systemctl reboot"})
		case "none":
			_, why, _ := strings.Cut(e.texts["kvm"], ": ")
			n = append(n, ui.NextStep{Title: "Chats run there, but without Docker for agents: " + why + ". Once that is changed, run this setup again"})
		}
		return n
	}
	local := strings.HasPrefix(url, "http://127.0.0.1")
	if local && !o.Here {
		n = append(n, ui.NextStep{Title: "Reach it through an SSH tunnel", Command: "ssh -N -L 7777:127.0.0.1:7777 " + o.Target})
	}
	if url != "" && !local {
		n = append(n, ui.NextStep{Title: "Use it from this terminal", Command: "export SB_ADDR=" + url})
	}
	n = append(n,
		ui.NextStep{Title: "Add an AI provider (it asks for the key)", Command: "swbctl provider add <name> --kind anthropic|openai|google|openrouter|claude-subscription"},
		ui.NextStep{Title: "Add a machine to run agents' chats", Command: "swbctl setup machine <ssh-target>"},
		ui.NextStep{Title: "Or open it in the Switchboard app, on your computer or Android", Command: ""},
	)
	return n
}

// sentence is an error's text as a sentence: capital first, one full stop at the end.
func sentence(s string) string { return strings.TrimSuffix(ui.Capital(s), ".") + "." }
