package core

import (
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- build attempts: a chat's start's image build, and the end of its log ----------
//
// The record (store.BuildAttempt) is made when a chat's start builds its project's image —
// locally in buildImage (the thread it was asked for comes from the chat's start), or on a
// pool machine from the lines the machine streams while it builds (machineapi.go, with the
// thread the machine's buildLog carries). It is settled as the build ends: built when the
// image came out, failed with the error when it didn't, interrupted when the server stopped
// under it or a new start of the chat began. The steps and their times are read from the
// build's own lines (docker build --progress=plain: "#7 3.21 text") when the log is read.

// maxAttemptErr: how much of a build's error an attempt keeps.
const maxAttemptErr = 4000

// attemptLog batches a build's log lines into its attempt row: a chatty local build writes
// thousands of lines, and each store append holds the store-wide mutex (the machine's own path
// batches the same way, internal/machine's buildLog). Flushed before the attempt is settled;
// an append to a settled attempt is dropped by the store (its log is final).
type attemptLog struct {
	e   *Engine
	id  string
	who string // the chat's id, for log messages
	mu  sync.Mutex
	buf strings.Builder
}

func (l *attemptLog) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.WriteString(line)
	l.buf.WriteByte('\n')
	if l.buf.Len() >= 64*1024 {
		l.flushLocked()
	}
}

// flush writes what is buffered to the attempt (safe to call more than once, and after a settle).
func (l *attemptLog) flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flushLocked()
}

func (l *attemptLog) flushLocked() {
	if l.buf.Len() == 0 {
		return
	}
	if err := l.e.st.AppendBuildOutput(l.id, l.buf.String()); err != nil {
		log.Printf("the build log of %s: %v", l.who, err)
	}
	l.buf.Reset()
}

// recordStartBuildLines keeps the log of the image build a chat's start is doing on a machine
// (its buildLog streams the build's lines here as they come). A line of no start under way on
// this server (a late batch after a restart settled the attempt; a warm start's, which has no
// start record) goes only to the apps' ephemeral view, as it always has.
//
// The attempt is kept in e.startAttempts by the thread, for the start's own end to settle
// (endStartAttempt): looking one up by thread alone would mistake a proposal build's attempt
// (running beside the start) for the start's, and late batches would make the attempt again
// once it is settled.
func (e *Engine) recordStartBuildLines(m *store.Machine, pid, threadID string, lines []string) {
	if len(lines) == 0 || e.StartPhaseOf(threadID) == nil {
		return
	}
	t, err := e.st.Thread(threadID)
	if err != nil || t.ProjectID != pid || t.Status != "starting" {
		return
	}
	text := strings.Join(lines, "\n") + "\n"
	if v, ok := e.startAttempts.Load(threadID); ok { // (this start's attempt: appended, or settled already — late batches are dropped)
		a, err := e.st.BuildAttempt(v.(string))
		if err != nil || a.Status != "running" {
			return
		}
		if err := e.st.AppendBuildOutput(a.ID, text); err != nil {
			log.Printf("the build log of %s's start: %v", threadID, err)
		}
		return
	}
	// A first batch: the id is reserved in the map before the row is made, so two batches racing
	// here make one attempt, not two (the loser's lines join the winner's; an orphaned row would
	// keep showing as the chat's newest).
	id := store.NewID("ba_")
	if v, loaded := e.startAttempts.LoadOrStore(threadID, id); loaded {
		if a, err := e.st.BuildAttempt(v.(string)); err == nil && a.Status == "running" {
			if err := e.st.AppendBuildOutput(a.ID, text); err != nil {
				log.Printf("the build log of %s's start: %v", threadID, err)
			}
		}
		return
	}
	a := &store.BuildAttempt{ID: id, ProjectID: pid, ThreadID: threadID, Machine: m.ID, MachineName: m.Name,
		Status: "running", Started: time.Now().UnixMilli()}
	if err := e.st.InsertBuildAttempt(a); err != nil {
		e.startAttempts.Delete(threadID) // (no row was made: the next batch tries again)
		log.Printf("the build attempt of %s's start: %v", threadID, err)
		return
	}
	if err := e.st.AppendBuildOutput(a.ID, text); err != nil {
		log.Printf("the build log of %s's start: %v", threadID, err)
	}
}

// endStartAttempt ends the image build of a chat's start on a machine: the machine's buildLog
// flushed its lines before the start command answered (internal/machine/images.go), so the log
// is whole by now. err is the start's error (nil: its build came out). The map entry stays (a
// settled attempt: late batches are dropped, never make the attempt again) until the chat
// leaves "starting" (endStartPhase).
func (e *Engine) endStartAttempt(threadID string, err error) {
	v, ok := e.startAttempts.Load(threadID)
	if !ok {
		return // (the start built nothing on the machine: no attempt to end)
	}
	a, aerr := e.st.BuildAttempt(v.(string))
	if aerr != nil || a.Status != "running" {
		return
	}
	status, msg := "built", ""
	switch {
	case e.bgCtx.Err() != nil:
		status, msg = "interrupted", "the server stopped while the build was running"
	case err != nil:
		if s := e.StartPhaseOf(threadID); s != nil && (s.Phase == PhaseWorkspace || s.Phase == PhaseAgent) {
			status = "built" // (the machine's own steps: it reports the workspace only once its image is built — the start failed after the build, not in it)
		} else {
			status, msg = "failed", clip(e.maskText(a.ProjectID, err.Error()), maxAttemptErr) // (masked before clipped)
		}
	}
	if serr := e.st.SettleBuildAttempt(a.ID, status, msg); serr != nil {
		log.Printf("ending the build attempt of %s's start: %v", threadID, serr)
	}
}

// settleBuildAttempts, at start: an attempt still running was cut by the server's stop (or
// crash), like its project's build (settleInterruptedBuilds).
func (e *Engine) settleBuildAttempts() {
	n, err := e.st.SettleBuildAttempts("the server stopped while its build was running")
	if err != nil {
		log.Printf("settling the build attempts: %v", err)
	} else if n > 0 {
		log.Printf("settled %d build attempts the server's stop cut", n)
	}
}

// ---------- reading a build's steps out of its log ----------

// buildStepLine is a line of docker build --progress=plain output from a step: "#7 3.21 text"
// (the seconds since the build began). Buildkit's own step lines carry no elapsed time:
// "#7 DONE 0.12s", "#7 ERROR ...".
var (
	buildStepLine  = lazyRegexp(`^#(\d+) ([0-9]+(?:\.[0-9]+)?)\s`)
	buildStepDone  = lazyRegexp(`^#(\d+) (DONE|ERROR|CACHED|EXPORTING) ([0-9]+(?:\.[0-9]+)?)s`)
	buildExitCode  = lazyRegexp(`exit status (\d+)`)
	buildExitCode2 = lazyRegexp(`exit code: (\d+)`)
)

// buildStep is one step of a build, read from its log's lines: the step's number (docker's,
// "#N …"), what it took (its last line's elapsed minus the step before it's last: the seconds
// between its steps are its preparing), how many lines it wrote, and whether it's the step a
// failed build died at (the last one its log reached).
type buildStep struct {
	Step    int
	Took    float64
	Lines   int
	Failed  bool
	ErrText string // an ERROR line's text, when the step wrote one
}

// parseBuildSteps reads a build's log into its steps, in the order they ran. A log without
// step lines (a build that never got going, output of another shape) gives none.
func parseBuildSteps(output string, failed bool) []buildStep {
	var steps []buildStep
	byNum := map[int]int{}    // step number → its index in steps (indices, not pointers: append may move the slice)
	last := map[int]float64{} // each step's last elapsed
	prevEnd := 0.0            // the step before the current one ended (its last elapsed)
	cur := -1                 // the step the current line belongs to
	curIdx := -1
	for _, line := range strings.Split(output, "\n") {
		num, secs, text := 0, 0.0, ""
		if m := buildStepLine.FindStringSubmatch(line); m != nil {
			num, _ = strconv.Atoi(m[1])
			secs, _ = strconv.ParseFloat(m[2], 64)
			text = line[len(m[0]):]
		} else if m := buildStepDone.FindStringSubmatch(line); m != nil {
			num, _ = strconv.Atoi(m[1])
			secs, _ = strconv.ParseFloat(m[3], 64)
			text = line[len(m[0]):]
		} else {
			continue
		}
		if num != cur { // (a new step: the one before ended at its last elapsed; the seconds between are this step's preparing)
			if curIdx >= 0 {
				prevEnd = max(prevEnd, last[cur])
			}
			cur = num
			if i, ok := byNum[num]; ok { // (a step's lines interleave with later steps': BuildKit runs them in parallel)
				curIdx = i
			} else {
				curIdx = len(steps)
				steps = append(steps, buildStep{Step: num})
				byNum[num] = curIdx
			}
		}
		s := &steps[curIdx]
		if d := secs - prevEnd; d > s.Took { // (its last line's elapsed, DONE's completion included: the step ended then)
			s.Took = d
		}
		s.Lines++
		if secs > last[num] {
			last[num] = secs
		}
		if strings.HasPrefix(strings.TrimSpace(text), "ERROR") && s.ErrText == "" {
			s.ErrText = strings.TrimSpace(text)
		}
	}
	// a failed build died at the last step its log reached (docker stops at the one that
	// failed; its error line carries the step's number too when it names one)
	if failed && len(steps) > 0 {
		steps[len(steps)-1].Failed = true
	}
	return steps
}

// buildExitStatus is the exit status a build's error reports (docker's, or the builder's), or
// 0 when it names none.
func buildExitStatus(err string) int {
	for _, re := range []*lazyRE{buildExitCode, buildExitCode2} {
		if m := re.FindStringSubmatch(err); m != nil {
			n, _ := strconv.Atoi(m[1])
			return n
		}
	}
	return 0
}
