// Package follow has a machine run its control plane's build: it fetches a platform's swbctl from
// it, checks that it may run it, and puts it in place of the one here.
package follow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
)

// ErrTokenRotate: the control plane says this machine's token must rotate first.
var ErrTokenRotate = errors.New("this machine's token must rotate: rotating it")

// AnswerMax is how long the control plane may take to begin an answer: it holds the binary's for
// two minutes while it downloads the release for another platform (internal/api fetched).
var AnswerMax = 3 * time.Minute

var errNotServed = errors.New("none")

// Source is the control plane as a machine downloads from it: Client authorises the calls.
type Source struct {
	Client *http.Client
	Server string
}

// Build is a fetched swbctl, checked, beside the file it is for.
type Build struct {
	*release.Staged
	Sig     []byte // its release's manifest and signature (nil: none, or not this binary's)
	Version string // the signed release's ("": this is a development build, which checks nothing)
}

// Fetch downloads p's swbctl to beside dst. A build that isn't a development one takes only a
// signed release's (GET /machine/v1/binary.sig), checked before it is run at all, and never one
// older than itself (release.CheckFollow): going back is by hand, as on the control plane. The
// caller Removes it.
func (s Source) Fetch(ctx context.Context, p release.Platform, dst string) (*Build, error) {
	q := ""
	if p != release.Own() { // (its own: known from its refused hello)
		q = "?" + url.Values{"os": {p.OS}, "arch": {p.Arch}}.Encode()
	}
	// the signature first: a release machine whose control plane serves none can't take its
	// binary, so it isn't downloaded (every check, every 5 minutes) only to be refused
	sig, err := s.signature(ctx, q)
	dev := release.IsDevBuild(core.Build)
	if errors.Is(err, ErrTokenRotate) || err != nil && !dev {
		return nil, err
	}
	if sig == nil && !dev {
		_, err := release.CheckFollow(core.Build, "", 0, p, nil)
		return nil, fmt.Errorf("not taking the control plane's binary: %v", err)
	}
	body, err := s.get(ctx, "/machine/v1/binary"+q)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	// a fresh file of its own beside dst (never a predictable name), hashed as written
	st, err := release.Stage(filepath.Dir(dst), "."+filepath.Base(dst)+".*.new", body, release.MaxBinary)
	if err != nil {
		return nil, fmt.Errorf("can't update %s: %v", dst, err)
	}
	b := &Build{Staged: st, Sig: sig}
	if b.Version, err = release.CheckFollow(core.Build, st.SHA256, st.Size, p, sig); err != nil {
		st.Remove()
		return nil, fmt.Errorf("not taking the control plane's binary: %v", err)
	}
	if b.Version == "" && sig != nil {
		if _, err := release.CheckSigned(st.SHA256, st.Size, p, sig); err != nil {
			b.Sig = nil
		}
	}
	return b, nil
}

// Self is the running program: its file, what runs (release.RunningBinary), and its re-exec.
type Self struct {
	Exe, Running string
	Exec         func(exe string, argv, env []string) error
}

// Replace puts b in place of the running program and starts it with the same command line, so the
// CLI on this computer moves with it. The build running now is kept as swbctl.old with its
// signature (review N5), the same files as on a server, to go back to by hand.
func (b *Build) Replace(ctx context.Context, self Self) error {
	if own, _, err := release.FileSHA256(self.Running); err == nil && own == b.SHA256 {
		// the control plane serves this very binary, yet says the versions differ
		return fmt.Errorf("the control plane's binary is this one; restart the control plane")
	}
	// it must run here, and be what was signed, before it replaces this one
	if err := b.Executable(); err != nil {
		return err
	}
	vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	out, err := exec.CommandContext(vctx, b.Path, "version").Output()
	cancel()
	if err != nil {
		return fmt.Errorf("the control plane's binary doesn't run here: %v", err)
	}
	got := strings.TrimSpace(string(out))
	if b.Version != "" && got != b.Version {
		return fmt.Errorf("the control plane's binary says it is %s, and its signature is release %s's", got, b.Version)
	}
	log.Printf("updating to %s", got)
	r := release.Replace{Exe: self.Exe, Running: self.Running, RunningSig: release.SigFor(self.Running, self.Exe, release.Own())}
	if err := r.Do(b.Path, b.SHA256, b.Size, b.Sig); err != nil {
		return err
	}
	log.Printf("updated to the control plane's version; restarting")
	b.Remove() // (deferred calls don't run across the exec)
	return self.Exec(self.Exe, os.Args, os.Environ())
}

// signature is the release's manifest and signature the control plane serves for its binary (nil:
// it serves none).
func (s Source) signature(ctx context.Context, q string) ([]byte, error) {
	body, err := s.get(ctx, "/machine/v1/binary.sig"+q)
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

// get GETs a machine route of the control plane. A 403 with the rotate header is ErrTokenRotate:
// a control plane that serves the binary only on a token in date (this one serves it in the
// rotate-only grace too) has the machine rotate first.
func (s Source) get(ctx context.Context, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", s.Server+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := release.Do(s.Client, req, AnswerMax)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		return resp.Body, nil
	}
	why, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden && resp.Header.Get(core.MachineRotateHeader) == "1" {
		return nil, ErrTokenRotate
	}
	err = fmt.Errorf("downloading the control plane's version (%s): HTTP %d: %s", path, resp.StatusCode, cmp.Or(strings.TrimSpace(string(why)), "no reason given"))
	if resp.StatusCode == http.StatusNotFound {
		err = fmt.Errorf("%w: %w", err, errNotServed)
	}
	return nil, err
}
