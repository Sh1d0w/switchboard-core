package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"io"
	"log"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// MachineRemovedHeader is set on the 401 a removed machine's token gets: its agent then
// uninstalls itself. A token the control plane never knew gets a bare 401 (the agent only
// stops): a wrong or restored server mustn't wipe a machine.
const MachineRemovedHeader = "X-Switchboard-Machine-Removed"

// MachineRotateHeader says a machine's token must rotate: on the 403 an expired or replaced
// token gets on a route that doesn't serve it (all but hello, the rotation and the binary
// download), and on an outdated hello's 409 when the token is due. Its agent then rotates the
// token and carries on.
const MachineRotateHeader = "X-Switchboard-Token-Rotate"

// ValidMachineToken says whether s is a machine token's shape: sbm_ + 64 hex (32 random
// bytes). Everything that accepts a token from the world — a rotate answer, a token file,
// the environment, the control plane's gate — checks it with this one function, so a control
// plane (or anything on the path when plain HTTP is allowed) can't slip newlines and further
// variables into what a machine writes and systemd reads.
func ValidMachineToken(s string) bool {
	if len(s) != 68 || !strings.HasPrefix(s, "sbm_") {
		return false
	}
	for i := 4; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// ValidRotationID: a rotation's id — the agent's random string, compared and never parsed: at
// most 64 letters, digits, - or _. The control plane and the agent (for the id it keeps beside
// its token file) check it with this one function.
func ValidRotationID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// viaPrevKey marks a request that authenticated with the token its rotation replaced (still
// within the window): only hello and the rotation get this far with it — hello says rotate,
// and the rotation's retry gets the new token.
type viaPrevKey struct{}

func machineViaPrev(r *http.Request) bool {
	v, _ := r.Context().Value(viaPrevKey{}).(bool)
	return v
}

// isRotationRoute: the machine API's routes a machine on a replaced or expired token (its
// rotate-only grace) may still call — they're how it learns of the new token and fetches it.
// (The API's binary routes are let through too: MachineTokenGate's rotation argument.)
func isRotationRoute(r *http.Request) bool {
	return r.Method == "POST" && (r.URL.Path == "/machine/v1/hello" || r.URL.Path == "/machine/v1/token/rotate")
}

// machineBearer is the token a machine request carries.
func machineBearer(r *http.Request) string {
	return strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
}

// clientAddr is the request's address without its port (the audit's ip).
func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// machineGateHook runs between a request's token lookup and its registration (tests: an
// Owner's rotation lands in that gap).
var machineGateHook func()

// MachineTokenGate is the check every machine route applies — the API's binary download
// included — in one place, so the order and the wording can't drift apart: the token's shape
// (ValidMachineToken), the lookup (MachineByToken, the replaced token's window included), the
// removed-machine check, the token's age (90 days, then a 30-day rotate-only grace, then
// nothing), and the replaced-token check. rotation says whether this request is one a machine
// on a replaced or expired token still needs: hello, the rotation itself, and the binary and
// its signature (an outdated machine updates before its new build's hello rotates; they serve
// the server's own public program). Those are let through; the rest are refused with the
// rotate header.
//
// A request let through is registered as in flight on its machine (an Owner's rotation, which
// ends the token at once, cancels it), and its token is checked again when an Owner's rotation
// ran between the lookup and the registration — so no request slips past the cancel. The
// token's clock starts at its first request when it has none, and a rotation's sealed copy of
// the token is blanked at the token's first use.
//
// On refusal the answer is written and ok is false. Otherwise it returns the machine, the
// request carrying the guarded context (and whether it arrived on the replaced token:
// machineViaPrev), and done, to call when the request ends.
func MachineTokenGate(e *Engine, w http.ResponseWriter, r *http.Request, rotation bool) (m *store.Machine, req *http.Request, done func(), ok bool) {
	tok := machineBearer(r)
	gen := e.machineReqGen() // (before the lookup: a rotation after it bumps the generation)
	m, viaPrev, ok := machineTokenCheck(e, w, tok, rotation)
	if !ok {
		return nil, nil, nil, false
	}
	if machineGateHook != nil {
		machineGateHook()
	}
	ctx, done, stale := e.machineReqGuard(r, m.ID, gen)
	if stale {
		// an Owner's rotation ran after the lookup and before the registration: its cancel
		// missed this request, so the token is looked up again (refused if it's gone)
		m2, v2, ok := machineTokenCheck(e, w, tok, rotation)
		if !ok || m2.ID != m.ID {
			done()
			if ok {
				http.Error(w, "unknown machine", http.StatusUnauthorized)
			}
			return nil, nil, nil, false
		}
		m, viaPrev = m2, v2
	}
	if m.TokenIssued == 0 {
		// a token without a clock yet (enrolled, or from before rotation): its 90 days begin
		// at its first request — a hello that never gets through (a version mismatch, a
		// refusal) doesn't strand the clock at zero. A rotated token's begin at its issue.
		_ = e.st.StampMachineTokenIssued(m.ID)
	}
	if !viaPrev && m.TokenPending {
		// the machine uses the token its rotation gave it: the sealed copy kept for a retry
		// of a lost answer has served its purpose
		_ = e.st.ConfirmMachineToken(m.ID, tok)
	}
	if viaPrev {
		ctx = context.WithValue(ctx, viaPrevKey{}, true)
	}
	return m, r.WithContext(ctx), done, true
}

// machineTokenCheck is the gate's token check (MachineTokenGate): on refusal the answer is
// written and ok is false.
func machineTokenCheck(e *Engine, w http.ResponseWriter, tok string, rotation bool) (m *store.Machine, viaPrev, ok bool) {
	if !ValidMachineToken(tok) {
		http.Error(w, "unknown machine", http.StatusUnauthorized)
		return nil, false, false
	}
	m, viaPrev, err := e.st.MachineByToken(tok)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			if id, name, rerr := e.st.RemovedMachine(tok); rerr == nil {
				// removed from the pool here: still a 401 (an older agent stops on it), and
				// the header tells a newer one to uninstall itself
				log.Printf("machine %s (%s), removed from the pool, connected: it is told to uninstall itself", id, name)
				w.Header().Set(MachineRemovedHeader, "1")
				http.Error(w, "this machine was removed from the pool", http.StatusUnauthorized)
				return nil, false, false
			}
			if e.requireEmpty() == nil {
				// a new control plane, perhaps about to be restored from a backup that knows
				// this machine: it waits, rather than take this for being removed
				http.Error(w, "this control plane is new and doesn't know any machines yet", http.StatusServiceUnavailable)
			} else {
				// the agent waits and asks again (its Owner may re-place its token): only the
				// removed header above stops it for good
				http.Error(w, "unknown machine (was it removed from the pool?)", http.StatusUnauthorized)
			}
			return nil, false, false
		}
		http.Error(w, "try again", http.StatusServiceUnavailable)
		return nil, false, false
	}
	if age := machineTokenAgeOf(m); age > MachineTokenLife {
		switch {
		case age > MachineTokenLife+MachineTokenGrace:
			http.Error(w, "this machine's token has expired: its Owner must rotate it (Settings → Machines) or enrol this machine again", http.StatusUnauthorized)
			return nil, false, false
		case !rotation:
			w.Header().Set(MachineRotateHeader, "1")
			http.Error(w, "this machine's token has expired: rotate it", http.StatusForbidden)
			return nil, false, false
		}
	}
	if viaPrev && !rotation {
		// A token replaced minutes ago (its rotation window still open): the machine missed
		// the new one — hello says rotate (its retry gets the same token), and the other
		// routes answer the rotate 403 rather than serve a credential on its way out. (Its
		// age was reset when the new token issued, so the grace check above can't see this:
		// the replaced token is told apart here.)
		w.Header().Set(MachineRotateHeader, "1")
		http.Error(w, "this machine's token was replaced: rotate it", http.StatusForbidden)
		return nil, false, false
	}
	return m, viaPrev, true
}

// MachineAPI serves /machine/v1/ to the machines in the pool. It takes only machine tokens
// (which work nowhere else), and a machine reaches only the chats placed on it and their
// projects.
func (e *Engine) MachineAPI() http.Handler {
	mux := http.NewServeMux()
	type handler func(w http.ResponseWriter, r *http.Request, m *store.Machine)
	auth := func(h handler) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			// (in flight on this machine once through: an Owner's rotation, which ends the
			// token at once, cancels it, the way revoking a device closes its streams)
			m, r, done, ok := MachineTokenGate(e, w, r, isRotationRoute(r))
			if !ok {
				return
			}
			defer done()
			h(w, r, m)
		}
	}
	// a chat placed on this machine
	chat := func(h func(w http.ResponseWriter, r *http.Request, m *store.Machine, t *store.Thread, rt *threadRT)) http.HandlerFunc {
		return auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
			t, err := e.st.Thread(r.PathValue("tid"))
			rt := e.liveRuntime(r.PathValue("tid"))
			if err != nil || rt == nil || rt.machine != m.ID || t.MachineID != m.ID {
				http.Error(w, "this chat doesn't run on this machine", http.StatusForbidden)
				return
			}
			h(w, r, m, t, rt)
		})
	}
	// a project with a chat on this machine
	project := func(h func(w http.ResponseWriter, r *http.Request, m *store.Machine, p *store.Project)) http.HandlerFunc {
		return auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
			p, err := e.st.Project(r.PathValue("pid"))
			if err != nil || !e.machineHasProject(m.ID, p.ID) {
				http.Error(w, "no chat of this project runs on this machine", http.StatusForbidden)
				return
			}
			h(w, r, m, p)
		})
	}

	mux.HandleFunc("POST /machine/v1/hello", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		var req struct {
			Info        store.MachineInfo `json:"info"`
			Boot        string            `json:"boot"`
			UpdateError string            `json:"update_error"` // why its last try to update failed (newer agents)
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "bad hello", http.StatusBadRequest)
			return
		}
		// a machine runs this very build: one that differs replaces itself with the binary served
		// here (and restarts). For a machine on another system or CPU that one is downloaded first
		// (machinerelease.go): while it isn't here, one with this runner and protocol is taken as
		// it is, and updated once it is.
		other := otherPlatform(req.Info.OS, req.Info.Arch)
		fits := req.Info.Version == Version && (other || SameBuild(req.Info.Build))
		behind := fits && machineBehind(req.Info)
		if behind && e.conn(m.ID).toUpdate() {
			fits = false
		}
		// One nearing expiry (or in the grace) is told to rotate, so it does before its token
		// dies rather than after. One on the token its rotation replaced (its answer was
		// lost) is told to rotate too: its retry, with the rotation id it started with, gets
		// the same token — the old one dies at the window's end, so it can't carry on with it.
		rotateRequired := machineViaPrev(r) || machineTokenAgeOf(m) > MachineTokenLife-machineRotateHeadsUp
		if !fits {
			if rotateRequired {
				// an outdated machine that is also due rotates first (a newer agent reads the
				// header on this 409), then updates; an older agent updates first — the
				// binary routes serve a token in its grace — and its new build's hello rotates
				w.Header().Set(MachineRotateHeader, "1")
			}
			o := &MachineOutdated{Build: clip(firstNonEmpty(req.Info.Build, req.Info.Version), 80), OS: clip(req.Info.OS, 20), Arch: clip(req.Info.Arch, 20), SelfUpdate: true, Since: time.Now().Unix()}
			why := strings.Map(func(r rune) rune { // (a terminal prints it: no escape sequences)
				if hiddenRune(r) {
					return -1
				}
				return r
			}, req.UpdateError)
			if why = strings.Join(strings.Fields(why), " "); why != "" {
				o.Reason = clip("its last try failed: "+why, 300)
			}
			said := fmt.Sprintf("this machine runs a different Switchboard (%s; the control plane runs %s)", firstNonEmpty(req.Info.Build, req.Info.Version), firstNonEmpty(Build, Version))
			if other {
				if err := cantFollow(req.Info); err != nil {
					o.SelfUpdate, o.Reason = false, clip(err.Error(), 300)
					said += ": update it by hand: " + o.Reason
				} else {
					_, _ = e.machineReleaseJob(platformOf(o.OS, o.Arch)) // (it asks for it next)
				}
			}
			if e.conn(m.ID).setOutdated(o) { // (shown in the Machines pane)
				e.machinesChanged()
			}
			http.Error(w, said, http.StatusConflict)
			return
		}
		e.conn(m.ID).setOutdated(nil) // (machinesChanged below)
		req.Info.Docker = tidyDockerHost(req.Info.Docker)
		req.Info.Provider, req.Info.Cant = clip(req.Info.Provider, 40), tidyCant(req.Info.Cant)
		e.dockerSeen.Delete(m.ID) // (what it said now is newer)
		_ = e.st.MachineSeen(m.ID, req.Info)
		e.registryHello(m.ID) // (a new agent process holds no registry logins: its polls say what it holds)
		wasLeaving, greeted := e.conn(m.ID).hello(clip(req.Boot, 64))
		if behind {
			e.updateBehind(m.ID, platformOf(req.Info.OS, req.Info.Arch), greeted)
		}
		if wasLeaving {
			// back from a stop or restart it said. A quick one never read as gone quiet
			// (machinePolled), so what waits for a machine coming online is started here
			e.machineBack(m.ID)
		}
		// The agent (re)started: its chats' network policies may have changed meanwhile —
		// its project's for each, and each chat's own too: a grant made while it was away
		// rides along (netask.go; a per-chat push an older machine reads as the project's).
		sent := map[string]bool{}
		for _, id := range e.chatsOn(m.ID) {
			if t, err := e.st.Thread(id); err == nil {
				if p, err := e.st.Project(t.ProjectID); err == nil {
					if !sent[p.ID] {
						sent[p.ID] = true
						_ = e.post(m.ID, "policy", policyPayload(p))
					}
					_ = e.post(m.ID, "policy", map[string]any{"project_id": p.ID, "thread_id": t.ID, "policy": e.policyFor(t, p)})
				}
			}
		}
		_ = e.post(m.ID, "resource", noVMPayload(m.DockerNoVM)) // (its Docker without a VM, as the owner set it)
		_ = e.post(m.ID, "resource", cacheMaxPayload(m.DockerCacheMax))
		e.machineGC(m.ID) // drop what was deleted or finished while it was away
		e.machinesChanged()
		if e.ResourceSettings().DockerKeep { // "New machines set it up" (resources.go: a no-op where it's there)
			id := m.ID
			e.goBG(func() {
				time.Sleep(5 * time.Second) // (after its first report: it says what it can run)
				if c := e.capabilityOf(id); c.Docker != nil && chatvm.Runs(c.Docker.Tier) && e.machineOnline(id) {
					_ = e.prepareOn(id, KindDocker)
				}
			})
		}
		e.androidHello(m.ID)
		writeJSON(w, 200, map[string]any{"machine_id": m.ID, "name": m.Name, "rotate_required": rotateRequired})
	}))

	// A machine rotates its own token (protocol 6): the control plane says to at its hello
	// (rotate_required, or the rotate header on its 409), or a route answers 403 with the rotate
	// header. The contract (security-model.md, "Pool machines"):
	//   - the body carries rotation_id (a random string of at most 64 letters, digits, - or _:
	//     ValidRotationID), else 400;
	//   - 200 {"ok":true,"token":"sbm_…"}: the new token, shown once. A retry with the same
	//     rotation id within the 10-minute window — the answer was lost, so it may carry the
	//     token it replaced — gets the same token, until the new token's first use;
	//   - 409: a rotation under another id is in flight, or the token was already replaced
	//     (its new one is in use); 403 (no rotate header): the token isn't due. Each is a sign
	//     someone besides the machine holds its token: refused, audited, and the Owner is told
	//     (an inbox notice on the machine, until the Owner rotates its token);
	//   - the token it replaces serves hello and this route for the window, and nothing else.
	mux.HandleFunc("POST /machine/v1/token/rotate", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		var req struct {
			RotationID string `json:"rotation_id"`
			Boot       string `json:"boot"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			http.Error(w, "bad rotation request", http.StatusBadRequest)
			return
		}
		rid := strings.TrimSpace(req.RotationID)
		if !ValidRotationID(rid) {
			http.Error(w, "a rotation carries a rotation id: a random string of at most 64 letters, digits, - or _", http.StatusBadRequest)
			return
		}
		detail := "rotated"
		if machineViaPrev(r) {
			detail = "rotated (replaced token)" // the machine's answer was lost: it retries with the old one
		}
		if boot := clip(strings.TrimSpace(req.Boot), 64); boot != "" {
			detail += " (boot " + boot + ")"
		}
		ip := clientAddr(r)
		// the due date: hello's rotate_required and a route's rotate 403 both come at
		// MachineTokenLife minus the heads-up (or in the grace) — that's when a machine rotates
		dueBefore := time.Now().Add(-(MachineTokenLife - machineRotateHeadsUp)).UnixMilli()
		tok, retry, err := e.st.RotateOwnMachineToken(m.ID, machineBearer(r), rid, dueBefore)
		switch {
		case err == nil && retry:
			e.st.LogAuthAudit(m.ID, "machine", detail+" (retry)", "ok", ip)
			writeJSON(w, 200, map[string]any{"ok": true, "token": tok})
		case err == nil:
			e.st.LogAuthAudit(m.ID, "machine", detail, "ok", ip)
			e.machinesChanged() // (its rotation date)
			writeJSON(w, 200, map[string]any{"ok": true, "token": tok})
		case errors.Is(err, store.ErrRotationInFlight):
			e.machineRotationRefused(m, detail, ip, "another rotation of its token is in flight")
			http.Error(w, "a rotation is in flight for this machine: retry it with the rotation id it started with", http.StatusConflict)
		case errors.Is(err, store.ErrTokenReplaced):
			e.machineRotationRefused(m, detail, ip, "the token it carried was already replaced, and the new one is in use")
			http.Error(w, "this machine's token was already replaced", http.StatusConflict)
		case errors.Is(err, store.ErrRotationNotDue):
			e.machineRotationRefused(m, detail, ip, "its token isn't due to rotate yet")
			http.Error(w, "this machine's token doesn't need rotating yet", http.StatusForbidden)
		default:
			http.Error(w, "try again", http.StatusServiceUnavailable)
		}
	}))

	// What the machine's chats hold beside their containers (resources.go): every resource,
	// its shared items and what it can run, on each change and every minute.
	mux.HandleFunc("POST /machine/v1/resources", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		var rep MachineResourceReport
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&rep); err != nil {
			http.Error(w, "bad report", http.StatusBadRequest)
			return
		}
		if rep.TooLarge() {
			http.Error(w, "report too large", http.StatusBadRequest)
			return
		}
		e.machineResourceReport(m, rep)
		w.WriteHeader(http.StatusNoContent)
	}))

	// The agent says it's stopping (its service stopped or restarting): the machine is offline at
	// once, so nothing new is placed there until its next hello. Its chats' containers keep
	// running meanwhile, as far as the control plane is concerned, for machineOffline: a
	// restart's new process reports them again (and takes the commands still queued).
	mux.HandleFunc("POST /machine/v1/bye", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		var req struct {
			Boot string `json:"boot"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			http.Error(w, "bad goodbye", http.StatusBadRequest)
			return
		}
		if e.conn(m.ID).bye(clip(req.Boot, 64)) {
			log.Printf("machine %s (%s): its agent is stopping: offline until it says hello again", m.ID, m.Name)
			e.machinesChanged()
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	// A machine's upload of a chat's device's screen, for the viewer waiting for it
	// (screen.go): it returns when the viewer is done.
	mux.HandleFunc("POST /machine/v1/t/{tid}/screen/{sid}", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		if err := e.ScreenUpload(r.Context(), m, r.PathValue("tid"), r.PathValue("sid"), r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	// A machine's dial for the input stream of a viewer in control of a chat's browser
	// (browsercontrol.go): it lasts as long as control does. Never logged.
	mux.HandleFunc("GET /machine/v1/t/{tid}/input/{cid}", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		rc := http.NewResponseController(w)
		flush := func() error {
			_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
			return rc.Flush()
		}
		begun := false
		err := e.BrowserInputStream(r.Context(), m, r.PathValue("tid"), r.PathValue("cid"), w, flush, func() {
			begun = true
			w.Header().Set("Content-Type", sidecar.ScreenType)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_ = flush()
		})
		if err != nil && !begun {
			http.Error(w, "no control waits for this stream", http.StatusNotFound)
		}
	}))

	// The machine's long poll: it reports what runs there and gets its commands.
	mux.HandleFunc("POST /machine/v1/poll", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		var req struct {
			Running []string          `json:"running"`
			Acked   []string          `json:"acked"`      // the commands of its last poll's answer
			Old     []string          `json:"old_runner"` // running chats whose container runs an older runner
			Images  map[string]string `json:"images"`     // running chats' images (switchboard.image)
			Boot    string            `json:"boot"`       // the agent process polling (hello's)
			Busy    *[]string         `json:"busy"`       // its running chats mid-turn (newer agents; absent: it doesn't say)
			Docker  *DockerHost       `json:"docker"`     // its Docker as last read (newer agents)
			// RegistryLogins: the generation of each project's registry logins its image cache
			// holds (newer agents; absent: one that doesn't take them)
			RegistryLogins map[string]int64 `json:"registry_logins"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "bad poll", http.StatusBadRequest)
			return
		}
		c := e.machinePolled(m.ID, req.Running)
		if c.polledBy(clip(req.Boot, 64)) {
			log.Printf("machine %s (%s): another agent process still serves it: online again", m.ID, m.Name)
			e.machinesChanged()
			e.machineBack(m.ID)
		}
		e.machineRunners(m.ID, req.Running, req.Old, req.Images) // (restarted when next given work: runnerrenew.go)
		if req.Docker != nil {
			e.noteDocker(m.ID, tidyDockerHost(req.Docker), m.Info.Docker)
		}
		c.ack(req.Acked)
		e.reconcileMachine(m, req.Running, req.Busy, clip(req.Boot, 64))
		if len(req.RegistryLogins) > 10000 {
			req.RegistryLogins = map[string]int64{} // (nonsense: taken for none held, so the set is sent again)
		}
		e.registryReported(m.ID, req.RegistryLogins) // (after reconcile: the chats it carries on with count)
		deadline := time.NewTimer(pollWait)
		defer deadline.Stop()
		for {
			if c.mustHello(req.Busy != nil && len(*req.Busy) > 0) {
				http.Error(w, "an update for this machine is ready: say hello again", http.StatusConflict)
				return
			}
			if q := c.take(); len(q) > 0 {
				writeJSON(w, 200, q)
				return
			}
			select {
			case <-c.notify:
			case <-deadline.C:
				writeJSON(w, 200, []MachineCommand{})
				return
			case <-r.Context().Done():
				return
			}
		}
	}))

	// A start's progress on the machine (the image download, then the workspace), for the
	// apps (startphase.go). Only for a chat starting there.
	mux.HandleFunc("POST /machine/v1/start-progress", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		var req struct {
			ThreadID string `json:"thread_id"`
			Phase    string `json:"phase"`
			Done     int    `json:"done"`
			Total    int    `json:"total"`
			Bytes    int64  `json:"bytes"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
			http.Error(w, "bad progress", http.StatusBadRequest)
			return
		}
		if req.Phase != PhasePulling && req.Phase != PhaseBuilding && req.Phase != PhaseWorkspace {
			http.Error(w, "unknown step", http.StatusBadRequest)
			return
		}
		if rt := e.liveRuntime(req.ThreadID); rt == nil || rt.machine != m.ID {
			w.WriteHeader(http.StatusNoContent) // (not starting there: nothing to show)
			return
		}
		done, total, bytes := max(0, min(req.Done, 10000)), max(0, min(req.Total, 10000)), max(0, req.Bytes)
		e.moveStart(req.ThreadID, req.Phase, func(s *StartPhase) { // (late reports are dropped: moveStart)
			switch s.Phase {
			case PhasePulling:
				s.Done, s.Total = done, max(total, done)
			case PhaseWorkspace: // (the repositories being copied there; none: the rest of the step)
				s.Done, s.Total, s.Bytes = min(done, total), total, bytes
				if total == 0 {
					s.Done, s.Bytes = 0, 0
				}
			}
		}, true)
		w.WriteHeader(http.StatusNoContent)
	}))

	mux.HandleFunc("POST /machine/v1/results/{id}", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		var res commandResult
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&res); err != nil {
			http.Error(w, "bad result", http.StatusBadRequest)
			return
		}
		c := e.conn(m.ID)
		c.mu.Lock()
		ch := c.waiters[r.PathValue("id")]
		c.mu.Unlock()
		if ch != nil {
			select {
			case ch <- res:
			default:
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	// The image registry, read-only: the base image (the machine's loopback proxy forwards its
	// Docker's pulls here). Machines build their projects' images themselves (workerbuilds.go).
	mux.HandleFunc("/machine/v1/registry/", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		may := func(name string) bool { return name == "sb/base" }
		r2 := r.Clone(r.Context())
		r2.URL.Path = strings.TrimPrefix(r.URL.Path, "/machine/v1/registry")
		r2.URL.RawPath = ""
		r2.Header.Del("Authorization")
		read := e.reg.Handler(false, may, "")
		if r.Method != http.MethodGet || !strings.Contains(r2.URL.Path, "/blobs/") {
			read.ServeHTTP(w, r2)
			return
		}
		cw := &countingWriter{ResponseWriter: w}
		read.ServeHTTP(cw, r2)
		if d := path.Base(r2.URL.Path); cw.n > 0 && len(d) > 19 { // (layers travel only when a machine lacks them)
			log.Printf("machine %s fetched %s from the image registry (%.1f MB)", m.Name, d[:19], float64(cw.n)/(1<<20))
		}
	}))

	// The base image for a machine's git work and clean-ups outside a start (a start names
	// it itself): in the registry, or 204 when the machine builds its own. Building or pushing
	// it can take a while: 202 says to ask again.
	mux.HandleFunc("GET /machine/v1/base", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		job, err := e.sharedBaseJob(m.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		select {
		case <-job.done:
			switch {
			case job.err != nil:
				http.Error(w, job.err.Error(), http.StatusInternalServerError)
			case job.pull == nil:
				w.WriteHeader(http.StatusNoContent)
			default:
				writeJSON(w, 200, job.pull)
			}
		case <-time.After(25 * time.Second):
			w.WriteHeader(http.StatusAccepted)
		case <-r.Context().Done():
		}
	}))

	// The runner's control API, forwarded by the machine as resumable calls.
	mux.HandleFunc("POST /machine/v1/t/{tid}/call", chat(func(w http.ResponseWriter, r *http.Request, m *store.Machine, t *store.Thread, rt *threadRT) {
		e.machineCall(w, r, m, rt)
	}))

	// A file the user sent the chat, streamed (not through the call relay, which buffers and
	// base64-encodes: attachments can be 20 MB).
	mux.HandleFunc("GET /machine/v1/t/{tid}/attachments/{sha}", chat(func(w http.ResponseWriter, r *http.Request, m *store.Machine, t *store.Thread, rt *threadRT) {
		e.serveAttachment(w, r, t.ID, r.PathValue("sha"))
	}))

	// A file out of the chat's container (ctl PUT /blob, relayed by the machine), streamed in;
	// and one of its project's videos' files back (ctl GET /blob/{sha}): served by the chat's
	// own control API (blobstream.go), a consult agent's (?consult=<id>) by its.
	streamCtl := func(w http.ResponseWriter, r *http.Request, rt *threadRT, p string) {
		if g := r.URL.Query().Get("consult"); g != "" {
			if _, _, ok := consultPath("/consult/" + g + "/"); !ok {
				http.Error(w, "bad consult agent", http.StatusBadRequest)
				return
			}
			p = "/consult/" + g + p
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path, r2.URL.RawPath = p, ""
		r2.Header.Del("Authorization")
		rt.ctl.ServeHTTP(w, r2)
	}
	mux.HandleFunc("PUT /machine/v1/t/{tid}/blobs", chat(func(w http.ResponseWriter, r *http.Request, m *store.Machine, t *store.Thread, rt *threadRT) {
		streamCtl(w, r, rt, "/blob")
	}))
	mux.HandleFunc("GET /machine/v1/t/{tid}/blobs/{sha}", chat(func(w http.ResponseWriter, r *http.Request, m *store.Machine, t *store.Thread, rt *threadRT) {
		if !store.ValidBlobSHA(r.PathValue("sha")) {
			http.Error(w, "no such video file", http.StatusNotFound)
			return
		}
		streamCtl(w, r, rt, "/blob/"+r.PathValue("sha"))
	}))

	// The chat's model API (the gateway), streamed through.
	mux.HandleFunc("/machine/v1/t/{tid}/gw/", chat(func(w http.ResponseWriter, r *http.Request, m *store.Machine, t *store.Thread, rt *threadRT) {
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + strings.TrimPrefix(r.URL.Path, "/machine/v1/t/"+t.ID+"/gw/")
		r2.URL.RawPath = ""
		r2.Header.Del("Authorization")
		rt.gw.ServeHTTP(w, r2)
	}))

	mux.HandleFunc("POST /machine/v1/t/{tid}/egress", chat(func(w http.ResponseWriter, r *http.Request, m *store.Machine, t *store.Thread, rt *threadRT) {
		var req struct {
			Host, Reason, Via string
			Askable           bool // (a browser's: the agent's own navigation, chatweb.Navigated)
			More              int  // (a browser's: more hosts past the minute's cap)
		}
		if json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req) == nil {
			if req.Via == "download" { // (a browser's download asked for: NoteBrowserDownloads)
				e.browserDownloadNote(t.ID)
			} else if req.Via == "browser" { // (its browser's, coalesced there: browser.go)
				e.browserRefused(t.ID, chatweb.Refusal{Host: req.Host, Reason: req.Reason, Askable: req.Askable, More: min(max(req.More, 0), 1<<20)})
			} else if req.Via == "device" { // (its Android device's: devices.go)
				e.egressBlockedVia(t.ID, clip(req.Host, 255), clip(req.Reason, 500), "device")
			} else {
				e.egressBlocked(t.ID, clip(req.Host, 255), clip(req.Reason, 500))
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	mux.HandleFunc("POST /machine/v1/t/{tid}/netlog", auth(e.serveNetBatch))

	// After a turn: the chat's branch, from the machine's copy into this one.
	mux.HandleFunc("POST /machine/v1/t/{tid}/repos/{repo}/branch", chat(func(w http.ResponseWriter, r *http.Request, m *store.Machine, t *store.Thread, rt *threadRT) {
		if err := e.importBranch(r.Context(), t, r.PathValue("repo"), r.Header.Get("X-Sb-Tip"), http.MaxBytesReader(w, r.Body, 2<<30)); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	// Before a turn: the project's branches the machine doesn't have yet.
	mux.HandleFunc("GET /machine/v1/p/{pid}/repos/{repo}/bundle", project(func(w http.ResponseWriter, r *http.Request, m *store.Machine, p *store.Project) {
		e.serveBundle(w, r, p, r.PathValue("repo"), r.URL.Query()["have"], false)
	}))
	mux.HandleFunc("GET /machine/v1/p/{pid}/repos/{repo}/upstream", project(func(w http.ResponseWriter, r *http.Request, m *store.Machine, p *store.Project) {
		e.serveBundle(w, r, p, r.PathValue("repo"), r.URL.Query()["have"], true)
	}))

	// the project's skills as chats read them (/sb/skills), a tar
	mux.HandleFunc("GET /machine/v1/p/{pid}/skills", project(func(w http.ResponseWriter, r *http.Request, m *store.Machine, p *store.Project) {
		b, err := e.SkillsTar(p.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/x-tar")
		_, _ = w.Write(b)
	}))

	mux.HandleFunc("GET /machine/v1/p/{pid}/memory", project(func(w http.ResponseWriter, r *http.Request, m *store.Machine, p *store.Project) {
		files, err := e.MemoryList(p.ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out := map[string]string{}
		for _, f := range files {
			if c, err := e.MemoryRead(p.ID, f); err == nil {
				out[f] = c
			}
		}
		writeJSON(w, 200, out)
	}))

	// An image build's output on the machine: a build the control plane asked it for (its
	// build id: the lines are that build's log), or a chat's start's (a chat of the project runs
	// there). Masked before anyone sees them.
	mux.HandleFunc("POST /machine/v1/p/{pid}/log", auth(func(w http.ResponseWriter, r *http.Request, m *store.Machine) {
		var req struct {
			Lines    []string `json:"lines"`
			BuildID  string   `json:"build_id"`
			ThreadID string   `json:"thread_id"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "bad log", http.StatusBadRequest)
			return
		}
		pid := r.PathValue("pid")
		rb := e.remoteBuildFor(req.BuildID, m.ID, pid)
		if rb == nil {
			if _, err := e.st.Project(pid); err != nil || !e.machineHasProject(m.ID, pid) {
				http.Error(w, "no build or chat of this project runs on this machine", http.StatusForbidden)
				return
			}
		}
		var startLines []string
		for _, l := range req.Lines {
			if rb != nil {
				rb.line(clip(e.maskText(pid, l), 4000)) // (masked before clipped; logf masks again — a no-op)
			} else {
				l = clip(e.maskText(pid, l), 4000) // (masked before clipped: a secret straddling the cut must not show as its prefix)
				e.Emit(pid, "", "build_log", map[string]string{"text": l}, true)
				startLines = append(startLines, l)
			}
		}
		// A chat's start's build on this machine: the lines are kept as the chat's build
		// attempt (core buildattempts.go), so its start's build log — a failed one's, which
		// the project doesn't keep — stays readable after the fact.
		if rb == nil && req.ThreadID != "" {
			e.recordStartBuildLines(m, pid, req.ThreadID, startLines)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	return mux
}

// machinePolled records a sign of life and what runs on a machine.
func (e *Engine) machinePolled(id string, running []string) *machineConn {
	c := e.conn(id)
	c.mu.Lock()
	wasOnline := time.Since(c.lastPoll) < machineOffline.get()
	c.lastPoll = time.Now()
	c.running = map[string]bool{}
	for _, t := range running {
		c.running[t] = true
	}
	c.mu.Unlock()
	if !wasOnline {
		e.machinesChanged()
		e.machineBack(id)
	}
	return c
}

// machineBack starts what waited for a machine that is online again (it went quiet and polls
// again, or its agent said goodbye and says hello): its chats with waiting messages, and the
// images it's behind on (workerbuilds.go).
func (e *Engine) machineBack(id string) {
	e.goBG(func() { e.wakeChatsOn(id) })
	e.goBG(func() { e.machineBackOnline(id) })
}

// wakeChatsOn starts the chats with waiting messages that waited for their machine.
func (e *Engine) wakeChatsOn(machineID string) {
	threads, err := e.st.Threads("")
	if err != nil {
		return
	}
	for _, t := range threads {
		if t.MachineID != machineID || e.liveRuntime(t.ID) != nil {
			continue
		}
		if n, _ := e.st.PendingMail(t.ID); n > 0 {
			e.goBG(func() { e.ensureRunning(t.ID) })
		}
	}
}

// machinesChanged tells the apps to reload the pool (a machine came or went, or its load
// changed).
func (e *Engine) machinesChanged() { e.Emit("", "", "machines", nil, true) }

// chatsOn lists the chats live on a machine.
func (e *Engine) chatsOn(machineID string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var ids []string
	for id, rt := range e.rts {
		if rt.machine == machineID {
			ids = append(ids, id)
		}
	}
	return ids
}

// machineHasProject tells whether a chat of the project lives on the machine.
func (e *Engine) machineHasProject(machineID, projectID string) bool {
	for _, id := range e.chatsOn(machineID) {
		if t, err := e.st.Thread(id); err == nil && t.ProjectID == projectID {
			return true
		}
	}
	return false
}

// ---------- resumable calls ----------

// A runner on a machine calls its control API through the machine, which may hold a
// request only so long. A call runs here in the background; the machine asks for its
// result until it has it (the same call id each time), so a lost answer is asked for again
// rather than the call run twice: results are kept for a minute. A call nobody asks about
// for a minute is cancelled, as is one the machine withdraws (the runner gave up on it).

const maxPendingCalls = 64 // per machine (each chat has a handful: next, events, a tool)

type pendingCall struct {
	done      chan struct{}
	rec       *recorder
	cancel    context.CancelFunc
	abandon   *time.Timer
	path      string
	fetched   atomic.Bool // its result reached the machine
	withdrawn atomic.Bool // the runner gave up on it
}

func (e *Engine) machineCall(w http.ResponseWriter, r *http.Request, m *store.Machine, rt *threadRT) {
	var req struct {
		ID          string `json:"id"`
		Method      string `json:"method"`
		Path        string `json:"path"`
		ContentType string `json:"content_type"`
		Body        []byte `json:"body"`
		Cancel      bool   `json:"cancel"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 128<<20)).Decode(&req); err != nil || req.ID == "" || len(req.ID) > 64 {
		http.Error(w, "bad call", http.StatusBadRequest)
		return
	}
	key := m.ID + "/" + rt.id + "/" + req.ID
	if req.Cancel {
		if v, ok := e.calls.Load(key); ok {
			pc := v.(*pendingCall)
			pc.withdrawn.Store(true)
			pc.cancel()
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	v, ok := e.calls.Load(key)
	if !ok {
		pending := 0 // a machine's chats make a few calls at a time; a flood is refused
		e.calls.Range(func(k, v any) bool {
			if strings.HasPrefix(k.(string), m.ID+"/") {
				select {
				case <-v.(*pendingCall).done: // finished (kept a while for its answer)
				default:
					pending++
				}
			}
			return pending < maxPendingCalls
		})
		if pending >= maxPendingCalls {
			http.Error(w, "too many calls at once", http.StatusTooManyRequests)
			return
		}
		if !strings.HasPrefix(req.Path, "/") {
			http.Error(w, "bad call", http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		in, err := http.NewRequestWithContext(ctx, req.Method, "http://runner"+req.Path, bytes.NewReader(req.Body))
		if err != nil {
			cancel()
			http.Error(w, "bad call", http.StatusBadRequest)
			return
		}
		if req.ContentType != "" {
			in.Header.Set("Content-Type", req.ContentType)
		}
		pc := &pendingCall{done: make(chan struct{}), rec: &recorder{header: http.Header{}, status: 200}, cancel: cancel, path: req.Path}
		pc.abandon = time.AfterFunc(time.Minute, func() {
			log.Printf("machine %s: call %s %s abandoned", m.ID, req.Method, req.Path)
			cancel()
			e.calls.CompareAndDelete(key, pc)
		})
		if v, ok = e.calls.LoadOrStore(key, pc); !ok {
			v = pc
			go func() {
				rt.ctl.ServeHTTP(pc.rec, in)
				cancel()
				close(pc.done)
				pc.abandon.Stop()
				// kept a minute for an answer that got lost on the way (sooner if withdrawn); one
				// that never reached the runner gives back what it took
				wait := time.Minute
				if pc.withdrawn.Load() {
					wait = 0
				}
				time.AfterFunc(wait, func() {
					if e.calls.CompareAndDelete(key, pc) && !pc.fetched.Load() {
						e.undeliveredCall(rt, pc)
					}
				})
			}()
		} else { // the same call arrived twice at once
			pc.abandon.Stop()
			cancel()
		}
	}
	pc := v.(*pendingCall)
	answered := func() { // kept a little longer, in case the answer gets lost on the way
		pc.writeResult(w)
		time.AfterFunc(10*time.Second, func() { e.calls.CompareAndDelete(key, pc) })
	}
	select {
	case <-pc.done:
		answered()
		return
	default:
	}
	pc.abandon.Reset(time.Minute) // still wanted
	select {
	case <-pc.done:
		answered()
	case <-time.After(pollWait):
		w.WriteHeader(http.StatusAccepted) // ask again
	case <-r.Context().Done():
	}
}

// writeResult hands a finished call's result to the machine (one that fails to arrive is
// asked for again, by the same id).
func (pc *pendingCall) writeResult(w http.ResponseWriter) {
	pc.rec.mu.Lock()
	defer pc.rec.mu.Unlock()
	pc.fetched.Store(true)
	writeJSON(w, 200, map[string]any{"status": pc.rec.status, "content_type": pc.rec.header.Get("Content-Type"), "body": pc.rec.body.Bytes()})
}

// undeliveredCall gives back what a call took when its answer never reached the runner: a
// prompt's messages go back to the mailbox, a control command back to the queue.
func (e *Engine) undeliveredCall(rt *threadRT, pc *pendingCall) {
	// (the path as the machine relayed it, query included: /interject?room=…&lines=…)
	callPath, _, _ := strings.Cut(pc.path, "?")
	if id, rest, ok := consultPath(callPath); ok { // a consult agent's call, through its host's (consult.go)
		if rt = e.guestOf(rt.id, id); rt == nil {
			return
		}
		callPath = rest
	}
	if callPath != "/interject" && !strings.HasPrefix(callPath, "/next") {
		return
	}
	pc.rec.mu.Lock()
	body := append([]byte(nil), pc.rec.body.Bytes()...)
	pc.rec.mu.Unlock()
	if callPath == "/interject" { // the messages it handed over never got there
		var in struct {
			MailIDs     []int64        `json:"mail_ids"`
			ListedIDs   []int64        `json:"listed_ids"`
			ReadState   map[string]int `json:"read_state"`
			Nudge       string         `json:"nudge"`
			WarnPending bool           `json:"warn_pending"`
		}
		if json.Unmarshal(body, &in) == nil {
			if len(in.MailIDs) > 0 {
				_ = e.st.UndeliverMail(rt.id, in.MailIDs)
			}
			rt.unmarkLongNotified(in.ListedIDs)
			if len(in.ReadState) > 0 {
				state := map[int64]int{}
				for k, v := range in.ReadState {
					if id, err := strconv.ParseInt(k, 10, 64); err == nil {
						state[id] = v
					}
				}
				rt.restoreReadState(state)
			}
			if in.WarnPending {
				rt.restoreNudge(in.Nudge, true)
			} else {
				rt.restoreNudge(in.Nudge, false)
			}
		}
		return
	}
	var c Command
	if json.Unmarshal(body, &c) != nil || c.Type == "" {
		return
	}
	if c.Type == "prompt" {
		_ = e.st.RequeueMail(rt.id)
		rt.signal()
		return
	}
	rt.push(c)
}

// recorder keeps a handler's response for a resumable call.
type recorder struct {
	mu     sync.Mutex
	header http.Header
	status int
	body   bytes.Buffer
	wrote  bool
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.wrote {
		r.status, r.wrote = code, true
	}
}
func (r *recorder) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wrote = true
	return r.body.Write(b)
}

// countingWriter counts what a response sent.
type countingWriter struct {
	http.ResponseWriter
	n int64
}

func (w *countingWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.n += int64(n)
	return n, err
}

// ReadFrom keeps the server's own (sendfile) copy of a file: layers are big.
func (w *countingWriter) ReadFrom(r io.Reader) (int64, error) {
	n, err := io.Copy(w.ResponseWriter, r)
	w.n += n
	return n, err
}

// What a machine's resource report carries at most: a longer one is refused whole. The
// machine keeps the newest of its queued lines within these (machine/repqueue.go); its
// resources and shared items are its whole inventory, never cut.
const (
	MaxReportResources = 5000
	MaxReportShared    = 100
	MaxReportGone      = 5000
	MaxReportNotes     = 100
	MaxReportFailed    = 10
)

// TooLarge: the report is past what the control plane takes.
func (r MachineResourceReport) TooLarge() bool {
	return len(r.Resources) > MaxReportResources || len(r.Shared) > MaxReportShared || len(r.Notes) > MaxReportNotes || len(r.Gone) > MaxReportGone ||
		len(r.Failed) > MaxReportFailed || len(r.FailedAndroid) > MaxReportFailed || len(r.FailedBrowser) > MaxReportFailed
}
