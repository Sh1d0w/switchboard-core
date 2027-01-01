package core

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Project images are built on the machines that run them (access-decisions.md, 2026-12-12).
// The base image is built here and shared through the registry (imageshare.go); each machine
// builds its projects' images FROM it, with the build secrets, when a chat of the project
// starts there, or ahead of that:
//
//   - a validation build (BuildProjectImage): a saved or approved bootstrap script, Rebuild,
//     or a changed build secret builds the image on one machine (one that ran the project,
//     else the one with the most room: placement's score). Its log streams here, masked, and
//     is the project's build status and log, with the machine that built it. With no machine
//     online the status says so (build_status "none", build_reason "no_machine"), and it's
//     built when one comes online, or at the next chat's start.
//   - prewarm: the other machines that ran the project (its warm marks) build the new image in
//     the background, one build at a time on a machine, so their next chat doesn't wait. One
//     that's offline builds when it's back (or at its next chat's start).
//
// An image's identity (imageKey, and the tag a build gives it) covers the base, the script,
// the build secrets' names and the image's mark: the build secrets' values and the project's
// Rebuild count, keyed with this server's own key (imageMark). A new value or a Rebuild makes
// a new image everywhere, and idle chats restart into it when next given work (staleImage).

// ---------- the image's mark ----------

const imageMarkSetting = "image_mark_key" // this server's key for image marks (never sent anywhere)

// imageMarkKey is this server's key for image marks: 32 random bytes, made once and kept in the
// settings (kept in memory if saving failed: marks then change once after a restart).
func (e *Engine) imageMarkKey() []byte {
	e.markMu.Lock()
	defer e.markMu.Unlock()
	if e.markKey != nil {
		return e.markKey
	}
	if k, err := hex.DecodeString(e.st.Setting(imageMarkSetting)); err == nil && len(k) == 32 {
		e.markKey = k
		return k
	}
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	if err := e.st.SetSetting(imageMarkSetting, hex.EncodeToString(k)); err != nil {
		log.Printf("image mark key: not saved (images are built again after a restart): %v", err)
	}
	tokensMinted.Add(1) // (the server's masks take it in: servermask.go)
	e.markKey = k
	return k
}

// imageMarkOf fingerprints what a project's image is built with besides its script: the build
// secrets' values and the project's Rebuild count, with HMAC-SHA256 under the server's key, so
// it changes when a value does and says nothing of the values (a plain hash of a short secret
// could be guessed). "" with neither: the image's identity is then the script's and base's.
func imageMarkOf(key []byte, secrets map[string]string, rebuilds int64) string {
	if len(secrets) == 0 && rebuilds == 0 {
		return ""
	}
	names := make([]string, 0, len(secrets))
	for n := range secrets {
		names = append(names, n)
	}
	sort.Strings(names)
	mac := hmac.New(sha256.New, key)
	for _, n := range names { // (lengths first: no two lists read the same)
		fmt.Fprintf(mac, "%d:%s=%d:%s\x00", len(n), n, len(secrets[n]), secrets[n])
	}
	fmt.Fprintf(mac, "rebuild=%d", rebuilds)
	return hex.EncodeToString(mac.Sum(nil))[:16]
}

// imageMark is a project's image mark as things are now (imageMarkOf).
func (e *Engine) imageMark(p *store.Project) string {
	return imageMarkOf(e.imageMarkKey(), e.buildSecretValues(p.ID), e.rebuildCount(p.ID))
}

// buildSecretValues: the project's build secrets, by name.
func (e *Engine) buildSecretValues(projectID string) map[string]string {
	secs, _ := e.st.Secrets(projectID)
	out := map[string]string{}
	for _, s := range secs {
		if s.Scope == "build" {
			out[s.Name] = s.Value
		}
	}
	return out
}

func (e *Engine) rebuildCount(projectID string) int64 {
	n, _ := strconv.ParseInt(e.st.Setting("rebuild:"+projectID), 10, 64)
	return n
}

// Rebuild has the project's image built anew everywhere: its mark changes (a new tag), so
// every machine builds it again, and idle chats restart into it when next given work.
func (e *Engine) Rebuild(projectID string) error {
	l := e.lock("rebuild:" + projectID)
	l.Lock()
	defer l.Unlock()
	return e.st.SetSetting("rebuild:"+projectID, strconv.FormatInt(e.rebuildCount(projectID)+1, 10))
}

// imageRequest is the build of a project's image for script, with its build secrets and mark.
func (e *Engine) imageRequest(p *store.Project, script string) ImageRequest {
	secrets := e.buildSecretValues(p.ID)
	return ImageRequest{ProjectID: p.ID, Bootstrap: script, BuildSecrets: secrets,
		Mark: imageMarkOf(e.imageMarkKey(), secrets, e.rebuildCount(p.ID))}
}

// ImageKey is the project's image identity as it is now (ImageInputsChanged compares them).
func (e *Engine) ImageKey(projectID string) string {
	p, err := e.st.Project(projectID)
	if err != nil {
		return ""
	}
	return e.imageKey(p)
}

// ImageInputsChanged: a build secret was set or removed. When that changed the project's image
// (before: ImageKey before the change), it's built again ahead of its chats.
func (e *Engine) ImageInputsChanged(projectID, before string) {
	p, err := e.st.Project(projectID)
	if err != nil || strings.TrimSpace(p.Bootstrap) == "" || e.imageKey(p) == before {
		return
	}
	e.BuildProjectImage(projectID, "")
}

// ---------- builds on a machine ----------

// BuildRequest is a "build" command: a project's image for a machine to build ahead of its chats.
type BuildRequest struct {
	BuildID   string       `json:"build_id"` // its log lines name it (POST /machine/v1/p/{pid}/log)
	ProjectID string       `json:"project_id"`
	Image     ImageRequest `json:"image"`
	Base      *ImagePull   `json:"base,omitempty"` // the base image, from the registry (nil: the machine builds its own)
}

// BuildResult is what a machine answers a "build" command, and a start: the image it has.
type BuildResult struct {
	Tag     string `json:"tag"`
	Hash    string `json:"hash,omitempty"`
	Built   bool   `json:"built,omitempty"`   // built now (it wasn't there)
	Seconds int    `json:"seconds,omitempty"` // how long the build took
	// ImageID: a chat start's container label (switchboard.image), as the machine gave it
	ImageID string `json:"image_id,omitempty"`
}

// remoteBuild is a "build" command under way: its log lines arrive with its id.
type remoteBuild struct {
	machine, project string
	mu               sync.Mutex
	logf             func(string) // nil once the build ended
}

func (rb *remoteBuild) line(s string) {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	if rb.logf != nil {
		rb.logf(s)
	}
}

// buildRemote has a machine build a project's image (pulling the base image from here first,
// when it runs this computer's images); its log lines go to logf as they come.
func (e *Engine) buildRemote(ctx context.Context, machineID string, req ImageRequest, logf func(string)) (BuildResult, error) {
	var base *ImagePull
	if e.machineSharesImages(machineID) {
		b, err := e.publishBase(ctx)
		if err != nil {
			return BuildResult{}, err
		}
		base = b
	}
	id := randomHex(8)
	rb := &remoteBuild{machine: machineID, project: req.ProjectID, logf: logf}
	e.remoteBuilds.Store(id, rb)
	defer func() {
		e.remoteBuilds.Delete(id)
		rb.mu.Lock()
		rb.logf = nil // (a late line goes nowhere)
		rb.mu.Unlock()
	}()
	data, err := e.commandData(ctx, machineID, "build", BuildRequest{BuildID: id, ProjectID: req.ProjectID, Image: req, Base: base})
	if err != nil {
		return BuildResult{}, err
	}
	var res BuildResult
	if err := json.Unmarshal(data, &res); err != nil || res.Tag == "" {
		return BuildResult{}, fmt.Errorf("the machine's answer to the build wasn't understood")
	}
	return res, nil
}

// remoteBuildFor is the build under way whose log lines a machine sends (nil: none of its own).
func (e *Engine) remoteBuildFor(id, machineID, projectID string) *remoteBuild {
	if id == "" {
		return nil
	}
	v, ok := e.remoteBuilds.Load(id)
	if !ok {
		return nil
	}
	rb := v.(*remoteBuild)
	if rb.machine != machineID || rb.project != projectID {
		return nil
	}
	return rb
}

// machineName is a machine's name, for the apps ("" when it's gone).
func (e *Engine) machineName(id string) string {
	if m, err := e.st.Machine(id); err == nil {
		return m.Name
	}
	return ""
}

// fitsLabels: the machine has every label the project asks for.
func fitsLabels(m store.Machine, p *store.Project) bool {
	for _, l := range p.MachineLabels {
		if !slices.Contains(m.Labels, l) {
			return false
		}
	}
	return true
}

// buildsAhead: the machine may build the project's image ahead of its chats: active, online,
// with the project's labels, and running this computer's kind of images (one on another kind
// of CPU builds its own at its chats' starts, as before: it may run an older Switchboard).
func (e *Engine) buildsAhead(m store.Machine, p *store.Project) bool {
	return m.State == "active" && e.machineOnline(m.ID) && fitsLabels(m, p) && e.machineSharesImages(m.ID)
}

// buildMachine picks the machine a project's image is built on ahead of its chats (""
// when none is online): prefer (the chat that proposed the script: its machine), else one that
// ran the project (a warm mark: it has the layers and repositories), the best placement score
// first, else the pool machine with the best placement score, else this computer.
func (e *Engine) buildMachine(p *store.Project, prefer string) string {
	ms, err := e.st.Machines()
	if err != nil {
		return ""
	}
	var cands []store.Machine
	for _, m := range ms {
		if e.buildsAhead(m, p) {
			if m.ID == prefer {
				return m.ID
			}
			cands = append(cands, m)
		}
	}
	if len(cands) == 0 {
		return ""
	}
	warm := map[string]bool{}
	cs := make([]placeCandidate, 0, len(cands))
	e.place.mu.Lock()
	now := time.Now()
	for _, m := range cands {
		warm[m.ID] = e.st.Setting("warm:"+m.ID+":"+p.ID) != ""
		c := placeCandidate{ID: m.ID, Name: m.Name, Capacity: m.Capacity, Price: m.Price, Image: warm[m.ID]}
		c.Running, _ = e.machineLoad(m.ID)
		if s := e.place.samples[m.ID]; s != nil && now.Sub(s.at) < sampleStale {
			c.Usage = s
		}
		cs = append(cs, c)
	}
	e.place.mu.Unlock()
	ranked := scoreCandidates(cs)
	// one that ran the project first; then this computer last unless it ran it: it doesn't
	// keep the images of projects whose chats run elsewhere (sweepProjectImages), so it builds
	// one only when it's the only machine there is
	rank := func(s placeScore) int {
		switch {
		case warm[s.c.ID]:
			return 0
		case s.c.ID != store.LocalMachine:
			return 1
		}
		return 2
	}
	slices.SortStableFunc(ranked, func(a, b placeScore) int { return cmp.Compare(rank(a), rank(b)) })
	return ranked[0].c.ID
}

// ---------- validation builds ----------

// validation is a project's validation build under way; again: asked for again meanwhile (it
// builds once more, with the project as it is then).
type validation struct{ again bool }

// validationRetries: how often a validation build whose machine went offline or restarted
// under it is given to a machine again (a build that takes its machine down each time isn't
// tried for ever).
const validationRetries = 2

// BuildProjectImage builds the project's image ahead of its chats, on one machine (prefer, if
// it can: buildMachine), as the project's build (status, log, the machine): "building", or
// "none" when no machine is online (build_reason "no_machine"). One at a time per project: asked
// again while one is under way, it builds once more after it.
func (e *Engine) BuildProjectImage(projectID, prefer string) string {
	p, err := e.st.Project(projectID)
	if err != nil {
		return "none"
	}
	if strings.TrimSpace(p.Bootstrap) == "" { // no script: its chats run the base image, built here and shared
		e.goBG(func() { e.recordBase(projectID) })
		return "building"
	}
	e.valMu.Lock()
	if v := e.validations[projectID]; v != nil {
		v.again = true
		e.valMu.Unlock()
		return "building"
	}
	machine := e.buildMachine(p, prefer)
	if machine == "" {
		e.valMu.Unlock()
		e.noBuildMachine(p)
		return "none"
	}
	if e.validations == nil {
		e.validations = map[string]*validation{}
	}
	v := &validation{}
	e.validations[projectID] = v
	e.valMu.Unlock()
	e.markBuilding(p, machine) // (from now: a chat's restart into the new image waits for it, currentImage)
	end := func() {
		e.valMu.Lock()
		delete(e.validations, projectID)
		e.valMu.Unlock()
	}
	if !e.goBG(func() {
		retries := 0
		for {
			retry := e.validateImage(projectID, machine, retries < validationRetries)
			e.valMu.Lock()
			if !v.again && !retry {
				delete(e.validations, projectID)
				e.valMu.Unlock()
				return
			}
			if retry && !v.again {
				retries++
			}
			v.again = false
			e.valMu.Unlock()
			cur, err := e.st.Project(projectID)
			if err != nil || strings.TrimSpace(cur.Bootstrap) == "" { // (deleted, or its script emptied: recordBase)
				end()
				return
			}
			if machine = e.buildMachine(cur, machine); machine == "" {
				end()
				e.noBuildMachine(cur)
				return
			}
			e.markBuilding(cur, machine)
		}
	}) {
		end()
	}
	return "building"
}

// validateImage builds the project's image for its current script on a machine and records it.
// It reports whether the build is to be given to a machine again: its machine went offline or
// restarted under it (not the script's fault), and it may be tried again (again; else that's
// the project's failed build).
func (e *Engine) validateImage(projectID, machine string, again bool) (retry bool) {
	p, err := e.st.Project(projectID)
	if err != nil || strings.TrimSpace(p.Bootstrap) == "" { // (emptied meanwhile: recordBase)
		return false
	}
	ctx, cancel := context.WithTimeout(e.bgCtx, time.Hour)
	defer cancel()
	b, err := e.buildImage(ctx, machine, p, p.Bootstrap, false, "") // (the project's saved script, not a chat's: no attempt)
	if err != nil {
		if e.bgCtx.Err() != nil {
			return false
		}
		log.Printf("project %s: its image didn't build on %s: %v", p.ID, b.machineName, e.maskText(p.ID, err.Error()))
		if b.lost != nil && !again {
			b.lost()
		}
		return b.lost != nil && again
	}
	if e.recordBuild(p, b.key, b) {
		e.markWarmKey(machine, p.ID, b.key)
		e.prewarm(p.ID)
	}
	return false
}

// machineLost: a build's error is its machine's going offline or restarting, not the build's.
func (e *Engine) machineLost(machine string, err error) bool {
	return machine != store.LocalMachine && (!e.machineOnline(machine) || strings.Contains(err.Error(), "the machine restarted"))
}

// recordBase records a project without a bootstrap script as built: its chats run the base
// image as it is (built here if it isn't yet). This computer isn't marked as running the
// project for it (projectRunsHere).
func (e *Engine) recordBase(projectID string) {
	p, err := e.st.Project(projectID)
	if err != nil || strings.TrimSpace(p.Bootstrap) != "" {
		return
	}
	ctx, cancel := context.WithTimeout(e.bgCtx, time.Hour)
	defer cancel()
	if b, err := e.buildImage(ctx, store.LocalMachine, p, p.Bootstrap, false, ""); err == nil { // (the base image: no chat's)
		e.recordBuild(p, b.key, b)
	}
}

// settleBuild puts a project's build state back to what its saved script's is, after a build
// that isn't the project's to keep (a proposed script's that failed, a start that was
// stopped): ready when its image was built for the project as it is now, else not built
// (reason: build_reason).
func (e *Engine) settleBuild(cur *store.Project, reason string) {
	if cur.Image != "" && e.st.Setting("built_key:"+cur.ID) == e.imageKey(cur) {
		cur.BuildStatus, cur.BuildReason = "ready", ""
	} else {
		cur.BuildStatus, cur.BuildReason = "none", reason
	}
	_ = e.st.SetProjectBuild(cur)
}

// settleInterruptedBuilds, at start: a build the server's stop (or crash) cut left its
// project "building" with nothing building it. It reads as not built (build_reason
// "interrupted"), and is built when a machine comes online (machineBackOnline), at its next
// chat's start, or with Rebuild.
func (e *Engine) settleInterruptedBuilds() {
	ps, err := e.st.Projects()
	if err != nil {
		return
	}
	for i := range ps {
		if p := &ps[i]; p.BuildStatus == "building" {
			p.BuildStatus, p.BuildReason = "none", "interrupted"
			_ = e.st.SetProjectBuild(p)
		}
	}
}

// markBuilding records that the project's image is being built on a machine (and tells the apps).
func (e *Engine) markBuilding(p *store.Project, machine string) {
	cur, err := e.st.Project(p.ID)
	if err != nil {
		return
	}
	cur.BuildStatus, cur.BuildReason = "building", ""
	cur.BuildMachine, cur.BuildMachineName = machine, e.machineName(machine)
	_ = e.st.SetProjectBuild(cur)
	e.Emit(p.ID, "", "build", map[string]any{"status": "building", "machine": machine, "machine_name": cur.BuildMachineName}, false)
}

// noBuildMachine records that no machine is online to build the project's image: it's built
// when one comes online (machineBackOnline), or at the next chat's start.
func (e *Engine) noBuildMachine(p *store.Project) {
	cur, err := e.st.Project(p.ID)
	if err != nil {
		return
	}
	cur.BuildStatus, cur.BuildReason = "none", "no_machine"
	_ = e.st.SetProjectBuild(cur)
	e.Emit(p.ID, "", "build", map[string]any{"status": "none", "reason": "no_machine"}, false)
}

// recordBuild records a build of the project's image (key: the image's identity it was built
// for) as the project's, while the project still has the script that was built (an approved
// script may have replaced it meanwhile, with a build of its own), and tells the apps. It
// reports whether it was recorded.
func (e *Engine) recordBuild(p *store.Project, key string, b imageBuild) bool {
	cur, err := e.st.Project(p.ID)
	if err != nil || cur.Bootstrap != p.Bootstrap {
		return false
	}
	switch {
	case b.built:
		cur.BuildSeconds = int(b.res.Took.Seconds())
	case cur.BuildMachine != b.machine || cur.BuildStatus != "ready" || cur.Image != b.res.Tag:
		cur.BuildSeconds = 0 // (it was there already: how long it took isn't known; another image's time isn't its)
	}
	cur.Image, cur.ImageHash, cur.BuildStatus, cur.BuildReason = b.res.Tag, b.res.Hash, "ready", ""
	cur.BuildMachine, cur.BuildMachineName = b.machine, b.machineName
	if b.built {
		cur.BuildLog = b.log
	}
	if err := e.st.SetProjectBuild(cur); err != nil {
		return false
	}
	_ = e.st.SetSetting("built_key:"+p.ID, key)
	e.emitBuilt(p.ID, b)
	return true
}

// emitBuilt tells the apps the project's image is ready (after it was recorded: they read it).
func (e *Engine) emitBuilt(projectID string, b imageBuild) {
	e.Emit(projectID, "", "build", map[string]any{"status": "ready", "hash": b.res.Hash, "image": b.res.Tag,
		"seconds": int(b.res.Took.Seconds()), "built": b.built, "machine": b.machine, "machine_name": b.machineName}, false)
}

// settleStartBuild: a chat's start on a machine had the project's image (built there, or
// there already) for key. Unless a validation build is under way (it records its own), the
// project's build is recorded as ready on that machine when it wasn't for key: a project
// whose image no machine was online to build is built by its first chat.
func (e *Engine) settleStartBuild(p *store.Project, key, machine string, res *BuildResult) {
	if res == nil || res.Tag == "" || strings.TrimSpace(p.Bootstrap) == "" {
		return
	}
	cur, err := e.st.Project(p.ID)
	if err != nil || cur.Bootstrap != p.Bootstrap || e.imageKey(cur) != key || cur.BuildStatus == "building" {
		return
	}
	if cur.BuildStatus == "ready" && e.st.Setting("built_key:"+p.ID) == key {
		return
	}
	b := imageBuild{res: ImageResult{Tag: res.Tag, Hash: res.Hash, Took: time.Duration(res.Seconds) * time.Second},
		built: res.Built, machine: machine, machineName: e.machineName(machine)}
	if b.built {
		b.log = cur.BuildLog // (its log went to the apps as it came, not into the project's)
	}
	e.recordBuild(cur, key, b)
}

// ---------- prewarm ----------

// prewarmQueue is one machine's builds ahead of its chats: one at a time, each project once.
type prewarmQueue struct {
	running bool
	pids    []string
}

// prewarm has every machine that ran the project before build its current image in the
// background (prewarmDue).
func (e *Engine) prewarm(projectID string) {
	p, err := e.st.Project(projectID)
	if err != nil {
		return
	}
	ms, err := e.st.Machines()
	if err != nil {
		return
	}
	for _, m := range ms {
		if e.prewarmDue(m, p) {
			e.queuePrewarm(m.ID, p.ID)
		}
	}
}

// prewarmMachine queues the builds a machine is behind on (it was offline, or the base image
// changed): every project it ran whose image changed since.
func (e *Engine) prewarmMachine(machineID string) {
	m, err := e.st.Machine(machineID)
	if err != nil {
		return
	}
	e.forgetPrewarmFailures(machineID) // (it was away: what failed there before is tried again, once)
	keys, _ := e.st.SettingKeys("warm:" + machineID + ":*")
	for _, k := range keys {
		p, err := e.st.Project(strings.TrimPrefix(k, "warm:"+machineID+":"))
		if err == nil && e.prewarmDue(*m, p) {
			e.queuePrewarm(m.ID, p.ID)
		}
	}
}

// prewarmDue: the machine ran the project (a warm mark) but hasn't its current image, may build
// it ahead (buildsAhead), and the image builds (its last build was ready; one that failed on
// this machine for this key isn't tried again).
func (e *Engine) prewarmDue(m store.Machine, p *store.Project) bool {
	if strings.TrimSpace(p.Bootstrap) == "" || p.BuildStatus != "ready" || !e.buildsAhead(m, p) {
		return false
	}
	warm, key := e.st.Setting("warm:"+m.ID+":"+p.ID), e.imageKey(p)
	if warm == "" || warm == key {
		return false
	}
	e.prewarmMu.Lock()
	defer e.prewarmMu.Unlock()
	return !e.prewarmFailed[m.ID+"/"+key]
}

// queuePrewarm adds a project to a machine's builds ahead (once: a change while it waits is
// built then; one while it builds builds again after).
func (e *Engine) queuePrewarm(machineID, projectID string) {
	e.prewarmMu.Lock()
	if e.prewarms == nil {
		e.prewarms = map[string]*prewarmQueue{}
	}
	q := e.prewarms[machineID]
	if q == nil {
		q = &prewarmQueue{}
		e.prewarms[machineID] = q
	}
	if !slices.Contains(q.pids, projectID) {
		q.pids = append(q.pids, projectID)
	}
	if q.running {
		e.prewarmMu.Unlock()
		return
	}
	q.running = true
	e.prewarmMu.Unlock()
	if !e.goBG(func() {
		for {
			e.prewarmMu.Lock()
			if len(q.pids) == 0 {
				q.running = false
				e.prewarmMu.Unlock()
				return
			}
			pid := q.pids[0]
			q.pids = q.pids[1:]
			e.prewarmMu.Unlock()
			e.prewarmOne(machineID, pid)
		}
	}) {
		e.prewarmMu.Lock()
		q.running = false
		e.prewarmMu.Unlock()
	}
}

// prewarmOne builds a project's current image on a machine ahead of its chats (its log isn't
// the project's: the validation build's is).
func (e *Engine) prewarmOne(machineID, projectID string) {
	p, err := e.st.Project(projectID)
	if err != nil {
		return
	}
	m, err := e.st.Machine(machineID)
	if err != nil || !e.prewarmDue(*m, p) {
		return
	}
	req := e.imageRequest(p, p.Bootstrap)
	key := e.requestKey(req) // (what's built: the project may change while it builds)
	ctx, cancel := context.WithTimeout(e.bgCtx, time.Hour)
	defer cancel()
	start := time.Now()
	if machineID == store.LocalMachine {
		var res ImageResult
		if res, err = e.images.Project(ctx, req, func(string) {}); err == nil {
			e.forgetImageID(res.Tag) // (its chats here run an older image now: staleImage)
		}
	} else {
		_, err = e.buildRemote(ctx, machineID, req, func(string) {})
	}
	if err != nil {
		if e.bgCtx.Err() == nil && !e.machineLost(machineID, err) {
			e.prewarmMu.Lock()
			if e.prewarmFailed == nil {
				e.prewarmFailed = map[string]bool{}
			}
			e.prewarmFailed[machineID+"/"+key] = true // (its next chat builds it, and says why it can't)
			e.prewarmMu.Unlock()
		}
		log.Printf("project %s: building its image ahead on %s: %s", p.ID, m.Name, e.maskText(p.ID, err.Error()))
		return
	}
	e.markWarmKey(machineID, p.ID, key)
	log.Printf("project %s: its image is ready on %s ahead of its chats (%s)", p.ID, m.Name, time.Since(start).Round(time.Second))
}

// forgetPrewarmFailures drops what's remembered of a machine's failed builds ahead (it came
// back online, or left the pool).
func (e *Engine) forgetPrewarmFailures(machineID string) {
	e.prewarmMu.Lock()
	defer e.prewarmMu.Unlock()
	for k := range e.prewarmFailed {
		if strings.HasPrefix(k, machineID+"/") {
			delete(e.prewarmFailed, k)
		}
	}
}

// machineBackOnline: a machine reported in after being offline. The images no machine was
// online to build, and those a server's stop cut the build of, are built (there if it can),
// and it catches up on the ones it's behind on.
func (e *Engine) machineBackOnline(machineID string) {
	if machineID == store.LocalMachine {
		return
	}
	if ps, err := e.st.Projects(); err == nil {
		for _, p := range ps {
			if p.BuildStatus == "none" && (p.BuildReason == "no_machine" || p.BuildReason == "interrupted") && strings.TrimSpace(p.Bootstrap) != "" {
				e.BuildProjectImage(p.ID, machineID)
			}
		}
	}
	e.prewarmMachine(machineID)
}

// ---------- the control plane's own images ----------

// migrateWorkerBuilds, once: the control plane built every project's image before, and marked
// itself warm for each; from now on it's warm only for the projects its own chats run (their
// images stay here: sweepProjectImages), and the others' images go.
func (e *Engine) migrateWorkerBuilds() {
	if e.st.Setting("worker_builds") == "1" {
		return
	}
	here := map[string]bool{} // projects with a chat whose home is this computer
	if ts, err := e.st.Threads(""); err == nil {
		for _, t := range ts {
			if !t.Archived && (t.MachineID == "" || t.MachineID == store.LocalMachine) {
				here[t.ProjectID] = true
			}
		}
	}
	keys, _ := e.st.SettingKeys("warm:" + store.LocalMachine + ":*")
	for _, k := range keys {
		if !here[strings.TrimPrefix(k, "warm:"+store.LocalMachine+":")] {
			_ = e.st.DeleteSettings(k) // (ids hold no glob characters)
		}
	}
	_ = e.st.SetSetting("worker_builds", "1")
}

// projectRunsHere: a chat of the project ran on this computer (its warm mark), or is starting
// or running here: its image here is kept.
func (e *Engine) projectRunsHere(projectID string) bool {
	if e.st.Setting("warm:"+store.LocalMachine+":"+projectID) != "" {
		return true
	}
	ts, err := e.st.Threads(projectID)
	if err != nil {
		return true // (can't tell: kept)
	}
	for _, t := range ts {
		if t.MachineID != "" && t.MachineID != store.LocalMachine {
			continue
		}
		if t.Status == "starting" || e.liveRuntime(t.ID) != nil {
			return true
		}
	}
	return false
}

// markWarmKey records that a machine has a project's image for key (and its repositories).
func (e *Engine) markWarmKey(machineID, projectID, key string) {
	k := "warm:" + machineID + ":" + projectID
	if e.st.Setting(k) != key {
		_ = e.st.SetSetting(k, key)
	}
}
