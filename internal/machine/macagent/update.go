package macagent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/machine/follow"
	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// This program's file, what it runs, and its re-exec (tests replace them).
var (
	selfExe     = os.Executable
	runningSelf = release.RunningBinary
	execSelf    = syscall.Exec
)

func (a *Agent) source() follow.Source {
	return follow.Source{Client: &http.Client{Transport: a.Up}, Server: a.Up.URL()}
}

// programPath is the helper's swbctl of this build for p.
func (a *Agent) programPath(p release.Platform) string {
	return filepath.Join(a.DataDir, release.BinaryAsset(p)+"-"+core.Build)
}

// program is the helper's swbctl of this build, fetched when it isn't here yet: after the install,
// and after an update.
func (a *Agent) program(ctx context.Context, p release.Platform) (string, error) {
	path := a.programPath(p)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	b, err := a.source().Fetch(ctx, p, path)
	if errors.Is(err, follow.ErrTokenRotate) {
		if err := a.Up.Rotate(ctx, ""); err != nil {
			return "", err
		}
		b, err = a.source().Fetch(ctx, p, path)
	}
	if err != nil {
		return "", fmt.Errorf("the helper's program: %w", err)
	}
	defer b.Remove() // (gone once placed)
	if b.Version != "" && b.Version != core.Build {
		// the control plane moved on since: this program first, then the helper's with it
		if err := a.update(ctx); err != nil {
			return "", err
		}
		return "", errors.New("updated, and still running the build before")
	}
	if err := b.Place(path); err != nil {
		return "", err
	}
	old, _ := filepath.Glob(filepath.Join(a.DataDir, release.BinaryAsset(p)+"-*"))
	for _, o := range old {
		if o != path {
			_ = os.Remove(o)
		}
	}
	log.Printf("fetched the helper's program for %s", p)
	return path, nil
}

// update replaces this program with the control plane's and starts it, which then replaces the
// helper.
func (a *Agent) update(ctx context.Context) error {
	exe, err := selfExe()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	b, err := a.source().Fetch(ctx, release.Own(), exe)
	if errors.Is(err, follow.ErrTokenRotate) {
		if err := a.Up.Rotate(ctx, ""); err != nil {
			return err
		}
		b, err = a.source().Fetch(ctx, release.Own(), exe)
	}
	if err != nil {
		return err
	}
	defer b.Remove()     // (gone once placed)
	if b.Version == "" { // (development builds share one name)
		_ = os.Remove(a.programPath(release.Linux(runtime.GOARCH)))
	}
	return b.Replace(ctx, follow.Self{Exe: exe, Running: runningSelf(), Exec: execSelf})
}
