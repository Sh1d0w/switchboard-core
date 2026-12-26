// Package ui holds what the setup engine and its three views share: the events the engine
// emits, the prompts it asks with, the answers it gets back, the Renderer every view
// implements and the exit codes of every command. It imports nothing beyond the standard
// library: the views (jsonui, plain, tui) depend on it, never the other way round.
package ui

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Exit codes, one table for every swbctl command (docs/site/reference/swbctl.md, "Exit codes").
const (
	ExitOK          = 0   // done
	ExitFailed      = 1   // failed
	ExitUsage       = 2   // usage, or a missing answer
	ExitRemoved     = 3   // removed from the pool (machine serve)
	ExitNeedsSudo   = 10  // needs sudo and none was given (as setup-host.sh)
	ExitInterrupted = 130 // interrupted (Ctrl+C, SIGTERM)
)

// Event types, as the --json protocol names them.
const (
	EventHello    = "hello"
	EventPlan     = "plan"
	EventStep     = "step"
	EventNeed     = "need"
	EventAuth     = "auth"
	EventSign     = "sign"
	EventProgress = "progress"
	EventNotice   = "notice"
	EventResult   = "result"
	EventDone     = "done"
	EventError    = "error"
)

// Step states. "wait" is never sent by the engine except to put a step back (exit 10).
const (
	StateWait = "wait"
	StateRun  = "run"
	StateOK   = "ok"
	StateSkip = "skip"
	StateFail = "fail"
)

// Event is one thing the engine says. Exactly one of the pointer fields is set, by Type.
type Event struct {
	Type     string
	Hello    *Hello
	Plan     []PlanStep
	Step     *Step
	Need     *Prompt
	Auth     *Auth
	Sign     *Sign
	Progress *Progress
	Notice   *Notice
	Result   *Result
	Err      *Failure
}

// Hello is the first event of every stream.
type Hello struct {
	Schema  int
	Version string // swbctl's own version
	Command string // "setup server", "setup machine"
}

// PlanStep is one row of the checklist. ID is setup-host.sh's step id: the desktop
// translates titles by it, so ids never change; Title is the English fallback.
type PlanStep struct {
	ID      string
	Title   string
	Network string // on the "tailscale" row: which network it really is
}

// Step is a change of one row's state. Warnings are things to do later that don't stop the
// setup (the light --here path's Docker and git checks), each with the command to run.
type Step struct {
	ID       string
	State    string
	Text     string
	Warnings []string
}

// Auth is a sign-in link to approve in a browser. Only login.tailscale.com or the given
// Headscale server's links ever get here (setup.ParseLine).
type Auth struct{ URL string }

// Sign is Tailnet Lock's state while the new computer waits for a signature.
type Sign struct {
	NodeKey     string // nodekey:…
	TLPub       string // tlpub:…, maybe empty
	Peer        string // "box-3 (100.64.0.7)": as this computer sees it held back; "" until then
	CanSignHere bool   // this computer is a signing device
	Signing     bool
	Error       string
}

// Command is what a signing device runs.
func (s *Sign) Command() string {
	if s == nil || s.NodeKey == "" {
		return ""
	}
	c := "tailscale lock sign " + s.NodeKey
	if s.TLPub != "" {
		c += " " + s.TLPub
	}
	return c
}

// Progress is a download's progress (bytes).
type Progress struct {
	ID          string
	Done, Total int64
}

// Notice is what the setup waits for outside it, before its first step (another Owner device
// approving the new machine).
type Notice struct{ Text string }

// Result is what a finished setup gives: url and network, and (for the views) how to go on.
type Result struct {
	Values map[string]string // url, network
	Next   []NextStep        // the next steps, as commands
}

// NextStep is a suggestion on the result screen: what it does and the command.
type NextStep struct{ Title, Command string }

// Failure ends a stream that didn't finish. Step is the id of the step it stopped at, Title
// its title; Resumable says that running the same Command again continues (every step of the
// setup checks before it acts). Code is the exit code the command ends with.
type Failure struct {
	Message   string
	Step      string
	Title     string
	Resumable bool
	Command   string
	Code      int
}

// PromptHome is the home menu's question (`swbctl` alone on a terminal): what to do. It is
// shown by the same views as the setup's prompts, outside any setup.
const PromptHome = "home"

// PromptKind says how a prompt is answered.
type PromptKind int

const (
	KindSelect  PromptKind = iota // one of Options
	KindText                      // a line of text
	KindSecret                    // a line of text, never echoed, never kept
	KindConfirm                   // yes or no
)

func (k PromptKind) String() string {
	switch k {
	case KindSelect:
		return "select"
	case KindText:
		return "text"
	case KindSecret:
		return "secret"
	case KindConfirm:
		return "confirm"
	}
	return "unknown"
}

// Option is one choice of a select prompt; Help is its one line (who can reach it…).
type Option struct{ Value, Label, Help string }

// Prompt is something the engine needs and doesn't have. Every prompt names the flag (or the
// stdin line) that answers it, so a script can always give the answer up front: NewPrompt
// refuses a prompt without one, and a test walks every prompt the engine can emit.
type Prompt struct {
	ID      string
	Flag    string // "--network": what answers it on the command line
	Title   string // the question
	Help    string // a line or two under it
	Missing string // "the network isn't chosen": for the error when nobody can answer
	Choices string // "tailscale|headscale|mesh|local": for that error
	Kind    PromptKind
	Options []Option
	Default string
	// Placeholder shows in an empty field; Suggestions are offered as completions.
	Placeholder string
	Suggestions []string
	// Optional prompts don't stop anything when nobody answers (Tailnet Lock's "sign it
	// from here?": the setup goes on waiting for another signing device).
	Optional bool
	// Validate checks a typed answer (as typed, in the terminal UI); nil accepts anything.
	Validate func(string) error `json:"-"`
	// Lines are the summary's rows (label, value), for KindConfirm's review.
	Lines [][2]string
	// Command is the equivalent command line, shown with the review.
	Command string
}

// NewPrompt makes a prompt; a prompt without an id or a flag is a programming error.
func NewPrompt(id, flag string, kind PromptKind, title string) Prompt {
	if id == "" || strings.TrimSpace(flag) == "" {
		panic(fmt.Sprintf("ui.NewPrompt(%q): every prompt names the flag that answers it", id))
	}
	return Prompt{ID: id, Flag: flag, Kind: kind, Title: title}
}

// Secret reports whether the answer must never be shown or kept.
func (p *Prompt) Secret() bool { return p.Kind == KindSecret }

// Answer answers the prompt with the same ID. A secret comes in Secret (zeroed by whoever
// consumes it), anything else in Value. None says that nobody can answer it here (no
// terminal, stdin closed): the engine then fails naming the prompt's flag.
type Answer struct {
	ID     string
	Value  string
	Secret []byte
	None   bool
	// PlainOK, with the server's address: the server allows plain http to its mesh address
	// (the app's secrets line, plain_ok; --plain-ok on the command line)
	PlainOK bool
}

// Zero overwrites b: secrets don't outlive their use.
func Zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// Renderer is one view of the engine's stream: it returns when the event stream ends (the
// channel is closed) and sends answers to the engine's needs. It must keep reading events
// until the channel is closed, so the engine never blocks on it.
type Renderer interface {
	Run(ctx context.Context, events <-chan Event, answers chan<- Answer) error
}

// ExitError carries an exit code from the table above.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("exit %d", e.Code)
	}
	return e.Err.Error()
}
func (e *ExitError) Unwrap() error { return e.Err }

// Exit wraps err with code.
func Exit(code int, err error) error { return &ExitError{Code: code, Err: err} }

// ErrInterrupted is a second Ctrl+C: leave at once.
var ErrInterrupted = errors.New("interrupted")

// Code is the exit code for err: 0 for nil, the ExitError's code, 130 for an interruption or
// a cancelled context, else 1.
func Code(err error) int {
	if err == nil {
		return ExitOK
	}
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code
	}
	if errors.Is(err, ErrInterrupted) || errors.Is(err, context.Canceled) {
		return ExitInterrupted
	}
	return ExitFailed
}
