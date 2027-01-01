package core

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Placement: the machine a new chat starts on (or one whose home machine is gone: draining,
// removed, or without the project's labels). A chat with a home machine stays there
// (placeChat); this only ranks the others. Running chats are never moved to rebalance.
//
// Candidates are the active, online machines with the project's labels. A single candidate
// is taken as it is. With more, each gets a score from its latest usage sample (taken every
// 30 s in the background, never per placement):
//
//	score = 0.35·cpu + 0.25·memory + 0.10·disk + 0.30·slots   (headroom, each 0..1)
//	      + 0.10 if the project's image (its current bootstrap) is already there (no pull)
//	      + 0.03 if its repositories are there already
//	      + 0.03·(1 − price / the dearest candidate's price)   (a tie-breaker)
//
//	cpu    1 − the mean of busy (smoothed over samples) and the 1-minute load per core (≤ 1)
//	memory available ÷ total
//	disk   free ÷ total, on Docker's data root (else Switchboard's data, else /)
//	slots  1 − (chats there + chats just placed there) ÷ capacity (down to −1 when over)
//
// A project's orchestrator is light (leanChat: about 600 MB, no checkout, builds or Docker): it
// takes no slot and reserves nothing, and a full machine is as good as another for it. Its score
// has full slots and no image or repositories bonus (it uses neither); the floors still hold.
//
// A machine without a recent sample (an older agent, not Linux, just connected) counts as
// half free on cpu, memory and disk, and is never filtered out. Chats placed on a machine
// since its sample was taken count as one busy core and 1 GiB each, so a burst of helpers
// spreads out instead of piling onto the machine that looked idle a moment ago. A placement
// is pending for 90 s, and for as long as its chat is still starting (an image build can
// take minutes), until its runtime is live (then it counts as running) or it fails.
//
// Then, in order: machines with room and above the floors (15% of the disk free, at least 5 GiB and at most 100 GiB; 1 GiB memory), then
// full ones (capacity is a preference, not a limit), then ones low on memory, then ones low
// on disk; the best score within the first group that has any (below a floor: the one with
// the most of what's short). Falling back to a machine below a floor emits a warning on
// the chat. Ties go to this machine, then the oldest.

const (
	sampleEvery  = 30 * time.Second
	sampleStale  = 2 * time.Minute  // an older sample isn't used
	reserveFor   = 90 * time.Second // a placement counts as pending at least this long,
	reserveMax   = 15 * time.Minute // and while its chat is starting (an image build), at most this
	diskFloor    = 5 << 30          // bytes free on Docker's data root, at least (lowDisk)
	diskFloorPct = 15               // and this share of the disk, up to diskFloorMax
	diskFloorMax = 100 << 30
	memFloor     = 1 << 30 // bytes available
	pendingCores = 1.0     // what a just-placed chat is taken to use until sampled
	pendingMem   = 1 << 30
	maxPrice     = 100000 // per hour, for validation

	wCPU, wMem, wDisk, wSlots = 0.35, 0.25, 0.10, 0.30
	wImage, wRepos, wPrice    = 0.10, 0.03, 0.03
	// wBrowser: the machine can run the project's browser (or it has none): a project with the
	// browser on prefers such machines, about as much as a warm image and a little more
	wBrowser = 0.15
)

// lowDisk: free is below the disk's floor, diskFloorPct of total within [diskFloor,
// diskFloorMax] (a fixed 5 GB was 1% of a 500 GB disk: too late to tidy).
func lowDisk(free, total uint64) bool {
	return free < min(max(total*diskFloorPct/100, diskFloor), diskFloorMax)
}

// usageSample is what placement keeps of a machine's usage.
type usageSample struct {
	at                  time.Time
	taken               int64   // the reading's own time (a cached reading isn't counted twice)
	busy                float64 // 0..1, smoothed
	load                float64 // 1-minute load per core
	cores               int
	memAvail, memTotal  uint64
	diskFree, diskTotal uint64
	hasDisk             bool
	pressure            *Pressure
}

// placeCandidate is one machine as placement sees it.
type placeCandidate struct {
	ID, Name  string
	Capacity  int
	Running   int // chats live there
	Pending   int // placed there moments ago, not live yet
	Unsampled int // placed there since its sample was taken
	Price     float64
	Usage     *usageSample // nil: no recent sample
	Image     bool         // the project's current image is already there (pulled, or built here)
	Repos     bool         // its repositories are there
	// NoBrowser: the project's agents have a browser and this machine can't run one (D18: a
	// preference in the score, wBrowser)
	NoBrowser bool
}

// placeScore is a candidate's score and its parts.
type placeScore struct {
	c                      *placeCandidate
	CPU, Mem, Disk, Slots  float64 // headroom, 0..1
	Price                  float64 // the price term's share, 0..1
	Score                  float64
	full, lowMem, lowDisk  bool
	busyPct, memFree, free float64 // for the reason: CPU %, GB available, GB free
}

func (s *placeScore) tier() int {
	switch {
	case s.lowDisk:
		return 3
	case s.lowMem:
		return 2
	case s.full:
		return 1
	}
	return 0
}

// scoreCandidates scores machines as the comment at the top says, best first.
func scoreCandidates(cs []placeCandidate) []placeScore {
	dearest := 0.0
	for _, c := range cs {
		dearest = max(dearest, c.Price)
	}
	out := make([]placeScore, len(cs))
	for i := range cs {
		c := &cs[i]
		s := placeScore{c: c, CPU: 0.5, Mem: 0.5, Disk: 0.5}
		if u := c.Usage; u != nil {
			cores := float64(max(1, u.cores))
			util := (u.busy + min(1, u.load)) / 2
			util = min(1, util+float64(c.Unsampled)*pendingCores/cores)
			s.CPU, s.busyPct = 1-util, util*100
			if u.memTotal > 0 {
				// the floor is what the sample saw; chats on their way only lower the score
				avail := max(0, float64(u.memAvail)-float64(c.Unsampled)*pendingMem)
				s.Mem, s.memFree, s.lowMem = avail/float64(u.memTotal), float64(u.memAvail)/1e9, u.memAvail < memFloor
			}
			if u.hasDisk && u.diskTotal > 0 {
				s.Disk, s.free, s.lowDisk = float64(u.diskFree)/float64(u.diskTotal), float64(u.diskFree)/1e9, lowDisk(u.diskFree, u.diskTotal)
			}
		}
		load := c.Running + c.Pending
		s.Slots = max(-1, 1-float64(load)/float64(max(1, c.Capacity))) // below 0 when over capacity
		s.full = load >= max(1, c.Capacity)
		if dearest > 0 {
			s.Price = 1 - c.Price/dearest
		}
		s.Score = wCPU*s.CPU + wMem*s.Mem + wDisk*s.Disk + wSlots*s.Slots + wPrice*s.Price
		if c.Image {
			s.Score += wImage
		}
		if c.Repos {
			s.Score += wRepos
		}
		if !c.NoBrowser {
			s.Score += wBrowser // (D18: a preference, not a rule)
		}
		out[i] = s
	}
	slices.SortStableFunc(out, func(a, b placeScore) int {
		if d := cmp.Compare(a.tier(), b.tier()); d != 0 {
			return d
		}
		switch a.tier() { // below a floor: the one nearest to it
		case 3:
			if d := cmp.Compare(b.free, a.free); d != 0 {
				return d
			}
		case 2:
			if d := cmp.Compare(b.memFree, a.memFree); d != 0 {
				return d
			}
		}
		if d := cmp.Compare(b.Score, a.Score); d != 0 {
			return d
		}
		if a.c.ID == store.LocalMachine || b.c.ID == store.LocalMachine {
			return boolInt(b.c.ID == store.LocalMachine) - boolInt(a.c.ID == store.LocalMachine)
		}
		return 0 // (stable: the store lists the oldest first)
	})
	return out
}

func clamp01(v float64) float64 { return min(1, max(0, v)) }

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// placementReason says why the first was picked: its strongest leads over the runner-up
// (the first that scores lower: ones it ties with are named).
func placementReason(ranked []placeScore) string {
	best := ranked[0]
	if len(ranked) == 1 {
		return "the only machine available"
	}
	var tied []string
	next := ranked[len(ranked)-1]
	for _, s := range ranked[1:] {
		// (below a floor, the order is by what's short, not the score: no ties there)
		if s.tier() != best.tier() || best.tier() >= 2 || best.Score-s.Score > 1e-9 {
			next = s
			break
		}
		tied = append(tied, s.c.Name)
	}
	type factor struct {
		lead float64
		text string
	}
	var fs []factor
	add := func(lead float64, text string) {
		if lead > 1e-9 {
			fs = append(fs, factor{lead, text})
		}
	}
	if best.c.Usage != nil {
		add(wCPU*(best.CPU-next.CPU), fmt.Sprintf("CPU %.0f%% busy", best.busyPct))
		add(wMem*(best.Mem-next.Mem), fmt.Sprintf("%.1f GB memory free", best.memFree))
		if best.c.Usage.hasDisk {
			add(wDisk*(best.Disk-next.Disk), fmt.Sprintf("%.0f GB disk free", best.free))
		}
	}
	add(wSlots*(best.Slots-next.Slots), fmt.Sprintf("%d of %d chats", best.c.Running+best.c.Pending, best.c.Capacity))
	add(wImage*float64(boolInt(best.c.Image)-boolInt(next.c.Image)), "its image is already there")
	add(wRepos*float64(boolInt(best.c.Repos)-boolInt(next.c.Repos)), "its repositories are there")
	add(wBrowser*float64(boolInt(next.c.NoBrowser)-boolInt(best.c.NoBrowser)), "it can run the project's browser")
	if best.c.Price == 0 {
		add(wPrice*(best.Price-next.Price), "costs nothing extra")
	} else {
		add(wPrice*(best.Price-next.Price), fmt.Sprintf("cheaper (%.2f an hour)", best.c.Price))
	}
	if best.tier() < next.tier() {
		switch next.tier() {
		case 1:
			fs = append([]factor{{1, next.c.Name + " is full"}}, fs...)
		case 2:
			fs = append([]factor{{1, next.c.Name + " is low on memory"}}, fs...)
		case 3:
			fs = append([]factor{{1, next.c.Name + " is low on disk"}}, fs...)
		}
	}
	slices.SortStableFunc(fs, func(a, b factor) int { return cmp.Compare(b.lead, a.lead) })
	var parts []string
	for _, f := range fs[:min(3, len(fs))] {
		parts = append(parts, f.text)
	}
	head := fmt.Sprintf("best of %d machines", len(ranked))
	if len(tied) > 0 {
		head += " (tied with " + strings.Join(tied, ", ") + ")"
	}
	if len(parts) == 0 || len(tied) == len(ranked)-1 {
		return head
	}
	return head + ": " + strings.Join(parts, ", ")
}

// placementWarning is set when the pick is below a floor (every candidate was).
func placementWarning(best placeScore) string {
	switch {
	case best.lowDisk:
		return fmt.Sprintf("Every machine that can run this chat is low on disk; it starts on %s, which has %.1f GB free.", best.c.Name, best.free)
	case best.lowMem:
		return fmt.Sprintf("Every machine that can run this chat is low on disk or memory; it starts on %s, which has %.1f GB of memory available.", best.c.Name, best.memFree)
	}
	return ""
}

// ---------- the engine's side ----------

// placer holds what placement knows between placements.
type placer struct {
	mu       sync.Mutex // one placement at a time, so each sees the ones before it
	samples  map[string]*usageSample
	reserved map[string]reservation // thread id -> where it was just placed
	// usage reads a machine's load (readLoad: no Docker counts or sizes); tests replace it
	usage func(ctx context.Context, id string) (*HostUsage, error)
}

type reservation struct {
	machine string
	at      time.Time
}

func (e *Engine) readMachineUsage(ctx context.Context, id string) (*HostUsage, error) {
	if f := e.place.usage; f != nil {
		return f(ctx, id)
	}
	return e.readLoad(ctx, id)
}

// SampleMachines keeps a recent usage sample of every online machine: for placement, and for
// the pressure the apps and agents see (a lone or draining machine's too).
func (e *Engine) SampleMachines(ctx context.Context) {
	tick := time.NewTicker(sampleEvery)
	defer tick.Stop()
	for {
		e.noteLocalDocker() // (not a sample: the apps hear when this computer's Docker changed)
		e.sampleMachines(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (e *Engine) sampleMachines(ctx context.Context) {
	ms, err := e.st.Machines()
	if err != nil {
		return
	}
	var ids []string
	for _, m := range ms {
		if e.machineOnline(m.ID) {
			ids = append(ids, m.ID)
		}
	}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if u, err := e.readMachineUsage(rctx, id); err == nil && u != nil {
				e.recordSample(id, u, time.Now())
			}
		}()
	}
	wg.Wait()
}

// recordSample keeps a reading; busy is smoothed with the previous sample (half each).
func (e *Engine) recordSample(id string, u *HostUsage, now time.Time) {
	s := &usageSample{at: now, taken: u.Taken, busy: clamp01(u.CPU.Percent / 100), cores: max(1, u.CPU.Cores),
		memAvail: u.Memory.Available, memTotal: u.Memory.Total}
	s.load = u.CPU.Load[0] / float64(s.cores)
	level := ""
	defer func() {
		if level != "" { // (outside place.mu)
			e.machinesChanged()
		}
	}()
	if d, ok := placementDisk(u.Disks); ok {
		s.diskFree, s.diskTotal, s.hasDisk = d.Free, d.Total, true
		e.noteDisk(id, d.Free, d.Total) // (low: tidied now, not only ranked lower)
	}
	e.place.mu.Lock()
	defer e.place.mu.Unlock()
	if e.place.samples == nil {
		e.place.samples = map[string]*usageSample{}
	}
	prev := e.place.samples[id]
	if prev != nil && now.Sub(prev.at) >= sampleStale { // (the apps were told nothing meanwhile: machinePressure)
		prev = nil
	}
	if prev != nil {
		if prev.taken == u.Taken && u.Taken != 0 {
			return // the same reading
		}
		s.busy = (prev.busy + s.busy) / 2
	}
	s.pressure = pressureOf(u, s.busy)
	if prev == nil || prev.pressure.Level != s.pressure.Level {
		level = s.pressure.Level
	}
	e.place.samples[id] = s
}

// placementDisk is the filesystem images and containers go on: Docker's data root, else
// Switchboard's data, else the root.
func placementDisk(ds []DiskUsage) (DiskUsage, bool) {
	for _, role := range []string{"docker", "data", "system"} {
		for _, d := range ds {
			if slices.Contains(d.Roles, role) {
				return d, true
			}
		}
	}
	return DiskUsage{}, false
}

// imageKeyVersion changes what every image key is when what a key names changes: "2", images
// built on the machines that run them (a machine's key from before named a pulled image).
const imageKeyVersion = "2"

// imageKey identifies a project's image the same way on every machine: the base image's
// tag, the bootstrap script, the build secrets' names and the image's mark (their values and
// the Rebuild count, keyed: imageMark). (The tag a machine builds also hashes its base image's
// id, which may differ between machines.)
func (e *Engine) imageKey(p *store.Project) string {
	return e.requestKey(e.imageRequest(p, p.Bootstrap))
}

// requestKey is the image key of a build's request: what a machine is asked to build (a
// start's Image, a "build" command's), so what's recorded as built there is what was asked
// for, whatever changed while it built.
func (e *Engine) requestKey(req ImageRequest) string {
	names := make([]string, 0, len(req.BuildSecrets))
	for n := range req.BuildSecrets {
		names = append(names, n)
	}
	slices.Sort(names)
	in := imageKeyVersion + "\x00" + e.images.BaseTag() + "\x00" + req.Bootstrap + "\x00" + strings.Join(names, ",")
	if req.Mark != "" {
		in += "\x00" + req.Mark
	}
	h := sha256.Sum256([]byte(in))
	return hex.EncodeToString(h[:])[:16]
}

// markWarm records that a machine has the project's current image and repositories (a chat
// of it started there, or the image was built there).
func (e *Engine) markWarm(machineID string, p *store.Project) {
	e.markWarmKey(machineID, p.ID, e.imageKey(p))
}

// The warm marks go with what they describe: a machine's when it leaves the pool, a
// project's when it's deleted, and a machine's for the projects a gc tells it to drop
// (their images and copies go there). A new base image, bootstrap, build secret or Rebuild
// changes the key, so the old mark stops counting by itself (and the machine builds the new
// image ahead of its chats: prewarm, workerbuilds.go).

// forgetMachine drops what placement knows of a machine that left the pool.
func (e *Engine) forgetMachine(machineID string) {
	_ = e.st.DeleteSettings("warm:" + machineID + ":*")
	e.forgetPrewarmFailures(machineID)
	e.machineStops.Range(func(k, v any) bool {
		if v.(machineStop).machine == machineID {
			e.machineStops.Delete(k)
		}
		return true
	})
	e.place.mu.Lock()
	defer e.place.mu.Unlock()
	delete(e.place.samples, machineID)
	for tid, r := range e.place.reserved {
		if r.machine == machineID {
			delete(e.place.reserved, tid)
		}
	}
}

// forgetProject drops a deleted project's warm marks, Rebuild count and built image key.
func (e *Engine) forgetProject(projectID string) {
	_ = e.st.DeleteSettings("warm:*:" + projectID)
	_ = e.st.DeleteSettings("rebuild:" + projectID)
	_ = e.st.DeleteSettings("built_key:" + projectID)
}

// coldExcept drops a machine's warm marks but those of the projects it keeps.
func (e *Engine) coldExcept(machineID string, keep map[string]bool) {
	prefix := "warm:" + machineID + ":"
	keys, _ := e.st.SettingKeys(prefix + "*")
	for _, k := range keys {
		if !keep[strings.TrimPrefix(k, prefix)] {
			_ = e.st.DeleteSettings(k) // (ids hold no glob characters)
		}
	}
}

// placeNew picks one of the candidates for a chat and reserves it (an orchestrator reserves
// nothing), so placements under way at the same moment spread out. The chat's "placed" event says why.
func (e *Engine) placeNew(t *store.Thread, p *store.Project, ms []store.Machine) string {
	lean := leanChat(t)
	if len(ms) == 1 { // no choice: no usage needed
		if !lean {
			e.reserve(t.ID, ms[0].ID)
		}
		e.Emit(p.ID, t.ID, "placed", map[string]any{"machine": ms[0].ID, "name": ms[0].Name, "reason": "the only machine available"}, false)
		return ms[0].ID
	}
	key := e.imageKey(p)
	warm := make([]string, len(ms))
	noBrowser := make([]bool, len(ms))
	wantBrowser := browserOn(p) && !lean && !isConsult(t)
	for i, m := range ms {
		warm[i] = e.st.Setting("warm:" + m.ID + ":" + p.ID)
		noBrowser[i] = wantBrowser && e.browserKnownNone(m.ID)
	}
	e.place.mu.Lock()
	now := time.Now()
	e.pruneReservations(now)
	cs := make([]placeCandidate, 0, len(ms))
	for i, m := range ms {
		c := placeCandidate{ID: m.ID, Name: m.Name, Capacity: m.Capacity, Price: m.Price}
		if !lean {
			c.Running, _ = e.machineLoad(m.ID)
		}
		if s := e.place.samples[m.ID]; s != nil && now.Sub(s.at) < sampleStale {
			c.Usage = s
		}
		for tid, r := range e.place.reserved {
			if r.machine != m.ID || tid == t.ID {
				continue
			}
			pending := r.pending(e, tid, now)
			if pending && !lean {
				c.Pending++ // (once live, machineLoad counts it)
			}
			if c.Usage != nil && (pending || r.at.After(c.Usage.at)) { // not in its sample yet
				c.Unsampled++
			}
		}
		c.Image = !lean && warm[i] == key
		c.Repos = !lean && (warm[i] != "" || m.ID == store.LocalMachine) // (the control plane holds them)
		c.NoBrowser = noBrowser[i]
		cs = append(cs, c)
	}
	ranked := scoreCandidates(cs)
	best := ranked[0]
	if !lean {
		e.reserveLocked(t.ID, best.c.ID, now)
	}
	e.place.mu.Unlock()

	reason, warning := placementReason(ranked), placementWarning(best)
	scores := make([]map[string]any, 0, len(ranked))
	for _, s := range ranked {
		scores = append(scores, map[string]any{"machine": s.c.ID, "name": s.c.Name, "score": round2(s.Score),
			"cpu": round2(s.CPU), "memory": round2(s.Mem), "disk": round2(s.Disk), "slots": round2(s.Slots),
			"image": s.c.Image, "sampled": s.c.Usage != nil})
	}
	payload := map[string]any{"machine": best.c.ID, "name": best.c.Name, "reason": reason, "scores": scores}
	if warning != "" {
		payload["warning"] = warning
		log.Printf("chat %s: %s", t.ID, warning)
	}
	e.Emit(p.ID, t.ID, "placed", payload, false)
	return best.c.ID
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func (e *Engine) reserve(threadID, machineID string) {
	e.place.mu.Lock()
	defer e.place.mu.Unlock()
	e.reserveLocked(threadID, machineID, time.Now())
}

func (e *Engine) reserveLocked(threadID, machineID string, now time.Time) {
	if e.place.reserved == nil {
		e.place.reserved = map[string]reservation{}
	}
	e.pruneReservations(now)
	e.place.reserved[threadID] = reservation{machine: machineID, at: now}
}

// pending: the chat placed there is on its way (not live there yet, not failed): for
// reserveFor, and after that while it's still starting.
func (r reservation) pending(e *Engine, threadID string, now time.Time) bool {
	if rt := e.liveRuntime(threadID); rt != nil && rt.machine == r.machine {
		return false
	}
	t, err := e.st.Thread(threadID)
	if err != nil {
		return false
	}
	switch t.Status {
	case "starting":
		return now.Sub(r.at) < reserveMax
	case "error", "stopped", "done":
		return false // it didn't start
	}
	return now.Sub(r.at) < reserveFor
}

// pruneReservations drops the ones that can no longer count (place.mu held).
func (e *Engine) pruneReservations(now time.Time) {
	for id, r := range e.place.reserved {
		if now.Sub(r.at) >= reserveMax || (now.Sub(r.at) >= reserveFor && !r.pending(e, id, now)) {
			delete(e.place.reserved, id)
		}
	}
}

// Placement is why a chat was placed where it was (its latest "placed" event).
func (e *Engine) Placement(threadID string) map[string]string {
	evs, err := e.st.RecentEvents(threadID, []string{"placed"}, 1)
	if err != nil || len(evs) == 0 {
		return nil
	}
	var p struct {
		Machine string `json:"machine"`
		Reason  string `json:"reason"`
		Warning string `json:"warning"`
	}
	if json.Unmarshal(evs[len(evs)-1].Payload, &p) != nil {
		return nil
	}
	return map[string]string{"machine": p.Machine, "reason": p.Reason, "warning": p.Warning}
}
