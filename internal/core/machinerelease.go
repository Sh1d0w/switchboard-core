package core

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A machine follows the control plane's build with the program the control plane serves it
// (GET /machine/v1/binary). For one on another kind of CPU that isn't the program running here:
// the control plane downloads its own release's swbctl for that CPU (GitHub, checked against the
// signed manifest), keeps it in <data>/releases and serves that. The machine checks it against
// the signature for its own CPU, as it always has, so one installed before this follows too.

// machineRelease is the download of this build's release for one CPU.
type machineRelease struct {
	done chan struct{}
	got  *release.Fetched // once done
	err  error
}

type machineReleases struct {
	mu   sync.Mutex
	jobs map[string]*machineRelease // by CPU: the one under way, or the last
}

const (
	releaseFetchMax = 15 * time.Minute // (a stalled one ends sooner: release.DownloadStall)
	releaseRetry    = 15 * time.Minute // for a machine that carries on meanwhile
)

// NoMachineRelease is why this build has no swbctl for another CPU to download: nothing to wait
// for, the machine is updated by hand.
type NoMachineRelease string

func (e NoMachineRelease) Error() string { return string(e) }

// noMachineRelease is a NoMachineRelease, or nil when this build has one for arch.
func noMachineRelease(arch string) error {
	switch {
	case !release.ValidArch(arch):
		return NoMachineRelease("Switchboard has no swbctl for linux/" + arch)
	case !release.IsRelease(Build):
		return NoMachineRelease("the server runs a development build (" + Build + "), so there is no release for " + arch + " to download")
	}
	return nil
}

// cantFollow is why a machine on another CPU doesn't get to this build on its own, or nil: no
// release for its CPU, or it runs a newer one (release.CheckFollow: it never goes back).
func cantFollow(info store.MachineInfo) error {
	if err := noMachineRelease(info.Arch); err != nil {
		return err
	}
	if c, ok := release.Compare(Build, info.Build); ok && c < 0 && !release.IsDevBuild(info.Build) {
		return errors.New("it runs a newer release than the server (" + Build + ") and never goes back on its own")
	}
	return nil
}

func otherCPU(arch string) bool { return arch != "" && arch != runtime.GOARCH }

// MachineRelease is this build's release for linux/arch, downloaded if it isn't here yet; one
// download at a time per CPU, which goes on when ctx ends first.
func (e *Engine) MachineRelease(ctx context.Context, arch string) (*release.Fetched, error) {
	if err := noMachineRelease(arch); err != nil {
		return nil, err
	}
	j, err := e.machineReleaseJob(arch)
	if err != nil {
		return nil, err
	}
	select {
	case <-j.done:
		return j.got, j.err
	case <-ctx.Done():
		return nil, fmt.Errorf("still downloading release %s for %s", Build, arch)
	}
}

// machineReleaseJob is the download under way or finished; a new one when the last failed or
// its file is gone.
func (e *Engine) machineReleaseJob(arch string) (*machineRelease, error) {
	e.releases.mu.Lock()
	defer e.releases.mu.Unlock()
	if j := e.releases.jobs[arch]; j != nil {
		select {
		case <-j.done:
			if j.err == nil {
				if _, err := os.Stat(j.got.Binary); err == nil {
					return j, nil
				}
			}
		default:
			return j, nil
		}
	}
	j := &machineRelease{done: make(chan struct{})}
	if !e.goBG(func() {
		defer e.machinesChanged() // (why it failed shows with the machine)
		defer close(j.done)
		j.got, j.err = e.fetchMachineRelease(arch)
		if j.err != nil {
			j.err = fmt.Errorf("the server couldn't download release %s for %s: %w", Build, arch, j.err)
			log.Printf("machines: %v", j.err)
			return
		}
		log.Printf("machines: release %s for linux/%s is here: machines with that CPU update to it", Build, arch)
	}) {
		return nil, errors.New("the server is stopping")
	}
	if e.releases.jobs == nil {
		e.releases.jobs = map[string]*machineRelease{}
	}
	e.releases.jobs[arch] = j
	return j, nil
}

func (e *Engine) fetchMachineRelease(arch string) (*release.Fetched, error) {
	src, err := release.NewSource(os.Getenv)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(e.bgCtx, releaseFetchMax)
	defer cancel()
	cache := filepath.Join(e.cfg.DataDir, "releases")
	got, err := (&release.Fetcher{Source: src, Cache: cache}).Get(ctx, Build, arch)
	if err != nil {
		return nil, err
	}
	// earlier versions': no machine takes them any more
	ents, _ := os.ReadDir(cache)
	for _, d := range ents {
		if d.Name() != Build {
			_ = os.RemoveAll(filepath.Join(cache, d.Name()))
		}
	}
	return got, nil
}

// outdatedShown is the machine's outdated state for the apps, with why the last download of its
// swbctl failed.
func (e *Engine) outdatedShown(machineID string) *MachineOutdated {
	o := e.conn(machineID).outdatedState()
	if o != nil && o.SelfUpdate && otherCPU(o.Arch) {
		if _, err := e.machineReleaseState(o.Arch); err != nil {
			o.Reason = clip(err.Error(), 300)
		}
	}
	return o
}

// machineReleaseState: the release for arch is here; err is why the last download failed.
func (e *Engine) machineReleaseState(arch string) (ready bool, err error) {
	e.releases.mu.Lock()
	defer e.releases.mu.Unlock()
	j := e.releases.jobs[arch]
	if j == nil {
		return false, nil
	}
	select {
	case <-j.done:
		return j.err == nil, j.err
	default:
		return false, nil
	}
}

// machineBehind: a machine on another CPU, on this runner and protocol, runs another build
// that it would replace with this release.
func machineBehind(info store.MachineInfo) bool {
	if !otherCPU(info.Arch) || info.Build == Build || cantFollow(info) != nil {
		return false
	}
	if release.IsDevBuild(info.Build) {
		return true
	}
	c, ok := release.Compare(Build, info.Build)
	return ok && c > 0
}

// updateBehind gets the release for a machine that was taken as it is (machineBehind), then has
// it say hello again, which is refused now, so it updates. It keeps working until then, also when
// the release can't be downloaded. Another hello (greeting) ends it.
func (e *Engine) updateBehind(machineID, arch string, greeting int64) {
	c := e.conn(machineID)
	e.goBG(func() {
		for {
			_, err := e.MachineRelease(e.bgCtx, arch)
			if err == nil {
				c.askHello(greeting)
				return
			}
			select {
			case <-e.bgCtx.Done():
				return
			case <-time.After(releaseRetry):
			}
			if v, ok := e.machineConns.Load(machineID); !ok || v != c || !c.greetedAs(greeting) {
				return
			}
		}
	})
}

// RefusedMachineCPU is the CPU a machine named when its hello was last refused, if it is another
// than this one's: which swbctl it needs. "" otherwise.
func (e *Engine) RefusedMachineCPU(machineID string) string {
	if o := e.conn(machineID).outdatedState(); o != nil && otherCPU(o.Arch) {
		return o.Arch
	}
	return ""
}

// askHello has the machine's next poll refused, so it says hello again, unless it has since
// greeting.
func (c *machineConn) askHello(greeting int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.greeting != greeting {
		return
	}
	c.rehello = true
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

// mustHello: refuse this poll. Not while work is on its way there: the update restarts the agent,
// which would fail it.
func (c *machineConn) mustHello() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rehello && len(c.queue) == 0 && len(c.inflight) == 0 && len(c.waiters) == 0
}

func (c *machineConn) greetedAs(greeting int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.greeting == greeting
}
