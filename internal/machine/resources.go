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
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// Chat resources on this machine (core/resources.go): its chats' Docker VMs, run by a
// chatvm.Manager, and reported to the control plane on each change (a second later, so a
// burst is one report) and every minute: the whole list, the VM image, what this machine
// can run, and the transcript notes and failed preparations since the last report.

type resReports struct {
	repQueue
	kick chan struct{}
}

// startVMs starts the manager (nil when it can't: the chats run without Docker).
func (a *Agent) startVMs(ctx context.Context) {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("docker for agents: %v", err)
		return
	}
	a.rep.kick = make(chan struct{}, 1)
	cfg := a.vmConfig(exe)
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

// vmConfig is this machine's VM manager's: its reports, notes and egress.
func (a *Agent) vmConfig(exe string) chatvm.Config {
	return chatvm.Config{
		Dir: filepath.Join(a.DataDir, "vm"), Program: exe, Boxes: a.Boxes,
		Hide: []string{a.DataDir, a.RunDir}, // (the compose tier's engines: every chat's workspace, sockets and secrets are the same user's)
		Egress: func(t string) http.Handler {
			a.mu.Lock()
			defer a.mu.Unlock()
			if ch := a.chats[t]; ch != nil {
				return core.EgressVia(ch.egress, core.ViaDocker)
			}
			return nil
		},
		Changed: func(chatvm.Status) { a.kickReport() },
		Gone: func(t string) {
			a.rep.add(repLines{gone: []string{core.ResourceID(t, core.KindDocker)}})
			a.kickReport()
		},
		Note: func(t, text string) {
			a.rep.add(repLines{notes: []core.ResourceNote{{ThreadID: t, Text: text}}})
			a.kickReport()
		},
		Build: chatvm.DockerBuild,
	}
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

// reportResources sends the reports until ctx ends.
func (a *Agent) reportResources(ctx context.Context) {
	reportLoop(ctx, a.rep.kick, a.recheck, func() {
		if err := a.sendResources(ctx); err != nil && ctx.Err() == nil {
			log.Printf("docker for agents: report: %v", err)
		}
	})
}

// reportLoop calls send a second after a kick and every minute, and recheck (what this
// machine can run, probed again) at the start and every 10 minutes, however many kicks come.
func reportLoop(ctx context.Context, kick <-chan struct{}, recheck, send func()) {
	recheck()
	probed := time.Now()
	full := time.NewTicker(time.Minute)
	defer full.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
			select { // (a burst of changes: one report)
			case <-time.After(time.Second):
			case <-ctx.Done():
				return
			}
		case <-full.C:
			if time.Since(probed) > 10*time.Minute-30*time.Second { // (a tick heard late doesn't put the next probe off)
				probed = time.Now()
				recheck()
			}
		}
		send()
	}
}

// resourceReport is what this machine holds now.
func (a *Agent) resourceReport() core.MachineResourceReport {
	var rep core.MachineResourceReport
	rep.Full = true
	if a.vms != nil {
		list := a.vms.List()
		for _, s := range list {
			rep.Resources = append(rep.Resources, core.VMResource("", "", s))
		}
		rep.Shared = core.VMShared(a.vms, chatvm.UsersOf(list), "", "")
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
	rep, l := a.resourceReport(), a.rep.drain()
	rep.Gone, rep.Notes, rep.Failed, rep.FailedAndroid, rep.FailedBrowser = l.gone, l.notes, l.failed, l.failedAndroid, l.failedBrowser
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	code, body, err := a.post(rctx, "/machine/v1/resources", rep, nil)
	if err == nil && code == http.StatusNotFound {
		return nil // (a control plane from before resources: nothing to tell it)
	}
	if err == nil && code/100 != 2 {
		err = fmt.Errorf("%d %s", code, body)
	}
	if err != nil {
		a.rep.requeue(l)
	}
	return err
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
				a.rep.add(repLines{failed: []string{err.Error()}})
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
