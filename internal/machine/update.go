package machine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// update replaces this binary with the control plane's (they must match) and restarts. Both
// are swbctl, the whole product in one file: the control plane serves the program it runs
// (GET /machine/v1/binary; for another kind of CPU, its own release's for that CPU), which is
// checked, renamed over this one and re-exec'd with the same command line (os.Args: swbctl
// machine serve …), so the CLI on this computer moves with it.
//
// A machine that isn't a development build (release.IsDevBuild) runs it only as a signed
// release: the control plane serves its release's manifest and signature too
// (GET /machine/v1/binary.sig), and the binary must be that release's for this CPU
// (release.CheckFollow), checked before it is run at all, and never older than this machine's
// own build (review S6): going back is by hand here too, as on the control plane.
func (a *Agent) update(ctx context.Context) error {
	exe, err := selfExe()
	if err != nil {
		return err
	}
	exe, _ = filepath.EvalSymlinks(exe)
	// the signature first: a release machine whose control plane serves none can't take its
	// binary, so it isn't downloaded (every check, every 5 minutes) only to be refused
	sig, err := a.signature(ctx)
	if errors.Is(err, errTokenRotate) || err != nil && !release.IsDevBuild(core.Build) {
		return err // (the token must rotate first: Run does, then updates; or it couldn't be asked)
	}
	if sig == nil && !release.IsDevBuild(core.Build) {
		_, err := release.CheckFollow(core.Build, "", 0, runtime.GOARCH, nil)
		return fmt.Errorf("not taking the control plane's binary: %v", err)
	}
	body, err := a.download(ctx, "/machine/v1/binary", true)
	if err != nil {
		return err
	}
	defer body.Close()
	// a fresh file of its own beside this one (never a predictable name), hashed as written
	st, err := release.Stage(filepath.Dir(exe), "."+filepath.Base(exe)+".*.new", body, release.MaxBinary)
	if err != nil {
		return fmt.Errorf("can't update %s: %v", exe, err)
	}
	defer st.Remove() // (gone once placed)
	if own, _, err := release.FileSHA256(runningSelf()); err == nil && own == st.SHA256 {
		// the control plane serves this very binary, yet says the versions differ
		return fmt.Errorf("the control plane's binary is this one; restart the control plane")
	}
	signed, err := release.CheckFollow(core.Build, st.SHA256, st.Size, runtime.GOARCH, sig)
	if err != nil {
		return fmt.Errorf("not taking the control plane's binary: %v", err)
	}
	if signed == "" && sig != nil {
		// a development machine checks nothing; it keeps the signature only if it is the
		// binary's
		if _, err := release.CheckSigned(st.SHA256, st.Size, runtime.GOARCH, sig); err != nil {
			sig = nil
		}
	}
	// it must run here, and be what was signed, before it replaces this one
	if err := st.Executable(); err != nil {
		return err
	}
	vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	out, err := exec.CommandContext(vctx, st.Path, "version").Output()
	cancel()
	if err != nil {
		return fmt.Errorf("the control plane's binary doesn't run here: %v", err)
	}
	got := strings.TrimSpace(string(out))
	if signed != "" && got != signed {
		return fmt.Errorf("the control plane's binary says it is %s, and its signature is release %s's", got, signed)
	}
	log.Printf("updating to %s", got)
	// placed with the signature just checked beside it (swbctl.sig), and the build running now
	// kept as swbctl.old with its own (review N5): the same files as on a server, to go back to
	// by hand
	self := runningSelf()
	r := release.Replace{Exe: exe, Running: self, RunningSig: release.SigFor(self, exe, runtime.GOARCH)}
	if err := r.Do(st.Path, st.SHA256, st.Size, sig); err != nil {
		return err
	}
	log.Printf("updated to the control plane's version; restarting")
	st.Remove() // (deferred calls don't run across the exec)
	return execSelf(exe, os.Args, os.Environ())
}

// This program's file, what it runs, and its re-exec (tests replace them).
var (
	selfExe     = os.Executable
	runningSelf = release.RunningBinary
	execSelf    = syscall.Exec
)

// signature is the release's manifest and signature the control plane serves for its binary (nil:
// it serves none).
func (a *Agent) signature(ctx context.Context) ([]byte, error) {
	body, err := a.download(ctx, "/machine/v1/binary.sig", false)
	if errors.Is(err, errNotServed) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	defer body.Close()
	sig, err := io.ReadAll(io.LimitReader(body, release.MaxUpdateSig+1))
	if err != nil {
		return nil, fmt.Errorf("downloading the control plane's signature: %v", err)
	}
	if len(sig) > release.MaxUpdateSig {
		return nil, nil
	}
	return sig, nil
}

// answerMax is how long the control plane may take to begin an answer: it holds the binary's for
// two minutes while it downloads the release for this CPU (internal/api forCPU).
var answerMax = 3 * time.Minute

var errNotServed = errors.New("none")

// download GETs a machine route of the control plane with this machine's token. A 404 is an
// error too (required or not: optional only changes the message). A 403 with the rotate header
// is errTokenRotate: a control plane that serves the binary only on a token in date (this one
// serves it in the rotate-only grace too) has the machine rotate first.
func (a *Agent) download(ctx context.Context, path string, required bool) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", a.Server+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token())
	resp, err := release.Do(a.client, req, answerMax)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		why, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		resp.Body.Close()
		if resp.StatusCode == http.StatusForbidden && resp.Header.Get(core.MachineRotateHeader) == "1" {
			return nil, errTokenRotate
		}
		if !required && resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%s: %w", path, errNotServed)
		}
		return nil, fmt.Errorf("downloading the control plane's version (%s): HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(why)))
	}
	return resp.Body, nil
}
