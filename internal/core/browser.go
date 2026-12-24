package core

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Agents' browser (docs/site/reference/client-contract.md, "Agents' browser"): a chat's own
// sandboxed Chrome, a resource of kind "browser" beside Docker's and the Android device's.
// This server's own chats' browsers run under e.webs (internal/chatweb); a machine's under its
// agent, which reports them like its VMs and devices. The agent drives its browser over CDP
// at 127.0.0.1:9222 in its container; the first debugging request starts it (lazy start, D7),
// and three tools start it with options, say its state and stop it.

const KindBrowser = "browser"

// BrowserDetail is the browser kind's detail.
type BrowserDetail struct {
	Chrome  string `json:"chrome"`
	Shape   string `json:"shape"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Viewers int    `json:"viewers"` // watching its page now
	Held    bool   `json:"held"`    // the user stopped it: no debugging request starts it again
	WebGL   bool   `json:"webgl"`
	StartMs int64  `json:"start_ms,omitempty"`
	// Control: "user" while a viewer is in control of it (browsercontrol.go)
	Control string `json:"control,omitempty"`
}

// Browser capability tiers.
const (
	TierBrowser   = "browser" // browsers run here
	TierNoBrowser = "none"
)

// BrowserCapability: Tier browser, or none with Reason (Fix "apparmor": Set up loads
// Switchboard's AppArmor profile there). Limit: browsers at once (0: no limit). Chrome: the
// pinned version its browsers get. Control: take control is offered (browsercontrol.go:
// every machine this server pairs with, where browsers run).
type BrowserCapability struct {
	Tier    string `json:"tier"`
	Reason  string `json:"reason,omitempty"`
	Fix     string `json:"fix,omitempty"`
	Docs    string `json:"docs,omitempty"`
	Limit   int    `json:"limit"`
	Chrome  string `json:"chrome,omitempty"`
	Control bool   `json:"control"`
}

// browserDocs is the how-to's part on what a machine needs.
const browserDocs = "https://github.com/Sh1d0w/switchboard-core/blob/main/docs/site/how-to/browser-for-agents.md#what-a-machine-needs"

// BrowserShape is a browser's viewport (plan §2.6: shapes are viewport sizes). A phone's page
// is a per-page override a client sets itself (Emulation.setDeviceMetricsOverride): headless
// Chrome clamps a window that narrow (spike S4: 390 wide gave a 500-wide page).
type BrowserShape struct {
	ID     string `json:"id"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// BrowserShapes are the shapes offered, the default first.
var BrowserShapes = []BrowserShape{{"desktop", 1280, 800}, {"laptop", 1440, 900}, {"tablet", 820, 1180}}

// browserShape is a shape by id ("": the default).
func browserShape(id string) (BrowserShape, bool) {
	if id == "" {
		return BrowserShapes[0], true
	}
	for _, s := range BrowserShapes {
		if s.ID == id {
			return s, true
		}
	}
	return BrowserShape{}, false
}

// shapeOf names a viewport's shape ("": none of them).
func shapeOf(w, h int) string {
	for _, s := range BrowserShapes {
		if s.Width == w && s.Height == h {
			return s.ID
		}
	}
	return ""
}

// browserOn: the project lets its agents have a browser (its switch, else the server's
// default).
func browserOn(p *store.Project) bool { return p != nil && p.BrowserOn() }

// browserFor: the chat has a browser (a working chat with a shell, in a project with the
// browser on, whose container started with it; a consult by its host's: consultshare.go).
func (e *Engine) browserFor(t *store.Thread) bool {
	host := e.resourceChat(t)
	if host == nil {
		return false
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil || !browserOn(p) {
		return false
	}
	if v, ok := e.browserChats.Load(host.ID); ok && !v.(bool) {
		return false
	}
	return true
}

// ---------- settings ----------

const (
	browserMemKey   = "resources_browser_memory_gb"
	browserDiskKey  = "resources_browser_disk_gb"
	browserQuietKey = "resources_browser_quiet_min"

	DefaultBrowserMemGB    = 2
	DefaultBrowserDiskGB   = 2
	DefaultBrowserQuietMin = 5
	MaxBrowserMemGB        = 8
	MaxBrowserDiskGB       = 20
	MaxBrowserQuietMin     = 20 // (the quiet rule stops sooner than a turn's 20 minutes, never later)

	// browserTurnIdle: a browser without the agent's use stops after this during a turn;
	// browserWatchedIdle: a watched one waits this long whatever the turn (D8). The latter is
	// the launcher's own clock too, its bound when nothing here asks.
	browserTurnIdle    = 20 * time.Minute
	browserWatchedIdle = 30 * time.Minute
)

// settingInt is a whole-number setting within lo..hi (def when unset or out of range).
func (e *Engine) settingInt(key string, def, lo, hi int) int {
	v := e.st.Setting(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return def
	}
	return n
}

// browserDefaultOn is the server's Browser for agents: the default of every project that
// hasn't set its own switch.
func (e *Engine) browserDefaultOn() bool { return e.st.Setting(store.BrowserDefaultKey) != "0" }

func (e *Engine) browserMemGB() int {
	return e.settingInt(browserMemKey, DefaultBrowserMemGB, 1, MaxBrowserMemGB)
}
func (e *Engine) browserDiskGB() int {
	return e.settingInt(browserDiskKey, DefaultBrowserDiskGB, 1, MaxBrowserDiskGB)
}
func (e *Engine) browserQuietMin() int {
	return e.settingInt(browserQuietKey, DefaultBrowserQuietMin, 0, MaxBrowserQuietMin)
}

// setBrowserSettings checks and saves the browser's server-wide settings; a default turned
// off is a switch-off of every project that follows it, a default turned on a switch-on.
func (e *Engine) setBrowserSettings(on bool, mem, disk, quiet int) error {
	if err := checkBrowserSettings(mem, disk, quiet); err != nil {
		return err
	}
	was := e.browserDefaultOn()
	for k, v := range map[string]int{browserMemKey: mem, browserDiskKey: disk, browserQuietKey: quiet} {
		if err := e.st.SetSetting(k, strconv.Itoa(v)); err != nil {
			return err
		}
	}
	v := "1"
	if !on {
		v = "0"
	}
	if err := e.st.SetSetting(store.BrowserDefaultKey, v); err != nil {
		return err
	}
	if was != on {
		ps, _ := e.st.Projects()
		for i := range ps {
			if p := &ps[i]; p.Browser == "" {
				e.Emit(p.ID, "", "project", p, false)
				e.BrowserSwitched(p)
			}
		}
	}
	return nil
}

func checkBrowserSettings(mem, disk, quiet int) error {
	switch {
	case mem < 1 || mem > MaxBrowserMemGB:
		return fmt.Errorf("browser_memory_gb: 1 to %d", MaxBrowserMemGB)
	case disk < 1 || disk > MaxBrowserDiskGB:
		return fmt.Errorf("browser_disk_gb: 1 to %d", MaxBrowserDiskGB)
	case quiet < 0 || quiet > MaxBrowserQuietMin:
		return fmt.Errorf("browser_idle_quiet_min: 0 to %d", MaxBrowserQuietMin)
	}
	return nil
}

func browserLimitKey(machineID string) string { return "browser_limit:" + machineID }

// browserLimit is how many browsers a machine runs at once (0: no limit, the default).
func (e *Engine) browserLimit(machineID string) int {
	n, _ := strconv.Atoi(e.st.Setting(browserLimitKey(machineID)))
	return max(n, 0)
}

// SetBrowserLimit sets a machine's browser limit (0: none).
func (e *Engine) SetBrowserLimit(machineID string, n int) error {
	if n < 0 || n > 64 {
		return errors.New("browsers at once: 0 (no limit) to 64")
	}
	if _, err := e.st.Machine(machineID); err != nil {
		return err
	}
	v := ""
	if n > 0 {
		v = strconv.Itoa(n)
	}
	if err := e.st.SetSetting(browserLimitKey(machineID), v); err != nil {
		return err
	}
	if machineID != store.LocalMachine {
		// (its chats' lazy starts go by the limit their start brought: told now, and again with
		// every chat's start and every browser tool's call)
		_ = e.post(machineID, "resource", map[string]string{"kind": KindBrowser, "action": "limit", "limit": strconv.Itoa(n)})
	}
	return nil
}

// BrowserOpts is what a chat's browser starts with (the project's shape and switch, the
// server's caps, its machine's limit): sent with the chat's start, so a machine can start it
// on a debugging request without asking (lazy start).
type BrowserOpts struct {
	Shape   string `json:"shape"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	WebGL   bool   `json:"webgl,omitempty"`
	MemCap  int64  `json:"mem_cap"`
	DiskCap int64  `json:"disk_cap"`
	Limit   int    `json:"limit,omitempty"`
}

// browserOpts is a project's browser options on a machine (shape "": the project's).
func (e *Engine) browserOpts(p *store.Project, machineID, shape string) (BrowserOpts, error) {
	s, ok := browserShape(cmp.Or(shape, p.BrowserShape))
	if !ok {
		return BrowserOpts{}, fmt.Errorf("shape: %s, not %q", shapeIDs(), shape)
	}
	return BrowserOpts{Shape: s.ID, Width: s.Width, Height: s.Height, WebGL: p.BrowserWebGL,
		MemCap: int64(e.browserMemGB()) << 30, DiskCap: int64(e.browserDiskGB()) << 30, Limit: e.browserLimit(machineID)}, nil
}

func shapeIDs() string {
	var ids []string
	for _, s := range BrowserShapes {
		ids = append(ids, s.ID)
	}
	return strings.Join(ids, ", ")
}

// StartOpts is the options as the manager takes them.
func (o BrowserOpts) StartOpts(fresh bool) chatweb.StartOpts {
	return chatweb.StartOpts{Width: o.Width, Height: o.Height, WebGL: o.WebGL, MemCap: o.MemCap, DiskCap: o.DiskCap, Limit: o.Limit, Fresh: fresh}
}

// Check bounds options a machine was sent.
func (o BrowserOpts) Check() error {
	if s, ok := browserShape(o.Shape); !ok || o.Shape == "" {
		return errors.New("unknown shape")
	} else if o.Width != s.Width || o.Height != s.Height {
		return errors.New("not the shape's size")
	}
	if o.MemCap < 0 || o.MemCap > MaxBrowserMemGB<<30 || o.DiskCap < 0 || o.DiskCap > MaxBrowserDiskGB<<30 || o.Limit < 0 || o.Limit > 64 {
		return errors.New("caps out of range")
	}
	return nil
}

// ---------- this server's own browsers ----------

func (e *Engine) startBrowsers() {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("browsers: %v", err)
		return
	}
	cfg := chatweb.Config{
		Dir: filepath.Join(e.cfg.DataDir, "browser"), Program: exe, Machine: e.localMachineName(),
		IdleAfter: browserWatchedIdle, Build: chatweb.DockerBuild,
		Egress: e.browserEgress,
		Changed: func(s chatweb.Status) {
			e.resourceChanged(store.LocalMachine, e.browserResource(store.LocalMachine, e.localMachineName(), s))
		},
		Gone:      func(t string) { e.resourceGone(store.LocalMachine, ResourceID(t, KindBrowser)) },
		Note:      e.browserNote,
		LazyStart: e.browserLazyStart,
		Refused:   e.browserRefused,
	}
	if os.Geteuid() == 0 {
		cfg.User, cfg.Group = ChatUserName, ChatUserName
	}
	if e.webs, err = chatweb.New(cfg); err != nil {
		log.Printf("browsers: %v", err)
	}
}

// browserEgress is a browser's way out on this server: its chat's policy as it is at each
// request, each refusal to the manager's coalescing (chatweb.Manager.Refusals), which tells
// browserRefused.
func (e *Engine) browserEgress(threadID string) http.Handler {
	report := func(string, string) {}
	if e.webs != nil {
		report = e.webs.Refusals(threadID)
	}
	return NewEgressProxy(func() (NetPolicy, error) {
		t, err := e.st.Thread(threadID)
		if err != nil {
			return NetPolicy{}, err
		}
		p, err := e.st.Project(t.ProjectID)
		if err != nil {
			return NetPolicy{}, err
		}
		return e.policyFor(t, p), nil
	}, report)
}

// browserRefused tells a chat what its browser's network refused, coalesced by the manager
// (plan §4.6): a host as egress_blocked via "browser", askable only when it was the agent's
// own navigation; more hosts past the minute's cap as one transcript line.
func (e *Engine) browserRefused(threadID string, r chatweb.Refusal) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return
	}
	if r.More > 0 {
		e.Emit(t.ProjectID, t.ID, "resource_note", map[string]string{"kind": KindBrowser, "text": clip(r.Text(), 500)}, false)
		return
	}
	// (a machine's word too: a host name or an address, nothing else)
	host, reason := chatweb.NormHost(r.Host), clip(r.Reason, 500)
	if host == "" {
		return
	}
	if r.Askable && strings.Contains(reason, netAllowlistWord) {
		e.recordNetBlock(t.ID, host)
	}
	e.Emit(t.ProjectID, t.ID, "egress_blocked", map[string]string{"host": host, "reason": reason, "via": "browser"}, false)
}

// browserNote is a system line about a chat's browser in its transcript (stored); a failure
// reaches the agent with its next tool result too.
func (e *Engine) browserNote(thread, text string) {
	t, err := e.st.Thread(thread)
	if err != nil {
		return
	}
	e.Emit(t.ProjectID, t.ID, "resource_note", map[string]string{"kind": KindBrowser, "text": clip(text, 500)}, false)
	if text == chatweb.RestartedNote { // (its agent's DevTools connections ran through the restarted process)
		e.tellAgent(t.ID, browserRestartedNoteText)
		return
	}
	if why, ok := strings.CutPrefix(text, chatweb.FailedNote); ok {
		e.tellAgent(t.ID, "[Switchboard] Your browser failed: "+clip(why, 300)+". Its profile is kept: it starts again with your next request to 127.0.0.1:9222 (or switchboard_browser_start).")
	}
}

// browserRestartedNoteText is what an agent whose browser kept running through a restart of
// Switchboard is told, once: its DevTools connections were closed, its tabs weren't.
const browserRestartedNoteText = "[Switchboard] Switchboard restarted: your browser kept running with its tabs, but your connections to " +
	"127.0.0.1:9222 (Playwright, Puppeteer, CDP) were closed. Connect again (Playwright: chromium.connectOverCDP(\"http://127.0.0.1:9222\"), " +
	"then browser.contexts()[0].pages() has the tabs) and carry on."

// browserDownloadNoteText is what an agent is told the first time its chat asks for a
// browser's download (plan §12.6: not a block; the image has no browser for agents).
const browserDownloadNoteText = "[Switchboard] A browser download started in this chat. Don't install a browser: this chat has its own, " +
	"at 127.0.0.1:9222 (Playwright: chromium.connectOverCDP(\"http://127.0.0.1:9222\"); Puppeteer: puppeteer.connect({browserURL: \"http://127.0.0.1:9222\"}); " +
	"the browser skill has more). Set PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1 where a tool downloads one by itself. A project that needs Firefox or WebKit installs them in its bootstrap script."

// browserDownloadNote tells a chat's agent, once, that it has a browser of its own (a chat
// without one isn't told: it has nothing to point at).
func (e *Engine) browserDownloadNote(thread string) {
	t, err := e.st.Thread(thread)
	if err != nil || !e.webProof(t) {
		return
	}
	if _, told := e.browserDownloadTold.LoadOrStore(thread, true); told {
		return
	}
	e.tellAgent(thread, browserDownloadNoteText)
}

// browserLazyStart is the options a debugging request on this server starts a chat's
// browser with, or why it may not start.
func (e *Engine) browserLazyStart(ctx context.Context, thread string) (chatweb.StartOpts, error) {
	t, err := e.st.Thread(thread)
	if err != nil {
		return chatweb.StartOpts{}, err
	}
	if !e.browserFor(t) {
		return chatweb.StartOpts{}, errors.New("this project's browser is off")
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return chatweb.StartOpts{}, err
	}
	o, err := e.browserOpts(p, store.LocalMachine, "")
	if err != nil {
		return chatweb.StartOpts{}, err
	}
	return o.StartOpts(false), nil
}

func (e *Engine) localBrowserCapability() *BrowserCapability {
	if e.webs == nil {
		return &BrowserCapability{Tier: TierNoBrowser, Reason: "the browser couldn't start on this server", Docs: browserDocs}
	}
	return BrowserCapabilityOf(e.webs.Capability(), os.Geteuid() == 0)
}

// BrowserCapabilityOf is a manager's capability as machines report it (root: its agent runs
// as root, so Set up can load the AppArmor profile).
func BrowserCapabilityOf(c chatweb.Capability, root bool) *BrowserCapability {
	out := &BrowserCapability{Tier: TierBrowser, Chrome: chatweb.Pins().Chrome.Version, Control: true}
	if !c.Runs {
		out.Tier, out.Reason, out.Docs, out.Control = TierNoBrowser, c.Reason, browserDocs, false
		if c.Fix == chatweb.FixAppArmor && root {
			out.Fix = chatweb.FixAppArmor
		}
	}
	return out
}

// tidyBrowserCapability bounds what a machine reports.
func tidyBrowserCapability(b BrowserCapability) *BrowserCapability {
	if b.Tier != TierBrowser {
		b.Tier = TierNoBrowser
	}
	b.Reason = clip(b.Reason, 400)
	if b.Fix != chatweb.FixAppArmor {
		b.Fix = ""
	}
	b.Docs = ""
	if b.Tier == TierNoBrowser {
		b.Docs = browserDocs
	}
	if !chromeVersionOK(b.Chrome) {
		b.Chrome = ""
	}
	b.Limit = 0 // (the limit is this server's setting)
	b.Control = b.Control && b.Tier == TierBrowser
	return &b
}

func chromeVersionOK(v string) bool {
	if v == "" || len(v) > 24 {
		return false
	}
	for _, c := range v {
		if (c < '0' || c > '9') && c != '.' {
			return false
		}
	}
	return true
}

// browserCapabilityChanged records a machine's browser capability; a lost one the user can fix
// makes an inbox notice, a regained one takes it back.
func (e *Engine) browserCapabilityChanged(machineID string, c *BrowserCapability) {
	if c == nil {
		return
	}
	e.res.mu.Lock()
	mr := e.res.get(machineID)
	prev := mr.cap.Browser
	mr.cap.Browser = c
	e.res.mu.Unlock()
	if c.Tier == TierBrowser {
		e.clearResourceNotices(machineID, KindBrowser, "capability")
		return
	}
	if c.Fix != "" && (prev == nil || prev.Reason != c.Reason) && e.anyBrowserProject(machineID) {
		e.resourceNotice(machineID, KindBrowser, "capability", "Agents' browser can't run on "+cmp.Or(e.machineName(machineID), machineID), c.Reason)
	}
}

// anyBrowserProject: a project with the browser on may run chats on the machine.
func (e *Engine) anyBrowserProject(machineID string) bool {
	ps, _ := e.st.Projects()
	m, err := e.st.Machine(machineID)
	if err != nil {
		return false
	}
	for i := range ps {
		if browserOn(&ps[i]) && hasLabels(m.Labels, ps[i].MachineLabels) {
			return true
		}
	}
	return false
}

// browserCapabilityFor is a machine's browser capability as the apps see it.
func (e *Engine) browserCapabilityFor(machineID string) *BrowserCapability {
	var c *BrowserCapability
	if machineID == store.LocalMachine {
		c = e.localBrowserCapability()
	} else {
		e.res.mu.Lock()
		if mr := e.res.m[machineID]; mr != nil && mr.cap.Browser != nil {
			x := *mr.cap.Browser
			c = &x
		}
		e.res.mu.Unlock()
		if c == nil {
			c = &BrowserCapability{Tier: TierNoBrowser, Reason: "this machine hasn't said whether it can run a browser: it is offline, or runs an older Switchboard (update it)", Docs: browserDocs}
		}
	}
	c.Limit = e.browserLimit(machineID)
	return c
}

// browserRuns: the machine can run browsers.
func (e *Engine) browserRuns(machineID string) bool {
	c := e.browserCapabilityFor(machineID)
	return c != nil && c.Tier == TierBrowser
}

// browserKnownNone: the machine has said it can't run browsers. One that hasn't reported yet
// (just connected, this server just started) isn't counted out: placement goes on as it
// would without the browser until it has.
func (e *Engine) browserKnownNone(machineID string) bool {
	if machineID == store.LocalMachine {
		return !e.browserRuns(machineID)
	}
	e.res.mu.Lock()
	defer e.res.mu.Unlock()
	mr := e.res.m[machineID]
	return mr != nil && mr.cap.Browser != nil && mr.cap.Browser.Tier != TierBrowser
}

// browserResource is a browser's status as a resource, with this server's own view (who
// watches, its idle rule).
func (e *Engine) browserResource(machineID, machineName string, s chatweb.Status) Resource {
	r := BrowserResource(machineID, machineName, s)
	r.Browser.Viewers = e.viewersOf(s.Thread, KindBrowser)
	r.Browser.Control = e.browserControlOf(s.Thread)
	e.browserStops(&r)
	return r
}

// BrowserResource is a browser's status as a resource (machines report them so).
func BrowserResource(machineID, machineName string, s chatweb.Status) Resource {
	r := Resource{ID: ResourceID(s.Thread, KindBrowser), Kind: KindBrowser, ThreadID: s.Thread, ProjectID: s.Project,
		MachineID: machineID, Machine: machineName, State: s.State, Reason: s.Reason, By: s.By,
		StartedAt: ms(s.StartedAt), LastUsedAt: ms(s.LastUsed), StoppedAt: ms(s.StoppedAt), CPUs: 2,
		Disk: ResDisk{Own: s.DiskOwn, SharedID: "browser-root"},
		Browser: &BrowserDetail{Chrome: cmp.Or(s.Version, chatweb.Pins().Chrome.Version), Shape: shapeOf(s.Width, s.Height),
			Width: s.Width, Height: s.Height, Held: s.Held, WebGL: s.WebGL, StartMs: s.StartMs}}
	if r.By == chatweb.ByDisk { // (the disk cap: a failure, its reason says which)
		r.By = ByError
	}
	if s.Progress != nil {
		r.Progress = &ResProgress{Step: s.Progress.Step, Text: s.Progress.Text, Done: s.Progress.Done, Total: s.Progress.Total, Unit: s.Progress.Unit}
	}
	if s.State == ResRunning || s.State == ResStarting || s.State == ResStopping {
		r.Memory = &ResMemory{Used: s.MemUsed, Limit: s.MemLimit}
		r.Stops = &ResStops{Rule: "idle", AfterS: int(s.IdleAfter.Seconds()), At: ms(s.IdleAt),
			Text: fmt.Sprintf("after %d min without use, or with its chat", int(s.IdleAfter.Minutes()))}
	}
	if r.State == ResStopped || r.State == ResFailed {
		r.CPUs = 0
	}
	return r
}

// browserStops is a running browser's idle rule as this server applies it (the quiet rule
// while its chat isn't working, 20 minutes during a turn, 30 while watched: browserIdleFor).
func (e *Engine) browserStops(r *Resource) {
	if r.Stops == nil {
		return
	}
	quiet := e.browserQuietMin()
	after := browserTurnIdle
	if t, err := e.st.Thread(r.ThreadID); err == nil {
		// (the turn from the chat's stored status: this runs in the manager's Changed, where
		// the runtime's lock mustn't be taken)
		after, _ = e.browserIdleFor(t, r, e.boxStatusRunning(t))
	}
	r.Stops.AfterS = int(after.Seconds())
	if r.LastUsedAt > 0 {
		r.Stops.At = time.UnixMilli(r.LastUsedAt).Add(after).UnixMilli()
	}
	r.Stops.Text = fmt.Sprintf("after %d min without use during a turn, or with its chat", int(browserTurnIdle.Minutes()))
	if quiet > 0 {
		r.Stops.Text = fmt.Sprintf("after %d min without use while its chat isn't working (%d min during a turn, up to %d while watched), or with its chat",
			quiet, int(browserTurnIdle.Minutes()), int(browserWatchedIdle.Minutes()))
	}
}

// The idle rule's cases (browserIdleFor).
const (
	idleWatched = iota // someone watches it
	idleTurn           // its chat is working (or the quiet rule is off)
	idleQuiet          // its chat isn't working: the quiet rule
)

// browserIdleFor is how long a running browser may go without the agent's use now, and
// which case that is: 30 minutes while someone watches it (D8), 20 during a turn (inTurn),
// else the quiet rule's minutes (0: the turn's 20).
func (e *Engine) browserIdleFor(t *store.Thread, r *Resource, inTurn bool) (time.Duration, int) {
	switch {
	case r.Browser != nil && r.Browser.Viewers > 0 || e.viewersOf(t.ID, KindBrowser) > 0:
		return browserWatchedIdle, idleWatched
	case inTurn:
		return browserTurnIdle, idleTurn
	}
	if q := e.browserQuietMin(); q > 0 {
		return time.Duration(q) * time.Minute, idleQuiet
	}
	return browserTurnIdle, idleTurn
}

// BrowserShared is a browser manager's machine-wide item: its root (none while not built nor
// building).
func BrowserShared(m *chatweb.Manager, machineID, machineName string) []SharedItem {
	running := 0
	for _, s := range m.List() {
		if s.State == ResRunning || s.State == ResStarting {
			running++
		}
	}
	it := SharedItem{ID: "browser-root", Kind: "browser-root", MachineID: machineID, Machine: machineName, UsedBy: running, Chrome: chatweb.Pins().Chrome.Version}
	switch p := m.Preparing(); {
	case p != nil:
		it.State, it.Progress = "preparing", &ResProgress{Step: p.Step, Text: p.Text, Done: p.Done, Total: p.Total, Unit: p.Unit}
	case m.RootReady():
		it.State, it.Disk = "ready", m.RootSize()
	default:
		return nil
	}
	return []SharedItem{it}
}

// ---------- the agent's tools ----------

var browserTools = []ToolDef{
	{"browser_start", "Start your browser (or answer at once when it runs): a Chrome of your own, headless and sandboxed, beside your container. " +
		"You rarely need this: your first DevTools request to 127.0.0.1:9222 starts it with the project's options. Use it for another shape, a fresh profile, " +
		"or after the user stopped it. Load the skill \"browser\" first (switchboard_skill browser): it has the recipes (Playwright's connectOverCDP, Puppeteer's connect). " +
		"Its profile (sign-ins, site data) is kept when it stops (fresh: start from an empty one; a running browser is stopped and started again for it).",
		obj(map[string]any{
			"shape": map[string]any{"type": "string", "enum": shapeIDList(), "description": "Optional: its pages' viewport (the project's by default): desktop 1280x800, laptop 1440x900, tablet 820x1180. A phone: set it per page (Emulation.setDeviceMetricsOverride, Playwright's devices)"},
			"fresh": map[string]any{"type": "boolean", "description": "Optional: start from an empty profile: its sign-ins, site data, downloads and uploads go (a running browser restarts)"}})},
	{"browser_status", "Your browser's state (running, stopped, preparing…), its Chrome version, its viewport, what stops it, and whether the user stopped it.", obj(map[string]any{})},
	{"browser_stop", "Stop your browser. Its profile is kept for the next start (wipe: freed too, with its downloads and uploads). It also stops by itself when unused.",
		obj(map[string]any{"wipe": map[string]any{"type": "boolean", "description": "Optional: also free its profile, downloads and uploads"}})},
}

func shapeIDList() []string {
	var out []string
	for _, s := range BrowserShapes {
		out = append(out, s.ID)
	}
	return out
}

func init() { allTools = append(allTools, browserTools...) }

// BrowserRequest is a browser tool's call as a machine gets it (the "browser" command).
type BrowserRequest struct {
	ThreadID  string      `json:"thread_id"`
	ProjectID string      `json:"project_id"`
	Action    string      `json:"action"` // start | status | stop
	Opts      BrowserOpts `json:"opts"`
	Fresh     bool        `json:"fresh,omitempty"`
	Wipe      bool        `json:"wipe,omitempty"`
	// AsRuns: the start named no shape, so a browser that runs is answered as it is, whatever
	// its shape (Opts' shape is the project's, for a browser that has to start)
	AsRuns bool `json:"as_runs,omitempty"`
	// Holders names the chats a refusal at the limit names (their titles)
	Holders map[string]string `json:"holders,omitempty"`
}

// BrowserAnswer is what a browser tool answers. Fixed words and numbers only: nothing a page
// wrote (its title, its address) reaches the agent this way (plan §3.4).
type BrowserAnswer struct {
	State    string  `json:"state"`
	Endpoint string  `json:"endpoint,omitempty"`
	Chrome   string  `json:"chrome,omitempty"`
	Shape    string  `json:"shape,omitempty"`
	Width    int     `json:"width,omitempty"`
	Height   int     `json:"height,omitempty"`
	StartS   float64 `json:"start_s,omitempty"`
	Reason   string  `json:"reason,omitempty"`
	Stops    string  `json:"stops,omitempty"`
	Uptime   string  `json:"uptime,omitempty"`
	Held     bool    `json:"stopped_by_user,omitempty"`
	Files    string  `json:"files,omitempty"`
	Note     string  `json:"note,omitempty"`
	Error    string  `json:"error,omitempty"`
	Progress string  `json:"progress,omitempty"`
	// Control: "user" while a viewer is in control (its input and navigation are refused)
	Control string `json:"control,omitempty"`
}

// browserStartWait: a start answers within this (a machine's first preparation builds the
// root: longer; the agent is told to call again).
const browserStartWait = 4 * time.Minute

// browserEndpoint is where the agent reaches its browser.
const browserEndpoint = "http://127.0.0.1:9222"

// RunBrowserRequest runs a browser tool's call on a browser manager (this server's, or a
// machine's for its "browser" command).
func RunBrowserRequest(ctx context.Context, m *chatweb.Manager, req BrowserRequest) BrowserAnswer {
	switch req.Action {
	case "start":
		sctx, cancel := context.WithTimeout(ctx, browserStartWait)
		defer cancel()
		o := req.Opts.StartOpts(req.Fresh)
		if cur, ok := m.Get(req.ThreadID); ok && cur.State == chatweb.Running {
			if req.AsRuns {
				o.Width, o.Height = cur.Width, cur.Height
			}
			if req.Fresh { // (plan §3.1: fresh on a running browser stops it, empties its profile and starts it again)
				if err := m.Stop(sctx, req.ThreadID, ByAgent); err != nil {
					return BrowserAnswer{State: "failed", Error: err.Error()}
				}
			}
		}
		s, err := m.Start(sctx, req.ThreadID, req.ProjectID, o)
		var lim chatweb.ErrLimit
		switch {
		case err == nil:
			return browserAnswer(s)
		case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
			a := BrowserAnswer{State: "preparing", Note: "Still preparing it (a first time on this machine builds the browser once: minutes). Call switchboard_browser_start again: it waits for it."}
			if p := m.Preparing(); p != nil {
				a.Progress = progressText(p.Text, p.Done, p.Total, p.Unit)
			}
			return a
		case errors.As(err, &lim):
			var names []string
			for _, t := range strings.Split(lim.Holders, ", ") {
				names = append(names, cmp.Or(req.Holders[t], t))
			}
			return BrowserAnswer{State: "failed", Error: fmt.Sprintf("%s runs as many browsers as it may (%s)", lim.Machine, strings.Join(names, ", ")) + limitAgentAdvice}
		case errors.Is(err, chatweb.ErrOther):
			return BrowserAnswer{State: "failed", Error: "your browser runs with another shape: stop it first (switchboard_browser_stop), then start it with this one"}
		}
		return BrowserAnswer{State: "failed", Error: err.Error()}
	case "status":
		s, ok := m.Get(req.ThreadID)
		if !ok {
			s = chatweb.Status{State: chatweb.Stopped}
		}
		return browserAnswer(s)
	case "stop":
		if err := m.Stop(ctx, req.ThreadID, ByAgent); err != nil {
			return BrowserAnswer{State: "failed", Error: err.Error()}
		}
		a := BrowserAnswer{State: "stopped", Note: "Stopped; its profile is kept. Your next request to 127.0.0.1:9222 starts it again."}
		if req.Wipe {
			if err := m.Free(req.ThreadID); err != nil {
				return BrowserAnswer{State: "stopped", Error: err.Error()}
			}
			a.Note = "Stopped and wiped: the next start has an empty profile, and /sb/browser is empty."
		}
		return a
	}
	return BrowserAnswer{Error: "unknown action " + req.Action}
}

func browserAnswer(s chatweb.Status) BrowserAnswer {
	a := BrowserAnswer{State: s.State, Reason: s.Reason, Held: s.Held && s.State != chatweb.Running, Chrome: cmp.Or(s.Version, chatweb.Pins().Chrome.Version)}
	if s.Width > 0 {
		a.Shape, a.Width, a.Height = shapeOf(s.Width, s.Height), s.Width, s.Height
	}
	switch s.State {
	case chatweb.Running:
		a.Endpoint, a.Files = browserEndpoint, "/sb/browser/downloads (its downloads), /sb/browser/uploads (files to upload)"
		a.StartS = float64(s.StartMs/100) / 10
		a.Uptime = time.Since(s.StartedAt).Round(time.Second).String()
		a.Stops = "after some minutes without use (fewer while you aren't working), or with your chat; it starts again with your next request"
		a.Note = "Connect over CDP at " + browserEndpoint + " (Playwright: chromium.connectOverCDP; Puppeteer: connect({browserURL})). Don't launch or install another browser."
	case chatweb.Failed:
		a.Note = "It failed (reason). Its profile is kept: your next request to 127.0.0.1:9222, or switchboard_browser_start, starts it again."
	case chatweb.Stopped:
		if a.Held {
			a.Note = "The user stopped it: requests to 127.0.0.1:9222 don't start it. Start it with switchboard_browser_start only if you still need it."
		} else {
			a.Note = "Not running: your next request to " + browserEndpoint + " starts it (about a second)."
		}
	}
	return a
}

// browserTool runs the agent's browser_start, browser_status and browser_stop.
func (e *Engine) browserTool(ctx context.Context, rt *threadRT, t *store.Thread, name string, raw json.RawMessage) (string, error) {
	host := e.resourceChat(t)
	if host == nil || !e.browserFor(t) {
		return "", errors.New(e.noBrowserWhy(t))
	}
	var args struct {
		Shape string `json:"shape"`
		Fresh bool   `json:"fresh"`
		Wipe  bool   `json:"wipe"`
	}
	if len(raw) > 0 && string(raw) != "null" { // (the user's Start has none)
		// (an option it can't read is refused, not dropped: a start taken for fresh, a stop for a wipe)
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("arguments: shape is one of %s, fresh and wipe are true or false", shapeIDs())
		}
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return "", err
	}
	machine := store.LocalMachine
	if rt != nil && rt.machine != "" {
		machine = rt.machine
	}
	if isConsult(t) && (args.Fresh || args.Wipe) {
		return "", errSharedData
	}
	cur, err := e.resourceOf(host.ID, KindBrowser)
	live := err == nil && resLive(cur)
	req := BrowserRequest{ThreadID: host.ID, ProjectID: t.ProjectID, Action: strings.TrimPrefix(name, "browser_"), Fresh: args.Fresh, Wipe: args.Wipe,
		AsRuns: args.Shape == ""}
	if req.Opts, err = e.browserOpts(p, machine, args.Shape); err != nil {
		return "", err
	}
	if req.Action == "start" {
		if c := e.browserCapabilityFor(machine); c.Tier != TierBrowser {
			return "", fmt.Errorf("no browser on %s: %s. Tell the user (graphics, motion videos and HTML to PDF still work)", cmp.Or(e.machineName(machine), "this machine"), cmp.Or(c.Reason, "it can't run one"))
		}
		req.Holders = map[string]string{}
		for _, r := range e.resourcesOf(func(r Resource) bool {
			return r.MachineID == machine && r.Kind == KindBrowser && r.State != ResStopped && r.State != ResFailed
		}) {
			// (a title is its chat's words: the agent hears those of its own project's chats only)
			if th, err := e.st.Thread(r.ThreadID); err == nil && th.ProjectID == t.ProjectID {
				req.Holders[r.ThreadID] = cmp.Or(th.Title, th.ID)
			} else {
				req.Holders[r.ThreadID] = "a chat of another project"
			}
		}
	}
	var a BrowserAnswer
	if machine == store.LocalMachine {
		if e.webs == nil {
			return "", errors.New("the browser couldn't start on this server")
		}
		a = RunBrowserRequest(ctx, e.webs, req)
	} else {
		if !e.machineReady(ctx, machine) {
			return "", fmt.Errorf("%s is offline: %s. Try again when it's back", cmp.Or(e.machineName(machine), "the chat's machine"), strings.TrimPrefix(e.offlineWhy(machine), "the machine is offline: "))
		}
		cctx, cancel := context.WithTimeout(ctx, browserStartWait+30*time.Second)
		defer cancel()
		b, err := e.commandData(cctx, machine, "browser", req)
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(b, &a); err != nil {
			return "", fmt.Errorf("the machine's answer: %w", err)
		}
	}
	if a.Error == "" {
		switch {
		case req.Action == "start" && isConsult(t) && live && a.State == chatweb.Running:
			a.Note += sharedReuseNote
		case req.Action == "status" && isConsult(t) && a.State == chatweb.Running:
			a.Note += sharedStatusNote
		case req.Action == "stop" && live:
			e.sharedStopped(host, t, KindBrowser, req.Wipe, false)
		case req.Action == "start" && req.Fresh && live:
			e.sharedStopped(host, t, KindBrowser, true, true)
		}
	}
	if a.Error == "" && e.browserHeld(host.ID) {
		a.Control = "user"
		a.Note = strings.TrimSpace(a.Note + " The user is in control of it: don't click, type or navigate in it until they hand it back; reading the page and screenshots still work.")
	}
	if a.Error != "" {
		if a.State == "failed" && req.Action == "start" {
			e.browserRefusedAtLimit(machine, a.Error)
		}
		return "", errors.New(a.Error)
	}
	out, _ := json.Marshal(a)
	return string(out), nil
}

// limitRefusedMu guards the refusals at a machine's limit counted (deviceRefused,
// browserRefusedAtLimit).
var limitRefusedMu sync.Mutex

// browserRefusedAtLimit: a start refused at the machine's limit three times in an hour makes
// a notice (the user may raise the limit or stop one).
func (e *Engine) browserRefusedAtLimit(machineID, why string) {
	if !strings.Contains(why, "as many browsers as it may") {
		return
	}
	key := "weblimit:" + machineID
	now := time.Now()
	limitRefusedMu.Lock()
	defer limitRefusedMu.Unlock()
	v, _ := e.prepFails.LoadOrStore(key, &[]time.Time{})
	ts := v.(*[]time.Time)
	kept := (*ts)[:0]
	for _, t := range *ts {
		if now.Sub(t) < time.Hour {
			kept = append(kept, t)
		}
	}
	*ts = append(kept, now)
	if len(*ts) >= 3 {
		*ts = (*ts)[:0]
		e.resourceNotice(machineID, KindBrowser, "limit", "Agents wait for a browser on "+cmp.Or(e.machineName(machineID), machineID),
			why+". Raise the machine's limit (Settings → Machines) or stop a browser.")
	}
}

// browserPreamble is the agent's line about its browser ("" when it has none).
func (e *Engine) browserPreamble(p *store.Project, t *store.Thread) string {
	host := e.resourceChat(t)
	if !browserOn(p) || host == nil {
		return ""
	}
	if v, ok := e.browserChats.Load(host.ID); ok && !v.(bool) {
		return ""
	}
	if machine := cmp.Or(host.MachineID, store.LocalMachine); !e.browserRuns(machine) {
		return "- Browser: none on this machine (" + clip(e.browserCapabilityFor(machine).Reason, 200) + "). Never install or download a browser: " +
			"if a task needs one, tell the user. Graphics, motion videos and HTML to PDF still work.\n"
	}
	return "- Browser: a Chrome of your own (headless, sandboxed, beside your container) answers the DevTools protocol at " +
		"`127.0.0.1:9222`: connect to it (Playwright `chromium.connectOverCDP(\"http://127.0.0.1:9222\")`, Puppeteer " +
		"`puppeteer.connect({browserURL: \"http://127.0.0.1:9222\"})`; see the browser skill). Your first request starts it. " +
		"Never install or download a browser, and don't run Switchboard's own renderer from the image (it is for graphics and videos only). " +
		"It reaches the network only as you do, and your own servers at `localhost` (or `*.localhost` names). " +
		"Its downloads land in `/sb/browser/downloads`; put files to upload in `/sb/browser/uploads`.\n"
}

// noBrowserWhy says why a chat has no browser.
func (e *Engine) noBrowserWhy(t *store.Thread) string {
	if p, err := e.st.Project(t.ProjectID); err == nil && !browserOn(p) {
		return "this project's browser is off (the user turns it on in Project settings → Docker & devices)"
	}
	if e.resourceChat(t) == nil {
		return "this chat has no browser (it has no shell)"
	}
	return "this chat has no browser yet: the browser was turned on after its container started (it gets one when its container next starts)"
}

// ---------- the project's switch ----------

// browserOffNote is what an agent whose browser ran is told when its project turns it off.
const browserOffNote = "[Switchboard] The browser was turned off for this project: your browser was stopped (its profile is kept) and 127.0.0.1:9222 and the browser tools are gone from this chat."

// browserStoppedNote is what an agent is told when the user stops its browser.
const browserStoppedNote = "[Switchboard] The user stopped your browser (its profile is kept). Requests to 127.0.0.1:9222 no longer start it: start it again with switchboard_browser_start only if you still need it."

// BrowserSwitched follows a project's browser switch (its own, or the server's default it
// follows). Off: its chats' sockets go and their browsers stop (profiles kept until the chats
// are done; by the user, for chatweb.SwitchedOffReason), the tools and the prompt line go at
// the next turn. On: each chat gets it at its container's next start.
func (e *Engine) BrowserSwitched(p *store.Project) {
	if browserOn(p) {
		e.browserOffDone.Range(func(k, v any) bool { // (a later switch-off starts over)
			if v.(string) == p.ID {
				e.browserOffDone.Delete(k)
			}
			return true
		})
		e.ReloadAgents(func(t *store.Thread) bool { return t.ProjectID == p.ID })
		return
	}
	e.browserSwitching.Store(p.ID, true)
	e.goBG(func() {
		defer e.browserSwitching.Delete(p.ID)
		ctx, cancel := context.WithTimeout(e.bgCtx, 2*time.Minute)
		defer cancel()
		e.mu.Lock()
		live := map[string]string{}
		for id, rt := range e.rts {
			live[id] = rt.machine
		}
		e.mu.Unlock()
		off := e.newSwitchedOff(p.ID, KindBrowser)
		for id, machine := range live {
			t, err := e.st.Thread(id)
			if err != nil || t.ProjectID != p.ID {
				continue
			}
			e.browserChats.Store(id, false)
			if machine == store.LocalMachine {
				if e.webs != nil {
					e.webs.DetachWhy(ctx, id, ByUser, chatweb.SwitchedOffReason)
					off.detached.Store(id, true)
				}
			} else if err := e.command(ctx, machine, "resource", map[string]string{"thread_id": id, "kind": KindBrowser, "action": "detach", "why": chatweb.WhySwitchedOff}); err != nil {
				log.Printf("chat %s: turning its browser off: %v", id, err)
			} else {
				off.detached.Store(id, true)
			}
		}
		if _, err := e.stopAll(ctx, p.ID, "", KindBrowser, browserOffNote, chatweb.WhySwitchedOff, off.tell); err != nil {
			log.Printf("project %s: stopping its browsers: %v", p.ID, err)
		}
		e.finishSwitchedOff(off, browserOffNote)
		for id := range off.had {
			_, told := off.told.Load(id)
			_, detached := off.detached.Load(id)
			if told || detached {
				e.browserOffDone.Store(id, p.ID)
			}
		}
		e.ReloadAgents(func(t *store.Thread) bool { return t.ProjectID == p.ID })
	})
}

// browserStillOff: a machine reports a running browser for a chat whose project has the
// browser off (the machine was away when the switch went off). It is detached now, as the
// switch-off does it, and its agent told once.
func (e *Engine) browserStillOff(machineID string, r Resource) {
	if r.Kind != KindBrowser || r.State == ResStopped || r.State == ResFailed {
		return
	}
	t, err := e.st.Thread(r.ThreadID)
	if err != nil {
		return
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil || browserOn(p) {
		return
	}
	if _, busy := e.browserSwitching.Load(p.ID); busy {
		return
	}
	if _, done := e.browserOffDone.LoadOrStore(r.ThreadID, p.ID); done {
		return
	}
	e.browserChats.Store(r.ThreadID, false)
	e.goBG(func() {
		ctx, cancel := context.WithTimeout(e.bgCtx, time.Minute)
		defer cancel()
		if err := e.command(ctx, machineID, "resource", map[string]string{"thread_id": r.ThreadID, "kind": KindBrowser, "action": "detach", "why": chatweb.WhySwitchedOff}); err != nil {
			e.browserOffDone.Delete(r.ThreadID)
			log.Printf("chat %s: its browser, still running after the switch-off: %v", r.ThreadID, err)
			return
		}
		e.tellAgent(r.ThreadID, browserOffNote)
	})
}

// ---------- start, prepare, set up, remove ----------

// StartBrowser is the user's start of a chat's browser (POST …/resources/browser/start): it
// ends the hold of the user's own Stop, as the agent's start does.
func (e *Engine) StartBrowser(ctx context.Context, thread string) error {
	t, err := e.st.Thread(thread)
	if err != nil {
		return err
	}
	if !e.browserFor(t) {
		return resErr{e.noBrowserWhy(t), store.ErrConflict}
	}
	rt := e.liveRuntime(t.ID)
	if rt == nil {
		return resErr{"the chat isn't running: its browser starts with its agent", store.ErrConflict}
	}
	// (the tool's refusals are worded for the agent: the user's are said to the user)
	machine := cmp.Or(rt.machine, store.LocalMachine)
	if c := e.browserCapabilityFor(machine); c.Tier != TierBrowser {
		return fmt.Errorf("%s can't run a browser: %s", cmp.Or(e.machineName(machine), "the chat's machine"), cmp.Or(c.Reason, "it can't run one"))
	}
	_, err = e.browserTool(ctx, rt, t, "browser_start", nil)
	if err != nil {
		if why, ok := strings.CutSuffix(err.Error(), limitAgentAdvice); ok {
			return errors.New(why + ": stop one of them, or raise the machine's limit (Settings → Machines)")
		}
	}
	return err
}

// limitAgentAdvice ends a start's refusal at the machine's limit, as the agent hears it.
const limitAgentAdvice = ": stop yours elsewhere, or ask the user to raise the machine's limit"

// prepareBrowserOn starts building the browser's root on one machine (a no-op where it's
// ready or under way).
func (e *Engine) prepareBrowserOn(machineID string) error {
	if machineID != store.LocalMachine {
		return e.post(machineID, "resource", map[string]string{"kind": KindBrowser, "action": "prepare"})
	}
	if e.webs == nil {
		return errors.New("the browser couldn't start on this server")
	}
	e.goBG(func() {
		ctx, cancel := context.WithTimeout(e.bgCtx, time.Hour)
		defer cancel()
		last := time.Time{}
		err := e.webs.Prepare(ctx, func(chatweb.Progress) {
			if time.Since(last) > 2*time.Second {
				last = time.Now()
				e.sharedChanged(store.LocalMachine)
			}
		})
		e.sharedChanged(store.LocalMachine)
		if err != nil {
			log.Printf("browsers: preparing: %v", err)
			e.browserPrepareFailed(store.LocalMachine, err)
		}
	})
	return nil
}

// browserPrepareFailed: three failed preparations in a row make a notice.
func (e *Engine) browserPrepareFailed(machineID string, err error) {
	key := "resfail:" + KindBrowser + ":" + machineID
	n, _ := e.prepFails.LoadOrStore(key, new(atomic.Int32)) // (this server's and a machine's at once: atomic)
	if n.(*atomic.Int32).Add(1)%3 == 0 {
		e.resourceNotice(machineID, KindBrowser, "prepare", "Agents' browser couldn't be prepared on "+cmp.Or(e.machineName(machineID), machineID), clip(err.Error(), 300))
	}
}

// prepareProjectBrowser is Prepare now for a project's browsers: the root on its machines that
// can run them (or those named).
func (e *Engine) prepareProjectBrowser(projectID string, machines []string) ([]string, error) {
	if _, err := e.st.Project(projectID); err != nil {
		return nil, err
	}
	started := []string{}
	for _, m := range e.projectMachines(projectID) {
		if len(machines) > 0 && !slices.Contains(machines, m.MachineID) {
			continue
		}
		if !m.Online || m.Capability.Browser == nil || m.Capability.Browser.Tier != TierBrowser {
			continue
		}
		if err := e.prepareBrowserOn(m.MachineID); err == nil {
			started = append(started, m.MachineID)
		}
	}
	return started, nil
}

// setupMachineBrowser is Set up again (and Check again) for the browser: a machine whose
// AppArmor needs Switchboard's profile gets it loaded first (fix apparmor: only where its
// agent is root), then it is probed and the root built.
func (e *Engine) setupMachineBrowser(machineID string) (Capability, error) {
	if _, err := e.st.Machine(machineID); err != nil {
		return Capability{}, err
	}
	if machineID == store.LocalMachine {
		if e.webs == nil {
			return e.capabilityOf(machineID), nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if c := e.localBrowserCapability(); c.Fix == chatweb.FixAppArmor {
			if err := chatweb.InstallAppArmor(ctx); err != nil {
				return e.capabilityOf(machineID), fmt.Errorf("loading the AppArmor profile: %w", err)
			}
		}
		c := BrowserCapabilityOf(e.webs.Recheck(), os.Geteuid() == 0)
		e.browserCapabilityChanged(machineID, c)
		if c.Tier == TierBrowser {
			_ = e.prepareBrowserOn(machineID)
		}
		return e.capabilityOf(machineID), nil
	}
	if !e.machineOnline(machineID) {
		return e.capabilityOf(machineID), errors.New("the machine is offline")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := e.command(ctx, machineID, "resource", map[string]string{"kind": KindBrowser, "action": "setup"}); err != nil {
		return e.capabilityOf(machineID), err
	}
	return e.capabilityOf(machineID), nil
}

// setupAheadBrowser builds the root on every machine that can run browsers (or those named).
func (e *Engine) setupAheadBrowser(machines []string) ([]string, error) {
	ms, _ := e.st.Machines()
	started := []string{}
	for _, m := range ms {
		if len(machines) > 0 && !slices.Contains(machines, m.ID) {
			continue
		}
		if m.ID != store.LocalMachine && !e.machineOnline(m.ID) || !e.browserRuns(m.ID) {
			continue
		}
		if err := e.prepareBrowserOn(m.ID); err == nil {
			started = append(started, m.ID)
		}
	}
	return started, nil
}

// removeBrowserShared removes a machine's browser root (refused while a browser runs).
func (e *Engine) removeBrowserShared(machineID string) error {
	if _, err := e.st.Machine(machineID); err != nil {
		return err
	}
	if machineID == store.LocalMachine {
		if e.webs == nil {
			return nil
		}
		if err := e.webs.RemoveRoot(); errors.Is(err, chatweb.ErrRunning) {
			return ErrResourceRunning
		} else if err != nil {
			return err
		}
		e.Emit("", "", "resource_shared", SharedItem{ID: "browser-root", Kind: "browser-root", MachineID: machineID, Machine: e.localMachineName(), State: "removed"}, true)
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return e.command(ctx, machineID, "resource", map[string]string{"kind": KindBrowser, "action": "remove_root"})
}

// BrowserSetup is the browser card of GET /resources/setup.
type BrowserSetup struct {
	On           bool               `json:"on"`
	Chrome       string             `json:"chrome"`
	MemoryGB     int                `json:"memory_gb"`
	DiskGB       int                `json:"disk_gb"`
	IdleQuietMin int                `json:"idle_quiet_min"`
	Shapes       []BrowserShape     `json:"shapes"`
	Machines     []BrowserSetupLine `json:"machines"`
}

// BrowserSetupLine is a machine's row in the browser card.
type BrowserSetupLine struct {
	MachineID  string       `json:"machine_id"`
	Machine    string       `json:"machine"`
	Online     bool         `json:"online"`
	Capability Capability   `json:"capability"` // ({browser: {…}}, as everywhere)
	State      string       `json:"state"`      // ready | preparing | failed | missing | cant
	Bytes      int64        `json:"bytes"`
	Items      []SharedItem `json:"items"`
	Running    int          `json:"running"`
}

func (e *Engine) browserSetup() BrowserSetup {
	out := BrowserSetup{On: e.browserDefaultOn(), Chrome: chatweb.Pins().Chrome.Version, MemoryGB: e.browserMemGB(), DiskGB: e.browserDiskGB(),
		IdleQuietMin: e.browserQuietMin(), Shapes: BrowserShapes, Machines: []BrowserSetupLine{}}
	ms, _ := e.st.Machines()
	for _, m := range ms {
		c := e.browserCapabilityFor(m.ID)
		l := BrowserSetupLine{MachineID: m.ID, Machine: m.Name, Online: m.ID == store.LocalMachine || e.machineOnline(m.ID),
			Capability: Capability{Browser: c}, State: "cant", Items: []SharedItem{}}
		if c.Tier == TierBrowser {
			l.State = "missing"
			for _, s := range e.sharedOf(m.ID) {
				if s.Kind == "browser-root" {
					l.Items = append(l.Items, s)
					l.Bytes += s.Disk
					l.State = imageState(s.State)
				}
			}
		}
		for _, r := range e.resourcesOf(func(r Resource) bool { return r.MachineID == m.ID && r.Kind == KindBrowser }) {
			if r.State == ResRunning || r.State == ResStarting {
				l.Running++
			}
		}
		out.Machines = append(out.Machines, l)
	}
	slices.SortStableFunc(out.Machines, func(a, b BrowserSetupLine) int {
		return cmp.Compare(btoi(a.MachineID != store.LocalMachine), btoi(b.MachineID != store.LocalMachine))
	})
	return out
}

// ---------- the idle rule, the turn's end, the chat's stop ----------

// browserTurnEnded: a chat's turn ended. A browser still running is mentioned once per start,
// with the next turn's context (a note: it starts no turn of its own).
func (e *Engine) browserTurnEnded(t *store.Thread) {
	if !isConsult(t) { // (a consult's: its host hears it once it has ended, consultLeftRunning)
		e.remindBrowser(t.ID, "")
	}
}

// remindBrowser mentions a chat's running browser to it, once per start (why: what came
// before, "" its turn's end).
func (e *Engine) remindBrowser(thread, why string) {
	r, err := e.resourceOf(thread, KindBrowser)
	if err != nil || r.State != ResRunning {
		return
	}
	if v, ok := e.webReminded.Load(thread); ok && v.(int64) == r.StartedAt {
		return
	}
	e.webReminded.Store(thread, r.StartedAt)
	_ = e.st.PutMail(&store.Mail{ThreadID: thread, FromThread: "system", Kind: store.NoteMail,
		Body: browserRunningNote + why + ": stop it with switchboard_browser_stop if you're done with it (it stops by itself when unused, its profile kept)."})
}

// browserRunningNote starts the reminder (dropped when the browser stops before it's read).
const browserRunningNote = "[Switchboard] Your browser is still running"

// browserQuietIdle stops the running browsers that have gone without the agent's use for as
// long as browserIdleFor allows now (the launcher's own clock is the 30-minute bound).
func (e *Engine) browserQuietIdle(ctx context.Context, now time.Time) {
	for _, r := range e.resourcesOf(func(r Resource) bool { return r.Kind == KindBrowser && r.State == ResRunning && !r.Stale }) {
		t, err := e.st.Thread(r.ThreadID)
		if err != nil {
			continue
		}
		if e.browserHeld(t.ID) { // (a user in control: control's own 5 minutes bound it)
			continue
		}
		idle, rule := e.browserIdleFor(t, &r, e.boxInTurn(t.ID))
		since := time.UnixMilli(max(r.LastUsedAt, r.StartedAt))
		if v, ok := e.devTurnEnded.Load(t.ID); ok && v.(time.Time).After(since) && rule == idleQuiet {
			since = v.(time.Time) // (the quiet rule counts from the turn's end)
		}
		if now.Sub(since) < idle {
			continue
		}
		// (cutoff: the use the rule asks for, after since; the machine looks again before it stops)
		if err := e.stopBrowserIdle(ctx, r, now.Add(-idle), int(idle.Minutes()), rule == idleQuiet); err != nil {
			log.Printf("browsers: the idle rule couldn't stop %s's browser: %v", t.ID, err)
		}
	}
}

// BrowserIdleReason is why a browser stopped by the idle rule after min minutes (quiet: while
// its chat wasn't working). A machine gets the numbers, never the words.
func BrowserIdleReason(min int, quiet bool) string {
	if quiet {
		return fmt.Sprintf("no use for %d min while its chat wasn't working", min)
	}
	return fmt.Sprintf("no use for %d min", min)
}

func (e *Engine) stopBrowserIdle(ctx context.Context, r Resource, cutoff time.Time, min int, quiet bool) error {
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if r.MachineID == store.LocalMachine {
		if e.webs == nil {
			return nil
		}
		if e.webs.UsedAfter(cctx, r.ThreadID, cutoff) { // (used since the record the rule read)
			return nil
		}
		return e.webs.StopWhy(cctx, r.ThreadID, ByIdle, BrowserIdleReason(min, quiet))
	}
	cmd := map[string]string{"thread_id": r.ThreadID, "kind": KindBrowser, "action": "stop", "by": ByIdle, "idle_min": strconv.Itoa(min)}
	if quiet {
		cmd["quiet"] = "1"
	}
	return e.command(cctx, r.MachineID, "resource", cmd)
}

// stopBrowserWithChat: the user stopped the chat; its browser stops at once, its profile kept.
func (e *Engine) stopBrowserWithChat(thread string) {
	r, err := e.resourceOf(thread, KindBrowser)
	if err != nil || r.State == ResStopped || r.State == ResFailed {
		return
	}
	e.goBG(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := e.StopResource(ctx, thread, KindBrowser, ByChat); err != nil {
			log.Printf("browsers: stopping %s's browser with its chat: %v", thread, err)
		}
	})
}

// RunBrowsers runs this server's browsers, the idle rule of every machine's, and every 10
// minutes the sweep of those of chats that are gone. It returns when ctx ends.
func (e *Engine) RunBrowsers(ctx context.Context) {
	if e.webs != nil {
		go e.webs.Run(ctx)
		e.browserCapabilityChanged(store.LocalMachine, e.localBrowserCapability())
	}
	idle := time.NewTicker(quietCheckEvery)
	defer idle.Stop()
	sweep := time.NewTicker(10 * time.Minute)
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-idle.C:
			e.browserQuietIdle(ctx, now)
		case <-sweep.C:
			if e.webs != nil {
				e.browserCapabilityChanged(store.LocalMachine, e.localBrowserCapability())
				if freed := e.webs.Sweep(ctx, e.keepChatResources); len(freed) > 0 {
					log.Printf("browsers: freed the files of %d chats that are gone", len(freed))
				}
			}
		}
	}
}

// UseBrowsersForTests replaces this server's browser manager (tests in other packages).
func (e *Engine) UseBrowsersForTests(m *chatweb.Manager) { e.webs = m }

// tidyBrowserDetail bounds a machine's report of a browser (who watches is known here).
func tidyBrowserDetail(r *Resource, viewers int, control string) {
	if r.Browser == nil {
		r.Browser = &BrowserDetail{}
	}
	d := *r.Browser
	if !chromeVersionOK(d.Chrome) {
		d.Chrome = ""
	}
	d.Width, d.Height = min(max(d.Width, 0), 16384), min(max(d.Height, 0), 16384)
	d.Shape = shapeOf(d.Width, d.Height)
	d.StartMs = min(max(d.StartMs, 0), int64(time.Hour/time.Millisecond))
	d.Viewers, d.Control = viewers, control
	r.Browser = &d
	r.Disk.SharedID = "browser-root"
}

// browserSkipEnv is in every chat's environment: Playwright and Puppeteer never download a
// browser (an agent's is at 127.0.0.1:9222).
var browserSkipEnv = []string{"PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1", "PUPPETEER_SKIP_DOWNLOAD=1"}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
