package core

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A chat's start, step by step, for the apps: a start can take minutes (the project's image
// built again after it changed, sent to the registry, downloaded by the chat's machine) and
// "starting" alone looks stuck. The current step goes out as an ephemeral "start_phase" event
// and with GET /api/v1/threads/{id} ("start"); it ends when the chat leaves "starting".
//
// The steps, in order:
//
//	machine    waiting for the chat's machine to come online
//	image      the project's image: checked, built when it changed (a build already under way
//	           waits); on another machine only checked (it builds its own)
//	sending    the base image into the control plane's registry, for the chat's machine (once
//	           a version)
//	repos      the project's repositories fetched
//	pulling    the machine downloads the base image (done/total: its layers), when it lacks it
//	building   the machine builds the project's image (on the base it pulled; a machine with
//	           another kind of CPU builds the base too), when it lacks it
//	workspace  the workspace made ready and the container started (on a machine, first its
//	           copies of the project's repositories: done/total, bytes)
//	agent      the container is up; the agent starts in it
const (
	PhaseMachine   = "machine"
	PhaseImage     = "image"
	PhaseSending   = "sending"
	PhaseRepos     = "repos"
	PhasePulling   = "pulling"
	PhaseBuilding  = "building"
	PhaseWorkspace = "workspace"
	PhaseAgent     = "agent"
)

// StartPhase is where a chat's start is.
type StartPhase struct {
	Phase   string `json:"phase"`             // one of the Phase* steps ("" once the start ended)
	Since   int64  `json:"since"`             // when this step began (ms)
	Began   int64  `json:"began"`             // when the start began (ms)
	Remote  bool   `json:"remote"`            // on another machine (its image is sent and downloaded)
	Machine string `json:"machine,omitempty"` // that machine's name
	Built   bool   `json:"built,omitempty"`   // the image is being built (not only checked)
	Done    int    `json:"done,omitempty"`    // pulling: layers downloaded; workspace: repositories copied to the machine
	Total   int    `json:"total,omitempty"`   // pulling: layers in all (0: not known yet); workspace: repositories (0: none being copied)
	Bytes   int64  `json:"bytes,omitempty"`   // workspace: bytes of the repositories received so far
	// ImageBuilt: this start built the project's image (or waited for its build)
	ImageBuilt bool `json:"image_built,omitempty"`
	// Took: what each finished step took (ms), by step
	Took map[string]int64 `json:"took,omitempty"`
	// Now: the server's clock when this was sent (ms), for the apps' times whatever their clock
	Now int64 `json:"now,omitempty"`
}

// clone copies a start's record (its Took is its own).
func (s *StartPhase) clone() *StartPhase {
	c := *s
	c.Took = maps.Clone(s.Took)
	return &c
}

// startPhases holds the starts under way, by thread id.
type startPhases struct {
	mu sync.Mutex
	m  map[string]*StartPhase
}

// StartPhaseOf is the start under way for a chat, if any.
func (e *Engine) StartPhaseOf(threadID string) *StartPhase {
	e.phases.mu.Lock()
	defer e.phases.mu.Unlock()
	if s := e.phases.m[threadID]; s != nil {
		c := s.clone()
		c.Now = time.Now().UnixMilli()
		return c
	}
	return nil
}

// setStartPhase moves a chat's start to a step (and tells the apps); edit, when given, sets
// the step's details. A step it is already at only changes its details.
func (e *Engine) setStartPhase(threadID, phase string, edit func(*StartPhase)) {
	e.moveStart(threadID, phase, edit, false)
}

// moveStart is setStartPhase; fromMachine: a machine's report, which only moves a start that
// is under way, and never once its container is up (a late report).
//
// The status is read under the lock that endStartPhase takes: a start that ended (its status
// is written before the record goes) is never made again by a late step.
func (e *Engine) moveStart(threadID, phase string, edit func(*StartPhase), fromMachine bool) {
	e.phases.mu.Lock()
	defer e.phases.mu.Unlock()
	t, err := e.st.Thread(threadID)
	if err != nil || t.Status != "starting" {
		return
	}
	now := time.Now().UnixMilli()
	if e.phases.m == nil {
		e.phases.m = map[string]*StartPhase{}
	}
	s := e.phases.m[threadID]
	if fromMachine && (s == nil || s.Phase == PhaseAgent) {
		return
	}
	changed := s == nil || s.Phase != phase || edit != nil
	if s == nil {
		s = &StartPhase{Began: now}
		if t.MachineID != "" && t.MachineID != store.LocalMachine {
			s.Remote = true
			if m, err := e.st.Machine(t.MachineID); err == nil {
				s.Machine = m.Name
			}
		}
		e.phases.m[threadID] = s
	}
	if s.Phase != phase {
		if s.Phase != "" {
			if s.Took == nil {
				s.Took = map[string]int64{}
			}
			s.Took[s.Phase] += now - s.Since
		}
		s.Phase, s.Since, s.Built, s.Done, s.Total, s.Bytes = phase, now, false, 0, 0, 0
	}
	if edit != nil {
		edit(s)
	}
	if s.Built {
		s.ImageBuilt = true
	}
	if changed { // (under the lock: the apps get a start's steps in order, its end last)
		c := s.clone()
		c.Now = now
		e.Emit(t.ProjectID, t.ID, "start_phase", c, true)
	}
}

// placedStart starts a chat's record afresh once it has a machine (where it waits for one
// is the only step before that).
func (e *Engine) placedStart(t *store.Thread) {
	e.phases.mu.Lock()
	if s := e.phases.m[t.ID]; s != nil {
		s.Remote, s.Machine = false, ""
		if t.MachineID != "" && t.MachineID != store.LocalMachine {
			s.Remote = true
			if m, err := e.st.Machine(t.MachineID); err == nil {
				s.Machine = m.Name
			}
		}
	}
	e.phases.mu.Unlock()
}

// endStartPhase: the chat left "starting" (started, failed, stopped).
func (e *Engine) endStartPhase(t *store.Thread) {
	e.startAttempts.Delete(t.ID) // (its start's build attempt, settled by endStartAttempt: late log batches are dropped now the start is over)
	e.phases.mu.Lock()
	defer e.phases.mu.Unlock()
	if _, had := e.phases.m[t.ID]; had {
		delete(e.phases.m, t.ID)
		e.Emit(t.ProjectID, t.ID, "start_phase", StartPhase{}, true)
	}
}

// dropStaleStart forgets a chat's start record once its start is over, unless the chat is
// still starting (its agent's hello ends it): a start given up for a delete, or one that
// returned early, leaves none behind.
func (e *Engine) dropStaleStart(threadID string) {
	e.phases.mu.Lock()
	if t, err := e.st.Thread(threadID); err == nil && t.Status == "starting" {
		e.phases.mu.Unlock()
		return
	}
	delete(e.phases.m, threadID)
	e.phases.mu.Unlock()
	e.startAttempts.Delete(threadID)
}

// phaseKey carries a start's step reporter into the image code (a build or a push it does
// for a chat's start shows as that start's step).
type phaseKey struct{}

type phaseFunc func(phase string, edit func(*StartPhase))

// WithStartPhase gives ctx a start's step reporter: the image code reports a build to it (a
// machine's own build too: internal/machine).
func WithStartPhase(ctx context.Context, f func(phase string, edit func(*StartPhase))) context.Context {
	return context.WithValue(ctx, phaseKey{}, phaseFunc(f))
}

// ReportPhase tells the start in ctx (if any) its step.
func ReportPhase(ctx context.Context, phase string, edit func(*StartPhase)) {
	if f, ok := ctx.Value(phaseKey{}).(phaseFunc); ok && f != nil {
		f(phase, edit)
	}
}

// building marks the image step as a build (or a wait for one under way).
func building(s *StartPhase) { s.Built = true }
