// Package macagent is a Mac as one of a control plane's machines. The chats run in the Linux VM of
// the Mac's Docker app, and so does the machine agent, in a container there (the helper: helper.go,
// internal/machine). This agent is the Mac's part: it holds the machine's token, starts Docker and
// the helper, carries the helper's calls to the control plane (internal/machine/link), and updates
// and removes the install.
package macagent

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/machine"
	"github.com/Sh1d0w/switchboard-core/internal/machine/link"
	"github.com/Sh1d0w/switchboard-core/internal/machine/upstream"
	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// Name is what an install's things in Docker are named by.
const Name = "switchboard"

// onlinePath is there once the control plane took this machine since the install.
func onlinePath(dataDir string) string { return filepath.Join(dataDir, "online") }

// Agent is the Mac's agent.
type Agent struct {
	Up       *upstream.Server // the control plane, with the machine's token
	Provider Provider
	Name     string // what it makes in Docker is named by it
	DataDir  string // the helper's program

	host    machine.HostInfo
	started bool // the provider was started once

	ctx    context.Context // Run's
	cancel context.CancelCauseFunc
}

// relinkAfter is how long after a link ended the next begins; retryAfter, after a helper that
// couldn't be started (its program or image, mostly).
var relinkAfter, retryAfter = time.Second, 30 * time.Second

// Run serves until ctx ends or the control plane removed this machine (machine.ErrRemoved). An
// update doesn't return: it runs the new build in this process's place.
func (a *Agent) Run(ctx context.Context) error {
	a.ctx, a.cancel = context.WithCancelCause(ctx)
	defer a.cancel(nil)
	a.host = machine.HostInfo{OS: runtime.GOOS, Provider: a.Provider.Name()}
	a.host.Hostname, _ = os.Hostname()
	if err := os.MkdirAll(a.DataDir, 0o700); err != nil {
		return err
	}
	h, err := a.handler()
	if err != nil {
		return err
	}
	for a.ctx.Err() == nil {
		if err := a.start(a.ctx); err != nil {
			if a.ctx.Err() == nil {
				log.Printf("%v (trying again in %s)", err, retryAfter)
			}
			_ = sleep(a.ctx, retryAfter)
			continue
		}
		if err := a.link(a.ctx, h); a.ctx.Err() == nil {
			log.Printf("the link to the helper ended: %v", err)
		}
		_ = sleep(a.ctx, relinkAfter)
	}
	if err := context.Cause(a.ctx); errors.Is(err, machine.ErrRemoved) {
		log.Print("the control plane removed this machine: uninstalling")
		if rerr := a.RemoveHelper(ctx); rerr != nil { // (started again, it is told so again)
			return rerr
		}
		return err
	}
	return nil
}

// start has the provider and the helper running.
func (a *Agent) start(ctx context.Context) error {
	arch, err := a.waitProvider(ctx)
	if err != nil {
		return err
	}
	program, err := a.program(ctx, release.Linux(arch))
	if err != nil {
		return err
	}
	return a.ensureHelper(ctx, program)
}

// link answers the helper over a docker exec until it ends.
func (a *Agent) link(ctx context.Context, h http.Handler) error {
	ectx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := a.Provider.Command(ectx, "exec", "-i", a.container(), "swbctl", "machine", "link", linkSocket)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var said firstWords
	cmd.Stderr = &said
	if err := cmd.Start(); err != nil {
		return err
	}
	err = link.Serve(ctx, stream{out, in, cancel}, h)
	cancel()
	_ = cmd.Wait()
	if s := strings.TrimSpace(strings.ToValidUTF8(said.String(), "")); s != "" {
		return errors.New(s)
	}
	return err
}

// firstWords keeps the start of what a command says.
type firstWords struct{ strings.Builder }

func (f *firstWords) Write(p []byte) (int, error) {
	_, _ = f.Builder.Write(p[:min(len(p), max(0, 4<<10-f.Len()))])
	return len(p), nil
}

// stream is a docker exec's stdio; closed, the exec ends.
type stream struct {
	io.Reader
	io.Writer
	close func()
}

func (s stream) Close() error { s.close(); return nil }
