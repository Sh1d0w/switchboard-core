package setup

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/osutil"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// `setup machine --here`: this computer joins a server's pool. scripts/add-machine.sh (the
// command Settings > Machines shows) runs it. The token was shown only once, so one given here
// is kept in pendingToken until the machine has joined: a run that stopped is continued without
// it. From then on the machine's own token file counts, which only the machine rotates.

var machineTokenRe = regexp.MustCompile(`^sbm_[0-9a-f]{64}$`)

const exitNeedsToken = 11 // setup-host.sh: the server refuses the machine token

func (e *Engine) hereMachine() bool { return e.opts.Mode == "machine" && e.opts.Here }

// networkFor is how this computer reaches a server: Tailscale for a tailnet name, else a
// network it is on already.
func networkFor(serverURL string) string {
	if u, err := url.Parse(serverURL); err == nil && u.Scheme == "https" && strings.HasSuffix(strings.ToLower(u.Hostname()), ".ts.net") {
		return "tailscale"
	}
	return "none"
}

func (e *Engine) machineConf(name string) string {
	return filepath.Join(e.deps.Host.ConfigDir(), "switchboard-machine", name)
}

func (e *Engine) pendingToken() string { return e.machineConf("token.setup") }

// resolveHereToken finds the token an earlier run kept for this server, or asks for one. With
// the machine's own token file there it sends none: the installer reads that file itself.
func (e *Engine) resolveHereToken(ctx context.Context) error {
	if len(e.sec.Token) > 0 {
		t := cleanToken(e.sec.Token)
		ui.Zero(e.sec.Token)
		if e.sec.Token = t; !machineTokenRe.Match(t) {
			return e.usage(notAToken)
		}
		return e.keepPending()
	}
	if server, tok, ok := bytes.Cut(readFile(e.pendingToken()), []byte("\n")); ok && string(server) == e.opts.ServerURL {
		if t := cleanToken(tok); machineTokenRe.Match(t) {
			e.sec.Token = t
			return nil
		}
	}
	for _, l := range strings.Split(string(readFile(e.machineConf("env"))), "\n") {
		if l == "SB_SERVER="+e.opts.ServerURL && machineTokenRe.Match(cleanToken(readFile(e.machineConf("token")))) {
			return nil
		}
	}
	return e.askHereToken(ctx, "")
}

const notAToken = "That isn't a machine token (sbm_ and 64 letters and digits): copy the whole of it."

func (e *Engine) askHereToken(ctx context.Context, why string) error {
	for range 3 {
		a, err := e.ask(ctx, promptHereToken(why))
		if err != nil {
			return err
		}
		t := cleanToken(a.Secret)
		ui.Zero(a.Secret)
		if machineTokenRe.Match(t) {
			ui.Zero(e.sec.Token)
			e.sec.Token = t
			return e.keepPending()
		}
		why = notAToken
	}
	return e.usage(notAToken)
}

func (e *Engine) keepPending() error {
	p := e.pendingToken()
	err := os.MkdirAll(filepath.Dir(p), 0o700)
	if err == nil {
		b := append([]byte(e.opts.ServerURL+"\n"), e.sec.Token...)
		defer ui.Zero(b)
		err = osutil.WriteFile(p, bytes.NewReader(append(b, '\n')), 0o600)
	}
	if err != nil {
		return e.failCode("", "Couldn't keep the token for a run after this one: "+err.Error(), ui.ExitFailed, false)
	}
	return nil
}

// cleanToken drops the spaces and line breaks picked up in a copy.
func cleanToken(b []byte) []byte { return bytes.Join(bytes.Fields(b), nil) }

func readFile(p string) []byte {
	b, _ := readSmall(p, 64<<10)
	return b
}
