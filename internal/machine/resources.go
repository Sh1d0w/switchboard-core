package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// Chat resources on this machine (core/resources.go): its chats' Docker VMs, run by a
// chatvm.Manager, and reported to the control plane on each change (a second later, so a
// burst is one report) and every minute: the whole list, the VM image, what this machine
// can run, and the transcript notes and failed preparations since the last report.

type resReports struct {
	mu     sync.Mutex
	gone   []string
	notes  []core.ResourceNote
	failed []string
	// failedAndroid: the Android preparations that failed
	failedAndroid []string
	// failedBrowser: the browser root's preparations that failed
	failedBrowser []string
	kick          chan struct{}
}

// startVMs starts the manager (nil when it can't: the chats run without Docker).
func (a *Agent) startVMs(ctx context.Context) {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("docker for agents: %v", err)
		return
	}
	a.rep.kick = make(chan struct{}, 1)
	cfg := chatvm.Config{
		Dir: filepath.Join(a.DataDir, "vm"), Program: exe,
		Hide: []string{a.DataDir, a.RunDir}, // (the compose tier's engines: every chat's workspace, sockets and secrets are the same user's)
		Egress: func(t string) http.Handler {
			a.mu.Lock()
			defer a.mu.Unlock()
			if ch := a.chats[t]; ch != nil {
				return ch.egress
			}
			return nil
		},
		Changed: func(chatvm.Status) { a.kickReport() },
		Gone: func(t string) {
			a.rep.mu.Lock()
			a.rep.gone = lastN(append(a.rep.gone, core.ResourceID(t, core.KindDocker)), maxRepGone)
			a.rep.mu.Unlock()
			a.kickReport()
		},
		Note: func(t, text string) {
			a.rep.mu.Lock()
			a.rep.notes = lastN(append(a.rep.notes, core.ResourceNote{ThreadID: t, Text: text}), maxRepNotes)
			a.rep.mu.Unlock()
			a.kickReport()
		},
		Build: chatvm.DockerBuild,
	}
	if os.Geteuid() == 0 {
		cfg.User, cfg.Group = core.ChatUserName, core.ChatUserName
		cfg.SubUID, cfg.SubGID = chatvm.EnsureSubIDs(core.ChatUserName)
	}
	m, err := chatvm.New(cfg)
	if err != nil {
		log.Printf("docker for agents: %v", err)
		return
	}
	a.vms = m
	go m.Run(ctx)
}

// startReports starts the resource reports, once both managers are set: a report's first act
// probes them (recheck), and that mustn't read a.devs before startDevices publishes it.
func (a *Agent) startReports(ctx context.Context) {
	if a.vms == nil && a.devs == nil && a.webs == nil {
		return // (nothing to report: no Docker, no devices, no browsers; sendResources says the same)
	}
	go a.reportResources(ctx)
}

func (a *Agent) kickReport() {
	select {
	case a.rep.kick <- struct{}{}:
	default:
	}
}

// reportResources sends the reports until ctx ends; the capability is probed again every
// 10 minutes.
func (a *Agent) reportResources(ctx context.Context) {
	a.recheck()
	full := time.NewTicker(time.Minute)
	defer full.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-a.rep.kick:
			select { // (a burst of changes: one report)
			case <-time.After(time.Second):
			case <-ctx.Done():
				return
			}
		case <-full.C:
			if n%10 == 0 {
				a.recheck()
			}
		}
		if err := a.sendResources(ctx); err != nil && ctx.Err() == nil {
			log.Printf("docker for agents: report: %v", err)
		}
	}
}

// resourceReport is what this machine holds now.
func (a *Agent) resourceReport() core.MachineResourceReport {
	var rep core.MachineResourceReport
	rep.Full = true
	if a.vms != nil {
		for _, s := range a.vms.List() {
			rep.Resources = append(rep.Resources, core.VMResource("", "", s))
		}
		rep.Shared = core.VMShared(a.vms, "", "")
		rep.Capability = core.ToCapability(a.vms.Capability())
	}
	a.deviceReport(&rep)
	a.browserReport(&rep)
	if rep.Resources == nil {
		rep.Resources = []core.Resource{}
	}
	return rep
}

func (a *Agent) sendResources(ctx context.Context) error {
	if a.vms == nil && a.devs == nil && a.webs == nil {
		return nil
	}
	rep := a.resourceReport()
	a.rep.mu.Lock()
	rep.Gone, rep.Notes, rep.Failed, rep.FailedAndroid, rep.FailedBrowser = a.rep.gone, a.rep.notes, a.rep.failed, a.rep.failedAndroid, a.rep.failedBrowser
	a.rep.gone, a.rep.notes, a.rep.failed, a.rep.failedAndroid, a.rep.failedBrowser = nil, nil, nil, nil, nil
	a.rep.mu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	code, body, err := a.post(rctx, "/machine/v1/resources", rep, nil)
	if err == nil && code == http.StatusNotFound {
		return nil // (a control plane from before resources: nothing to tell it)
	}
	if err == nil && code/100 != 2 {
		err = fmt.Errorf("%d %s", code, body)
	}
	if err != nil { // (the gone ids and notes go with the next one)
		a.rep.mu.Lock()
		a.rep.gone = lastN(append(rep.Gone, a.rep.gone...), maxRepGone)
		a.rep.notes = lastN(append(rep.Notes, a.rep.notes...), maxRepNotes)
		a.rep.failed = lastN(append(rep.Failed, a.rep.failed...), maxRepFailed)
		a.rep.failedAndroid = lastN(append(rep.FailedAndroid, a.rep.failedAndroid...), maxRepFailed)
		a.rep.failedBrowser = lastN(append(rep.FailedBrowser, a.rep.failedBrowser...), maxRepFailed)
		a.rep.mu.Unlock()
	}
	return err
}

// What a report carries at most (the control plane refuses a longer one whole, core's
// machineapi.go: a report that failed mustn't grow the next past that, or none would ever
// arrive again): the newest are kept.
const (
	maxRepGone   = 5000
	maxRepNotes  = 100
	maxRepFailed = 10
)

func lastN[T any](l []T, n int) []T {
	if len(l) > n {
		return l[len(l)-n:]
	}
	return l
}

// resource runs the control plane's "resource" command: stop, free, forget or detach (no
// Docker until its next start) a chat's Docker, or prepare, set up again, or remove the VM
// image.
func (a *Agent) resource(ctx context.Context, payload json.RawMessage) error {
	var p struct {
		ThreadID string `json:"thread_id"`
		Kind     string `json:"kind"`
		Action   string `json:"action"`
		By       string `json:"by"`
		On       bool   `json:"on"`  // novm: Docker without a VM
		Max      int64  `json:"max"` // cachemax: the registry cache's size (0: the default)
		// Why names a stop's own reason (chatvm.WhySwitchedOff: the project's switch was turned
		// off; an unknown name is none: the reason by gives)
		Why string `json:"why"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return err
	}
	if p.Kind == core.KindAndroid {
		return a.androidResource(ctx, payload)
	}
	if p.Kind == core.KindBrowser {
		return a.browserResource(ctx, payload)
	}
	if p.Kind != core.KindDocker {
		return fmt.Errorf("unknown kind %q", p.Kind)
	}
	if a.vms == nil {
		return errors.New("Docker for agents isn't running on this machine")
	}
	switch p.Action {
	case "stop", "free", "forget", "detach":
		if !validID(p.ThreadID) {
			return errors.New("bad chat id")
		}
	}
	var err error
	switch p.Action {
	case "stop":
		by := p.By
		if by != chatvm.ByUser && by != chatvm.ByChat && by != chatvm.ByAgent {
			by = chatvm.ByUser
		}
		why := ""
		if by == chatvm.ByUser {
			why = chatvm.StopReasonOf(p.Why)
		}
		err = a.vms.StopWhy(ctx, p.ThreadID, by, why)
	case "detach": // (its project turned Docker off: no socket until its next start)
		a.vms.DetachWhy(ctx, p.ThreadID, chatvm.ByUser, chatvm.StopReasonOf(p.Why))
	case "free":
		err = a.vms.Free(p.ThreadID)
	case "novm": // the owner's Docker without a VM (the compose tier where there's no KVM)
		_, err = a.vms.SetNoVM(ctx, p.On)
	case "cachemax": // the owner's size of the registry cache (0: the default)
		err = a.vms.SetCacheMax(p.Max)
	case "forget":
		err = a.vms.Forget(ctx, p.ThreadID)
	case "prepare", "setup":
		if p.Action == "setup" {
			a.vms.Recheck()
		}
		go func() {
			pctx, cancel := context.WithTimeout(context.Background(), time.Hour)
			defer cancel()
			done := make(chan struct{})
			go func() { // (the build's progress in reports)
				t := time.NewTicker(2 * time.Second)
				defer t.Stop()
				for {
					select {
					case <-done:
						return
					case <-t.C:
						a.kickReport()
					}
				}
			}()
			a.vms.RetryPrepare() // (asked for: a failed build is tried again now)
			if err := a.vms.Prepare(pctx); err != nil {
				a.rep.mu.Lock()
				a.rep.failed = lastN(append(a.rep.failed, err.Error()), maxRepFailed)
				a.rep.mu.Unlock()
			}
			close(done)
			a.kickReport()
		}()
	case "remove_image":
		err = a.vms.RemoveImage()
	case "remove_cache":
		err = a.vms.RemoveCache()
	default:
		return fmt.Errorf("unknown action %q", p.Action)
	}
	a.kickReport()
	return err
}

// recheck probes again what this machine can run.
func (a *Agent) recheck() {
	if a.vms != nil {
		a.vms.Recheck()
	}
	if a.devs != nil {
		a.devs.Recheck()
	}
	if a.webs != nil {
		a.webs.Recheck()
	}
}
