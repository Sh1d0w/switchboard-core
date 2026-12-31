// Package machine is the agent that makes a computer one of a Switchboard control plane's
// machines: it runs the chats the control plane places on it, in Docker, exactly as the
// control plane runs its own. It dials the control plane (HTTPS over the tailnet, with its
// machine token), long-polls for commands, and serves each chat's three sockets: the model
// and control APIs are forwarded to the control plane (which keeps the keys, the chat logic
// and the repositories), and the egress proxy runs here with the policy it was sent.
//
// Everything the control plane sends is checked before it touches the disk or Docker.
package machine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/claudecode"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/release"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type Agent struct {
	Server  string // the control plane, e.g. https://box.tailnet.ts.net
	Token   string
	DataDir string // repositories, chat workspaces
	RunDir  string // sockets, secrets (tmpfs, short path)
	PlainOK bool   // SB_PLAIN_OK=1: http to a private (mesh) IP address is fine
	// TokenFile is where a rotated token is kept (SB_TOKEN_FILE, or the data directory's
	// own): a rotation outlives this process. Empty: the token doesn't survive a restart.
	TokenFile string

	// The token's bookkeeping (guarded by mu, like Token):
	// lastGood is the token the control plane last took (a hello, a rotation; at the start,
	// the one the service started with): a refusal that tried the other tokens on this
	// machine goes back to it.
	lastGood string
	// tried: the tokens a refusal (a bare 401) tried since the last one taken, so each is
	// tried once before the 5-minute wait (no back-to-back hellos).
	tried map[string]bool
	// unsaved: a token this process carries but hasn't kept in TokenFile yet — one picked up
	// from the token or env file (kept once a hello takes it: one the control plane refuses
	// never overwrites the token that last worked), or a rotated one whose write failed
	// (tried again at the next hello).
	unsaved string

	client    *http.Client
	images    *core.ImageBuilder
	reg       *regProxy // its Docker's way to the control plane's registry (images.go)
	runnerDir string
	identity  string // the machine-id file all chat containers here share

	// updateErr: why the last update failed, told at the next hello so the apps can show it (Run's
	// loop only)
	updateErr string

	boot     string      // this process, for the control plane
	greeted  atomic.Bool // this process said hello and was taken (so its goodbye counts)
	instance string      // this data directory's own id: with the machine id, it labels the containers

	mu       sync.Mutex
	id       string                           // this machine's id (persisted: it labels the containers)
	chats    map[string]*chat                 // running here (or starting), by thread id
	busy     map[string]bool                  // chats whose runner is mid-turn (what its relayed control calls say; reported with every poll)
	consults map[string]map[string]time.Time  // by host chat, its consult agents mid-turn, and when each last said so
	queues   map[string][]core.MachineCommand // commands waiting, per chat or project
	starting map[string]int                   // chats and projects with a start under way
	seen     map[string]time.Time             // commands received (the control plane may resend)
	// touched: when a command for a chat or project last arrived here or finished (this
	// machine's clock): a gc's keep list is as old as the gc, so it leaves alone what was
	// touched after it arrived
	touched map[string]time.Time
	gcAt    map[string]time.Time // gc and clean commands waiting: when each arrived
	locks   sync.Map             // "chat:<id>" / "project:<id>" -> *sync.Mutex
	cpTips  sync.Map             // project/repo -> the control plane's branch tips at the last sync
	sound   sync.Map             // project/repo -> its copy's core.MirrorPrint when it was found sound (heal.go)
	seeded  sync.Map             // project/repo -> the upstream tips its copy last took (sync.go seed)
	pushed  sync.Map             // thread/repo -> the branch tip last sent to the control plane

	prunedCache time.Time      // Docker's build cache was last pruned (images.go; guarded by mu)
	sweptCaches time.Time      // the kept projects' package caches were last capped (gc; guarded by mu)
	workers     sync.WaitGroup // the commands' workers (enqueue)

	vms *chatvm.Manager // its chats' Docker VMs (resources.go; nil: none here)
	// devs: its chats' Android devices (devices.go; nil: none here)
	devs *chatdev.Manager
	// webs: its chats' browsers (browser.go; nil: none here)
	webs *chatweb.Manager
	// webLimit: the machine's browser limit as the control plane last said it, plus one (0: not
	// heard since this agent started; browser.go)
	webLimit atomic.Int32
	rep      resReports
	// claude: Claude Code here, for chats while a Claude subscription is set up (core/claudesub.go)
	claude *claudecode.Installer
}

var (
	// ErrRemoved: the control plane removed this machine (its token answered the removed
	// header); the service stops.
	ErrRemoved = errors.New("this machine was removed from the pool (its token no longer works)")
	// errUninstall: the control plane says it removed this machine (core.MachineRemovedHeader):
	// it uninstalls itself.
	errUninstall = fmt.Errorf("%w: uninstalling", ErrRemoved)
	// errTokenInvalid: the control plane doesn't know this machine's token — its Owner rotated
	// it, it expired past its rotate-only grace, or a control plane was restored without it.
	// The machine keeps its work and waits for a new token to be put on it; only the removed
	// header means gone.
	errTokenInvalid = errors.New("the control plane doesn't know this machine's token")
	// errTokenRotate: the control plane says this machine's token must rotate (a route answers
	// 403 with the rotate header — the token expired, or a rotation replaced it; an outdated
	// hello answers 409 with it; hello says rotate_required). The agent then rotates and
	// carries on with the new token.
	errTokenRotate = errors.New("this machine's token must rotate: rotating it")
	errOutdated    = errors.New("outdated")
	idRe           = regexp.MustCompile(`^[A-Za-z0-9_]{3,40}$`)
	envNameRe      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

func validID(s string) bool { return idRe.MatchString(s) }

// SecureServer refuses a control plane reached in the clear: the token, chats' secrets and
// the self-update binary travel this way. https, or http to this computer or a Tailscale or
// Headscale address (WireGuard encrypts those).
func SecureServer(raw string) error { return secureServer(raw, false) }

// secureServer: with plainOK (SB_PLAIN_OK=1, which the server's install command adds only
// when its address is a mesh listener's), also http to a private or unique-local IP address:
// the mesh encrypts it. Never to a name, which could resolve anywhere.
func secureServer(raw string, plainOK bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("SB_SERVER %q isn't a URL", raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	if a, err := netip.ParseAddr(u.Hostname()); u.Scheme == "http" && err == nil && a.Zone() == "" {
		a = a.Unmap()
		if a.IsLoopback() || netip.MustParsePrefix("100.64.0.0/10").Contains(a) || netip.MustParsePrefix("fd7a:115c:a1e0::/48").Contains(a) {
			return nil
		}
		if plainOK && (a.IsPrivate() && !a.IsLinkLocalUnicast()) {
			return nil
		}
	}
	return fmt.Errorf("SB_SERVER must be https (e.g. https://box.tailnet.ts.net, via tailscale serve), or http to a mesh address: %s would send the machine's token and chats' secrets in the clear", raw)
}

func validName(s string) bool {
	return s != "" && len(s) < 100 && s[0] != '.' && !strings.ContainsAny(s, "/\\ \x00") && !strings.Contains(s, "..")
}

// Run connects and serves until ctx ends, reconnecting as needed.
func (a *Agent) Run(ctx context.Context) error {
	a.Server = strings.TrimRight(a.Server, "/")
	if a.Server == "" || !core.ValidMachineToken(a.Token) {
		return fmt.Errorf("set SB_SERVER and SB_TOKEN (a machine token from Settings > Machines)")
	}
	if err := secureServer(a.Server, a.PlainOK); err != nil {
		return err
	}
	log.Printf("updates: %s (from its control plane)", release.FollowMode(core.Build))
	a.client = &http.Client{Transport: serverTransport(a.Server)}
	a.chats, a.queues, a.seen = map[string]*chat{}, map[string][]core.MachineCommand{}, map[string]time.Time{}
	a.busy = map[string]bool{}
	a.starting, a.touched, a.gcAt = map[string]int{}, map[string]time.Time{}, map[string]time.Time{}
	a.boot = randomID()
	a.mu.Lock()
	a.lastGood = a.Token // (what the service started with: the best this process knows of)
	a.mu.Unlock()
	core.SetChatUser(core.ResolveChatUser()) // (root: the sb-chat user, never uid 0)
	_ = os.RemoveAll(a.spool())              // bundles left by a crash
	for _, d := range []string{a.DataDir, a.RunDir, a.spool()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		if err := core.SecureDir(d); err != nil {
			return err
		}
	}
	_ = os.Remove(filepath.Join(a.RunDir, onlineFile)) // (an earlier start's)
	runnerDir, imagesDir, err := core.WriteAssets(filepath.Join(a.DataDir, "assets"))
	if err != nil {
		return err
	}
	a.runnerDir = runnerDir
	a.claude = claudecode.New(a.DataDir)
	a.claude.Bind(ctx) // (a download stops with this agent, not with the chat start that waited for it)
	if a.identity, err = core.HostIdentity(a.DataDir); err != nil {
		return err
	}
	if a.instance, err = pairingInstance(a.DataDir); err != nil {
		return err
	}
	a.images = &core.ImageBuilder{ImagesDir: imagesDir, WorkDir: filepath.Join(a.DataDir, "build"), SecretDir: filepath.Join(a.RunDir, "b"), Owner: a.hostLabel}
	if b, err := os.ReadFile(filepath.Join(a.DataDir, "id")); err == nil && validID(strings.TrimSpace(string(b))) {
		a.id = strings.TrimSpace(string(b))
	}
	if err := a.startRegistryProxy(ctx); err != nil {
		return fmt.Errorf("the image registry's proxy: %v", err)
	}
	a.startVMs(ctx)      // Docker for agents (resources.go)
	a.startDevices(ctx)  // Android devices (devices.go)
	a.startBrowsers(ctx) // agents' browser (browser.go)
	a.startReports(ctx)  // the resource reports (resources.go), after the managers are set
	// the commands' context: ended (and their workers waited for) before an uninstall, so no
	// chat starts under it
	var wcancel context.CancelFunc
	work := func() context.Context {
		c, cancel := context.WithCancel(ctx)
		wcancel = cancel
		return c
	}
	wctx := work()
	defer func() { wcancel() }()
	for ctx.Err() == nil {
		err := a.session(wctx)
		switch {
		case errors.Is(err, errOutdated):
			if err := a.update(ctx); err != nil {
				if errors.Is(err, errTokenRotate) {
					// a control plane that serves its binary only on a token that's in date:
					// rotate first, then update
					if rerr := a.rotateToken(ctx); rerr != nil {
						log.Printf("token rotation before the update: %v (reconnecting)", rerr)
						sleep(ctx, 5*time.Second)
					}
					continue
				}
				log.Printf("update: %v (trying again in %s)", err, updateRetry)
				a.updateErr = err.Error()
				sleep(ctx, updateRetry)
			}
			continue
		case errors.Is(err, errUninstall):
			log.Print("the control plane removed this machine from its pool: uninstalling")
			wcancel()
			a.waitWorkers(2 * time.Minute)
			a.removeAll()
			done, uerr := Uninstall(ctx, a.DataDir, a.RunDir)
			for _, d := range done {
				log.Print(d)
			}
			if uerr == nil {
				return ErrRemoved
			}
			// it asks again later: the control plane says so again, and what's left is found
			// by what this machine still has (its identity, token and service stay till the end)
			log.Printf("uninstall: %v (trying again in 5 minutes)", uerr)
			wctx = work()
			sleep(ctx, 5*time.Minute)
		case errors.Is(err, errTokenInvalid):
			// the token is gone but the machine isn't removed: keep its work, pick up a new
			// token the moment one is put on the machine (the token file or the env file) —
			// each tried once, and kept in the token file only once a hello takes it — and
			// ask again meanwhile
			if a.reloadToken() {
				log.Print("trying another token found on this machine")
				continue
			}
			log.Printf("control plane: %v (waiting for a new token; asking again in 5 minutes)", err)
			sleep(ctx, 5*time.Minute)
		case errors.Is(err, errTokenRotate):
			// the token's 90 days are up (its rotate-only grace), or a rotation replaced it
			// and its answer was lost: rotate now, and the polls carry on with the new token
			if rerr := a.rotateToken(ctx); rerr != nil {
				log.Printf("token rotation: %v (reconnecting)", rerr)
			}
			sleep(ctx, 2*time.Second)
		case err != nil && ctx.Err() == nil:
			log.Printf("control plane: %v (reconnecting)", err)
			sleep(ctx, 5*time.Second)
		}
	}
	a.bye()
	return nil
}

// bye tells the control plane this agent is stopping (its service stopped or restarting), so
// the machine reads offline at once and no new chat is placed here meanwhile; a restart's
// hello brings it back. Best effort: a control plane that doesn't hear it takes the machine
// offline after a while without polls, as before.
func (a *Agent) bye() {
	if !a.greeted.Load() {
		// (this process never connected: the control plane knows no boot of it, and a stop
		// while it can't be reached mustn't wait for it)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if status, body, err := a.post(ctx, "/machine/v1/bye", map[string]string{"boot": a.boot}, nil); err != nil || status >= 300 {
		log.Printf("control plane: couldn't say this machine is stopping (it reads offline after 45 s): %v %s", err, strings.TrimSpace(string(body)))
		return
	}
	log.Print("told the control plane this machine is stopping")
}

// session says hello, re-attaches the chats still running here, and serves commands. What
// runs here is reported with every poll, which is where the control plane reconciles.
func (a *Agent) session(ctx context.Context) error {
	host, _ := os.Hostname()
	info := store.MachineInfo{Hostname: host, OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), MemoryMB: memoryMB(), Version: core.Version, Build: core.Build, TailscaleVersion: core.TailscaleVersion(),
		Docker: core.ReadDockerHostNow(ctx)}
	var hello struct {
		MachineID      string `json:"machine_id"`
		Name           string `json:"name"`
		RotateRequired bool   `json:"rotate_required"`
	}
	tok := a.token() // (only this loop changes it: what the hello carries)
	hctx, cancel := context.WithTimeout(ctx, callMax)
	status, body, err := a.post(hctx, "/machine/v1/hello", map[string]any{"info": info, "boot": a.boot, "update_error": a.updateErr}, &hello)
	cancel()
	if errors.Is(err, errTokenRotate) {
		// outdated, and the token is due: rotate first (Run), then this hello's 409 again,
		// and the update
		return err
	}
	if status == http.StatusConflict {
		log.Printf("control plane: %s", strings.TrimSpace(string(body)))
		return errOutdated
	}
	if err != nil {
		return err
	}
	if !validID(hello.MachineID) {
		return fmt.Errorf("bad hello")
	}
	if old := a.machineID(); old != hello.MachineID {
		if old != "" { // paired anew: the old pairing's containers serve no one now
			// (this agent's: a twin with the same old id, from a copied data directory, keeps its own)
			if boxes, err := core.HostContainers(ctx, a.labelFor(old), a.DataDir); err == nil && len(boxes) > 0 {
				ids := []string{"rm", "-f"}
				for id := range boxes {
					ids = append(ids, id)
				}
				_, _ = core.Docker(ctx, ids...)
				log.Printf("removed the containers of this machine's previous pairing (%s)", old)
			}
		}
		a.mu.Lock()
		a.id = hello.MachineID
		a.mu.Unlock()
		if err := os.WriteFile(filepath.Join(a.DataDir, "id"), []byte(hello.MachineID+"\n"), 0o600); err != nil {
			return err
		}
	}
	a.greeted.Store(true)
	a.updateErr = ""
	a.helloAccepted(tok)
	log.Printf("connected to %s as %q (%s)", a.Server, hello.Name, hello.MachineID)
	if hello.RotateRequired {
		// the control plane says the token is due (or past) its 90 days: rotate before the
		// polls start, so the machine never runs on a token that's about to die
		if err := a.rotateToken(ctx); err != nil {
			return err
		}
	}
	helloAt := time.Now()
	running, err := runningChats(ctx, a.hostLabel(), a.DataDir)
	if err != nil {
		return fmt.Errorf("docker: %v", err)
	}
	a.reattach(ctx, running)
	if err := os.WriteFile(filepath.Join(a.RunDir, onlineFile), []byte(hello.Name+"\n"), 0o600); err != nil {
		log.Printf("the setup can't see that this machine is online: %v", err)
	}
	var acked []string
	for ctx.Err() == nil {
		served := a.served() // before listing containers: one that starts meanwhile isn't a death
		running, old, images, err := chatsRunning(ctx, a.hostLabel(), a.DataDir)
		if err != nil {
			return fmt.Errorf("docker: %v", err)
		}
		var oldRunner []string // (the control plane restarts them when they're next given work)
		for id := range old {
			oldRunner = append(oldRunner, id)
		}
		var cmds []core.MachineCommand
		reported := a.report(running, served)
		pctx, cancel := context.WithTimeout(ctx, 40*time.Second)
		_, _, err = a.post(pctx, "/machine/v1/poll", map[string]any{"running": reported, "acked": acked,
			"old_runner": oldRunner, "images": images, "boot": a.boot, "busy": a.busyChats(reported),
			"docker":          core.ReadDockerHost(),    // (its Docker, as last read: Settings → Machines shows it)
			"registry_logins": a.registryGens()}, &cmds) // (the generations its image cache holds: registry.go)
		cancel()
		if err != nil {
			return err
		}
		acked = acked[:0]
		for _, c := range cmds {
			acked = append(acked, c.ID)
			a.enqueue(ctx, c)
		}
		if time.Since(helloAt) >= rehelloEvery && len(acked) == 0 {
			// a long session says hello again (Run reconnects at once): the hello is where
			// the control plane says the token is due, so the machine rotates in the first
			// day of its last week — not whenever it next happens to reconnect, which leaves
			// the due week open to a rotation by someone else
			return nil
		}
	}
	return nil
}

// onlineFile, in RunDir, is there once the control plane took this agent since it started
// (install-machine.sh and setup-host.sh wait for it).
const onlineFile = "online"

// rehelloEvery: how long a session runs before it says hello again (tests shorten it).
var rehelloEvery = 24 * time.Hour

// callMax bounds the short calls the main loop waits for, and how long a get may go unanswered:
// one that hangs would take the machine offline for good, with nothing in its log.
var callMax = 2 * time.Minute

// updateRetry: how long after a failed update the machine asks again (tests shorten it).
var updateRetry = 5 * time.Minute

// The chats' container listings (tests replace them: they need Docker).
var (
	runningChats = core.RunningChats
	chatsRunning = core.ChatsRunning
)

// helloAccepted: the control plane took this token at a hello. It is the one to go back to,
// the refusal's tried list starts over, and a token this process carries unsaved (picked up,
// or a rotation's whose write failed) is kept in the token file now.
func (a *Agent) helloAccepted(tok string) {
	a.mu.Lock()
	a.lastGood, a.tried = tok, nil
	save := a.unsaved != "" && a.unsaved == tok
	a.mu.Unlock()
	if !save || a.TokenFile == "" {
		return
	}
	if err := a.writeTokenFile(tok); err != nil {
		log.Printf("the token isn't kept in %s (%v): this process carries on with it, and tries again at its next hello", a.TokenFile, err)
		return
	}
	a.mu.Lock()
	if a.unsaved == tok {
		a.unsaved = ""
	}
	a.mu.Unlock()
}

// served lists the chats served here whose container should be up (not starting).
func (a *Agent) served() map[string]bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]bool{}
	for id, ch := range a.chats {
		if !ch.starting {
			out[id] = true
		}
	}
	return out
}

// busyChats: of the chats reported running, those whose runner is mid-turn (setBusy). The
// control plane takes a chat it dropped while this machine was away back as "running" or
// "idle" by this (machines.go takeBackStatus); a control plane before this ignores it.
func (a *Agent) busyChats(running []string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []string{} // (never null: an empty list vouches "nothing mid-turn", where an absent field says nothing)
	for id := range a.busy {
		if a.busy[id] && slices.Contains(running, id) {
			out = append(out, id)
		}
	}
	return out
}

// setBusy records a chat's runner as mid-turn or not, from the control calls it relays
// (observeCtl).
func (a *Agent) setBusy(threadID string, busy bool) {
	a.mu.Lock()
	a.busy[threadID] = busy
	inTurn := a.boxInTurn(threadID)
	a.mu.Unlock()
	if a.vms != nil { // (its Docker's idle rule: chatvm SetTurn)
		a.vms.SetTurn(threadID, inTurn)
	}
}

// setConsultBusy records a consult agent in host's container as mid-turn or not: it uses the
// same Docker.
func (a *Agent) setConsultBusy(host, id string, busy bool) {
	a.mu.Lock()
	if a.consults == nil {
		a.consults = map[string]map[string]time.Time{}
	}
	if a.consults[host] == nil {
		a.consults[host] = map[string]time.Time{}
	}
	if busy {
		a.consults[host][id] = time.Now()
	} else {
		delete(a.consults[host], id)
	}
	inTurn := a.boxInTurn(host)
	a.mu.Unlock()
	if a.vms != nil {
		a.vms.SetTurn(host, inTurn)
	}
}

// consultQuiet: a consult that said nothing for this long has ended (mid-turn its runner asks
// for commands every 25 s; one that was stopped says no last word).
const consultQuiet = 2 * time.Minute

// boxInTurn: the chat's runner or a consult agent's in its container is mid-turn (a.mu held).
func (a *Agent) boxInTurn(host string) bool {
	for id, at := range a.consults[host] {
		if time.Since(at) > consultQuiet {
			delete(a.consults[host], id)
		}
	}
	return a.busy[host] || len(a.consults[host]) > 0
}

// report is what runs here as far as the control plane is concerned: the chats being
// served whose container runs or is starting. A container this agent has let go of (being
// removed) isn't reported; a chat that was served before the containers were listed and
// isn't among them died, and is let go of.
func (a *Agent) report(running, served map[string]bool) []string {
	a.mu.Lock()
	var out, dead []string
	for id, ch := range a.chats {
		switch {
		case running[id] || ch.starting || !served[id]: // (not served before the listing: it just started)
			out = append(out, id)
		default:
			dead = append(dead, id)
		}
	}
	a.mu.Unlock()
	for _, id := range dead {
		if l := a.lock("chat:" + id); l.TryLock() { // not while a command handles it
			a.stop(id)
			l.Unlock()
		}
	}
	return out
}

// enqueue runs commands in the order sent, one at a time per chat (start, stop, forget,
// config) or per project (memory, policy); a command seen before (resent because an answer
// got lost) is skipped.
func (a *Agent) enqueue(ctx context.Context, c core.MachineCommand) {
	p := commandIDs(c)
	key := "chat:" + p.ThreadID
	switch c.Type {
	case "memory", "policy", "skills":
		key = "project:" + p.ProjectID
	case "resync": // (minutes for a large repository)
		key = "resync:" + p.ProjectID
	case "usage", "load", "gc", "storage": // their own queues: a gc can take a while, usage is asked for live
		key = c.Type
	case "build": // one queue: one image build ahead at a time on a machine (each takes minutes)
		key = "build"
	case "clean": // one at a time with gc: they remove the same things
		key = "gc"
	case "resource": // a chat's (with its other commands), or the machine's (prepare, set up)
		if p.ThreadID == "" {
			key = "resource"
		}
	case "registry_logins": // one queue: each is the whole set, taken in the order sent
		key = "registry"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for id, at := range a.seen {
		if now.Sub(at) > 10*time.Minute {
			delete(a.seen, id)
		}
	}
	if _, dup := a.seen[c.ID]; dup {
		return
	}
	a.seen[c.ID] = now
	q, busy := a.queues[key]
	if c.Type == "usage" || c.Type == "storage" { // only the newest waiting one: whoever asked before has stopped waiting
		q = q[:0]
	}
	if c.Type == "gc" { // only the newest waiting gc: its keep list is the newest (the clean-ups waiting stay)
		q = slices.DeleteFunc(q, func(w core.MachineCommand) bool {
			if w.Type == "gc" {
				delete(a.gcAt, w.ID)
				return true
			}
			return false
		})
	}
	if key == "gc" {
		if a.gcAt == nil {
			a.gcAt = map[string]time.Time{}
		}
		a.gcAt[c.ID] = now
	}
	a.touchLocked(now, p.ThreadID, p.ProjectID)
	a.queues[key] = append(q, c)
	if busy {
		return // its worker takes it in turn
	}
	a.workers.Add(1)
	go func() {
		defer a.workers.Done()
		for {
			a.mu.Lock()
			q := a.queues[key]
			if len(q) == 0 {
				delete(a.queues, key)
				a.mu.Unlock()
				return
			}
			next := q[0]
			a.queues[key] = q[1:]
			a.mu.Unlock()
			a.handle(ctx, next)
			ids := commandIDs(next)
			a.mu.Lock()
			delete(a.gcAt, next.ID)
			a.touchLocked(time.Now(), ids.ThreadID, ids.ProjectID) // (a chat that ran and stopped meanwhile)
			a.mu.Unlock()
		}
	}()
}

type cmdIDs struct {
	ThreadID  string `json:"thread_id"`
	ProjectID string `json:"project_id"`
}

// commandIDs: the chat and project a command is for (none: "").
func commandIDs(c core.MachineCommand) cmdIDs {
	var p cmdIDs
	_ = json.Unmarshal(c.Payload, &p)
	if c.Type == "gc" || c.Type == "clean" || !validID(p.ThreadID) {
		p.ThreadID = ""
	}
	if c.Type == "gc" || c.Type == "clean" || !validID(p.ProjectID) {
		p.ProjectID = ""
	}
	return p
}

// arrived: when a gc or clean command arrived here (now if unknown: a test's direct call).
func (a *Agent) arrived(id string) time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	if at, ok := a.gcAt[id]; ok {
		return at
	}
	return time.Now()
}

// touchLocked records that a command for these chats or projects arrived or finished now
// (a.mu held); entries a day old go (no gc waits that long).
func (a *Agent) touchLocked(now time.Time, ids ...string) {
	if a.touched == nil {
		a.touched = map[string]time.Time{}
	}
	for _, id := range ids {
		if id != "" {
			a.touched[id] = now
		}
	}
	if len(a.touched) > 1000 {
		for id, at := range a.touched {
			if now.Sub(at) > 24*time.Hour {
				delete(a.touched, id)
			}
		}
	}
}

// touchedSince: a command for id arrived or finished here at or after since.
func (a *Agent) touchedSince(id string, since time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	at, ok := a.touched[id]
	return ok && !at.Before(since)
}

// gc removes the copies of chats and projects this machine no longer needs: deleted,
// finished, or moved elsewhere (it may have been offline when that happened), or projects none
// of whose chats here needs them any more (the control plane's keep list: core.gcKeep), with
// their images and build scratch; it caps a kept project's package cache (at most hourly).
// since is when the keep list arrived: anything a command touched since stays (the list
// can't know of it). It returns what it removed, and the space that took (of files; images
// aren't counted).
func (a *Agent) gc(threads, projects []string, since time.Time) ([]string, int64) {
	var removed []string
	var freed int64
	since = since.Add(-time.Minute) // (a little earlier: the list was made before it got here)
	keep := map[string]bool{}
	for _, id := range append(threads, projects...) {
		keep[id] = true
	}
	a.mu.Lock()
	for id, ch := range a.chats { // what runs here stays, whatever the list says
		keep[id], keep[ch.saved.ProjectID] = true, true
	}
	a.mu.Unlock()
	for _, kind := range []string{"threads", "projects", "build"} {
		dir := filepath.Join(a.DataDir, kind)
		entries, _ := os.ReadDir(dir)
		for _, d := range entries {
			id := d.Name()
			if keep[id] || !validID(id) {
				continue
			}
			l := a.lock("chat:" + id)
			if kind != "threads" {
				l = a.lock("project:" + id)
			}
			l.Lock()
			if a.inUse(id) || a.touchedSince(id, since) { // started meanwhile, or newer than the list
				l.Unlock()
				continue
			}
			what := "the copy of chat " + id
			switch kind {
			case "threads":
				a.stop(id)
			case "projects":
				core.PruneImages("switchboard/p-"+id, "", a.hostLabel())
				what = "the copy of project " + id
			case "build":
				what = "the image build files of project " + id
			}
			if n, err := core.RemoveTreeSized(filepath.Join(dir, id), a.images.BaseTag()); err == nil {
				log.Printf("removed %s (no longer needed here)", what)
				removed = append(removed, "removed "+what)
				freed += n
			}
			l.Unlock()
		}
	}
	a.mu.Lock()
	sweep := time.Since(a.sweptCaches) > time.Hour // (a walk of every cache: not on every gc)
	if sweep {
		a.sweptCaches = time.Now()
	}
	a.mu.Unlock()
	for id := range keep { // the projects still here: their newest image only, no leftovers
		if validID(id) && strings.HasPrefix(id, "pj_") {
			core.TidyProjectImages(id, a.hostLabel())
			if !sweep {
				continue
			}
			cache := filepath.Join(a.DataDir, "projects", id, "cache")
			if n, err := core.SweepProjectCache(cache, a.images.BaseTag()); err != nil {
				log.Printf("project %s cache: %v", id, err)
			} else if n > 0 {
				log.Printf("project %s cache emptied: %d MB, past the limit", id, n>>20)
				removed = append(removed, fmt.Sprintf("emptied project %s's package cache (%s)", id, core.HumanBytes(n)))
				freed += n
			}
		}
	}
	a.tidyPulled(keep) // (pulled images: each project's current one only)
	// earlier versions' base images: a pull of a new one prunes them, but only a pull that
	// happened here; when the new base was already here (or the agent restarted between), the
	// old one stayed for good (2 GB a version: found on a worker 2026-12-06)
	core.PruneOldBases(a.storageOpts()) // (its own: another Switchboard on this Docker may use its own)
	a.pruneBuildCache()
	if a.vms != nil { // the Docker disks of chats this machine no longer holds (resources.go)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		for _, t := range a.vms.Sweep(ctx, func(t string) bool { return keep[t] || a.inUse(t) || a.touchedSince(t, since) }) {
			removed = append(removed, "freed the Docker disk of chat "+t)
		}
		cancel()
	}
	if a.devs != nil { // the Android devices' disks of chats this machine no longer holds
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		for _, t := range a.devs.Sweep(ctx, func(t string) bool { return keep[t] || a.inUse(t) || a.touchedSince(t, since) }) {
			removed = append(removed, "freed the Android device of chat "+t)
		}
		cancel()
	}
	if a.webs != nil { // the browsers' profiles of chats this machine no longer holds
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		for _, t := range a.webs.Sweep(ctx, func(t string) bool { return keep[t] || a.inUse(t) || a.touchedSince(t, since) }) {
			removed = append(removed, "freed the browser of chat "+t)
		}
		cancel()
	}
	return removed, freed
}

// inUse: a chat (or a project's chat) runs here, is starting, or has a command waiting.
func (a *Agent) inUse(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.starting[id] > 0 || len(a.queues["chat:"+id]) > 0 || len(a.queues["project:"+id]) > 0 {
		return true
	}
	for tid, ch := range a.chats {
		if tid == id || ch.saved.ProjectID == id {
			return true
		}
	}
	return false
}

// removeAll clears this machine once it has left the pool: its chats' containers stop and
// their sockets and secrets go (workspaces stay on disk).
func (a *Agent) removeAll() {
	running, err := core.RunningChats(context.Background(), a.hostLabel(), a.DataDir)
	if err != nil {
		running = map[string]bool{}
	}
	a.mu.Lock()
	for id := range a.chats {
		running[id] = true
	}
	a.mu.Unlock()
	for id := range running {
		a.stop(id)
	}
	if a.vms != nil { // every VM stopped and its disk removed (the data folder goes next)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		a.vms.Sweep(ctx, func(string) bool { return false })
		cancel()
	}
	if a.devs != nil { // every device stopped and its disk removed
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		a.devs.Sweep(ctx, func(string) bool { return false })
		a.devs.RemoveAll(ctx)
		cancel()
	}
	if a.webs != nil { // every browser stopped and its profile removed
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		a.webs.Sweep(ctx, func(string) bool { return false })
		cancel()
	}
}

// waitWorkers waits for the commands under way to end (their context was cancelled), at most d.
func (a *Agent) waitWorkers(d time.Duration) {
	done := make(chan struct{})
	go func() { a.workers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		log.Print("some commands are still running; uninstalling anyway")
	}
}

func randomID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (a *Agent) machineID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.id
}

// hostLabel marks this machine's containers (a control plane may share the Docker):
// "machine:<id>@<instance>". The instance tells apart two agents with the same machine id on
// one Docker (a data directory copied elsewhere). Containers labelled "machine:<id>", from
// before, are this agent's when they mount its workspace of their chat (core's owns).
func (a *Agent) hostLabel() string { return a.labelFor(a.machineID()) }

func (a *Agent) labelFor(machineID string) string {
	if a.instance == "" {
		return "machine:" + machineID
	}
	return "machine:" + machineID + "@" + a.instance
}

// pairingInstance is this data directory's instance id, made once and kept in it with the
// directory's path: a copy of the directory somewhere else makes its own.
func pairingInstance(dataDir string) (string, error) {
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dataDir, "instance")
	if b, err := os.ReadFile(path); err == nil {
		if id, at, ok := strings.Cut(strings.TrimSpace(string(b)), " "); ok && at == abs && len(id) == 16 && validID(id) {
			return id, nil
		}
	}
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	s := hex.EncodeToString(id)
	return s, os.WriteFile(path, []byte(s+" "+abs+"\n"), 0o600)
}

// consultConfig writes (or removes) a consult agent's OpenCode config in its host chat's cfg
// dir, which the chat's container has at /sb/cfg: /sb/cfg/consult/<id>/oc (core/consult.go).
func (a *Agent) consultConfig(threadID, consult string, files map[string]string, remove bool) error {
	if !validID(threadID) || !validID(consult) {
		return fmt.Errorf("bad chat or consult id")
	}
	dir := filepath.Join(a.paths(threadID, "").Cfg, "consult", consult)
	if remove {
		return os.RemoveAll(dir)
	}
	return core.WriteConfigFiles(filepath.Join(dir, "oc"), files)
}

func (a *Agent) lock(key string) *sync.Mutex {
	v, _ := a.locks.LoadOrStore(key, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// handle runs one command and reports its result. Commands for one chat run one at a time.
func (a *Agent) handle(ctx context.Context, c core.MachineCommand) {
	var p struct {
		ThreadID  string              `json:"thread_id"`
		ProjectID string              `json:"project_id"`
		Files     map[string]string   `json:"files"`
		Policy    core.NetPolicy      `json:"policy"`
		Tips      map[string][]string `json:"tips"`
		Consult   string              `json:"consult"` // consult_config: the consult agent (core/consult.go)
		Remove    bool                `json:"remove"`  // consult_config: its config goes
	}
	var data any // what a query answers
	err := json.Unmarshal(c.Payload, &p)
	if err == nil && c.Type != "start" {
		switch {
		case (c.Type == "stop" || c.Type == "forget" || c.Type == "config" || c.Type == "workspace" || c.Type == "consult_config") && !validID(p.ThreadID):
			err = fmt.Errorf("bad chat id")
		case c.Type == "consult_config" && !validID(p.Consult):
			err = fmt.Errorf("bad consult id")
		case (c.Type == "memory" || c.Type == "policy" || c.Type == "skills") && !validID(p.ProjectID):
			err = fmt.Errorf("bad project id")
		case c.Type == "policy" && p.ThreadID != "" && !validID(p.ThreadID):
			err = fmt.Errorf("bad chat id")
		}
	}
	if err == nil {
		switch c.Type {
		case "start":
			var spec core.ChatSpec
			if err = json.Unmarshal(c.Payload, &spec); err == nil {
				a.mu.Lock()
				a.starting[spec.ThreadID]++
				a.starting[spec.ProjectID]++
				a.mu.Unlock()
				l := a.lock("chat:" + spec.ThreadID)
				l.Lock()
				var img *core.BuildResult
				if img, err = a.start(ctx, &spec); err == nil {
					data = img // (the image it started from: the control plane records a build it made)
				}
				l.Unlock()
				a.mu.Lock()
				for _, k := range []string{spec.ThreadID, spec.ProjectID} {
					if a.starting[k]--; a.starting[k] <= 0 {
						delete(a.starting, k)
					}
				}
				a.mu.Unlock()
			}
		case "stop", "forget":
			l := a.lock("chat:" + p.ThreadID)
			l.Lock()
			a.stop(p.ThreadID)
			if c.Type == "forget" { // the chat moved to another machine, or was freed
				if a.vms != nil {
					if verr := a.vms.Forget(ctx, p.ThreadID); verr != nil {
						log.Printf("chat %s: docker: %v", p.ThreadID, verr)
					}
				}
				if a.devs != nil {
					if derr := a.devs.Forget(ctx, p.ThreadID); derr != nil {
						log.Printf("chat %s: android device: %v", p.ThreadID, derr)
					}
				}
				if a.webs != nil {
					if werr := a.webs.Forget(ctx, p.ThreadID); werr != nil {
						log.Printf("chat %s: browser: %v", p.ThreadID, werr)
					}
				}
				err = core.RemoveTree(filepath.Join(a.DataDir, "threads", p.ThreadID), a.images.BaseTag())
				a.pushed.Range(func(k, _ any) bool {
					if strings.HasPrefix(k.(string), p.ThreadID+"/") {
						a.pushed.Delete(k)
					}
					return true
				})
			}
			l.Unlock()
		case "config":
			l := a.lock("chat:" + p.ThreadID)
			l.Lock()
			err = core.WriteConfigFiles(a.paths(p.ThreadID, "").Cfg, p.Files)
			l.Unlock()
		case "consult_config":
			err = a.consultConfig(p.ThreadID, p.Consult, p.Files, p.Remove)
			if p.Remove { // (it ended, maybe mid-turn)
				a.setConsultBusy(p.ThreadID, p.Consult, false)
			}
		case "workspace": // what a chat's workspace holds that its published branch doesn't
			var image string
			if image, err = a.baseImage(ctx); err == nil {
				l := a.lock("chat:" + p.ThreadID)
				l.Lock()
				data, err = core.WorkspaceStatus(ctx, image, a.paths(p.ThreadID, "").Work, p.Tips)
				l.Unlock()
			}
		case "resync": // check a repository's copy here thoroughly, and repair it (heal.go)
			err = a.resync(ctx, c.Payload)
		case "memory":
			err = a.syncMemory(ctx, p.ProjectID)
		case "skills":
			err = a.syncSkills(ctx, p.ProjectID)
		case "policy":
			if p.ThreadID != "" { // one chat's policy: its project's with its own network grants (core/netask.go)
				a.setChatPolicy(p.ThreadID, p.Policy)
			} else {
				a.setPolicy(p.ProjectID, p.Policy)
			}
		case "gc":
			var keep struct {
				Threads  []string `json:"threads"`
				Projects []string `json:"projects"`
			}
			if err = json.Unmarshal(c.Payload, &keep); err == nil {
				if keep.Threads == nil || keep.Projects == nil { // (an empty list is a list; none at all isn't)
					err = fmt.Errorf("gc: no lists of what to keep")
				} else {
					a.gc(keep.Threads, keep.Projects, a.arrived(c.ID))
				}
			}
		case "build": // the project's image ahead of its chats (core/workerbuilds.go)
			var req core.BuildRequest
			if err = json.Unmarshal(c.Payload, &req); err == nil {
				data, err = a.build(ctx, &req)
			}
		case "usage": // read-only, of fixed paths: nothing in the payload is used
			data, err = core.CollectHostUsage(ctx, a.DataDir, a.hostLabel())
		case "load": // the same, light: CPU, memory and disks for placement
			data, err = core.CollectHostLoad(ctx, a.DataDir)
		case "storage": // what Switchboard takes here, item by item (read-only, fixed paths)
			data, err = a.storage(ctx)
		case "clean": // one of the clean-ups the storage view offers (checked again here)
			data, err = a.clean(ctx, c.Payload, a.arrived(c.ID))
		case "resource": // a chat's Docker or device: stop, free, forget; the VM image, the Android versions (resources.go, devices.go)
			err = a.resource(ctx, c.Payload)
		case "device": // an agent's device tool (devices.go)
			data, err = a.device(ctx, c.Payload)
		case "browser": // an agent's browser tool (browser.go)
			data, err = a.browser(ctx, c.Payload)
		case "screen": // a viewer waits for a device's screen or a browser's page (devices.go)
			err = a.screen(c.Payload)
		case "control": // a viewer took control of a chat's browser (browser.go)
			err = a.browserControl(c.Payload)
		case "registry_logins": // the projects' registry logins for the image cache, in memory only (registry.go)
			err = a.registryLogins(c.Payload)
		default:
			err = fmt.Errorf("unknown command %q", c.Type)
		}
	}
	out := map[string]any{"ok": err == nil}
	if err == nil && data != nil {
		out["data"] = data
	}
	if err != nil {
		out["error"] = err.Error()
		log.Printf("%s: %v", c.Type, err)
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	a.postResult(rctx, c.ID, out)
}

// postResult sends a command's result (fire and forget). A rotation that lands while the
// command runs turns the token it read away (403, the rotate header: the replaced token serves
// only hello and the rotation): it waits for the main loop's rotation to bring the new token
// (bounded by ctx) and sends it once more — otherwise the result is lost and the control
// plane waits out its timeout.
func (a *Agent) postResult(ctx context.Context, id string, out any) {
	path := "/machine/v1/results/" + id
	tok := a.token()
	if _, _, err := a.post(ctx, path, out, nil); !errors.Is(err, errTokenRotate) {
		return
	}
	for a.token() == tok && ctx.Err() == nil {
		sleep(ctx, 200*time.Millisecond)
	}
	if ctx.Err() != nil {
		return
	}
	_, _, _ = a.post(ctx, path, out, nil)
}

// ---------- plumbing ----------

func (a *Agent) spool() string { return filepath.Join(a.DataDir, "tmp") }

func (a *Agent) post(ctx context.Context, path string, in, out any) (int, []byte, error) {
	b, _ := json.Marshal(in)
	return a.do(ctx, "POST", path, bytes.NewReader(b), out)
}

// get gives up on silence, not on a slow transfer (a project's skills can be large).
func (a *Agent) get(ctx context.Context, path string, out any) (int, []byte, error) {
	return a.do(ctx, "GET", path, nil, out)
}

func (a *Agent) do(ctx context.Context, method, path string, body io.Reader, out any) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.Server+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token())
	req.Header.Set("Content-Type", "application/json")
	var resp *http.Response
	if method == "GET" {
		resp, err = release.Do(a.client, req, callMax)
	} else { // (its callers bound it)
		resp, err = a.client.Do(req)
	}
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized && resp.Header.Get(core.MachineRemovedHeader) == "1":
		return resp.StatusCode, b, errUninstall
	case resp.StatusCode == http.StatusUnauthorized:
		// without the removed header the machine isn't gone: its token just doesn't work
		return resp.StatusCode, b, errTokenInvalid
	case (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusConflict) && resp.Header.Get(core.MachineRotateHeader) == "1" && path != "/machine/v1/token/rotate":
		// a route's 403 (the token expired, or was replaced), or an outdated hello's 409 on a
		// token that's due: rotate
		return resp.StatusCode, b, errTokenRotate
	case resp.StatusCode >= 300 && resp.StatusCode != http.StatusAccepted:
		return resp.StatusCode, b, fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out != nil && resp.StatusCode == 200 && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			return resp.StatusCode, b, err
		}
	}
	return resp.StatusCode, b, nil
}

// token is this machine's token: rotation and pickup change it while the agent runs (its
// workers keep going), so every reader takes the lock — a racing read of the field is a data
// race, not just a stale token.
func (a *Agent) token() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Token
}

// reloadToken picks up a new token someone put on this machine (its Owner rotated and handed
// one over), after a refusal (a bare 401): the token file the service reads from, or the env
// file the service manager loaded — the operator's route ("put it in SB_TOKEN") — which is what
// makes that instruction take effect while the machine runs. Each candidate is tried once per
// refusal: it says whether there is one this refusal hasn't tried. Once they're all tried it
// goes back to the token the control plane last took (a refusal from something that isn't the
// control plane — a proxy's moment, another server at the address — mustn't leave the machine
// on a token that never worked) and returns false: the caller waits 5 minutes, and the next
// refusal tries them all again. A picked-up token isn't written anywhere here: a hello that
// takes it keeps it (helloAccepted), so one the control plane refuses never overwrites the
// token file's.
func (a *Agent) reloadToken() bool {
	var candidates []string
	fileTok := "" // (what the token file holds)
	if a.TokenFile != "" {
		if b, err := os.ReadFile(a.TokenFile); err == nil {
			if t := strings.TrimSpace(string(b)); core.ValidMachineToken(t) {
				fileTok = t
				candidates = append(candidates, t)
			}
		}
	}
	for _, p := range a.envFiles() {
		if t, ok := sbTokenIn(p); ok {
			candidates = append(candidates, t)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.tried == nil {
		a.tried = map[string]bool{}
	}
	a.tried[a.Token] = true // (refused just now)
	for _, t := range candidates {
		if !a.tried[t] {
			a.tried[t] = true
			a.Token, a.unsaved = t, t
			return true
		}
	}
	a.tried, a.unsaved = nil, ""
	if a.lastGood != "" {
		a.Token = a.lastGood
		if a.TokenFile != "" && fileTok != a.lastGood {
			a.unsaved = a.lastGood // (a rotated token whose write failed: kept at the next hello)
		}
	}
	return false
}

// envFiles are the env files a service manager may have loaded the token from: the one beside
// the token file (a new install keeps both in one folder), then the standard location.
func (a *Agent) envFiles() []string {
	var out []string
	if a.TokenFile != "" {
		out = append(out, filepath.Join(filepath.Dir(a.TokenFile), "env"))
	}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		out = append(out, filepath.Join(x, "switchboard-machine", "env"))
	} else if h, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(h, ".config", "switchboard-machine", "env"))
	}
	return out
}

// sbTokenIn reads SB_TOKEN from an env file (a KEY=VALUE line); ok says the file held one.
func sbTokenIn(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "SB_TOKEN="); ok {
			if t := strings.TrimSpace(v); core.ValidMachineToken(t) {
				return t, true
			}
		}
	}
	return "", false
}

// rotateToken asks the control plane for a new machine token (it said to: hello flagged it, or
// a route answered the rotate header) and carries on with it. The order is what a crash is
// survived by: the token is kept where the service reads it from first (a few milliseconds:
// nothing has used it yet, so the control plane still answers this rotation's retry with it),
// then it becomes this process's — the one it replaces serves only hello and the rotation from
// now on, and the workers' requests need the new one — and the rotation id is forgotten last.
// A crash before the write restarts on the replaced token and the kept id, and the retry gets
// the same token; a crash after it restarts on the new token. (Used first and written second,
// the token's first use would end the retry, and a crash between the two would leave the
// machine with no token that works.) A write that fails is logged and tried again at the next
// hello: the token is in use either way. The rotation carries a rotation id the server binds
// the new token to: a retry — the answer was lost, or the agent restarted before it saved the
// token — gets the same token, until the new token's first use.
func (a *Agent) rotateToken(ctx context.Context) error {
	rid, err := a.rotationID()
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"rotation_id": rid, "boot": a.boot})
	ctx, cancel := context.WithTimeout(ctx, callMax)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", a.Server+"/machine/v1/token/rotate", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token())
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("token rotate: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(b, &out); err != nil || !core.ValidMachineToken(out.Token) {
		return errors.New("the control plane sent no machine token")
	}
	var werr error
	if a.TokenFile != "" {
		werr = a.writeTokenFile(out.Token)
	}
	if rotateStep != nil {
		rotateStep("kept")
	}
	a.mu.Lock()
	a.Token, a.lastGood, a.tried, a.unsaved = out.Token, out.Token, nil, ""
	if werr != nil {
		a.unsaved = out.Token // (kept at the next hello that takes it: helloAccepted)
	}
	a.mu.Unlock()
	a.forgetRotationID()
	switch {
	case a.TokenFile == "":
		log.Print("machine token rotated, but there's no token file to keep it in (SB_TOKEN_FILE): it won't survive a restart")
	case werr != nil:
		log.Printf("machine token rotated, but it isn't kept in %s (%v): this process carries on with it, and tries again at its next hello", a.TokenFile, werr)
	default:
		log.Printf("machine token rotated (kept in %s)", a.TokenFile)
	}
	return nil
}

// rotateStep is called at a rotation's steps (tests: "kept" — the token file is written, the
// token not yet in use, the rotation id still kept).
var rotateStep func(step string)

// rotationID is the id this machine's rotation carries (a random string, at most 64 letters,
// digits, - or _: core.ValidRotationID): the server binds the pending token to it, so a retry
// gets the same token instead of being refused ("a rotation is in flight"). It is kept beside
// the token file (a restart mid-rotation must retry with the same id) until the rotation's
// answer arrives; a hand-placed file that isn't an id's shape is ignored.
func (a *Agent) rotationID() (string, error) {
	if a.TokenFile != "" {
		if b, err := os.ReadFile(a.TokenFile + ".rotating"); err == nil {
			if rid := strings.TrimSpace(string(b)); core.ValidRotationID(rid) {
				return rid, nil
			}
		}
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	rid := hex.EncodeToString(b) // 48 chars of [0-9a-f]: a rotation id's alphabet
	if a.TokenFile != "" {
		if err := writeFile0600(a.TokenFile+".rotating", rid+"\n"); err != nil {
			return "", err
		}
	}
	return rid, nil
}

func (a *Agent) forgetRotationID() {
	if a.TokenFile != "" {
		os.Remove(a.TokenFile + ".rotating")
	}
}

// writeFile0600 writes path durably: a fresh owner-only temp file in the same directory, its
// bytes synced, then renamed over path, then the directory synced (a crash must not leave a
// half-written token, or lose the rename itself).
func writeFile0600(path, content string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // (a no-op once the rename lands)
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return store.FsyncDir(dir)
}

// writeTokenFile keeps the new token where the service reads it from (0600, durably), and the
// env file beside it in step (also durably: a crash mid-write must not leave SB_SERVER gone,
// or the service can't start). The step holds when the env file sits next to the token file —
// a new install does; a legacy install's env file elsewhere is picked up at a refused token
// instead (reloadToken).
func (a *Agent) writeTokenFile(tok string) error {
	dir := filepath.Dir(a.TokenFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := writeFile0600(a.TokenFile, tok+"\n"); err != nil {
		return err
	}
	envPath := filepath.Join(dir, "env")
	b, err := os.ReadFile(envPath)
	if err != nil {
		return nil // no env file beside the token file (SB_TOKEN_FILE elsewhere): nothing to keep in step
	}
	lines := strings.Split(string(b), "\n")
	changed := false
	for i, l := range lines {
		if strings.HasPrefix(l, "SB_TOKEN=") {
			lines[i] = "SB_TOKEN=" + tok
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if err := writeFile0600(envPath, strings.Join(lines, "\n")); err != nil {
		log.Printf("the token file is updated; the env file beside it isn't (%v)", err)
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func memoryMB() int64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	var kb int64
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			fmt.Sscanf(strings.TrimSpace(strings.TrimPrefix(line, "MemTotal:")), "%d", &kb)
		}
	}
	return kb / 1024
}
