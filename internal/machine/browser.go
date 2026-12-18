package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// Agents' browsers on this machine (core/browser.go): its chats' Chromes, run by a
// chatweb.Manager, reported with the VMs and devices (resources.go). Each browser goes out
// through its own egress proxy on its chat's policy; its refusals reach the control plane
// coalesced, marked as the browser's. The options it starts with came with its chat's start
// (savedChat.Browser): a debugging request starts it without asking anyone.

// browserIdleAfter is the launcher's own clock (the control plane's rules stop it sooner:
// core.browserIdleFor).
const browserIdleAfter = 30 * time.Minute

// startBrowsers starts the manager (nil when it can't: the chats have no browser).
func (a *Agent) startBrowsers(ctx context.Context) {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("browsers: %v", err)
		return
	}
	if a.rep.kick == nil {
		a.rep.kick = make(chan struct{}, 1)
	}
	cfg := a.browserConfig(exe)
	if os.Geteuid() == 0 {
		cfg.User, cfg.Group = core.ChatUserName, core.ChatUserName
	}
	m, err := chatweb.New(cfg)
	if err != nil {
		log.Printf("browsers: %v", err)
		return
	}
	a.webs = m
	go m.Run(ctx)
}

// browserConfig is this machine's browser manager's: its reports, notes, egress and lazy start.
func (a *Agent) browserConfig(exe string) chatweb.Config {
	return chatweb.Config{
		Dir: filepath.Join(a.DataDir, "browser"), Program: exe, IdleAfter: browserIdleAfter, Build: chatweb.DockerBuild,
		Egress:  a.browserEgress,
		Changed: func(chatweb.Status) { a.kickReport() },
		Gone: func(t string) {
			a.rep.mu.Lock()
			a.rep.gone = lastN(append(a.rep.gone, core.ResourceID(t, core.KindBrowser)), maxRepGone)
			a.rep.mu.Unlock()
			a.kickReport()
		},
		Note: func(t, text string) {
			a.rep.mu.Lock()
			if len(a.rep.notes) < 100 {
				a.rep.notes = append(a.rep.notes, core.ResourceNote{ThreadID: t, Text: text, Kind: core.KindBrowser})
			}
			a.rep.mu.Unlock()
			a.kickReport()
		},
		LazyStart: a.browserLazyStart,
		Refused:   a.browserRefused,
	}
}

// browserOpts is a chat's browser options as its start brought them (nil: no browser here).
func (a *Agent) browserOpts(thread string) *core.BrowserOpts {
	a.mu.Lock()
	ch := a.chats[thread]
	a.mu.Unlock()
	if ch == nil {
		return nil
	}
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.saved.Browser
}

func (a *Agent) browserLazyStart(_ context.Context, thread string) (chatweb.StartOpts, error) {
	o := a.browserOpts(thread)
	if o == nil {
		return chatweb.StartOpts{}, errors.New("this project's browser is off")
	}
	opts := *o
	if v := a.webLimit.Load(); v > 0 { // (the machine's limit as last heard, not as this chat's start brought it)
		opts.Limit = int(v - 1)
	}
	return opts.StartOpts(false), nil
}

// heardBrowserLimit keeps the machine's browser limit as the control plane last said it (a
// chat's start, a browser tool's call, the limit's change): its chats' lazy starts go by it.
func (a *Agent) heardBrowserLimit(n int) {
	if n >= 0 && n <= 64 {
		a.webLimit.Store(int32(n) + 1)
	}
}

// browserEgress is a chat's browser's way out: the chat's policy, looked up at each request
// (as deviceEgress), its refusals to the manager's coalescing.
func (a *Agent) browserEgress(thread string) http.Handler {
	report := func(string, string) {}
	if a.webs != nil {
		report = a.webs.Refusals(thread)
	}
	return core.NewEgressProxy(func() (core.NetPolicy, error) {
		a.mu.Lock()
		ch := a.chats[thread]
		a.mu.Unlock()
		if ch == nil {
			return core.NetPolicy{}, errors.New("its chat doesn't run here")
		}
		ch.mu.Lock()
		defer ch.mu.Unlock()
		return ch.saved.Policy, nil
	}, report)
}

// browserRefused tells the control plane what a chat's browser was refused (coalesced).
func (a *Agent) browserRefused(thread string, r chatweb.Refusal) {
	go func() { // (the coalescer isn't held up by the network)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _, _ = a.post(ctx, "/machine/v1/t/"+thread+"/egress", map[string]any{"host": r.Host, "reason": r.Reason, "via": "browser",
			"askable": r.Askable, "more": r.More}, nil)
	}()
}

// browserReport adds the browsers to a report.
func (a *Agent) browserReport(rep *core.MachineResourceReport) {
	if a.webs == nil { // (said, so the control plane doesn't take this machine for an older one)
		rep.Capability.Browser = &core.BrowserCapability{Tier: core.TierNoBrowser, Reason: "the browser couldn't start on this machine (its agent's log says why)"}
		return
	}
	for _, s := range a.webs.List() {
		rep.Resources = append(rep.Resources, core.BrowserResource("", "", s))
	}
	rep.Shared = append(rep.Shared, core.BrowserShared(a.webs, "", "")...)
	rep.Capability.Browser = core.BrowserCapabilityOf(a.webs.Capability(), os.Geteuid() == 0)
}

// browser runs the control plane's "browser" command: an agent's browser tool.
func (a *Agent) browser(ctx context.Context, payload json.RawMessage) (any, error) {
	if a.webs == nil {
		return nil, errors.New("the browser isn't running on this machine")
	}
	var req core.BrowserRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, err
	}
	if !validID(req.ThreadID) || !validID(req.ProjectID) {
		return nil, errors.New("bad chat id")
	}
	if err := req.Opts.Check(); err != nil {
		return nil, err
	}
	if a.browserOpts(req.ThreadID) == nil {
		return nil, errors.New("this chat has no browser here (its container started without one)")
	}
	a.heardBrowserLimit(req.Opts.Limit)
	ans := core.RunBrowserRequest(ctx, a.webs, req)
	a.kickReport()
	return ans, nil
}

// browserResource runs the "resource" command for the browser kind.
func (a *Agent) browserResource(ctx context.Context, payload json.RawMessage) error {
	var p struct {
		ThreadID string `json:"thread_id"`
		Action   string `json:"action"`
		By       string `json:"by"`
		// IdleMin and Quiet: a stop by the idle rule after these minutes (quiet: while its chat
		// wasn't working); the reason is made here from the numbers
		IdleMin string `json:"idle_min"`
		Quiet   string `json:"quiet"`
		// Why names a stop's own reason (chatweb.WhySwitchedOff; an unknown name is none)
		Why string `json:"why"`
		// Limit: the machine's browsers at once, for the "limit" action
		Limit string `json:"limit"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return err
	}
	if a.webs == nil {
		return errors.New("the browser isn't running on this machine")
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
		by, why := p.By, ""
		if n, err := strconv.Atoi(p.IdleMin); by == chatweb.ByIdle && err == nil && n >= 1 && n <= 24*60 {
			// (the control plane saw its use in a report up to a minute old: used since, it stays)
			if a.webs.UsedAfter(ctx, p.ThreadID, time.Now().Add(-time.Duration(n)*time.Minute)) {
				return nil
			}
			why = core.BrowserIdleReason(n, p.Quiet == "1")
		} else if by != chatweb.ByIdle && by != chatweb.ByUser && by != chatweb.ByChat && by != chatweb.ByAgent {
			by = chatweb.ByUser // (an idle stop without its minutes stays the rule's: only the user's Stop holds)
		}
		if by == chatweb.ByUser {
			why = chatweb.StopReasonOf(p.Why)
		}
		err = a.webs.StopWhy(ctx, p.ThreadID, by, why)
	case "detach": // (its project turned the browser off: no socket until its next start)
		a.webs.DetachWhy(ctx, p.ThreadID, chatweb.ByUser, chatweb.StopReasonOf(p.Why))
		a.mu.Lock()
		ch := a.chats[p.ThreadID]
		a.mu.Unlock()
		if ch != nil {
			ch.mu.Lock()
			ch.saved.Browser = nil // (no lazy start either, also after this agent restarts)
			saved := ch.saved
			ch.mu.Unlock()
			if err := a.save(saved); err != nil {
				log.Printf("chat %s: %v", p.ThreadID, err)
			}
		}
	case "free":
		err = a.webs.Free(p.ThreadID)
	case "forget":
		err = a.webs.Forget(ctx, p.ThreadID)
	case "setup":
		if c := a.webs.Capability(); !c.Runs && c.Fix == chatweb.FixAppArmor && os.Geteuid() == 0 {
			if err := chatweb.InstallAppArmor(ctx); err != nil {
				return fmt.Errorf("loading the AppArmor profile: %w", err)
			}
		}
		if c := a.webs.Recheck(); c.Runs {
			a.prepareBrowserRoot()
		}
	case "prepare":
		a.prepareBrowserRoot()
	case "limit":
		n, err := strconv.Atoi(p.Limit)
		if err != nil || n < 0 || n > 64 {
			return errors.New("bad limit")
		}
		a.heardBrowserLimit(n)
	case "remove_root":
		err = a.webs.RemoveRoot()
	default:
		return fmt.Errorf("unknown action %q", p.Action)
	}
	a.kickReport()
	return err
}

// prepareBrowserRoot builds the browsers' root in the background (a no-op when it's ready or
// under way), reporting its progress.
func (a *Agent) prepareBrowserRoot() {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		last := time.Time{}
		err := a.webs.Prepare(ctx, func(chatweb.Progress) {
			if time.Since(last) > 2*time.Second {
				last = time.Now()
				a.kickReport()
			}
		})
		if err != nil {
			a.rep.mu.Lock()
			a.rep.failedBrowser = append(a.rep.failedBrowser, err.Error())
			a.rep.mu.Unlock()
		}
		a.kickReport()
	}()
}

// browserScreen streams a chat's browser's page up to the control plane (the "screen"
// command, kind browser), for the viewer waiting there; the control plane re-encodes every
// record it passes on (core/browserscreen.go).
func (a *Agent) browserScreen(thread, sid string) error {
	if a.webs == nil {
		return errors.New("the browser isn't running on this machine")
	}
	if s, ok := a.webs.Get(thread); !ok || s.State != chatweb.Running {
		return chatweb.ErrNotRunning
	}
	go func() { // (the command answers at once; the upload runs until the viewer goes)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(a.webs.Screen(ctx, thread, pw, func() {})) }()
		code, body, err := a.postStream(ctx, "/machine/v1/t/"+thread+"/screen/"+sid, sidecar.ScreenType, pr)
		cancel()
		_ = pr.Close()
		if err == nil && code/100 != 2 {
			err = fmt.Errorf("%d %s", code, body)
		}
		if err != nil {
			log.Printf("chat %s: browser screen: %v", thread, err)
		}
	}()
	return nil
}

// browserControl runs the "control" command (take control, client-contract.md): a viewer takes
// control of a chat's browser. The machine dials out for the input stream (GET
// /machine/v1/t/{tid}/input/{cid}, the mirror of the screen's upload) and passes it to the
// launcher until the control plane ends it, the browser stops or this agent does. The command
// answers once the launcher has control (or with why it hasn't): the control plane tells the
// viewer it is in control only then. The stream's records are never logged: they can hold
// passwords.
func (a *Agent) browserControl(payload json.RawMessage) error {
	var p struct {
		ThreadID string `json:"thread_id"`
		CID      string `json:"cid"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return errors.New("bad control command")
	}
	if !validID(p.ThreadID) || len(p.CID) != 32 || !isHex(p.CID) {
		return errors.New("bad control stream")
	}
	if a.webs == nil {
		return errors.New("the browser isn't running on this machine")
	}
	if s, ok := a.webs.Get(p.ThreadID); !ok || s.State != chatweb.Running {
		return chatweb.ErrNotRunning
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready, failed := make(chan struct{}), make(chan error, 1)
	go func() { // (control lasts as long as the stream)
		defer cancel()
		resp, err := a.inputStream(ctx, p.ThreadID, p.CID)
		if err != nil {
			failed <- fmt.Errorf("the input stream: %w", err)
			return
		}
		defer resp.Body.Close()
		// (the plane's records as they come: the launcher reads each again; it lets go when
		// the stream ends, and the stream ends when it lets go)
		if err := a.webs.Control(ctx, p.ThreadID, resp.Body, func() { close(ready) }); err != nil {
			failed <- err
		}
	}()
	select {
	case <-ready:
		return nil
	case err := <-failed:
		return err
	case <-time.After(browserControlWait):
		cancel()
		return errors.New("the browser didn't take control in time")
	}
}

// browserControlWait: the launcher takes control within this (the control plane waits 15 s
// for the command).
const browserControlWait = 10 * time.Second

// inputStream opens the control plane's input stream for a chat's browser.
func (a *Agent) inputStream(ctx context.Context, thread, cid string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.Server+"/machine/v1/t/"+thread+"/input/"+cid, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token())
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp, nil
}
