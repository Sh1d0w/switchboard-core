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

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// Android devices on this machine (core/devices.go): its chats' emulators, run by a
// chatdev.Manager, reported with the VMs (resources.go). Each device goes out through its
// own egress proxy on its chat's policy, whose refusals are reported as the device's.

// startDevices starts the manager (nil when it can't: the chats have no devices).
func (a *Agent) startDevices(ctx context.Context) {
	if a.Host != nil {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		log.Printf("android devices: %v", err)
		return
	}
	if a.rep.kick == nil {
		a.rep.kick = make(chan struct{}, 1)
	}
	cfg := a.deviceConfig(exe)
	if os.Geteuid() == 0 {
		cfg.User, cfg.Group = core.ChatUserName, core.ChatUserName
	}
	m, err := chatdev.New(cfg)
	if err != nil {
		log.Printf("android devices: %v", err)
		return
	}
	a.devs = m
	go m.Run(ctx)
}

// deviceConfig is this machine's device manager's: its reports, notes and egress, and the
// screen's rotation asked of the chat's container on this machine's Docker (its host label).
func (a *Agent) deviceConfig(exe string) chatdev.Config {
	return chatdev.Config{
		Dir: filepath.Join(a.DataDir, "android"), Program: exe,
		Hide:    []string{a.DataDir, a.RunDir}, // (as the compose tier's engines: every chat's workspace, sockets and secrets are the same user's)
		Egress:  a.deviceEgress,
		Changed: func(chatdev.Status) { a.kickReport() },
		Gone: func(t string) {
			a.rep.add(repLines{gone: []string{core.ResourceID(t, core.KindAndroid)}})
			a.kickReport()
		},
		Shared: a.kickReport,
		Note: func(t, text string) {
			a.rep.add(repLines{notes: []core.ResourceNote{{ThreadID: t, Text: text, Kind: core.KindAndroid}}})
			a.kickReport()
		},
		Rotation: func(ctx context.Context, t string) (int, error) { return core.DeviceRotation(ctx, a.hostLabel(), t) },
	}
}

// deviceEgress is a chat's device's way out: the chat's policy, its refusals reported as
// the device's (the platform's own background hosts not at all).
//
// The policy is looked up at each request: the chat's container (and its record here) may
// be made again while the device runs, and a device adopted after an agent restart is
// served before its chat is.
func (a *Agent) deviceEgress(thread string) http.Handler {
	h := core.NewEgressProxy(func() (core.NetPolicy, error) {
		a.mu.Lock()
		ch := a.chats[thread]
		a.mu.Unlock()
		if ch == nil {
			return core.NetPolicy{}, errors.New("its chat doesn't run here")
		}
		ch.mu.Lock()
		defer ch.mu.Unlock()
		return ch.saved.Policy, nil
	}, func(host, reason string) {
		if chatdev.Quiet(host) {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _, _ = a.post(ctx, "/machine/v1/t/"+thread+"/egress", map[string]string{"host": host, "reason": reason, "via": "device"}, nil)
	})
	core.LogEgress(h, core.ViaDevice, a.netLogger(thread))
	return h
}

// deviceReport adds the devices to a report.
func (a *Agent) deviceReport(rep *core.MachineResourceReport) {
	if a.devs == nil {
		if a.Host != nil {
			rep.Capability.Android = &core.AndroidCapability{Tier: chatdev.TierNone, Reason: noDevicesHere}
		}
		return
	}
	for _, s := range a.devs.List() {
		rep.Resources = append(rep.Resources, core.DeviceResource("", "", s, 0))
	}
	rep.Shared = append(rep.Shared, core.DeviceShared(a.devs, "", "")...)
	c := a.devs.Capability()
	rep.Capability.Android = &core.AndroidCapability{Tier: c.Tier, Reason: c.Reason, Fix: c.Fix, Packages: c.Packages}
}

// device runs the control plane's "device" command: an agent's device tool.
func (a *Agent) device(ctx context.Context, payload json.RawMessage) (any, error) {
	if a.devs == nil {
		return nil, errors.New("Android devices aren't running on this machine")
	}
	var req core.DeviceRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil, err
	}
	if !validID(req.ThreadID) || !validID(req.ProjectID) {
		return nil, errors.New("bad chat id")
	}
	a.mu.Lock()
	ch := a.chats[req.ThreadID]
	a.mu.Unlock()
	if ch == nil || !ch.saved.Android {
		return nil, errors.New("this chat has no Android device here (its container started without one)")
	}
	ans := core.RunDeviceRequest(ctx, a.devs, req)
	a.kickReport()
	return ans, nil
}

// androidResource runs the "resource" command for the android kind.
func (a *Agent) androidResource(ctx context.Context, payload json.RawMessage) error {
	var p struct {
		ThreadID string `json:"thread_id"`
		Action   string `json:"action"`
		By       string `json:"by"`
		API      string `json:"api"`
		Profile  string `json:"profile"`
		QuietMin string `json:"quiet_min"` // (a stop by idle while the chat wasn't working: its minutes)
		// Why names a stop's own reason (chatdev.WhySwitchedOff: the project's switch was turned
		// off; an unknown name is none: the reason by gives)
		Why string `json:"why"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return err
	}
	if a.devs == nil {
		return errors.New("Android devices aren't running on this machine")
	}
	switch p.Action {
	case "stop", "free", "forget", "detach":
		if !validID(p.ThreadID) {
			return errors.New("bad chat id")
		}
	}
	api := 0
	if p.API != "" {
		n, err := strconv.Atoi(p.API)
		if _, ok := chatdev.Pins().Image(n); err != nil || !ok {
			return fmt.Errorf("API level %q isn't offered", p.API)
		}
		api = n
	}
	var err error
	switch p.Action {
	case "stop":
		by, why := p.By, ""
		if n, err := strconv.Atoi(p.QuietMin); by == chatdev.ByIdle && err == nil && n >= 1 && n <= core.MaxAndroidQuietMin {
			why = core.QuietIdleReason(n)
		} else if by != chatdev.ByUser && by != chatdev.ByChat && by != chatdev.ByAgent {
			by = chatdev.ByUser
		}
		if by == chatdev.ByUser {
			why = chatdev.StopReasonOf(p.Why)
		}
		err = a.devs.StopWhy(ctx, p.ThreadID, by, why)
	case "detach": // (its project turned Android devices off: no socket until its next start)
		a.devs.DetachWhy(ctx, p.ThreadID, chatdev.ByUser, chatdev.StopReasonOf(p.Why))
	case "free":
		err = a.devs.Free(p.ThreadID)
	case "forget":
		err = a.devs.Forget(ctx, p.ThreadID)
	case "setup":
		a.devs.Recheck()
	case "prepare":
		if api == 0 {
			return errors.New("no API level")
		}
		if _, ok := chatdev.ProfileByID(p.Profile); !ok {
			p.Profile = chatdev.DefaultProfile
		}
		go func() {
			pctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
			defer cancel()
			last := time.Time{}
			err := a.devs.Prepare(pctx, api, p.Profile, func(chatdev.Progress) {
				if time.Since(last) > 2*time.Second {
					last = time.Now()
					a.kickReport()
				}
			})
			if err != nil {
				a.rep.add(repLines{failedAndroid: []string{err.Error()}})
			}
			a.kickReport()
		}()
	case "remove_version":
		if api == 0 {
			return errors.New("no API level")
		}
		err = a.devs.RemoveVersion(ctx, api)
	default:
		return fmt.Errorf("unknown action %q", p.Action)
	}
	a.kickReport()
	return err
}

// screen runs the "screen" command: it streams a chat's device's screen up to the control
// plane, for the viewer waiting there, until the viewer goes or the stream ends.
func (a *Agent) screen(payload json.RawMessage) error {
	var p struct {
		ThreadID string `json:"thread_id"`
		SID      string `json:"sid"`
		Kind     string `json:"kind"` // "" (an Android device: as before) or "browser"
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return err
	}
	if !validID(p.ThreadID) || len(p.SID) != 32 || !isHex(p.SID) {
		return errors.New("bad stream")
	}
	if p.Kind == core.KindBrowser {
		return a.browserScreen(p.ThreadID, p.SID)
	}
	if p.Kind != "" && p.Kind != core.KindAndroid {
		return fmt.Errorf("unknown kind %q", p.Kind)
	}
	if a.devs == nil {
		return errors.New("Android devices aren't running on this machine")
	}
	if _, ok := a.devs.Get(p.ThreadID); !ok {
		return chatdev.ErrNotRunning
	}
	go func() { // (the command answers at once; the upload runs until the viewer goes)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pr, pw := io.Pipe()
		go func() {
			err := a.devs.Screen(ctx, p.ThreadID, pw, func() {})
			pw.CloseWithError(err)
		}()
		code, body, err := a.postStream(ctx, "/machine/v1/t/"+p.ThreadID+"/screen/"+p.SID, chatdev.ScreenType, pr)
		cancel()
		_ = pr.Close()
		if err == nil && code/100 != 2 {
			err = fmt.Errorf("%d %s", code, body)
		}
		if err != nil {
			log.Printf("chat %s: screen: %v", p.ThreadID, err)
		}
	}()
	return nil
}

func isHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// postStream posts body, of type ctype, until it ends (or ctx does).
func (a *Agent) postStream(ctx context.Context, path, ctype string, body io.Reader) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", a.server+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", ctype)
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode, b, nil
}
