package core

import (
	"context"
	"log"
)

// Chat containers keep running across a restart of the control plane (or a machine agent),
// an upgrade included, and are adopted when it's back. Each is labelled with the runner it
// was started with (switchboard.runner = RunnerVersion) and its image (switchboard.image). One
// that runs an older runner, or an older image than a start would now (staleImage: a new
// bootstrap script, Rebuild, a new base), is restarted when its chat is next given work while
// idle: its runner asks for work (ctl.go's /next) and mail waits, so the container is replaced
// before the mail is handed over. Nothing runs in it then (a busy chat is never interrupted);
// the agent session resumes in the new container.

func (rt *threadRT) setOldRunner(old bool) {
	rt.mu.Lock()
	rt.oldRunner = old
	rt.mu.Unlock()
}

func (rt *threadRT) setImage(image string) {
	rt.mu.Lock()
	rt.image, rt.imageKnown = image, true
	rt.mu.Unlock()
}

// imageMark is the container's image label, and whether it's known yet (a chat adopted after a
// restart learns it from its machine's next report).
func (rt *threadRT) imageMark() (string, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.image, rt.imageKnown
}

// renewDue: a restart of the container (an older runner or image) is under way (startChat
// then replaces it although it runs).
func (rt *threadRT) renewDue() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.renewing
}

// renewRunner is asked by an idle runner's request for work: when mail waits and the
// container runs an older runner or image (or an older runner has a command it doesn't know:
// /compact, /clear), the container is restarted (once at a time) and the work is left for the
// new one (true).
func (e *Engine) renewRunner(rt *threadRT) bool {
	if rt.host != "" || len(e.runningConsults(rt.id)) > 0 { // (a consult's runner, or consults run in it: consult.go)
		return false
	}
	old := rt.isOld()
	if n, _ := e.st.PendingMail(rt.id); n == 0 && !(old && rt.hasNewControl()) {
		return false
	}
	switch {
	case old:
		e.startRenewal(rt, "its next message", "an older runner")
	case e.staleImage(rt):
		e.startRenewal(rt, "its next message", "an older image")
	default:
		return false
	}
	return true
}

// renewForControl renews an idle older runner for a command it doesn't know (a busy one is
// renewed when its turn ends: renewRunner).
func (e *Engine) renewForControl(rt *threadRT) {
	if !rt.isBusy() {
		e.startRenewal(rt, "the user's action", "an older runner")
	}
}

func (e *Engine) startRenewal(rt *threadRT, why, what string) {
	if rt.host != "" || len(e.runningConsults(rt.id)) > 0 { // (a restart would end the consults running in it: consult.go)
		return
	}
	rt.mu.Lock()
	already := rt.renewing
	rt.renewing = true
	rt.mu.Unlock()
	if already {
		return
	}
	log.Printf("chat %s: its container runs %s; restarting it for %s", rt.id, what, why)
	e.goBG(func() {
		e.startChat(rt.id, false)
		rt.mu.Lock() // (a start under way elsewhere took it, or it failed: the next request tries again)
		rt.renewing = false
		rt.mu.Unlock()
	})
}

// renewedRunner: the chat's container was just started, with this runner and image.
func (e *Engine) renewedRunner(threadID, image string) {
	if rt := e.liveRuntime(threadID); rt != nil {
		rt.setOldRunner(false)
		rt.setImage(image)
		rt.mu.Lock() // (only a start ends a renewal: a machine's report doesn't)
		rt.renewing = false
		rt.mu.Unlock()
	}
}

// localChats is this control plane's running chat containers, which of them run an older
// runner, and their images.
func (e *Engine) localChats(ctx context.Context) (running, old map[string]bool, images map[string]string, err error) {
	return chatsRunning(ctx, e.hostLabel(), e.cfg.DataDir)
}

// chatsRunning is host's running chat containers (runningChats), which of them run an older
// runner than this build's, and each one's image (its switchboard.image label).
func chatsRunning(ctx context.Context, host, dataDir string) (running, old map[string]bool, images map[string]string, err error) {
	boxes, err := hostChats(ctx, host, dataDir, false)
	if err != nil {
		return nil, nil, nil, err
	}
	running, old, images = map[string]bool{}, map[string]bool{}, map[string]string{}
	for _, b := range boxes {
		running[b.Thread] = true
		if b.Runner != RunnerVersion {
			old[b.Thread] = true
		}
		images[b.Thread] = b.Image
	}
	return running, old, images, nil
}

// ChatsRunning is chatsRunning, for the machine agent (it reports the older runners and the
// images).
func ChatsRunning(ctx context.Context, host, dataDir string) (running, old map[string]bool, images map[string]string, err error) {
	return chatsRunning(ctx, host, dataDir)
}

// machineRunners takes a machine's report of which of its chats run an older runner, and
// their images.
func (e *Engine) machineRunners(machineID string, running, old []string, images map[string]string) {
	isOld := map[string]bool{}
	for _, id := range old {
		isOld[id] = true
	}
	for _, id := range running {
		if rt := e.liveRuntime(id); rt != nil && rt.machine == machineID {
			rt.setOldRunner(isOld[id])
			if !e.awaitingReport(rt) { // (a listing from before a start would name the old image)
				rt.setImage(images[id])
			}
		}
	}
}
