package machine

import (
	"context"
	"os"
	"path/filepath"
	"syscall"

	"github.com/Sh1d0w/switchboard-core/internal/machine/follow"
	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// update replaces this program with the control plane's (they must match) and restarts: here, or
// on the computer this agent works for.
func (a *Agent) update(ctx context.Context) error {
	if a.Host != nil {
		return a.Host.Update(ctx)
	}
	exe, err := selfExe()
	if err != nil {
		return err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	b, err := follow.Source{Client: a.client, Server: a.server}.Fetch(ctx, release.Own(), exe)
	if err != nil {
		return err
	}
	defer b.Remove() // (gone once placed)
	return b.Replace(ctx, follow.Self{Exe: exe, Running: runningSelf(), Exec: execSelf})
}

// This program's file, what it runs, and its re-exec (tests replace them).
var (
	selfExe     = os.Executable
	runningSelf = release.RunningBinary
	execSelf    = syscall.Exec
)
