package machine

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// testWebs gives the agent a browser manager on fake units, its root built, and a chat of it
// served with the options its start brought (nil: none).
func testWebs(t *testing.T, opts *core.BrowserOpts) (*Agent, *chatweb.Manager, string, *chatweb.FakeUnits) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("runs as a non-root install")
	}
	dir, err := os.MkdirTemp("", "mweb") // (a short folder: the sockets' paths must fit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	a := &Agent{DataDir: dir, RunDir: dir + "/run", id: "mc_7", instance: "0123456789abcdef", chats: map[string]*chat{}}
	cfg := a.browserConfig("/bin/true")
	f := chatweb.NewFakeUnits()
	cfg.Units, cfg.Facts, cfg.Egress, cfg.Refused = f, chatweb.FactsForTests(false), nil, nil
	m, err := chatweb.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := chatweb.SeedRootForTests(m); err != nil {
		t.Fatal(err)
	}
	a.webs = m
	const th = "tmweb000001"
	a.chats[th] = &chat{saved: savedChat{ThreadID: th, ProjectID: "pj1", Browser: opts}}
	sock := dir + "/s"
	_ = os.MkdirAll(sock, 0o700)
	if err := m.Attach(th, "pj1", sock, chatweb.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	return a, m, th, f
}

// The browser command runs only for a chat whose start brought a browser, with checked
// options; the resource command's stops name their reasons from the plane's numbers and
// names only, and an idle stop holds off a browser used since the plane looked; a detach
// also ends the lazy start.
func TestMachineBrowser(t *testing.T) {
	opts := &core.BrowserOpts{Shape: "tablet", Width: 820, Height: 1180, MemCap: 2 << 30, DiskCap: 2 << 30}
	a, m, th, f := testWebs(t, opts)
	ctx := context.Background()
	run := func(req core.BrowserRequest) (core.BrowserAnswer, error) {
		b, _ := json.Marshal(req)
		out, err := a.browser(ctx, b)
		if err != nil {
			return core.BrowserAnswer{}, err
		}
		return out.(core.BrowserAnswer), nil
	}
	bad := *opts
	bad.MemCap = 64 << 30
	if _, err := run(core.BrowserRequest{ThreadID: th, ProjectID: "pj1", Action: "start", Opts: bad}); err == nil {
		t.Fatal("a 64 GB cap taken")
	}
	if _, err := run(core.BrowserRequest{ThreadID: "tmweb000002", ProjectID: "pj1", Action: "start", Opts: *opts}); err == nil {
		t.Fatal("a chat without a browser here started one")
	}
	ans, err := run(core.BrowserRequest{ThreadID: th, ProjectID: "pj1", Action: "start", Opts: *opts})
	if err != nil || ans.State != chatweb.Running || ans.Shape != "tablet" {
		t.Fatalf("start: %+v %v", ans, err)
	}
	if o, err := a.browserLazyStart(ctx, th); err != nil || o.Width != 820 {
		t.Fatalf("lazy start: %+v %v", o, err)
	}
	var rep core.MachineResourceReport
	a.browserReport(&rep)
	if len(rep.Resources) != 1 || rep.Resources[0].Kind != core.KindBrowser || rep.Capability.Browser == nil || rep.Capability.Browser.Tier != core.TierBrowser {
		t.Fatalf("report: %+v %+v", rep.Resources, rep.Capability.Browser)
	}
	resource := func(p map[string]string) error {
		p["thread_id"], p["kind"] = th, core.KindBrowser
		b, _ := json.Marshal(p)
		return a.resource(ctx, b)
	}
	// (the plane's idle stop rests on a report up to a minute old: a browser used since stays)
	if err := resource(map[string]string{"action": "stop", "by": chatweb.ByIdle, "idle_min": "5", "quiet": "1"}); err != nil {
		t.Fatal(err)
	}
	if s, _ := m.Get(th); s.State != chatweb.Running {
		t.Fatalf("an idle stop of a browser just used: %+v", s)
	}
	f.SetLastUse(time.Now().Add(-4 * time.Minute)) // (the launcher's word is fresher than the manager's)
	m.SetUsedForTests(th, time.Now().Add(-10*time.Minute))
	if err := resource(map[string]string{"action": "stop", "by": chatweb.ByIdle, "idle_min": "5", "quiet": "1"}); err != nil {
		t.Fatal(err)
	}
	if s, _ := m.Get(th); s.State != chatweb.Running {
		t.Fatalf("an idle stop of a browser used 4 min ago: %+v", s)
	}
	f.SetLastUse(time.Now().Add(-6 * time.Minute))
	m.SetUsedForTests(th, time.Now().Add(-6*time.Minute))
	for _, c := range []struct {
		p      map[string]string
		by, in string
	}{
		{map[string]string{"action": "stop", "by": chatweb.ByIdle, "idle_min": "5", "quiet": "1"}, chatweb.ByIdle, "no use for 5 min while its chat wasn't working"},
		{map[string]string{"action": "stop", "by": chatweb.ByUser, "why": "words the plane says"}, chatweb.ByUser, "you stopped it"},
		{map[string]string{"action": "stop", "by": "root"}, chatweb.ByUser, "you stopped it"},
		{map[string]string{"action": "detach", "why": chatweb.WhySwitchedOff}, chatweb.ByUser, chatweb.SwitchedOffReason},
	} {
		if _, err := m.Start(ctx, th, "pj1", opts.StartOpts(false)); err != nil {
			t.Fatal(err)
		}
		m.SetUsedForTests(th, time.Now().Add(-6*time.Minute))
		if err := resource(c.p); err != nil {
			t.Fatalf("%v: %v", c.p, err)
		}
		s, _ := m.Get(th)
		if s.State != chatweb.Stopped || s.By != c.by || !strings.Contains(s.Reason, c.in) {
			t.Fatalf("%v: %+v", c.p, s)
		}
	}
	if _, err := a.browserLazyStart(ctx, th); err == nil {
		t.Fatal("a lazy start after the switch-off")
	}
	if err := resource(map[string]string{"action": "free"}); err != nil {
		t.Fatal(err)
	}
	if err := resource(map[string]string{"action": "launch"}); err == nil {
		t.Fatal("an unknown action taken")
	}
}
