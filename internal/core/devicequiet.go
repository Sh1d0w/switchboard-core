package core

// Agents stop their Android device when they're done testing: each device holds up to 8 GB
// of the machine's memory. Four layers, so a device left running costs little:
//
//  1. switchboard_device_stop, which the tools' descriptions, the skill and device_start's
//     answer ask for as soon as testing is done and before handing work over;
//  2. at the end of a turn with the device still running, one note with the next turn's
//     context (once per device start, never each turn): it's still running, stop it if done;
//  3. while the chat isn't working (no turn under way), a device without adb use stops after
//     androidQuietMin minutes (5 by default; a setting), counted from its last adb use or the
//     turn's end, whichever is later; during a turn the launcher's own 20-minute rule holds;
//  4. the chat's own end (done, archived, stopped, deleted) stops it at once (cleanup.go,
//     runtime.go).
//
// A stopped device is ordinary for the agent: its next start keeps its apps and data.

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const (
	androidQuietKey        = "resources_android_quiet_min"
	DefaultAndroidQuietMin = 5
	MaxAndroidQuietMin     = 120
	quietCheckEvery        = 30 * time.Second
)

// QuietIdleReason is why a device stopped by the quiet rule.
func QuietIdleReason(min int) string {
	return fmt.Sprintf("no adb use for %d min while its chat wasn't working", min)
}

// androidQuietMin is the quiet rule's minutes (0: off, only the 20-minute rule).
func (e *Engine) androidQuietMin() int {
	v := e.st.Setting(androidQuietKey)
	if v == "" {
		return DefaultAndroidQuietMin
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > MaxAndroidQuietMin {
		return DefaultAndroidQuietMin
	}
	return n
}

func (e *Engine) setAndroidQuietMin(n int) error {
	if n < 0 || n > MaxAndroidQuietMin {
		return fmt.Errorf("android_idle_quiet_min: 0 to %d", MaxAndroidQuietMin)
	}
	return e.st.SetSetting(androidQuietKey, strconv.Itoa(n))
}

// runningDevice is a chat's Android device when it runs (ok false otherwise).
func (e *Engine) runningDevice(thread string) (Resource, bool) {
	r, err := e.resourceOf(thread, KindAndroid)
	if err != nil || r.State != ResRunning {
		return Resource{}, false
	}
	return r, true
}

// deviceTurnEnded: a chat's turn ended. The quiet rule counts from now, and a device still
// running is mentioned once per start, with the next turn's context (a note: it starts no
// turn of its own).
func (e *Engine) deviceTurnEnded(t *store.Thread) {
	if isConsult(t) { // (its host's device; the host hears that it runs once the consult has ended, consultLeftRunning)
		if host := e.resourceChat(t); host != nil {
			e.devTurnEnded.Store(host.ID, time.Now())
		}
		return
	}
	e.devTurnEnded.Store(t.ID, time.Now())
	e.remindDevice(t.ID, "")
}

// remindDevice mentions a chat's running device to it, once per start (why: what came
// before, "" its turn's end).
func (e *Engine) remindDevice(thread, why string) {
	r, ok := e.runningDevice(thread)
	if !ok {
		return
	}
	if v, ok := e.devReminded.Load(thread); ok && v.(int64) == r.StartedAt {
		return
	}
	e.devReminded.Store(thread, r.StartedAt)
	mem := ""
	if r.Memory != nil && r.Memory.Used > 0 {
		mem = fmt.Sprintf(" (%.1f GB)", float64(r.Memory.Used)/(1<<30))
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: thread, FromThread: "system", Kind: store.NoteMail,
		Body: deviceRunningNote + mem + why + ": stop it with switchboard_device_stop if you're done testing."})
}

// deviceRunningNote starts the reminder (dropped when the device stops before it's read).
const deviceRunningNote = "[Switchboard] Your Android device is still running"

// deviceStoppedNoteDrop: the device stopped; a reminder not read yet says nothing true now.
func (e *Engine) deviceStoppedNoteDrop(thread string) {
	_ = e.st.DropSystemMail(thread, deviceRunningNote)
}

// quietIdle stops the running devices of chats that aren't working and haven't used adb for
// the quiet rule's minutes (since the later of the last adb use and the turn's end).
func (e *Engine) quietIdle(ctx context.Context, now time.Time) {
	min := e.androidQuietMin()
	if min <= 0 {
		return
	}
	quiet := time.Duration(min) * time.Minute
	for _, r := range e.resourcesOf(func(r Resource) bool { return r.Kind == KindAndroid && r.State == ResRunning && !r.Stale }) {
		t, err := e.st.Thread(r.ThreadID)
		if err != nil || e.boxInTurn(t.ID) {
			continue
		}
		since := time.UnixMilli(max(r.LastUsedAt, r.StartedAt))
		if v, ok := e.devTurnEnded.Load(t.ID); ok && v.(time.Time).After(since) {
			since = v.(time.Time)
		}
		if now.Sub(since) < quiet {
			continue
		}
		if err := e.stopDeviceQuiet(ctx, r, min); err != nil {
			log.Printf("android: the quiet rule couldn't stop %s's device: %v", t.ID, err)
		}
	}
}

func (e *Engine) stopDeviceQuiet(ctx context.Context, r Resource, min int) error {
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if r.MachineID == store.LocalMachine {
		if e.devs == nil {
			return nil
		}
		return e.devs.StopWhy(cctx, r.ThreadID, ByIdle, QuietIdleReason(min))
	}
	return e.command(cctx, r.MachineID, "resource", map[string]string{"thread_id": r.ThreadID, "kind": KindAndroid, "action": "stop",
		"by": ByIdle, "quiet_min": strconv.Itoa(min)})
}

// stopDeviceWithChat: the user stopped the chat; its Android device (running, or starting)
// stops at once, its apps and data kept.
func (e *Engine) stopDeviceWithChat(thread string) {
	r, err := e.resourceOf(thread, KindAndroid)
	if err != nil || r.State == ResStopped || r.State == ResFailed {
		return
	}
	e.goBG(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := e.StopResource(ctx, thread, KindAndroid, ByChat); err != nil {
			log.Printf("android: stopping %s's device with its chat: %v", thread, err)
		}
	})
}

// runQuietIdle runs the quiet rule until ctx ends.
func (e *Engine) runQuietIdle(ctx context.Context) {
	tick := time.NewTicker(quietCheckEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			e.quietIdle(ctx, now)
		}
	}
}
