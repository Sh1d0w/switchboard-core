// Package tui is the terminal UI of `swbctl setup`: the first-run wizard, the live
// checklist, the sudo field, the approval link with its QR code, Tailnet Lock's signing, and
// the result. It is the only package that imports Charm (bubbletea, lipgloss, huh, bubbles);
// a test keeps it that way. It shows the engine's stream (internal/setup) like the other two
// views; nothing here decides anything about the setup.
package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/progress"
	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/huh/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// Renderer runs the terminal UI on In/Out.
type Renderer struct {
	In, Out *os.File
	NoColor bool
	NoOpen  bool
	Cancel  func()                 // the first Ctrl+C: stop the setup
	Open    func(url string) error // the browser
	Copy    func(text string) error

	mu   sync.Mutex
	prog *tea.Program

	// for tests
	input         io.Reader
	output        io.Writer
	now           func() time.Time
	width, height int
	options       []tea.ProgramOption
}

type eventMsg struct{ ev ui.Event }
type endMsg struct{}
type secondMsg time.Time
type noteMsg struct{ id int }
type interruptMsg struct{}

// Run shows the stream until it ends and the person closes the result (or presses Ctrl+C
// twice: ErrInterrupted at once). Afterwards a short summary stays in the terminal.
func (r *Renderer) Run(ctx context.Context, events <-chan ui.Event, answers chan<- ui.Answer) (err error) {
	m := newModel(r, answers)
	// (not the setup's context: after a Ctrl+C the screen stays to show where it stopped, and
	// closes when the stream ends)
	_ = ctx
	opts := []tea.ProgramOption{tea.WithoutSignalHandler()}
	if r.input != nil {
		opts = append(opts, tea.WithInput(r.input))
	} else if r.In != nil {
		opts = append(opts, tea.WithInput(r.In))
	}
	out := r.output
	if out == nil {
		out = r.Out
	}
	if out != nil {
		opts = append(opts, tea.WithOutput(out))
	}
	if r.NoColor {
		opts = append(opts, tea.WithColorProfile(colorprofile.Ascii))
	}
	if r.width > 0 {
		opts = append(opts, tea.WithWindowSize(r.width, r.height))
	}
	opts = append(opts, r.options...)
	p := tea.NewProgram(m, opts...)
	// a panic elsewhere (the engine's goroutines, a reader) gives the terminal back first: its
	// settings as now, the normal screen, the cursor, no bracketed paste, focus reports or
	// keyboard enhancements
	in := r.In
	if f, ok := r.input.(*os.File); ok {
		in = f
	}
	if saved, err := ui.SaveTerminal(in); err == nil {
		remove := ui.OnPanic(func() {
			if out != nil {
				_, _ = io.WriteString(out, "\x1b[<u\x1b[?1004l\x1b[?2004l\x1b[?1000l\x1b[?1006l\x1b[?25h\x1b[?1049l\r\n")
			}
			saved()
		})
		defer remove()
	}
	r.mu.Lock()
	r.prog = p
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.prog = nil
		r.mu.Unlock()
	}()

	// the stream, into the program; read to its end whatever happens to the program
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				p.Kill()
			}
		}()
		for ev := range events {
			p.Send(eventMsg{ev})
		}
		p.Send(endMsg{})
	}()
	final, perr := p.Run()
	fm, _ := final.(*model)
	if fm == nil {
		fm = m
	}
	if fm.interrupted {
		return ui.ErrInterrupted
	}
	if errors.Is(perr, tea.ErrProgramPanic) {
		return fmt.Errorf("the terminal screen stopped on an internal error (the setup was stopped; please report it): %w", perr)
	}
	if perr != nil && !errors.Is(perr, tea.ErrProgramKilled) && !errors.Is(perr, context.Canceled) {
		return perr
	}
	if out != nil {
		fmt.Fprint(out, fm.summary())
	}
	return nil
}

// Interrupt leaves at once (the screen closed and the terminal given back): a second Ctrl+C
// or SIGTERM that came as a signal.
func (r *Renderer) Interrupt() {
	r.mu.Lock()
	p := r.prog
	r.mu.Unlock()
	if p != nil {
		p.Send(interruptMsg{})
	}
}

// ---- the model ----

type row struct {
	id, title, state, text string
	warnings               []string
	started                time.Time
	took                   time.Duration
}

type model struct {
	r       *Renderer
	answers chan<- ui.Answer
	st      styles
	dark    bool
	width   int
	height  int
	now     func() time.Time
	begun   time.Time // the plan's arrival: the run's clock
	ended   time.Time

	// the wizard
	need      *ui.Prompt
	form      *huh.Form
	value     *string
	confirmed *bool
	choice    *choiceList
	asked     []string // the wizard's prompts answered
	invalid   string   // what's wrong with the typed value, as typed

	// the checklist
	rows        []row
	progress    map[string]*ui.Progress
	auth        string
	opened      bool
	sign        *ui.Sign
	signAsk     bool // the engine asked: sign from here?
	note        string
	noteID      int
	result      *ui.Result
	notice      string // what it waits for before the first step
	failure     *ui.Failure
	done        bool
	streamEnded bool // the stream ended
	stopping    bool
	sudoAsked   bool
	homeMenu    bool // the stream is swbctl's home menu, not a setup

	spinner     spinner.Model
	bar         progress.Model
	interrupted bool
}

func newModel(r *Renderer, answers chan<- ui.Answer) *model {
	now := r.now
	if now == nil {
		now = time.Now
	}
	m := &model{r: r, answers: answers, dark: true, now: now, width: 80, height: 24, progress: map[string]*ui.Progress{}}
	if r.width > 0 {
		m.width, m.height = r.width, r.height
	}
	m.st = newStyles(m.dark)
	m.spinner = spinner.New(spinner.WithSpinner(spinner.MiniDot), spinner.WithStyle(m.st.accent))
	m.bar = progress.New(progress.WithWidth(30), progress.WithFillCharacters('━', '─'), progress.WithColors(m.st.p.accent), progress.WithoutPercentage())
	return m
}

func (m *model) Init() tea.Cmd {
	return tea.Batch(tea.RequestBackgroundColor, m.spinner.Tick, tickSecond())
}

func tickSecond() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return secondMsg(t) })
}

func (m *model) send(a ui.Answer) {
	select {
	case m.answers <- a:
	default: // (the engine always waits for an asked answer; nothing else may block the UI)
		go func() { defer ui.Recover(); m.answers <- a }()
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		if m.form != nil {
			m.form = m.form.WithWidth(m.fieldWidth())
		}
	case tea.BackgroundColorMsg:
		m.dark = msg.IsDark()
		m.st = newStyles(m.dark)
		m.spinner.Style = m.st.accent
		if m.form != nil {
			m.form = m.form.WithTheme(huhTheme(m.st, m.r.NoColor))
		}
	case secondMsg:
		return m, tickSecond()
	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		return m, cmd
	case interruptMsg: // a second Ctrl+C or SIGTERM from outside: leave now
		m.interrupted = true
		return m, tea.Quit
	case noteMsg:
		if msg.id == m.noteID {
			m.note = ""
		}
		return m, nil
	case eventMsg:
		return m, m.event(msg.ev)
	case endMsg:
		m.streamEnded = true
		if m.ended.IsZero() {
			m.ended = m.now()
		}
		m.need, m.form, m.choice = nil, nil, nil
		// stopped (or nothing to show): leave; the summary stays in the terminal
		stopped := m.failure != nil && m.failure.Code == ui.ExitInterrupted // (a signal, not a key)
		if m.stopping || stopped || (m.failure != nil && len(m.rows) == 0) || (m.result == nil && m.failure == nil) {
			return m, tea.Quit
		}
		return m, nil
	case tea.KeyPressMsg:
		return m.key(msg)
	}
	return m.updateField(msg)
}

func (m *model) updateField(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.form == nil {
		return m, nil
	}
	f, cmd := m.form.Update(msg)
	if ff, ok := f.(*huh.Form); ok {
		m.form = ff
	}
	if m.need != nil && m.value != nil && m.need.Validate != nil {
		m.invalid = ""
		if v := strings.TrimSpace(*m.value); v != "" {
			if err := m.need.Validate(v); err != nil {
				m.invalid = err.Error()
			}
		}
	}
	switch m.form.State {
	case huh.StateCompleted:
		return m, m.answerField()
	case huh.StateAborted:
		return m.stop()
	}
	return m, cmd
}

// stop is the first Ctrl+C: the engine stops (its SSH child killed) and says where.
func (m *model) stop() (tea.Model, tea.Cmd) {
	if m.streamEnded {
		return m, tea.Quit
	}
	if m.stopping {
		m.interrupted = true
		return m, tea.Quit
	}
	m.stopping = true
	m.need, m.form, m.choice = nil, nil, nil
	if m.r.Cancel != nil {
		m.r.Cancel()
	}
	return m, nil
}

func (m *model) key(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if k.String() == "ctrl+c" {
		return m.stop()
	}
	if m.streamEnded {
		switch k.String() {
		case "enter", "q", "esc", "space":
			return m, tea.Quit
		case "c":
			if m.result != nil && m.result.Values["url"] != "" {
				return m, m.copy(m.result.Values["url"], "Copied the address")
			}
			if m.failure != nil && m.failure.Command != "" {
				return m, m.copy(m.failure.Command, "Copied the command")
			}
		}
		return m, nil
	}
	if m.choice != nil {
		if k.String() == "esc" {
			return m.stop()
		}
		if v, ok := m.choice.key(k.String()); ok {
			return m, m.answer(ui.Answer{ID: m.need.ID, Value: v})
		}
		return m, nil
	}
	if m.form != nil {
		if k.String() == "esc" && !m.inRun() {
			return m.stop()
		}
		return m.updateField(k)
	}
	switch k.String() {
	case "o":
		if m.auth != "" && m.r.Open != nil {
			if err := m.r.Open(m.auth); err != nil {
				return m, m.flash("Couldn't open a browser here: open the link on any device")
			}
			return m, m.flash("Opened in your browser")
		}
	case "c":
		if m.auth != "" {
			return m, m.copy(m.auth, "Copied the link")
		}
		if cmd := m.sign.Command(); cmd != "" {
			return m, m.copy(cmd, "Copied the command")
		}
	case "s":
		if m.sign != nil && m.sign.CanSignHere && m.sign.Peer != "" && !m.sign.Signing {
			m.signAsk = false
			m.send(ui.Answer{ID: "sign", Value: "yes"})
			return m, m.flash("Signing it from this computer…")
		}
	}
	return m, nil
}

func (m *model) inRun() bool { return len(m.rows) > 0 }

func (m *model) flash(text string) tea.Cmd {
	m.note = text
	m.noteID++
	id := m.noteID
	return tea.Tick(4*time.Second, func(time.Time) tea.Msg { return noteMsg{id} })
}

// copy puts text on the clipboard: through the terminal (OSC 52, which also works over SSH)
// and the system's clipboard tool when there is one.
func (m *model) copy(text, said string) tea.Cmd {
	if m.r.Copy != nil {
		_ = m.r.Copy(text)
	}
	return tea.Batch(tea.SetClipboard(text), m.flash(said))
}

// answerField sends the field's answer: a secret as bytes, the field's text dropped.
func (m *model) answerField() tea.Cmd {
	p := m.need
	var a ui.Answer
	switch {
	case p.Kind == ui.KindConfirm:
		a = ui.Answer{ID: p.ID, Value: "no"}
		if *m.confirmed {
			a.Value = "yes"
		}
	case p.Secret():
		a = ui.Answer{ID: p.ID, Secret: []byte(*m.value)}
		*m.value = "" // (a Go string can't be overwritten; this drops the field's copy)
	default:
		a = ui.Answer{ID: p.ID, Value: strings.TrimSpace(*m.value)}
		if a.Value == "" {
			a.Value = p.Default
		}
	}
	return m.answer(a)
}

func (m *model) answer(a ui.Answer) tea.Cmd {
	if m.need != nil && !m.need.Secret() && m.need.Kind != ui.KindConfirm {
		m.asked = append(m.asked, m.need.ID)
	}
	m.need, m.form, m.choice, m.value, m.confirmed, m.invalid = nil, nil, nil, nil, nil, ""
	m.send(a)
	return nil
}

func (m *model) event(ev ui.Event) tea.Cmd {
	switch ev.Type {
	case ui.EventPlan:
		m.rows = m.rows[:0]
		for _, s := range ev.Plan {
			m.rows = append(m.rows, row{id: s.ID, title: s.Title, state: ui.StateWait})
		}
		m.begun = m.now()
	case ui.EventStep:
		s := ev.Step
		for i := range m.rows {
			r := &m.rows[i]
			if r.id != s.ID {
				continue
			}
			now := m.now()
			if s.State == ui.StateRun && r.state != ui.StateRun {
				r.started = now
			}
			if s.State != ui.StateRun && r.state == ui.StateRun && !r.started.IsZero() {
				r.took = now.Sub(r.started)
			}
			r.state = s.State
			if s.Text != "" {
				r.text = s.Text
			}
			r.warnings = s.Warnings
		}
		delete(m.progress, s.ID)
	case ui.EventNeed:
		return m.ask(ev.Need)
	case ui.EventAuth:
		m.auth = ev.Auth.URL
		if m.auth != "" && !m.opened && !m.r.NoOpen && m.r.Open != nil && strings.HasPrefix(m.auth, "https://") {
			m.opened = true
			if m.r.Open(m.auth) == nil {
				return m.flash("Opened in your browser")
			}
		}
	case ui.EventSign:
		if ev.Sign.NodeKey == "" {
			m.sign, m.signAsk = nil, false
		} else {
			m.sign = ev.Sign
		}
	case ui.EventProgress:
		p := *ev.Progress
		m.progress[p.ID] = &p
	case ui.EventNotice:
		m.notice = ev.Notice.Text
	case ui.EventResult:
		m.result = ev.Result
	case ui.EventDone:
		m.done = true
		m.ended = m.now()
	case ui.EventError:
		m.failure = ev.Err
		m.ended = m.now()
	}
	return nil
}

// ask turns a need into a field. Tailnet Lock's question isn't a field: the s key answers it
// while the setup goes on waiting.
func (m *model) ask(p *ui.Prompt) tea.Cmd {
	if p.ID == "sign" {
		m.signAsk = true
		return nil
	}
	if p.ID == "sudo" {
		m.sudoAsked = true
		for i := range m.rows { // (put back: the script runs them again with the password)
			if m.rows[i].state == ui.StateRun {
				m.rows[i].state, m.rows[i].text = ui.StateWait, ""
			}
		}
	}
	m.need = p
	m.homeMenu = m.homeMenu || p.ID == ui.PromptHome
	m.form, m.choice, m.invalid = nil, nil, ""
	if p.Kind == ui.KindSelect {
		m.choice = newChoice(p.Options, p.Default)
		return nil
	}
	var field huh.Field
	switch p.Kind {
	case ui.KindConfirm:
		b := p.Default == "yes"
		m.confirmed = &b
		aff, neg := "Yes", "No"
		if p.ID == "confirm" {
			aff, neg = "Set it up", "Not now"
		}
		field = huh.NewConfirm().Affirmative(aff).Negative(neg).Value(m.confirmed)
	default:
		v := ""
		m.value = &v
		in := huh.NewInput().Prompt("❯ ").Value(m.value).Placeholder(p.Placeholder)
		if p.Secret() {
			in = in.EchoMode(huh.EchoModePassword)
		}
		if len(p.Suggestions) > 0 {
			in = in.Suggestions(p.Suggestions)
		}
		need := p
		in = in.Validate(func(s string) error {
			s = strings.TrimSpace(s)
			if s == "" {
				if need.Default != "" || need.Optional {
					return nil
				}
				return errors.New("it can't be empty")
			}
			if need.Validate != nil && !need.Secret() {
				return need.Validate(s)
			}
			return nil
		})
		field = in
	}
	m.form = huh.NewForm(huh.NewGroup(field)).WithShowHelp(false).WithShowErrors(false).
		WithTheme(huhTheme(m.st, m.r.NoColor)).WithWidth(m.fieldWidth())
	return m.form.Init()
}

func (m *model) fieldWidth() int { return max(20, min(m.width-4, 72)) }
