package machine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// webSizes counts the folders testWebs' managers measured.
var webSizes atomic.Int64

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
	cfg.Size = func(string, string) int64 { webSizes.Add(1); return 4096 }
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
	bad = *opts
	bad.Width = 9000 // (a size that isn't its shape's)
	if _, err := run(core.BrowserRequest{ThreadID: th, ProjectID: "pj1", Action: "start", Opts: bad}); err == nil {
		t.Fatal("a size that isn't the shape's taken")
	}
	if _, err := run(core.BrowserRequest{ThreadID: "tmweb000002", ProjectID: "pj1", Action: "start", Opts: *opts}); err == nil {
		t.Fatal("a chat without a browser here started one")
	}
	ans, err := run(core.BrowserRequest{ThreadID: th, ProjectID: "pj1", Action: "start", Opts: *opts})
	if err != nil || ans.State != chatweb.Running || ans.Shape != "tablet" {
		t.Fatalf("start: %+v %v", ans, err)
	}
	if o, err := a.browserLazyStart(ctx, th); err != nil || o.Width != 820 || o.Limit != 0 {
		t.Fatalf("lazy start: %+v %v", o, err)
	}
	webSizes.Store(0)
	rep := a.resourceReport()
	if n := webSizes.Load(); n != 2 { // (its profile and its share)
		t.Fatalf("%d folders measured for a report of one browser", n)
	}
	if len(rep.Shared) != 1 || rep.Shared[0].UsedBy != 1 || rep.Resources[0].Disk.Own != 8192 {
		t.Fatalf("report: %+v %+v", rep.Shared, rep.Resources)
	}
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
		{map[string]string{"action": "stop", "by": chatweb.ByIdle, "idle_min": "soon"}, chatweb.ByIdle, "no use for"},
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
		if held := c.by == chatweb.ByUser && c.p["action"] == "stop"; s.Held != held { // (only the user's own Stop holds)
			t.Fatalf("%v: held %v", c.p, s.Held)
		}
	}
	if _, err := a.browserLazyStart(ctx, th); err == nil {
		t.Fatal("a lazy start after the switch-off")
	}
	// the machine's limit, changed after the chat started: its lazy starts go by the new one
	a.chats[th].saved.Browser = opts
	if err := resource(map[string]string{"action": "limit", "limit": "3"}); err != nil {
		t.Fatal(err)
	}
	if o, err := a.browserLazyStart(ctx, th); err != nil || o.Limit != 3 {
		t.Fatalf("lazy start after the limit changed: %+v %v", o, err)
	}
	if err := resource(map[string]string{"action": "limit", "limit": "900"}); err == nil {
		t.Fatal("a limit of 900 taken")
	}
	// a machine whose manager couldn't start says so (not "an older Switchboard")
	var none core.MachineResourceReport
	(&Agent{}).browserReport(&none)
	if c := none.Capability.Browser; c == nil || c.Tier != core.TierNoBrowser || c.Reason == "" {
		t.Fatalf("no manager: %+v", c)
	}
	if err := resource(map[string]string{"action": "free"}); err != nil {
		t.Fatal(err)
	}
	if err := resource(map[string]string{"action": "launch"}); err == nil {
		t.Fatal("an unknown action taken")
	}
}

// The screen command of kind browser: the machine uploads the launcher's stream (its page's
// records) for the viewer waiting on the plane, to the browser's end.
func TestMachineBrowserScreen(t *testing.T) {
	opts := &core.BrowserOpts{Shape: "desktop", Width: 1280, Height: 800, MemCap: 2 << 30, DiskCap: 2 << 30}
	a, m, th, f := testWebs(t, opts)
	got := make(chan []byte, 1)
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/machine/v1/t/"+th+"/screen/sid1" || r.Header.Get("Content-Type") != sidecar.ScreenType {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		var kinds []byte
		for {
			typ, _, err := sidecar.ReadRecord(r.Body)
			if err != nil {
				break
			}
			kinds = append(kinds, typ)
			if typ == sidecar.RecFrame {
				go func() { _ = m.Stop(context.Background(), th, chatweb.ByUser) }()
			}
			if typ == sidecar.RecEnd {
				break
			}
		}
		got <- kinds
	}))
	defer cp.Close()
	a.Server, a.Token, a.client = cp.URL, "sbm_x", cp.Client()
	if err := a.browserScreen(th, "sid1"); err == nil {
		t.Fatal("a browser that doesn't run was cast")
	}
	if _, err := m.Start(context.Background(), th, "pj1", opts.StartOpts(false)); err != nil {
		t.Fatal(err)
	}
	f.Log(m.UnitName(th), sidecar.BrowserAction{Kind: "click", Text: "clicked 'Go'"})
	if err := a.browserScreen(th, "sid1"); err != nil {
		t.Fatal(err)
	}
	select {
	case k := <-got:
		if string(k[:2]) != "MA" || !strings.Contains(string(k), "F") || k[len(k)-1] != sidecar.RecEnd {
			t.Fatalf("uploaded: %s", k)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nothing uploaded")
	}
}

// The control command: checked (a bad id, a browser that doesn't run), then the machine dials
// the plane's input stream for that cid with its token and passes it to the launcher, which
// gets the lease and the input; the command answers only once the launcher has control, and
// with an error when it doesn't take it (no stream for that cid, another's control there);
// the stream's end hands control back.
func TestMachineBrowserControl(t *testing.T) {
	opts := &core.BrowserOpts{Shape: "desktop", Width: 1280, Height: 800, MemCap: 2 << 30, DiskCap: 2 << 30}
	a, m, th, f := testWebs(t, opts)
	cid := strings.Repeat("ab", 16)
	end := make(chan struct{})
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/machine/v1/t/"+th+"/input/"+cid || r.Header.Get("Authorization") != "Bearer sbm_x" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = sidecar.WriteRecord(w, sidecar.RecLease, []byte("lease1"))
		_ = sidecar.WriteRecord(w, sidecar.RecInput, []byte(`{"m":1,"events":[{"type":"key","down":true,"code":"KeyA","key":"a"}]}`))
		w.(http.Flusher).Flush()
		select {
		case <-end:
		case <-r.Context().Done():
		}
	}))
	defer cp.Close()
	defer close(end)
	a.Server, a.Token, a.client = cp.URL, "sbm_x", cp.Client()
	cmd := func(tid, c string) error {
		b, _ := json.Marshal(map[string]string{"thread_id": tid, "cid": c})
		return a.browserControl(b)
	}
	if err := cmd(th, cid); err == nil {
		t.Fatal("control of a browser that doesn't run")
	}
	if _, err := m.Start(context.Background(), th, "pj1", opts.StartOpts(false)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][2]string{{"../x", cid}, {th, "short"}, {th, strings.Repeat("zz", 16)}} {
		if err := cmd(bad[0], bad[1]); err == nil {
			t.Errorf("control %q: no error", bad)
		}
	}
	// (a stream the plane doesn't have: the command says so, it isn't taken as control)
	if err := cmd(th, strings.Repeat("cd", 16)); err == nil {
		t.Fatal("control without its stream: no error")
	}
	unit := m.UnitName(th)
	if err := cmd(th, cid); err != nil {
		t.Fatal(err)
	}
	// (no waiting: the command's answer says the launcher has it)
	if lease, _ := f.Control(unit); lease != "lease1" {
		t.Fatalf("the command answered before the launcher had control (%q)", lease)
	}
	// (a launcher that has another's control doesn't take this one: the command says so)
	if err := cmd(th, cid); err == nil || !strings.Contains(err.Error(), chatweb.ErrControlHeld.Error()) {
		t.Fatalf("control over another's: %v", err)
	}
	time.Sleep(200 * time.Millisecond) // (that second stream's request has ended at the plane)
	deadline := time.Now().Add(10 * time.Second)
	for {
		lease, inputs := f.Control(unit)
		if lease == "lease1" && len(inputs) == 1 && strings.Contains(string(inputs[0]), `"code":"KeyA"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the launcher got %q %v", lease, inputs)
		}
		time.Sleep(50 * time.Millisecond)
	}
	end <- struct{}{}
	for deadline = time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if lease, _ := f.Control(unit); lease == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control wasn't handed back at the stream's end")
		}
	}
}
