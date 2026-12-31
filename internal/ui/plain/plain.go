// Package plain is the line-based view: pipes, CI, TERM=dumb, screen readers, --no-input.
// One line per change, no escape sequences, no redraw, no spinner. With Prompts (an
// accessible terminal: SWBCTL_ACCESSIBLE=1 or --plain) it asks on lines: numbered choices,
// a hidden line for a secret. Without, a missing answer fails naming the flag that gives it.
package plain

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// Renderer writes to Out (progress, results) and Err (the failure), and asks on In.
type Renderer struct {
	Out, Err io.Writer
	In       io.Reader // the terminal, when Prompts
	Prompts  bool
	NoOpen   bool
	Open     func(url string) error // opens a link in the browser; nil: never
	// Compact: a window too small for the full screen (under 40×10): prompts without their
	// help lines, so the question stays in view
	Compact bool
}

type state struct {
	r       *Renderer
	in      *input
	titles  map[string]string
	order   []string
	auth    string
	sign    string // the command last shown
	signErr string
	signing bool
	pct     map[string]int64
	last    string             // the step line printed last ("" once something else is)
	mu      sync.Mutex         // Out, while a sign question waits on its own goroutine
	signAsk context.CancelFunc // withdraws the Tailnet Lock question (its request ended)
}

// Run prints the stream until it ends.
func (r *Renderer) Run(ctx context.Context, events <-chan ui.Event, answers chan<- ui.Answer) error {
	if r.Err == nil {
		r.Err = r.Out
	}
	s := &state{r: r, titles: map[string]string{}, pct: map[string]int64{}}
	if r.In != nil {
		s.in = newInput(r.In, lockedWriter{s})
		defer s.in.close()
	}
	send := func(a ui.Answer) {
		select {
		case answers <- a:
		case <-ctx.Done():
			ui.Zero(a.Secret)
		}
	}
	for ev := range events {
		s.event(ctx, ev, send)
	}
	return nil
}

func (s *state) printf(format string, a ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last = ""
	fmt.Fprintf(s.r.Out, format, a...)
}

// stepLine prints a step's line, unless it is the line printed just before (the same step
// again, now with notes: only the notes follow).
func (s *state) stepLine(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last != line {
		fmt.Fprintf(s.r.Out, "%s\n", line)
	}
	s.last = line
}

func (s *state) title(id string) string {
	if t := s.titles[id]; t != "" {
		return t
	}
	return id
}

var marks = map[string]string{ui.StateRun: "[run] ", ui.StateOK: "[ok]  ", ui.StateSkip: "[skip]", ui.StateFail: "[fail]"}

func (s *state) event(ctx context.Context, ev ui.Event, send func(ui.Answer)) {
	switch ev.Type {
	case ui.EventHello:
	case ui.EventPlan:
		for _, p := range ev.Plan {
			s.titles[p.ID] = p.Title
			s.order = append(s.order, p.ID)
		}
		s.printf("Setting up: %d steps.\n", len(ev.Plan))
	case ui.EventStep:
		st := ev.Step
		line := marks[st.State] + " " + s.title(st.ID)
		if st.Text != "" && st.Text != s.title(st.ID) {
			line += ": " + st.Text
		}
		s.stepLine(line)
		for _, w := range st.Warnings {
			s.printf("       note: %s\n", w)
		}
	case ui.EventNotice:
		s.printf("%s\n", ev.Notice.Text)
	case ui.EventAuth:
		if ev.Auth.URL == "" || ev.Auth.URL == s.auth {
			s.auth = ev.Auth.URL
			return
		}
		s.auth = ev.Auth.URL
		s.printf("Approve this computer in your browser:\n  %s\n", ev.Auth.URL)
		if !s.r.NoOpen && s.r.Open != nil && strings.HasPrefix(ev.Auth.URL, "https://") {
			if s.r.Open(ev.Auth.URL) == nil {
				s.printf("  (opened in your browser)\n")
			}
		}
	case ui.EventSign:
		sg := ev.Sign
		if cmd := sg.Command(); cmd != "" && cmd != s.sign {
			s.sign = cmd
			s.printf("Tailnet Lock is on: this computer waits until one of your signing devices signs it.\nOn a signing device, run:\n  %s\n", cmd)
		}
		if sg.Signing && !s.signing {
			s.printf("Signing it from this computer...\n")
		}
		s.signing = sg.Signing
		if sg.Error != "" && sg.Error != s.signErr {
			s.printf("Couldn't sign it from here: %s\n", sg.Error)
		}
		s.signErr = sg.Error
		if sg.NodeKey == "" {
			s.sign = ""
		}
		if sg.NodeKey == "" || sg.Signing {
			if s.signAsk != nil { // (nothing left to answer)
				s.signAsk()
				s.signAsk = nil
				s.in.withdraw("sign")
			}
		}
	case ui.EventProgress:
		p := ev.Progress
		if p.Total <= 0 {
			return
		}
		pct := p.Done * 100 / p.Total / 10 * 10
		if last, ok := s.pct[p.ID]; ok && pct <= last {
			return
		}
		s.pct[p.ID] = pct
		s.printf("Downloading: %d%% (%s of %s)\n", pct, Bytes(p.Done), Bytes(p.Total))
	case ui.EventNeed:
		s.need(ctx, *ev.Need, send)
	case ui.EventResult:
		s.result(ev.Result)
	case ui.EventDone:
		s.printf("Done.\n")
	case ui.EventError:
		f := ev.Err
		s.mu.Lock()
		defer s.mu.Unlock()
		if f.Code == ui.ExitInterrupted {
			fmt.Fprintf(s.r.Err, "%s\n", f.Message)
			if f.Resumable {
				fmt.Fprintf(s.r.Err, "Run the same command again to continue%s\n", again(f.Command))
			}
			return
		}
		fmt.Fprintf(s.r.Err, "Error: %s\n", f.Message)
		if f.Resumable {
			fmt.Fprintf(s.r.Err, "Nothing was removed. Run the same command again to continue%s\n", again(f.Command))
		}
	}
}

// again ends "run the same command again": with the command, when the setup can name it.
func again(command string) string {
	if command == "" {
		return "."
	}
	return ":\n  " + command
}

func (s *state) result(r *ui.Result) {
	if r == nil {
		return
	}
	if u := r.Values["url"]; u != "" {
		how := r.Values["network"]
		s.printf("Switchboard is ready: %s (%s)\n", u, how)
	} else {
		s.printf("It's ready.\n")
	}
	if len(r.Next) > 0 {
		s.printf("Next:\n")
		for _, n := range r.Next {
			if n.Command != "" {
				s.printf("  %s:\n    %s\n", n.Title, n.Command)
			} else {
				s.printf("  %s\n", n.Title)
			}
		}
	}
}

// need answers a prompt: on lines when it may ask, else none (the engine then fails naming
// the flag). Tailnet Lock's question doesn't stop the setup: it's asked on its own goroutine.
func (s *state) need(ctx context.Context, p ui.Prompt, send func(ui.Answer)) {
	if !s.r.Prompts || s.in == nil {
		if p.ID == "sign" {
			s.printf("This computer can sign it: run the same command with --sign-here, or sign it on a signing device.\n")
			return
		}
		send(ui.Answer{ID: p.ID, None: true})
		return
	}
	if p.ID == "sign" { // (the setup goes on meanwhile)
		if s.signAsk != nil {
			s.signAsk()
		}
		sctx, cancel := context.WithCancel(ctx)
		s.signAsk = cancel
		go func() {
			defer ui.Recover()
			if a := s.ask(sctx, p); sctx.Err() == nil {
				send(a)
			}
		}()
		return
	}
	a := s.ask(ctx, p)
	if ctx.Err() != nil {
		ui.Zero(a.Secret)
		s.printf("\n")
		return
	}
	send(a)
}

// ask asks on lines until it gets a valid answer (or the input ends, or ctx: none).
func (s *state) ask(ctx context.Context, p ui.Prompt) ui.Answer {
	defer s.in.resume()
	w := lockedWriter{s} // (not held while it waits: the setup's lines go on meanwhile)
	none := ui.Answer{ID: p.ID, None: true}
	if s.r.Compact {
		fmt.Fprintf(w, "%s\n", p.Title)
	} else {
		fmt.Fprintf(w, "\n%s\n", p.Title)
	}
	if p.Help != "" && !s.r.Compact {
		fmt.Fprintf(w, "%s\n", p.Help)
	}
	for tries := 0; tries < 10; tries++ {
		switch p.Kind {
		case ui.KindSelect:
			def := 1
			for i, o := range p.Options {
				if o.Value == p.Default {
					def = i + 1
				}
				fmt.Fprintf(w, "  %d) %s", i+1, o.Label)
				if o.Help != "" && !s.r.Compact {
					fmt.Fprintf(w, ": %s", o.Help)
				}
				fmt.Fprintln(w)
			}
			q := fmt.Sprintf("Choose 1-%d [%d]: ", len(p.Options), def)
			line, ok := s.line(ctx, p.ID, q)
			if !ok {
				return none
			}
			n := def
			if line != "" {
				var err error
				if n, err = strconv.Atoi(line); err != nil || n < 1 || n > len(p.Options) {
					fmt.Fprintf(w, "Type a number from 1 to %d.\n", len(p.Options))
					continue
				}
			}
			return ui.Answer{ID: p.ID, Value: p.Options[n-1].Value}
		case ui.KindConfirm:
			for _, l := range p.Lines {
				fmt.Fprintf(w, "  %-9s %s\n", l[0]+":", l[1])
			}
			if p.Command != "" {
				fmt.Fprintf(w, "Next time, without questions:\n  %s\n", p.Command)
			}
			hint := "[y/N]"
			if p.Default == "yes" {
				hint = "[Y/n]"
			}
			q := fmt.Sprintf("%s %s: ", p.Title, hint)
			line, ok := s.line(ctx, p.ID, q)
			if !ok {
				return none
			}
			switch strings.ToLower(line) {
			case "":
				return ui.Answer{ID: p.ID, Value: p.Default}
			case "y", "yes":
				return ui.Answer{ID: p.ID, Value: "yes"}
			case "n", "no":
				return ui.Answer{ID: p.ID, Value: "no"}
			}
			fmt.Fprintln(w, "Type y or n.")
		case ui.KindSecret:
			q := fmt.Sprintf("%s (not shown as you type): ", p.Title)
			b, ok := s.in.line(ctx, p.ID, true, q)
			fmt.Fprintln(w)
			if !ok {
				return none
			}
			if len(b) == 0 {
				fmt.Fprintln(w, "It can't be empty.")
				continue
			}
			return ui.Answer{ID: p.ID, Secret: b}
		default:
			q := fmt.Sprintf("%s: ", p.Title)
			if p.Default != "" {
				q = fmt.Sprintf("%s [%s]: ", p.Title, p.Default)
			}
			line, ok := s.line(ctx, p.ID, q)
			if !ok {
				return none
			}
			if line == "" {
				line = p.Default
			}
			if line == "" && !p.Optional {
				fmt.Fprintln(w, "It can't be empty.")
				continue
			}
			if p.Validate != nil && line != "" {
				if err := p.Validate(line); err != nil {
					fmt.Fprintf(w, "That isn't right: %s.\n", err)
					continue
				}
			}
			return ui.Answer{ID: p.ID, Value: line}
		}
	}
	return none
}

type lockedWriter struct{ s *state }

func (l lockedWriter) Write(p []byte) (int, error) {
	l.s.mu.Lock()
	defer l.s.mu.Unlock()
	return l.s.r.Out.Write(p)
}

// line is the next line for a question (q: its last line, shown again if need be).
func (s *state) line(ctx context.Context, id, q string) (string, bool) {
	b, ok := s.in.line(ctx, id, false, q)
	return strings.TrimSpace(string(b)), ok
}

// Bytes is a size for people: 41 MB.
func Bytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%d MB", n>>20)
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}
