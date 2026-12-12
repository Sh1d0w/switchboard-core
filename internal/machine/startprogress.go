package machine

import (
	"bufio"
	"context"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// startProgress tells the control plane where a chat's start is on this machine (the image
// download, layer by layer, then the workspace), for the apps: a start that downloads a new
// image takes minutes. Reports go one at a time, at most one a second; only the latest counts.
type startProgress struct {
	a        *Agent
	threadID string
	mu       sync.Mutex
	next     *progressReport // the latest not sent yet
	sending  bool
	last     time.Time
	layers   layerCount // the start's downloads (the base image's, then the project's: one count)
}

// layerCount: the layers a start's downloads have seen, and those done (by id: the project's
// image shares the base image's).
type layerCount struct{ seen, done map[string]bool }

func (l *layerCount) see(id string, done bool) (changed bool) {
	if l.seen == nil {
		l.seen, l.done = map[string]bool{}, map[string]bool{}
	}
	changed = !l.seen[id]
	l.seen[id] = true
	if done && !l.done[id] {
		l.done[id], changed = true, true
	}
	return changed
}

// pulled: a download finished, so every layer it saw is here.
func (l *layerCount) pulled() {
	for id := range l.seen {
		l.done[id] = true
	}
}

type progressReport struct {
	ThreadID string `json:"thread_id"`
	Phase    string `json:"phase"` // "pulling" | "building" | "workspace"
	Done     int    `json:"done,omitempty"`
	Total    int    `json:"total,omitempty"`
	Bytes    int64  `json:"bytes,omitempty"` // workspace: the repositories' bytes received
}

type progressKey struct{}

func withProgress(ctx context.Context, p *startProgress) context.Context {
	return context.WithValue(ctx, progressKey{}, p)
}

func progressOf(ctx context.Context) *startProgress {
	p, _ := ctx.Value(progressKey{}).(*startProgress)
	return p
}

// report queues a step (nil-safe: starts only carry one).
func (p *startProgress) report(phase string, done, total int) {
	if p == nil {
		return
	}
	p.queue(&progressReport{ThreadID: p.threadID, Phase: phase, Done: done, Total: total})
}

// reportRepos: the workspace step while the project's repositories are copied here (those
// done of all, and the bytes received so far).
func (p *startProgress) reportRepos(done, total int, bytes int64) {
	if p == nil {
		return
	}
	p.queue(&progressReport{ThreadID: p.threadID, Phase: core.PhaseWorkspace, Done: done, Total: total, Bytes: bytes})
}

func (p *startProgress) queue(r *progressReport) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next = r
	if !p.sending {
		p.sending = true
		go p.send()
	}
}

func (p *startProgress) send() {
	for {
		p.mu.Lock()
		if wait := time.Second - time.Since(p.last); wait > 0 {
			p.mu.Unlock()
			time.Sleep(wait)
			p.mu.Lock()
		}
		r := p.next
		p.next = nil
		if r == nil {
			p.sending = false
			p.mu.Unlock()
			return
		}
		p.last = time.Now()
		p.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, _, _ = p.a.post(ctx, "/machine/v1/start-progress", r, nil) // (a control plane from before has no such call: no matter)
		cancel()
	}
}

// reportBuilds: a build of the image here (the image code reports it: core.WithStartPhase)
// shows as the start's "building" step.
func reportBuilds(ctx context.Context) context.Context {
	prog := progressOf(ctx)
	if prog == nil {
		return ctx
	}
	return core.WithStartPhase(ctx, func(phase string, edit func(*core.StartPhase)) {
		var s core.StartPhase
		if phase == core.PhaseImage && edit != nil {
			edit(&s)
		}
		if s.Built {
			prog.report(core.PhaseBuilding, 0, 0)
		}
	})
}

// pullLineRe: a layer's line in docker pull's plain output ("<id>: <status>").
var pullLineRe = regexp.MustCompile(`^([0-9a-f]{12}): (.+)$`)

// pullLayers follows docker pull's plain output, counting its layers in l and calling fn with
// the layers done and known. It returns the output's last line (for an error), and reads r to
// its end (docker would block on a full pipe).
func pullLayers(r io.Reader, l *layerCount, fn func(done, total int)) string {
	defer io.Copy(io.Discard, r) // (a line past the scanner's limit ends the scan)
	last := ""
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		last = line
		m := pullLineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if l.see(m[1], m[2] == "Pull complete" || m[2] == "Already exists") {
			fn(len(l.done), len(l.seen))
		}
	}
	return last
}
