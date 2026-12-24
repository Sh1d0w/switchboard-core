package core

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm/chatvmtest"
	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

var sharedTools = []string{"device_start", "device_status", "device_stop", "browser_start", "browser_status", "browser_stop"}

// guestIn is a working consult in host's container, live, asked by initiator ("" the user).
func guestIn(t *testing.T, e *Engine, parent, host *store.Thread, initiator, stage string) *store.Thread {
	t.Helper()
	c := &store.Thread{ProjectID: host.ProjectID, Kind: "sub", ParentID: parent.ID, Role: "consult", Consult: consultWorking, Status: "idle"}
	if err := e.st.CreateThread(c); err != nil {
		t.Fatal(err)
	}
	e.updateConsult(c.ID, func(r *consultRecord) { r.Asker, r.Task, r.Initiator, r.Stage = parent.ID, "x", initiator, stage })
	e.guestRuntime(c.ID, host.ID, store.LocalMachine)
	return c
}

func notesTo(t *testing.T, e *Engine, id string) string {
	t.Helper()
	ms, err := e.st.TakeMail(id, 50, false)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, m := range ms {
		b.WriteString(m.Body + "\n")
	}
	return b.String()
}

func setBusy(rt *threadRT, busy bool) {
	rt.mu.Lock()
	rt.busy = busy
	rt.mu.Unlock()
}

// Every kind of consult has its host's device and browser tools and prompt lines, exactly when
// its host has them; an advisor's guest never does.
func TestConsultSharesHostTools(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p", Android: "on", Browser: "on", Docker: "on"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	host := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := e.st.CreateThread(host); err != nil {
		t.Fatal(err)
	}
	user := guestIn(t, e, host, host, "", "")
	guests := map[string]*store.Thread{
		"user's": user, "agent's": guestIn(t, e, host, host, "agent", ""), "tester": guestIn(t, e, host, host, "agent", stageTester),
		"nested": guestIn(t, e, user, host, "agent", ""),
	}
	advisor := guestIn(t, e, host, host, advisorInitiator, "")
	has := func(th *store.Thread) (tools []string, lines [3]bool) {
		for _, d := range e.toolsFor(th) {
			if slices.Contains(sharedTools, d.Name) {
				tools = append(tools, d.Name)
			}
		}
		return tools, [3]bool{e.androidPreamble(p, th) != "", e.browserPreamble(p, th) != "", e.dockerPreamble(p, th) != ""}
	}
	check := func(when string, want int) {
		t.Helper()
		ht, hl := has(host)
		if len(ht) != want {
			t.Errorf("%s: the host has %v, want %d", when, ht, want)
		}
		for name, c := range guests {
			if ct, cl := has(c); !slices.Equal(ct, ht) || cl != hl {
				t.Errorf("%s: the %s consult has %v %v, its host %v %v", when, name, ct, cl, ht, hl)
			}
		}
		if at, al := has(advisor); len(at) != 0 || al != [3]bool{} {
			t.Errorf("%s: an advisor's guest has %v %v", when, at, al)
		}
	}
	check("all on", 6)
	e.androidChats.Store(host.ID, false) // the host's container started without them
	e.browserChats.Store(host.ID, false)
	e.dockerChats.Store(host.ID, false)
	check("container without", 0)
	e.androidChats.Delete(host.ID)
	e.browserChats.Delete(host.ID)
	e.dockerChats.Delete(host.ID)
	p.Android, p.Browser, p.Docker = "off", "off", "off"
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	check("all off", 0)
	if _, err := e.deviceTool(context.Background(), e.liveRuntime(user.ID), user, "device_start", []byte(`{}`)); err == nil {
		t.Error("a consult started a device with devices off")
	}
	if _, err := e.browserTool(context.Background(), e.liveRuntime(user.ID), user, "browser_start", []byte(`{}`)); err == nil {
		t.Error("a consult started a browser with the browser off")
	}
}

// One device for the container, whoever starts it: a consult reuses the one its host started
// and the other way round, and can't drop its data; a stop reaches the others.
func TestConsultSharesHostDevice(t *testing.T) {
	e := newTestEngine(t)
	units := fakeDevs(t, e)
	host := devChat(t, e)
	c := guestIn(t, e, host, host, "agent", "")
	other := guestIn(t, e, host, host, "agent", "")

	p, _ := e.st.Project(host.ProjectID)
	p.AndroidProfile = "tablet" // the project's shape: not what the host asks for
	if err := e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	for tool, args := range map[string]string{"device_stop": `{"wipe":true}`, "device_start": `{"fresh":true}`} {
		if _, err := devTool(t, e, c, tool, args); !errors.Is(err, errSharedData) {
			t.Errorf("a consult's %s %s with no device known: %v", tool, args, err)
		}
	}
	if a, err := devTool(t, e, host, "device_start", `{"profile":"phone"}`); err != nil || a.State != chatdev.Running {
		t.Fatalf("host's start: %+v %v", a, err)
	}
	if a, err := devTool(t, e, host, "device_start", `{}`); err != nil || a.Width != 720 {
		t.Fatalf("the host's plain start of its running device: %+v %v", a, err)
	}
	if _, err := devTool(t, e, host, "device_start", `{"profile":"tablet"}`); err == nil {
		t.Error("another shape than the running device's was taken")
	}
	a, err := devTool(t, e, c, "device_start", `{}`)
	if err != nil || a.State != chatdev.Running || a.Width != 720 || !strings.Contains(a.Note, "ran already") {
		t.Fatalf("a consult's start of the running device: %+v %v", a, err)
	}
	if a, err := devTool(t, e, c, "device_status", `{}`); err != nil || a.State != chatdev.Running || !strings.Contains(a.Note, "only if you started it") {
		t.Fatalf("a consult's status: %+v %v", a, err)
	}
	if n := len(units.Running()); n != 1 {
		t.Fatalf("%d devices run", n)
	}
	if _, ok := oneRes(t, e, c.ID); ok {
		t.Fatal("the consult has a device of its own")
	}
	for tool, args := range map[string]string{"device_stop": `{"wipe":true}`, "device_start": `{"fresh":true}`} {
		if _, err := devTool(t, e, c, tool, args); !errors.Is(err, errSharedData) {
			t.Errorf("a consult's %s %s: %v", tool, args, err)
		}
	}
	notesTo(t, e, host.ID)
	if a, err := devTool(t, e, c, "device_stop", `{}`); err != nil || a.State != "stopped" {
		t.Fatalf("a consult's stop: %+v %v", a, err)
	}
	if r, ok := oneRes(t, e, host.ID); !ok || r.State != ResStopped {
		t.Fatalf("the host sees %+v", r)
	}
	for _, id := range []string{host.ID, other.ID} {
		if n := notesTo(t, e, id); !strings.Contains(n, "Consult agent `"+c.ID+"` stopped the Android device you share") {
			t.Errorf("%s was told %q", id, n)
		}
	}
	if n := notesTo(t, e, c.ID); n != "" {
		t.Errorf("the one that stopped it was told %q", n)
	}
	// Stopped, it starts again as it was (the project's shape would start it empty).
	if _, err := devTool(t, e, c, "device_start", `{"profile":"tablet"}`); err == nil || err.Error() != chatdev.ErrKeep.Error() {
		t.Errorf("a consult's start in another shape: %v", err)
	}
	if a, err := devTool(t, e, c, "device_start", `{}`); err != nil || a.State != chatdev.Running || a.Width != 720 {
		t.Fatalf("a consult's start of the stopped device: %+v %v", a, err)
	}
	if a, err := devTool(t, e, host, "device_status", `{}`); err != nil || a.State != chatdev.Running {
		t.Fatalf("the host's status: %+v %v", a, err)
	}
	if err := e.StopResource(context.Background(), host.ID, KindAndroid, ByUser); err != nil {
		t.Fatal(err)
	}
	if n := notesTo(t, e, c.ID); !strings.Contains(n, "stopped your Android device") || !strings.Contains(n, "you share with") {
		t.Errorf("the user's stop: the consult was told %q", n)
	}
}

func TestConsultSharesHostBrowser(t *testing.T) {
	e := newTestEngine(t)
	units := fakeWebs(t, e, false)
	host := webChat(t, e)
	c := guestIn(t, e, host, host, "agent", "")
	if a, err := webTool(t, e, c, "browser_start", `{}`); err != nil || a.State != chatweb.Running || strings.Contains(a.Note, "ran already") {
		t.Fatalf("a consult's start: %+v %v", a, err)
	}
	if a, err := webTool(t, e, host, "browser_status", `{}`); err != nil || a.State != chatweb.Running {
		t.Fatalf("the host's status: %+v %v", a, err)
	}
	if a, err := webTool(t, e, c, "browser_status", `{}`); err != nil || !strings.Contains(a.Note, "only if you started it") {
		t.Fatalf("a consult's status: %+v %v", a, err)
	}
	if a, err := webTool(t, e, c, "browser_start", `{}`); err != nil || !strings.Contains(a.Note, "ran already") {
		t.Fatalf("a consult's second start: %+v %v", a, err)
	}
	if n := len(units.Started()); n != 1 {
		t.Fatalf("%d browsers started", n)
	}
	for tool, args := range map[string]string{"browser_stop": `{"wipe":true}`, "browser_start": `{"fresh":true}`} {
		if _, err := webTool(t, e, c, tool, args); !errors.Is(err, errSharedData) {
			t.Errorf("a consult's %s %s: %v", tool, args, err)
		}
	}
	if _, err := webTool(t, e, host, "browser_start", `{"fresh":true}`); err != nil {
		t.Fatal(err)
	}
	if n := notesTo(t, e, c.ID); !strings.Contains(n, "restarted the browser you share with an empty profile") {
		t.Errorf("a fresh start: the consult was told %q", n)
	}
	if _, err := webTool(t, e, host, "browser_stop", `{}`); err != nil {
		t.Fatal(err)
	}
	if n := notesTo(t, e, c.ID); !strings.Contains(n, "The chat whose container you work in stopped the browser you share") {
		t.Errorf("the consult was told %q", n)
	}
}

// A consult's turn keeps what it shares from the idle rules, though its host sits idle.
func TestConsultTurnHoldsSharedDevice(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	host := devChat(t, e)
	c := guestIn(t, e, host, host, "agent", "")
	if _, err := devTool(t, e, host, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	late := time.Now().Add(24 * time.Hour)
	setBusy(e.liveRuntime(c.ID), true)
	e.quietIdle(context.Background(), late)
	if r, _ := oneRes(t, e, host.ID); r.State != ResRunning {
		t.Fatalf("stopped during the consult's turn: %+v", r)
	}
	setBusy(e.liveRuntime(c.ID), false)
	e.quietIdle(context.Background(), late)
	if r, _ := oneRes(t, e, host.ID); r.State != ResStopped {
		t.Fatalf("still up with no turn: %+v", r)
	}
}

// A consult that ends leaves the device up; its host hears of it, once.
func TestConsultEndLeavesDevice(t *testing.T) {
	e := newTestEngine(t)
	fakeDevs(t, e)
	host := devChat(t, e)
	c := guestIn(t, e, host, host, "agent", "")
	if _, err := devTool(t, e, c, "device_start", `{}`); err != nil {
		t.Fatal(err)
	}
	e.deviceTurnEnded(c)
	if n := notesTo(t, e, c.ID) + notesTo(t, e, host.ID); n != "" {
		t.Errorf("told at the consult's turn end: %q", n)
	}
	e.consultLeftRunning(c, host)
	e.consultLeftRunning(c, host)
	if n := notesTo(t, e, host.ID); strings.Count(n, "which shared it, ended") != 1 {
		t.Errorf("the host was told %q", n)
	}
	if r, _ := oneRes(t, e, host.ID); r.State != ResRunning {
		t.Errorf("%+v", r)
	}
}

func TestConsultTurnHoldsSharedBrowser(t *testing.T) {
	e := newTestEngine(t)
	fakeWebs(t, e, false)
	host := webChat(t, e)
	c := guestIn(t, e, host, host, "agent", "")
	if err := e.st.SetThreadStatus(c.ID, "running"); err != nil {
		t.Fatal(err)
	}
	if _, err := webTool(t, e, host, "browser_start", `{}`); err != nil {
		t.Fatal(err)
	}
	if r, _ := oneRes(t, e, host.ID); r.Stops.AfterS != int(browserTurnIdle.Seconds()) {
		t.Errorf("the stop shown during the consult's turn: %+v", r.Stops)
	}
	setBusy(e.liveRuntime(c.ID), true)
	e.browserQuietIdle(context.Background(), time.Now().Add(10*time.Minute))
	if r, _ := oneRes(t, e, host.ID); r.State != ResRunning {
		t.Fatalf("stopped during the consult's turn: %+v", r)
	}
	setBusy(e.liveRuntime(c.ID), false)
	e.browserQuietIdle(context.Background(), time.Now().Add(10*time.Minute))
	if r, _ := oneRes(t, e, host.ID); r.State != ResStopped {
		t.Fatalf("still up with no turn: %+v", r)
	}
}

func TestConsultEndLeavesBrowser(t *testing.T) {
	e := newTestEngine(t)
	fakeWebs(t, e, false)
	host := webChat(t, e)
	c, advisor := guestIn(t, e, host, host, "agent", ""), guestIn(t, e, host, host, advisorInitiator, "")
	if _, err := webTool(t, e, c, "browser_start", `{}`); err != nil {
		t.Fatal(err)
	}
	e.consultLeftRunning(advisor, host)
	done := *host
	done.DoneBy = "user"
	e.consultLeftRunning(c, &done)
	if n := notesTo(t, e, host.ID); n != "" {
		t.Errorf("after an advisor's guest, or to a done chat: %q", n)
	}
	e.consultLeftRunning(c, host)
	e.consultLeftRunning(c, host)
	if n := notesTo(t, e, host.ID); strings.Count(n, "which shared it, ended") != 1 {
		t.Errorf("the host was told %q", n)
	}
}

// The host's Docker with containers left running: a consult's turn holds off its idle rule,
// though the host's runner says it is idle, until the consult's turn or the consult ends.
func TestConsultTurnHoldsSharedDocker(t *testing.T) {
	e := newTestEngine(t)
	e.consultSeams = &consultSeams{sweep: func(string, string) (int, error) { return 0, nil }, config: func(string, bool) error { return nil }}
	host := liveChat(t, e)
	c := guestIn(t, e, host, host, "agent", "")
	t.Cleanup(chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierVM}))
	f := chatvmtest.New()
	cfg, err := e.vmConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Units, cfg.Dial, cfg.User, cfg.Group, cfg.IdleAfter = f, f.Dial, "", "", time.Hour
	vms, err := chatvm.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := chatvmtest.Image(cfg.Dir); err != nil {
		t.Fatal(err)
	}
	e.vms = vms
	sock, work := filepath.Join(t.TempDir(), "s"), t.TempDir()
	if err := os.MkdirAll(sock, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := vms.Attach(host.ID, host.ProjectID, sock, work, chatvm.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(sock, "docker.sock"))
	}}}
	f.Containers[vms.UnitName(host.ID)] = 1
	for _, path := range []string{"/_ping", "/_switchboard/ports?known=1"} { // (up, and its containers read)
		res, err := hc.Get("http://docker" + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}
	next := func(id, idle string) { // the runner's poll, given up at once: what it says counts
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		e.ctlHandler(e.liveRuntime(id)).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/next?idle="+idle, nil).WithContext(ctx))
	}
	idle := func(when string, want bool) {
		t.Helper()
		waitUntil(t, when, func() bool {
			s, ok := vms.Get(host.ID)
			return ok && s.State == chatvm.Running && !s.IdleAt.IsZero() == want
		})
	}
	next(host.ID, "1")
	idle("the idle rule counts with nobody in a turn", true)
	next(c.ID, "0")
	next(host.ID, "1")
	idle("a consult's turn holds it off", false)
	next(c.ID, "1")
	idle("its turn ended", true)
	next(c.ID, "0")
	idle("another turn", false)
	e.finishEnd(c, outcomeCancelled, "", false, false)
	idle("the consult ended mid-turn", true)
}

// A project's switch reaches the instructions of the consults at work too.
func TestReloadReachesConsults(t *testing.T) {
	e := newTestEngine(t)
	wrote := ""
	e.consultSeams = &consultSeams{config: func(id string, _ bool) error { wrote = id; return nil }}
	host := liveChat(t, e)
	c := guestIn(t, e, host, host, "agent", "")
	e.ReloadAgents(func(x *store.Thread) bool { return x.ID == c.ID })
	rt := e.liveRuntime(c.ID)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if wrote != c.ID || !slices.ContainsFunc(rt.control, func(c Command) bool { return c.Type == "reload" }) {
		t.Errorf("wrote %q, commands %+v", wrote, rt.control)
	}
}

// A consult that ends while its config is written again leaves none behind.
func TestReloadOfAnEndedConsult(t *testing.T) {
	e := newTestEngine(t)
	host := liveChat(t, e)
	c := guestIn(t, e, host, host, "agent", "")
	left := false
	e.consultSeams = &consultSeams{config: func(id string, remove bool) error {
		left = !remove
		e.dropRuntime(id)
		return nil
	}}
	e.ReloadAgents(func(x *store.Thread) bool { return x.ID == c.ID })
	if left {
		t.Error("its config was left")
	}
}

// liveChat is a live local chat, without a device or a browser.
func liveChat(t *testing.T, e *Engine) *store.Thread {
	t.Helper()
	p := &store.Project{Name: "plain"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Status: "idle"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.rts[th.ID] = &threadRT{id: th.ID, ch: make(chan struct{}), machine: store.LocalMachine}
	e.mu.Unlock()
	t.Cleanup(func() { e.mu.Lock(); delete(e.rts, th.ID); e.mu.Unlock() })
	return th
}
