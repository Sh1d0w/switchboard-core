package core

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Machines: chats run on this machine ("local") or on others in the pool. A machine runs
// `swbctl machine serve`, dials this control plane over HTTPS with its token, and long-polls
// for commands (start a chat, stop it, refresh its config…). Everything a chat talks to stays
// here: its control and model APIs are forwarded by the machine, which only runs the
// container and the egress proxy (with the policy sent to it). Repositories live here too:
// a machine syncs a project's branches before each turn and sends the chat's branch back
// after it (machinesync.go).

const (
	pollWait       = 20 * time.Second // a held poll or call returns by then; the machine asks again
	tailscaleFresh = 5 * time.Minute  // this computer's Tailscale version is read at most this often
)

// machineOffline: no poll for this long, the machine is offline (the apps show it so, and
// placement skips it). Tunable: tests shorten it.
var machineOffline = newTunable(45 * time.Second)

// commandLook is how often a waiting command looks whether its machine is still there.
var commandLook = newTunable(5 * time.Second)

// machineGrace: how long a machine that has stopped polling keeps its chats' runtimes,
// statuses and mail untouched. The apps see the machine offline after machineOffline either
// way; this only delays taking its chats' containers as gone, because a machine on a flaky
// link (a saturated download, a Wi-Fi drop-out) keeps its containers running throughout —
// minutes of failed polls happen, and a chat declared dead then wakes its coordinator with
// a notice that isn't true. Five minutes: comfortably past the drop-outs seen in the field,
// short enough that a start waiting for the machine is tolerable. Tunable: tests shorten it.
var machineGrace = newTunable(5 * time.Minute)

// The version read's bounds, as variables so a test can shorten them: the bound test must
// not add seconds to the suite, or leave long-lived stub children behind.
var (
	tailscaleReadTimeout = 5 * time.Second // the read gives up after this
	tailscaleReadWait    = 2 * time.Second // pipes a child leaves open are closed this long after
)

// TailscaleVersion is the version of the Tailscale installed on this computer, or "" when
// there is none or it can't be read. The client half of `tailscale version` (the binary's own
// version) prints without the daemon's socket, so it works as any user; a machine not on
// Tailscale simply reports nothing. The agent sends it with every hello, and the control
// plane reads its own for "This machine" (Machines).
func TailscaleVersion() string {
	bin, err := exec.LookPath("tailscale")
	if err != nil {
		bin = ""
		for _, p := range []string{"/usr/bin/tailscale", "/usr/local/bin/tailscale"} { // a service's PATH may be minimal
			if _, err := os.Stat(p); err == nil {
				bin = p
				break
			}
		}
		if bin == "" {
			return ""
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), tailscaleReadTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "version")
	// A tailscale that leaves its stdout open through a child (a wrapper script, a stuck
	// child) must not hold the caller past the timeout: WaitDelay bounds the wait on a
	// child that outlives the cancellation and on pipes left open after it exits.
	cmd.WaitDelay = tailscaleReadWait
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	v, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	v = strings.TrimPrefix(v, "tailscale version ")
	if v == "" || len(v) > 64 {
		return ""
	}
	return v
}

// localTailscaleVersion is this computer's own Tailscale version (Machines shows it for
// "This machine", which never says hello), read at most every few minutes: the app reloads
// the pool on every machine's sign of life.
func (e *Engine) localTailscaleVersion() string {
	e.tsMu.Lock()
	defer e.tsMu.Unlock()
	if time.Since(e.tsAt) < tailscaleFresh {
		return e.tsVersion
	}
	e.tsVersion, e.tsAt = TailscaleVersion(), time.Now()
	return e.tsVersion
}

// MachineCommand is work for a machine. Type: start | stop | forget | config | workspace |
// memory | skills | policy | gc | usage | load | storage (what Switchboard takes on its disk:
// storage.go) | clean (one of its clean-ups). A machine from before a type answers
// `unknown command "<type>"`.
type MachineCommand struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
	expires time.Time       // not delivered by then: dropped
	seq     int64           // order of sending
}

var commandSeq atomic.Int64

type commandResult struct {
	OK    bool            `json:"ok"`
	Error string          `json:"error,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"` // what the command answers, if anything (usage, a workspace check)
}

// machineConn is what the control plane knows of a connected machine.
type machineConn struct {
	mu       sync.Mutex
	queue    []MachineCommand
	inflight map[string]MachineCommand // handed to a poll, not yet acknowledged by the next
	notify   chan struct{}
	waiters  map[string]chan commandResult
	running  map[string]bool // chat containers it reported running
	lastPoll time.Time
	born     time.Time // when this control plane first knew of it (grace reads from there if it hasn't polled since: a restart)
	boot     string    // the agent process (a new one has lost what the old one was doing)
	leaving  bool      // that process said it's stopping (POST /machine/v1/bye): offline until a hello
	shown    bool      // online as the apps last heard
	outdated *MachineOutdated
	refused  time.Time     // its last refused hello (outdated expires outdatedFor after it)
	greeted  chan struct{} // closed by its next accepted hello
	update   time.Time     // since when its update waits for it to be idle (askHello)
	updating bool          // it was told to say hello again, to update (mustHello)
}

// MachineOutdated: the machine said hello with another build or runner than this control
// plane's, and was told to update itself (409). SelfUpdate is false for a machine on another CPU
// that can't (cantFollow): someone updates it by hand. Reason says why, or why its last try to
// update, or the download of its swbctl, failed. Cleared by its next hello that fits, and
// outdatedFor after its last refused one (a machine that can't update itself says hello again
// every 5 minutes: one silent for longer is gone, and is shown offline again). Kept in memory
// only: after a restart of the control plane, the next refused hello records it again.
type MachineOutdated struct {
	Build      string `json:"build"` // what it runs (core.Build, or core.Version without one)
	OS         string `json:"os,omitempty"`
	Arch       string `json:"arch"` // its CPU
	SelfUpdate bool   `json:"self_update"`
	Reason     string `json:"reason,omitempty"`
	Since      int64  `json:"since"` // unix seconds of the first refused hello
}

// setOutdated records (o) or clears (nil) the machine's outdated state, and says whether it
// changed in a way the apps should hear.
func (c *machineConn) setOutdated(o *MachineOutdated) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	prev := c.outdated
	if c.expired(time.Now()) {
		prev = nil
	}
	switch {
	case o == nil:
		c.outdated = nil
		return prev != nil
	case prev != nil && prev.Build == o.Build && prev.OS == o.OS && prev.Arch == o.Arch && prev.SelfUpdate == o.SelfUpdate:
		c.refused = time.Now()
		changed := prev.Reason != o.Reason
		prev.Reason = o.Reason
		return changed // (the same machine asking again: keep since)
	}
	c.outdated, c.refused = o, time.Now()
	return true
}

// outdatedFor: an outdated record is dropped this long after the machine's last refused hello
// (three of its 5-minute retries missed).
const outdatedFor = 15 * time.Minute

// expired says whether the outdated record has outlived outdatedFor (with c.mu held).
func (c *machineConn) expired(now time.Time) bool {
	return c.outdated != nil && now.Sub(c.refused) > outdatedFor
}

// expireOutdated drops an outdated record that has expired, and says whether it did (the
// apps should hear: the machine shows offline again).
func (c *machineConn) expireOutdated(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.expired(now) {
		return false
	}
	c.outdated = nil
	return true
}

func (c *machineConn) outdatedState() *MachineOutdated {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.outdated == nil || c.expired(time.Now()) {
		return nil
	}
	o := *c.outdated
	return &o
}

func (e *Engine) conn(machineID string) *machineConn {
	v, _ := e.machineConns.LoadOrStore(machineID, &machineConn{notify: make(chan struct{}, 1), inflight: map[string]MachineCommand{},
		waiters: map[string]chan commandResult{}, running: map[string]bool{}, born: time.Now()})
	return v.(*machineConn)
}

// booted records the agent process saying hello. A different one fails the waiters of
// the commands the old one had taken.
func (c *machineConn) booted(boot string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bootedLocked(boot)
}

func (c *machineConn) bootedLocked(boot string) {
	if c.boot != "" && c.boot != boot {
		for id := range c.inflight {
			if ch := c.waiters[id]; ch != nil {
				select {
				case ch <- commandResult{Error: "the machine restarted"}:
				default:
				}
			}
		}
		c.inflight = map[string]MachineCommand{}
	}
	c.boot = boot
}

// hello records the agent process saying hello (booted) and ends a goodbye's offline, saying
// whether there was one. One step: a goodbye can't fall between the two. greeted closes at
// its next hello.
func (c *machineConn) hello(boot string) (wasLeaving bool, greeted <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bootedLocked(boot)
	wasLeaving, c.leaving = c.leaving, false
	if c.greeted != nil {
		close(c.greeted)
	}
	c.greeted, c.update, c.updating = make(chan struct{}), time.Time{}, false
	return wasLeaving, c.greeted
}

// bye records the agent process saying it's stopping (a service stop or restart): offline at
// once, not after machineOffline without a poll, so no new work is placed on it meanwhile. Only
// the process that said hello last can say it (an old one's late goodbye can't take a new one
// offline). It says whether the apps showed the machine online until then (they hear now:
// machinesChanged).
func (c *machineConn) bye(boot string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if boot == "" || boot != c.boot || c.leaving {
		return false
	}
	// (shown too: a machine gone quiet whose apps haven't heard yet, Reconcile, would never be
	// said otherwise)
	was := c.shown || time.Since(c.lastPoll) < machineOffline.get()
	c.leaving, c.shown = true, false
	return was
}

// polledBy: a poll from the agent process boot. One from another process than the one that
// said goodbye means an agent still serves this machine (two were running with its token, a
// hand-started one beside the service, and the one that said hello last stopped): the goodbye
// is over, or the machine would read offline for as long as the other polls. It says whether
// it ended one. A late poll of the process that left (the same boot) ends nothing, nor does
// one that doesn't say who it is.
func (c *machineConn) polledBy(boot string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.leaving || boot == "" || boot == c.boot {
		return false
	}
	c.leaving = false
	return true
}

// restarting: its agent said it's stopping and it polled lately: a restart is back within
// seconds (a stop reads offline for good once machineOffline passes).
func (c *machineConn) restarting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leaving && time.Since(c.lastPoll) < machineOffline.get()
}

// polledSince: the machine has reported in after t (so its running list includes a
// container started before t).
func (c *machineConn) polledSince(t time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastPoll.After(t)
}

// online: the machine polled within machineOffline. What runs there is judged by it (a
// restarting agent's chats keep running, and its queued commands go to the new process);
// what may be placed there, and what the apps show, is available.
func (c *machineConn) online() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Since(c.lastPoll) < machineOffline.get()
}

// available: online, and its agent hasn't said it's stopping.
func (c *machineConn) available() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Since(c.lastPoll) < machineOffline.get() && !c.leaving
}

// isRunning: the machine is online and reported the chat's container running.
func (c *machineConn) isRunning(threadID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Since(c.lastPoll) < machineOffline.get() && c.running[threadID]
}

// inGrace: the machine hasn't polled within machineOffline but is within machineGrace of
// its last poll: its chats' containers are taken as still running there (Reconcile leaves
// them alone, placement and commands wait for it). Measured from its last poll, or from
// when this control plane first knew of it if it hasn't polled since (a restart).
func (c *machineConn) inGrace() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inGraceLocked()
}

func (c *machineConn) inGraceLocked() bool {
	if time.Since(c.lastPoll) < machineOffline.get() {
		return false // online: nothing is being waited for
	}
	from := c.born
	if c.lastPoll.After(from) {
		from = c.lastPoll
	}
	return time.Since(from) < machineGrace.get()
}

// graceLeft: how much longer the machine stays in grace (0: it isn't in one).
func (c *machineConn) graceLeft() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.lastPoll) < machineOffline.get() {
		return 0
	}
	from := c.born
	if c.lastPoll.After(from) {
		from = c.lastPoll
	}
	return max(0, machineGrace.get()-time.Since(from))
}

// currentBoot: the agent process this control plane last heard from ("" before a hello).
func (c *machineConn) currentBoot() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boot
}

// ack drops the commands the machine confirms it received.
func (c *machineConn) ack(ids []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		delete(c.inflight, id)
	}
}

// take hands a poll the unexpired commands: any the last poll's answer may have lost, then
// the queue, in order. The machine skips ones it has seen.
func (c *machineConn) take() []MachineCommand {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []MachineCommand
	now := time.Now()
	for id, cmd := range c.inflight {
		if now.Before(cmd.expires) {
			out = append(out, cmd)
		} else {
			delete(c.inflight, id)
		}
	}
	slices.SortFunc(out, func(a, b MachineCommand) int { return int(a.seq - b.seq) })
	for _, cmd := range c.queue {
		if now.Before(cmd.expires) {
			out = append(out, cmd)
			c.inflight[cmd.ID] = cmd
		}
	}
	c.queue = nil
	return out
}

// command sends work to a machine and waits for its result. A command not picked up in time
// (by ctx's end, or two minutes without one) is withdrawn, and a machine that goes offline
// fails its waiters — one within its grace (machineGrace) is waited for, as its chats are. A
// command lost on the way heals with the machine's next poll (reconcileMachine).
func (e *Engine) command(ctx context.Context, machineID, typ string, payload any) error {
	_, err := e.commandData(ctx, machineID, typ, payload)
	return err
}

// post queues work for a machine without waiting for its result (withdrawn after two minutes
// untaken, healed by reconcileMachine as command's is).
func (e *Engine) post(machineID, typ string, payload any) error {
	_, _, _, err := e.enqueue(machineID, typ, payload, time.Time{}, false)
	return err
}

func (e *Engine) enqueue(machineID, typ string, payload any, deadline time.Time, wait bool) (*machineConn, MachineCommand, chan commandResult, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, MachineCommand{}, nil, err
	}
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	cmd := MachineCommand{ID: hex.EncodeToString(id), Type: typ, Payload: b, expires: time.Now().Add(2 * time.Minute), seq: commandSeq.Add(1)}
	if !deadline.IsZero() {
		cmd.expires = deadline
	}
	c := e.conn(machineID)
	var ch chan commandResult
	c.mu.Lock()
	c.queue = append(c.queue, cmd)
	if wait {
		ch = make(chan commandResult, 1)
		c.waiters[cmd.ID] = ch
	}
	c.mu.Unlock()
	select {
	case c.notify <- struct{}{}:
	default:
	}
	return c, cmd, ch, nil
}

// commandData is command, returning what the machine answered.
func (e *Engine) commandData(ctx context.Context, machineID, typ string, payload any) (json.RawMessage, error) {
	deadline, _ := ctx.Deadline()
	c, cmd, wait, err := e.enqueue(machineID, typ, payload, deadline, true)
	if err != nil {
		return nil, err
	}
	defer func() {
		c.mu.Lock()
		delete(c.waiters, cmd.ID)
		delete(c.inflight, cmd.ID)
		c.queue = slices.DeleteFunc(c.queue, func(q MachineCommand) bool { return q.ID == cmd.ID })
		c.mu.Unlock()
	}()
	tick := time.NewTicker(commandLook.get())
	defer tick.Stop()
	for {
		select {
		case r := <-wait:
			if !r.OK {
				return nil, errors.New(r.Error)
			}
			return r.Data, nil
		case <-tick.C:
			c.mu.Lock()
			online := time.Since(c.lastPoll) < machineOffline.get()
			expired := time.Now().After(cmd.expires)
			grace := c.inGraceLocked()
			c.mu.Unlock()
			if expired { // withdrawn: the machine never took it while it could have
				return nil, errors.New("the machine didn't answer in time")
			}
			if !online && !grace { // (within its grace the command waits, as the chat does)
				return nil, fmt.Errorf("the machine went offline")
			}
		case <-ctx.Done():
			return nil, fmt.Errorf("the machine didn't answer: %w", ctx.Err())
		}
	}
}

// reconcileMachine squares what a machine says it runs with what this control plane knows:
// a chat placed there that has no runtime here (either side restarted) is taken back, and
// anything else is stopped (a late start, a chat that moved on). busy (nil: the machine
// doesn't report its turns' state) and boot say which chats of its are mid-turn and whether
// the same agent process saw the drop; they set a taken-back chat's status (takeBackStatus).
func (e *Engine) reconcileMachine(m *store.Machine, running []string, busy *[]string, boot string) {
	for _, id := range running {
		if rt := e.liveRuntime(id); rt != nil {
			if rt.machine != m.ID {
				_ = e.post(m.ID, "stop", map[string]string{"thread_id": id})
			} else {
				e.dockerStillOff(m.ID, id)
			}
			continue
		}
		t, err := e.st.Thread(id)
		if err != nil || t.MachineID != m.ID {
			_ = e.post(m.ID, "stop", map[string]string{"thread_id": id})
			continue
		}
		if e.stopSent(m.ID, id) {
			continue
		}
		rt, err := e.runtimeOn(id, m.ID)
		if err != nil {
			continue
		}
		status, turnOn := "", false
		if e.userStopped(t) { // (it stays so)
			e.midTurnDropped.Delete(id)
			turnOn = busy != nil && slices.Contains(*busy, id)
			if turnOn || busy == nil { // the Stop may not have reached its turn
				rt.push(Command{Type: "cancel"})
			}
		} else if t.Status == "stopped" {
			status = e.takeBackStatus(id, busy, boot)
		}
		rt.mu.Lock()
		rt.started = time.Now()
		if status == "running" || turnOn {
			rt.busy, rt.lastWork = true, time.Now() // (the machine vouches the turn is on: the server's view matches the status, until the runner's next word)
		}
		rt.mu.Unlock()
		if status != "" {
			e.setStatus(t, status)
		}
		_ = e.st.SetSetting("fresh:"+id, "")                 // it started there, even if the answer got lost
		if p, err := e.st.Project(t.ProjectID); err == nil { // its policy may have changed meanwhile
			// per-chat: with its network grants too, so a grant made while it was away arrives (netask.go)
			_ = e.post(m.ID, "policy", map[string]any{"project_id": p.ID, "thread_id": t.ID, "policy": e.policyFor(t, p)})
		}
		e.dockerStillOff(m.ID, id)
		log.Printf("machine %s: chat %s carries on", m.Name, id)
	}
	e.machineStops.Range(func(k, v any) bool { // (gone from its report: it stopped)
		if s := v.(machineStop); s.machine == m.ID && time.Since(s.at) > stopAgainAfter && !slices.Contains(running, k.(string)) {
			e.machineStops.CompareAndDelete(k, v)
		}
		return true
	})
}

// machineStop: a stop sent to a chat's machine. Until a new start (runtimeOn) the chat isn't
// taken back from the machine's report, which may be from before the stop reached it.
type machineStop struct {
	machine string
	at      time.Time
}

// stopAgainAfter: a chat still reported this long after its stop was sent gets another (that
// one was lost).
const stopAgainAfter = 30 * time.Second

func (e *Engine) stopOnMachine(machineID, threadID string) {
	e.machineStops.Store(threadID, machineStop{machineID, time.Now()})
	_ = e.post(machineID, "stop", map[string]string{"thread_id": threadID})
}

// stopSent: the chat was stopped on the machine and not started since.
func (e *Engine) stopSent(machineID, threadID string) bool {
	v, ok := e.machineStops.Load(threadID)
	if !ok || v.(machineStop).machine != machineID {
		return false
	}
	// (swapped, so a start that came meanwhile isn't stopped)
	if time.Since(v.(machineStop).at) > stopAgainAfter && e.machineStops.CompareAndSwap(threadID, v, machineStop{machineID, time.Now()}) {
		_ = e.post(machineID, "stop", map[string]string{"thread_id": threadID})
	}
	return true
}

// takeBackStatus: the status a chat taken back from its machine's report gets when it was
// taken as stopped. "running" when its turn was on when the machine took it as gone and
// still is: the machine vouches for it (it reports which of its chats are mid-turn, and
// the same agent process saw the drop), or it can't say (an older machine reports no turn
// state, or its agent restarted and lost its own — the drop is remembered). "idle" when
// the turn ended meanwhile (the machine says so) or was never on (nothing says it was).
func (e *Engine) takeBackStatus(chatID string, busy *[]string, boot string) string {
	dropped, was := e.midTurnDropped.LoadAndDelete(chatID)
	listed := busy != nil && slices.Contains(*busy, chatID)
	if !was {
		if listed { // (the machine says a turn is on)
			return "running"
		}
		return "idle"
	}
	if busy == nil || dropped.(string) != boot {
		return "running" // (the machine can't vouch for its turns' state: the drop stands)
	}
	if listed {
		return "running"
	}
	return "idle" // (the same agent process says the turn ended)
}

// dockerStillOff: a chat of a project whose Docker was turned off while its machine was away
// loses its Docker now (the machine's answer to the switch got lost); likewise its browser
// (a running one is told of by browserStillOff, from the machine's report).
func (e *Engine) dockerStillOff(machineID, threadID string) {
	t, err := e.st.Thread(threadID)
	if err != nil {
		return
	}
	p, err := e.st.Project(t.ProjectID)
	if err != nil {
		return
	}
	if !dockerOn(p) {
		e.dockerChats.Store(threadID, false)
		_ = e.post(machineID, "resource", map[string]string{"thread_id": threadID, "kind": KindDocker, "action": "detach", "why": chatvm.WhySwitchedOff})
	}
	if !browserOn(p) {
		e.browserChats.Store(threadID, false)
		_ = e.post(machineID, "resource", map[string]string{"thread_id": threadID, "kind": KindBrowser, "action": "detach", "why": chatweb.WhySwitchedOff})
	}
}

func policyPayload(p *store.Project) map[string]any {
	return map[string]any{"project_id": p.ID, "policy": NetPolicy{Network: p.Network, Allow: p.Allow}}
}

// ---------- the pool ----------

// MachineView is a machine as the app shows it.
type MachineView struct {
	store.Machine
	Online  bool `json:"online"`
	Running int  `json:"running"` // chats live there that count against capacity (machineLoad)
	// Orchestrators are the projects' main chats live there, which take none of it
	Orchestrators int  `json:"orchestrators"`
	Removing      bool `json:"removing"` // drained, then removed once its chats are done
	// Disk is the disk its images and chats go on, from a recent reading (absent until one)
	Disk *MachineDisk `json:"disk,omitempty"`
	// Outdated: it runs another build and was told to update itself; with self_update false
	// it can't: "outdated: update it by hand" (absent while it fits)
	Outdated *MachineOutdated `json:"outdated,omitempty"`
	// Capability: what it can run beside its chats (resources.go; an older machine: docker
	// tier none, "update it"). Its presence is how apps know the server has chat resources.
	Capability Capability `json:"capability"`
	// Resources: the totals of what runs and is kept there (resources.go)
	Resources ResTotals `json:"resources"`
	// Docker is its Docker: version, source, and what Set up again would change (notices);
	// absent until a reading
	Docker *DockerHost `json:"docker,omitempty"`
	// Pressure: how hard it is pressed, from the last sample (every 30 s; absent offline, and
	// until the first)
	Pressure *Pressure `json:"pressure,omitempty"`
}

// ensureLocalMachine makes this computer a member of the pool (New calls it), so it can be
// given a capacity and labels, or drained, like the others.
func (e *Engine) ensureLocalMachine() error {
	if _, err := e.st.Machine(store.LocalMachine); err == nil {
		return nil
	}
	return e.st.CreateLocalMachine(max(4, e.cfg.MaxActive))
}

func (e *Engine) Machines() ([]MachineView, error) {
	ms, err := e.st.Machines()
	if err != nil {
		return nil, err
	}
	out := make([]MachineView, 0, len(ms))
	for _, m := range ms {
		if m.ID == store.LocalMachine {
			m.Info.TailscaleVersion = e.localTailscaleVersion() // read here: it never says hello
		}
		id := m.ID
		rs := e.resourcesOf(func(r Resource) bool { return r.MachineID == id })
		chats, leads := e.machineLoad(m.ID)
		out = append(out, MachineView{Machine: m, Online: e.machineOnline(m.ID), Running: chats, Orchestrators: leads,
			Removing: e.st.Setting("remove_machine:"+m.ID) == "1", Disk: e.machineDisk(m.ID), Outdated: e.outdatedShown(m.ID),
			Capability: e.capabilityOf(m.ID), Resources: Totals(rs, e.sharedOf(m.ID)), Docker: e.machineDocker(&m),
			Pressure: e.machinePressure(m.ID)})
	}
	return out, nil
}

// MachineTokenLife is how long a machine token lasts before it must rotate, and the
// rotate-only grace after that: an expired token serves hello, the rotation and the binary
// download alone (the machine rotates at its next hello; an outdated one updates first), and
// after the grace only the Owner's rotate or re-enrol works.
const (
	MachineTokenLife  = 90 * 24 * time.Hour
	MachineTokenGrace = 30 * 24 * time.Hour
	// machineRotateHeadsUp: hello says rotate_required this long before expiry, so a machine
	// rotates on its own before its token dies rather than after.
	machineRotateHeadsUp = 7 * 24 * time.Hour
)

// RotateMachineToken is an Owner's rotation: the machine gets a new token, shown once. The
// old token ends at once — and the requests already open on it end with it (and any that
// passed the token check and hadn't registered yet are checked again: MachineTokenGate) —
// so the machine has to pick the new one up. A notice that someone else may hold the token
// (machineRotationRefused) is settled by it. (A machine's own rotation is its route's:
// store.RotateOwnMachineToken.)
func (e *Engine) RotateMachineToken(id string) (string, error) {
	tok, err := e.st.IssueMachineToken(id)
	if err != nil {
		return "", err
	}
	e.cancelMachineReqs(id) // the old token ends at once: what's open on it ends too
	e.clearResourceNotices(id, machineNoticeKind, machineNoticeCause)
	e.mreqMu.Lock()
	delete(e.mrefused, id) // (a refusal after this is a new one: told at once)
	e.mreqMu.Unlock()
	// the audit row is the caller's (it knows the actor)
	e.machinesChanged()
	return tok, nil
}

// The inbox notice a refused rotation raises (resourceNotice: kind "resource", one per
// machine while it lasts; both apps show its title and text, and open Machines from it).
const (
	machineNoticeKind  = "machine"
	machineNoticeCause = "token"
)

// machineRotationRefused records a machine's own rotation the control plane refused — another
// rotation in flight, a token already replaced, a token that isn't due: the machine's agent
// does none of these by itself, so someone besides the machine may hold its token. It is
// audited, and the Owner is told with an inbox notice (Settings → Machines' rotate settles
// it): a thief who rotated first is otherwise the machine from then on, unseen. Each reason
// is recorded at most once a minute per machine (until the Owner rotates): whoever holds the
// token can ask as often as it likes, and a refusal per request would push every other event
// out of the audit's bounded view and raise the notice again each time the Owner closes it.
func (e *Engine) machineRotationRefused(m *store.Machine, detail, ip, why string) {
	now := time.Now()
	e.mreqMu.Lock()
	last, seen := e.mrefused[m.ID][why]
	due := !seen || now.Sub(last) >= machineRefusalEvery
	if due {
		if e.mrefused == nil {
			e.mrefused = map[string]map[string]time.Time{}
		}
		if e.mrefused[m.ID] == nil {
			e.mrefused[m.ID] = map[string]time.Time{}
		}
		e.mrefused[m.ID][why] = now
	}
	e.mreqMu.Unlock()
	if !due {
		return
	}
	e.st.LogAuthAudit(m.ID, "machine", detail+" refused ("+why+")", "refused", ip)
	log.Printf("machine %s (%s): a rotation of its token was refused from %s: %s", m.ID, m.Name, ip, why)
	e.resourceNotice(m.ID, machineNoticeKind, machineNoticeCause, "Someone else may hold "+cmp.Or(m.Name, m.ID)+"'s token",
		"A rotation of this machine's token was refused from "+ip+": "+why+". The machine itself never asks that way, so its token may have been copied. Rotate its token in Settings → Machines and put the new one on the machine.")
}

// machineRefusalEvery: how often one reason for refusing a machine's rotation is recorded.
const machineRefusalEvery = time.Minute

// machineTokenAgeOf is how old a machine's token is, from its loaded row (0 before token
// rotation began: its 90 days start at its first use under the scheme).
func machineTokenAgeOf(m *store.Machine) time.Duration {
	if m.TokenIssued == 0 {
		return 0
	}
	return time.Since(time.UnixMilli(m.TokenIssued))
}

// machineReqGuard registers a machine request in flight and returns its context (the
// request's, cancellable) and the function to run when the request ends. An Owner's rotation
// — which ends the token at once — cancels them all, the way revoking a device closes its
// streams: a stolen token keeps nothing that was already open on it. gen is the rotations'
// generation read before the request's token lookup (machineReqGen): stale says a rotation ran
// since, so its cancel may have missed this request, and the caller checks the token again
// (registered by then, so a later rotation cancels it).
func (e *Engine) machineReqGuard(r *http.Request, machineID string, gen uint64) (ctx context.Context, done func(), stale bool) {
	ctx, cancel := context.WithCancel(r.Context())
	e.mreqMu.Lock()
	if e.mreqs == nil {
		e.mreqs = map[string]map[uint64]context.CancelFunc{}
	}
	e.mreqSeq++
	id := e.mreqSeq
	set := e.mreqs[machineID]
	if set == nil {
		set = map[uint64]context.CancelFunc{}
		e.mreqs[machineID] = set
	}
	set[id] = cancel
	stale = e.mreqGen != gen
	e.mreqMu.Unlock()
	var once sync.Once
	return ctx, func() {
		once.Do(func() {
			e.mreqMu.Lock()
			delete(e.mreqs[machineID], id)
			if len(e.mreqs[machineID]) == 0 {
				delete(e.mreqs, machineID)
			}
			e.mreqMu.Unlock()
			cancel()
		})
	}, stale
}

// machineReqGen is the Owner rotations' generation (cancelMachineReqs bumps it): read before a
// request's token lookup, it tells the request's registration whether a rotation ran between.
func (e *Engine) machineReqGen() uint64 {
	e.mreqMu.Lock()
	defer e.mreqMu.Unlock()
	return e.mreqGen
}

// cancelMachineReqs cancels the requests in flight on a machine (an Owner's rotation ends the
// token they carry; it runs after the new token is stored), and bumps the generation in the
// same step, so a request that looked its token up before the rotation and registers after
// this checks it again.
func (e *Engine) cancelMachineReqs(machineID string) {
	e.mreqMu.Lock()
	e.mreqGen++
	set := e.mreqs[machineID]
	delete(e.mreqs, machineID)
	e.mreqMu.Unlock()
	for _, cancel := range set {
		cancel()
	}
}

// machineOnline: the machine can take work (placement, consults, usage, storage, its tidying):
// it polled lately and its agent hasn't said it's stopping.
func (e *Engine) machineOnline(id string) bool {
	return id == store.LocalMachine || e.conn(id).available()
}

// offlineWhy words an offline machine for the apps (its usage, its storage).
func (e *Engine) offlineWhy(id string) string {
	if e.conn(id).restarting() {
		return "the machine is offline: its service is stopping or restarting"
	}
	return "the machine is offline: it hasn't reported in for a while"
}

// machineLoad counts the chats that use a machine's capacity: live there and not over, or with
// a consult agent at work in their container. (What still has a container there is chatsOn: a
// stopped or done chat's goes a little later.) Orchestrators live there are counted apart: they
// are light and use none of it (placement.go).
func (e *Engine) machineLoad(id string) (chats, orchestrators int) {
	for _, tid := range e.chatsOn(id) {
		t, err := e.st.Thread(tid)
		switch {
		case err != nil || over(t.Status) && len(e.hostedConsults(tid)) == 0:
		case e.leanNow(t): // (one from before still has its checkout: a chat like any other)
			orchestrators++
		default:
			chats++
		}
	}
	return chats, orchestrators
}

// over: a chat in this status has no work left, though its container may still be up. (Not
// "error": it may be waiting for its model, and carries on by itself.)
func over(status string) bool { return status == "stopped" || status == "done" }

// homeMachine is where a chat's workspace and agent session are: where it last ran (chats
// from before machines existed ran here).
func (e *Engine) homeMachine(t *store.Thread) string {
	if t.MachineID == "" && exists(filepath.Join(e.threadDir(t.ID), "work")) {
		return store.LocalMachine
	}
	return t.MachineID
}

// placeChat picks the machine a chat's container starts on. A chat stays on its home
// machine (its uncommitted work and agent session are there) unless that machine is
// draining or gone, or no longer has the project's labels; it waits for an offline home
// machine rather than leave its work behind. Otherwise: the best scored of the active,
// online machines with the project's labels (placement.go).
func (e *Engine) placeChat(ctx context.Context, t *store.Thread, p *store.Project) (string, error) {
	// Machines that fit but are offline may be reconnecting (after either side restarted):
	// a new chat waits a minute for one rather than fail.
	for end := time.Now().Add(time.Minute); ; {
		m, waiting, err := e.pickMachine(ctx, t, p)
		if err == nil || !waiting || time.Now().After(end) {
			return m, err
		}
		ReportPhase(ctx, PhaseMachine, nil) // (once, then only when it changes)
		select {
		case <-ctx.Done(): // (a delete, a Stop or a Done gave the start up)
			return "", context.Cause(ctx)
		case <-time.After(time.Second):
		}
	}
}

// pickMachine is one placement attempt; waiting: no machine is free, but some that fit are
// offline.
func (e *Engine) pickMachine(ctx context.Context, t *store.Thread, p *store.Project) (string, bool, error) {
	ms, err := e.st.Machines()
	if err != nil {
		return "", false, err
	}
	fits := func(m store.Machine) bool {
		if m.State != "active" {
			return false
		}
		for _, l := range p.MachineLabels {
			if !slices.Contains(m.Labels, l) {
				return false
			}
		}
		return true
	}
	home := e.homeMachine(t)
	needs := chatNeeds(t, p)
	unfit := "" // why a machine that fits otherwise was skipped
	var candidates []store.Machine
	offline := false
	for _, m := range ms {
		if !fits(m) {
			continue
		}
		if m.ID == home {
			if !e.machineOnline(m.ID) {
				ReportPhase(ctx, PhaseMachine, nil)
			}
			if !e.machineOnline(m.ID) && !e.awaitMachine(ctx, m.ID, e.machineWait(m.ID)) {
				return "", false, fmt.Errorf("its machine (%s) is offline: the chat continues when it's back, or drain that machine in Settings → Machines to move the chat (its uncommitted work stays behind)", m.Name)
			}
			return m.ID, false, nil
		}
		if why := cantRun(m, needs); why != "" {
			unfit = why
			continue
		}
		if !e.machineOnline(m.ID) {
			offline = true
			continue
		}
		candidates = append(candidates, m)
	}
	if len(candidates) == 0 {
		if unfit != "" && !offline {
			return "", false, fmt.Errorf("no machine can run this chat: %s", unfit)
		}
		if len(p.MachineLabels) > 0 {
			return "", offline, fmt.Errorf("no online machine has the labels this project needs (%v)", p.MachineLabels)
		}
		return "", offline, fmt.Errorf("no machine is available to run this chat")
	}
	return e.placeNew(t, p, candidates), false, nil
}

// chatNeeds are the resource kinds a new chat of p has to have on its machine: what the project
// turned on, never what is on by default.
func chatNeeds(t *store.Thread, p *store.Project) []string {
	if leanChat(t) || isConsult(t) {
		return nil
	}
	var kinds []string
	if androidOn(p) {
		kinds = append(kinds, KindAndroid)
	}
	return kinds
}

// tidyCant bounds what a machine says it can never run.
func tidyCant(said map[string]string) map[string]string {
	var out map[string]string
	for _, k := range []string{KindDocker, KindAndroid, KindBrowser} {
		if why := clip(said[k], 200); why != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = why
		}
	}
	return out
}

// cantRun is why m can never run one of kinds ("": it may; a machine that doesn't say is taken as
// one that can).
func cantRun(m store.Machine, kinds []string) string {
	for _, k := range kinds {
		if why := m.Info.Cant[k]; why != "" {
			return fmt.Sprintf("%s: %s", m.Name, why)
		}
	}
	return ""
}

// machineWait: how long placement waits for an offline home machine: the rest of its grace
// for one within it (its containers are taken as still running there: a start or a message
// waits for it rather than fail), the minute for one outside it (a restart is back within
// seconds).
func (e *Engine) machineWait(id string) time.Duration {
	if left := e.conn(id).graceLeft(); left > 0 {
		return left
	}
	return time.Minute
}

// awaitMachine waits a while for a machine to come online (it reconnects within seconds
// after either side restarts).
func (e *Engine) awaitMachine(ctx context.Context, id string, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); {
		if e.machineOnline(id) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
	return false
}

// restartWait: how long work for a chat already on a machine (its start there, its workspace's
// check, a consult in its container) waits for a machine whose agent said it's stopping. A
// restart is back in about a second; a stop isn't, and the work fails as for any offline
// machine.
var restartWait = 10 * time.Second

// machineReady: the machine is online, or its agent is restarting and came back within
// restartWait. For work on what is already there: before the goodbye such work was queued and
// taken by the restart's new process, and it mustn't fail for the second a restart takes.
func (e *Engine) machineReady(ctx context.Context, id string) bool {
	if e.machineOnline(id) {
		return true
	}
	return e.conn(id).restarting() && e.awaitMachine(ctx, id, restartWait)
}

// CreateMachine adds a machine to the pool and returns the token it connects with.
func (e *Engine) CreateMachine(name string, labels []string, capacity int) (*store.Machine, string, error) {
	if capacity <= 0 {
		capacity = 4
	}
	return e.st.CreateMachine(name, CleanLabels(labels), capacity)
}

// CleanLabels normalises machine labels: lower case, trimmed, no duplicates, at most 20
// of up to 40 characters each.
func CleanLabels(labels []string) []string {
	out := []string{}
	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		if l != "" && len(l) <= 40 && !slices.Contains(out, l) && len(out) < 20 {
			out = append(out, l)
		}
	}
	return out
}

// UpdateMachine changes a machine's name, labels, capacity, price or state (active | draining),
// and tells every app.
func (e *Engine) UpdateMachine(m *store.Machine) error {
	if err := CheckMachine(m); err != nil {
		return err
	}
	prev, err := e.st.Machine(m.ID)
	if err != nil {
		return err
	}
	if err := e.st.UpdateMachine(m); err != nil {
		return err
	}
	defer e.machinesChanged()
	if prev.DockerNoVM != m.DockerNoVM {
		id, on := m.ID, m.DockerNoVM
		e.goBG(func() { e.applyNoVM(id, on) })
	}
	if prev.DockerCacheMax != m.DockerCacheMax {
		id, n := m.ID, m.DockerCacheMax
		e.goBG(func() { e.applyCacheMax(id, n) })
	}
	if m.State == "active" { // taking it back cancels a removal
		return e.st.SetSetting("remove_machine:"+m.ID, "")
	}
	return nil
}

// CheckMachine checks a machine's settings as UpdateMachine takes them (its labels cleaned),
// saving nothing.
func CheckMachine(m *store.Machine) error {
	if m.State != "active" && m.State != "draining" {
		return fmt.Errorf("state is active or draining")
	}
	if m.Capacity < 1 || m.Capacity > 256 {
		return fmt.Errorf("capacity is 1 to 256 chats")
	}
	if !(m.Price >= 0 && m.Price <= maxPrice) { // (NaN fails both)
		return fmt.Errorf("the price per hour is 0 to %d", maxPrice)
	}
	if m.DockerCacheMax != 0 && (m.DockerCacheMax < minCacheMax || m.DockerCacheMax > maxCacheMax) {
		return fmt.Errorf("the image cache keeps 1 GiB to 64 TiB (0: the default, 20 GiB)")
	}
	m.Labels = CleanLabels(m.Labels)
	return nil
}

// applyNoVM gives a machine its "Docker without a VM" (docker_no_vm): this server's own VMs'
// manager, or the machine's agent (told again at each of its connections: machineapi.go).
// Off, its chats' compose engines stop.
func (e *Engine) applyNoVM(machineID string, on bool) {
	if machineID == store.LocalMachine {
		if e.vms == nil {
			return
		}
		ctx, cancel := context.WithTimeout(e.bgCtx, time.Minute)
		defer cancel()
		if _, err := e.vms.SetNoVM(ctx, on); err != nil {
			log.Printf("docker for agents: docker without a VM: %v", err)
		}
		e.capabilityChanged(machineID, toCapability(e.vms.Capability()))
		e.machinesChanged()
		return
	}
	_ = e.post(machineID, "resource", noVMPayload(on)) // (its next report has the capability)
}

func noVMPayload(on bool) map[string]any {
	return map[string]any{"kind": KindDocker, "action": "novm", "on": on}
}

// The registry cache's size a machine's owner may set (docker_cache_max; 0: the default).
const (
	minCacheMax = 1 << 30
	maxCacheMax = 64 << 40
)

// applyCacheMax gives a machine its registry cache's size (docker_cache_max): this server's
// own VMs' manager, or the machine's agent (told again at each of its connections:
// machineapi.go; an older one, which doesn't know it, keeps 20 GiB).
func (e *Engine) applyCacheMax(machineID string, n int64) {
	if machineID == store.LocalMachine {
		if e.vms == nil {
			return
		}
		if err := e.vms.SetCacheMax(n); err != nil {
			log.Printf("docker for agents: image cache size: %v", err)
		}
		return
	}
	_ = e.post(machineID, "resource", cacheMaxPayload(n))
}

func cacheMaxPayload(n int64) map[string]any {
	return map[string]any{"kind": KindDocker, "action": "cachemax", "max": n}
}

// RemoveMachine drains a machine: it takes no new chats, its running turns finish (its idle
// chats stop at once), and it leaves the pool once nothing runs there (reapMachines). Its
// chats continue elsewhere with their next message, from their branches. force removes it
// now: its token stops working and its chats stop here at once.
func (e *Engine) RemoveMachine(id string, force bool) (removed bool, err error) {
	if id == store.LocalMachine {
		return false, fmt.Errorf("this machine can be drained but not removed")
	}
	m, err := e.st.Machine(id)
	if err != nil {
		return false, err
	}
	m.State = "draining"
	if err := e.st.UpdateMachine(m); err != nil {
		return false, err
	}
	if err := e.st.SetSetting("remove_machine:"+id, "1"); err != nil {
		return false, err
	}
	if force {
		e.mu.Lock()
		var ids []string
		for tid, rt := range e.rts {
			if rt.machine == id {
				ids = append(ids, tid)
			}
		}
		e.mu.Unlock()
		for _, tid := range ids {
			e.StopContainer(tid)
			_ = e.st.RequeueMail(tid)
			if t, err := e.st.Thread(tid); err == nil && t.Status != "done" {
				midTurn := working(t)
				e.setStatus(t, "stopped")
				if midTurn {
					e.diedMidTurn(t, true) // (its coordinator hears: nothing else notices a chat whose runtime went with its machine)
				}
			}
		}
	}
	e.reapMachines()
	_, err = e.st.Machine(id)
	return errors.Is(err, store.ErrNotFound), nil
}

// removing: the machine leaves the pool once its chats are done.
func (e *Engine) removing(id string) bool { return e.st.Setting("remove_machine:"+id) == "1" }

// reapMachines removes drained machines marked for removal once nothing runs on them.
func (e *Engine) reapMachines() {
	ms, err := e.st.Machines()
	if err != nil {
		return
	}
	for _, m := range ms {
		if m.State == "draining" && e.removing(m.ID) && len(e.chatsOn(m.ID)) == 0 {
			_ = e.st.DeleteMachine(m.ID)
			_ = e.st.SetSetting("remove_machine:"+m.ID, "")
			e.machineConns.Delete(m.ID)
			e.forgetMachine(m.ID)
			e.machineGoneResources(m.ID) // (its uninstall stops its VMs and removes their disks)
			e.registryForget(m.ID)
			log.Printf("machine %s (%s) removed from the pool", m.ID, m.Name)
			e.machinesChanged()
		}
	}
}

// ---------- chats on machines ----------

// startRemote starts a chat on another machine: it builds the image there if needed,
// syncs the repositories and memory from here, and runs the container. It returns the image
// the machine started it from (nil: a machine that doesn't say).
func (e *Engine) startRemote(ctx context.Context, t *store.Thread, p *store.Project, spec *ChatSpec) (*BuildResult, error) {
	if !e.machineReady(ctx, t.MachineID) { // (a goodbye since it was placed: a restart is waited for)
		return nil, fmt.Errorf("its machine is offline")
	}
	rt, err := e.runtimeOn(t.ID, t.MachineID)
	if err != nil {
		return nil, err
	}
	ReportPhase(ctx, PhaseRepos, nil)
	_, claimed, err := e.claimProject(ctx, p, "") // (this computer's copies: its git runs in them)
	if err != nil {
		return nil, err
	}
	claimed()
	if err := e.prepareProject(ctx, t, p); err != nil { // the source of truth the machine syncs from
		return nil, err
	}
	// (the machine reports its own steps from here: the base image's download, the image's
	// build, then the workspace; machineapi.go)
	_ = e.st.RequeueMail(t.ID)
	e.syncRegistryLogins(t.MachineID) // (its project's registry logins for the machine's image cache, ahead of its pulls)
	data, err := e.commandData(ctx, t.MachineID, "start", spec)
	if err != nil {
		e.dropRuntime(t.ID)
		return nil, err
	}
	var res *BuildResult
	if len(data) > 0 {
		var r BuildResult
		if json.Unmarshal(data, &r) == nil && r.Tag != "" {
			res = &r
		}
	}
	rt.mu.Lock()
	rt.started = time.Now() // the machine reports it with its next poll
	rt.mu.Unlock()
	c := e.conn(t.MachineID)
	c.mu.Lock()
	c.running[t.ID] = true
	c.mu.Unlock()
	if !spec.Lean { // (a lean chat runs the base image, with no repositories)
		e.markWarmKey(t.MachineID, p.ID, e.requestKey(spec.Image)) // it built that image and fetched the repositories
	}
	e.Emit(p.ID, t.ID, "container", map[string]string{"state": "started", "machine": t.MachineID}, false)
	return res, nil
}

// pushToMachines sends a project's command once to each machine running its chats.
func (e *Engine) pushToMachines(projectID, typ string, payload any) {
	e.mu.Lock()
	targets := map[string][]string{} // machine -> its chats
	for id, rt := range e.rts {
		if rt.machine != store.LocalMachine {
			targets[rt.machine] = append(targets[rt.machine], id)
		}
	}
	e.mu.Unlock()
	for machine, ids := range targets {
		for _, id := range ids {
			if t, err := e.st.Thread(id); err == nil && t.ProjectID == projectID {
				_ = e.post(machine, typ, payload)
				break
			}
		}
	}
}

// memoryChanged refreshes the memory copy of machines running the project's chats.
func (e *Engine) memoryChanged(projectID string) {
	e.pushToMachines(projectID, "memory", map[string]string{"project_id": projectID})
}

// ProjectUpdated passes a project's new network policy to machines running its chats.
func (e *Engine) ProjectUpdated(p *store.Project) {
	e.pushToMachines(p.ID, "policy", policyPayload(p))
}
