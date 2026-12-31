package tui

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"github.com/Sh1d0w/switchboard-core/internal/setup"
	"github.com/Sh1d0w/switchboard-core/internal/ui"
	"github.com/Sh1d0w/switchboard-core/internal/ui/tui/tuitest"
)

// -update rewrites the golden files (the flag is teatest's, which this package links)
func updating() bool {
	f := flag.Lookup("update")
	return f != nil && f.Value.String() == "true"
}

// The screens, drawn by the model at a fixed clock for each scenario at 80×24, 60×20 and
// 40×12, with and without colour: the text is compared with testdata/frames/*.txt; every line
// fits the width, the frame fits the height, and without colour no colour escape is left.

var start = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

type clockT struct{ t time.Time }

func (c *clockT) now() time.Time { return c.t }

func prompt(id string, variant int) *ui.Prompt {
	n := 0
	for _, p := range setup.AllPrompts() {
		if p.ID == id {
			if n == variant {
				p := p
				return &p
			}
			n++
		}
	}
	panic("no prompt " + id)
}

func newTest(w, h int, noColor bool) (*model, *clockT, chan ui.Answer) {
	c := &clockT{start}
	answers := make(chan ui.Answer, 16)
	m := newModel(&Renderer{NoColor: noColor, width: w, height: h, now: c.now}, answers)
	return m, c, answers
}

func (m *model) feed(evs ...ui.Event) {
	for _, e := range evs {
		m.do(eventMsg{e})
	}
}

func (m *model) typeText(s string) {
	for _, r := range s {
		m.do(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// do is the program's loop for one message: Update, then the commands it returns and the
// messages they make, at once (a command still waiting after 50 ms is a timer: dropped).
func (m *model) do(msg tea.Msg) {
	_, cmd := m.Update(msg)
	m.run(cmd, 0)
}

func (m *model) run(cmd tea.Cmd, depth int) {
	if cmd == nil || depth > 20 {
		return
	}
	got := make(chan tea.Msg, 1)
	go func() { got <- cmd() }()
	var msg tea.Msg
	select {
	case msg = <-got:
	case <-time.After(50 * time.Millisecond):
		return
	}
	switch msg := msg.(type) {
	case nil, tea.QuitMsg:
	case tea.BatchMsg:
		for _, c := range msg {
			m.run(c, depth+1)
		}
	default:
		if fmt.Sprintf("%T", msg) == "tea.sequenceMsg" {
			return
		}
		_, next := m.Update(msg)
		m.run(next, depth+1)
	}
}

func step(id, state, text string) ui.Event {
	return ui.Event{Type: ui.EventStep, Step: &ui.Step{ID: id, State: state, Text: text}}
}

var serverPlan = ui.Event{Type: ui.EventPlan, Plan: []ui.PlanStep{
	{ID: "connect", Title: "Connecting over SSH"}, {ID: "copy", Title: "Copying the setup"},
	{ID: "os", Title: "Checking the system"}, {ID: "git", Title: "git"}, {ID: "docker", Title: "Docker"},
	{ID: "docker-access", Title: "Docker access"}, {ID: "tailscale", Title: "Tailscale", Network: "tailscale"},
	{ID: "linger", Title: "Staying up after logout"}, {ID: "install", Title: "Installing Switchboard"},
	{ID: "publish", Title: "Making it reachable"}, {ID: "tailscale-autoupdate", Title: "Keeping Tailscale up to date"},
}}

func (m *model) midRun(c *clockT) {
	m.feed(serverPlan, step("connect", "run", ""))
	c.t = c.t.Add(2 * time.Second)
	m.feed(step("connect", "ok", "me@box"), step("copy", "run", ""))
	m.feed(ui.Event{Type: ui.EventProgress, Progress: &ui.Progress{ID: "copy", Done: 9 << 20, Total: 21 << 20}})
	c.t = c.t.Add(3 * time.Second)
	m.feed(step("copy", "ok", ""), step("os", "ok", "Linux, x86_64"), step("git", "skip", "git and curl are there"),
		step("docker", "run", "Installing Docker"))
	c.t = c.t.Add(47 * time.Second)
}

var scenarios = []struct {
	name string
	run  func(m *model, c *clockT)
}{
	{"wizard-where", func(m *model, c *clockT) { m.feed(ui.Event{Type: ui.EventNeed, Need: prompt("where", 0)}) }},
	{"wizard-target-invalid", func(m *model, c *clockT) {
		p := prompt("target", 0)
		p.Suggestions = []string{"box", "pi", "nas"}
		m.feed(ui.Event{Type: ui.EventNeed, Need: p})
		m.typeText("me@box;id")
	}},
	{"wizard-target-ok", func(m *model, c *clockT) {
		m.feed(ui.Event{Type: ui.EventNeed, Need: prompt("target", 0)})
		m.typeText("me@box")
	}},
	{"wizard-network", func(m *model, c *clockT) {
		m.asked = []string{"where", "target"}
		m.feed(ui.Event{Type: ui.EventNeed, Need: prompt("network", 0)})
		m.do(tea.KeyPressMsg{Code: tea.KeyDown})
	}},
	{"wizard-review", func(m *model, c *clockT) {
		p := prompt("confirm", 0)
		p.Lines = [][2]string{{"Set up", "Switchboard on another computer"}, {"Computer", "me@box"}, {"Reachable by", "Your devices on your tailnet"}}
		p.Command = "swbctl setup server me@box --network tailscale"
		m.feed(ui.Event{Type: ui.EventNeed, Need: p})
	}},
	{"checklist", func(m *model, c *clockT) { m.midRun(c) }},
	{"download", func(m *model, c *clockT) {
		m.feed(serverPlan, step("connect", "run", ""))
		c.t = c.t.Add(2 * time.Second)
		m.feed(step("connect", "ok", "me@box"), step("copy", "run", "Downloading swbctl 0.2.0 for arm64"))
		m.feed(ui.Event{Type: ui.EventProgress, Progress: &ui.Progress{ID: "download", Done: 9 << 20, Total: 21 << 20}})
		c.t = c.t.Add(4 * time.Second)
	}},
	{"sudo", func(m *model, c *clockT) {
		m.midRun(c)
		m.feed(ui.Event{Type: ui.EventNeed, Need: prompt("sudo", 0)})
		m.typeText("hunter2")
	}},
	{"approve", func(m *model, c *clockT) {
		m.midRun(c)
		m.feed(step("docker", "ok", "Installed Docker"), step("docker-access", "ok", "me can use Docker"),
			step("tailscale", "run", "Sign this computer into your tailnet"),
			ui.Event{Type: ui.EventAuth, Auth: &ui.Auth{URL: "https://login.tailscale.com/a/1a2b3c4d5e6f"}})
	}},
	{"sign", func(m *model, c *clockT) {
		m.midRun(c)
		m.feed(step("docker", "ok", "Installed Docker"), step("tailscale", "run", "Tailnet Lock is on: waiting for a signature"),
			ui.Event{Type: ui.EventSign, Sign: &ui.Sign{NodeKey: "nodekey:" + strings.Repeat("ab", 32), TLPub: "tlpub:" + strings.Repeat("cd", 32), Peer: "box (100.64.0.7)", CanSignHere: true}})
	}},
	{"result", func(m *model, c *clockT) {
		m.feed(serverPlan)
		for _, r := range serverPlan.Plan {
			m.feed(step(r.ID, "run", ""))
			c.t = c.t.Add(20 * time.Second)
			m.feed(step(r.ID, "ok", ""))
		}
		m.feed(ui.Event{Type: ui.EventStep, Step: &ui.Step{ID: "docker-access", State: "ok", Text: "Added", Warnings: []string{"Log out and in once for Docker access in your own shell."}}})
		m.feed(ui.Event{Type: ui.EventResult, Result: &ui.Result{Values: map[string]string{"url": "https://box.tail1234.ts.net", "network": "tailscale"}, Next: []ui.NextStep{
			{Title: "Use it from this terminal", Command: "export SB_ADDR=https://box.tail1234.ts.net"},
			{Title: "Add an AI provider (it asks for the key)", Command: "swbctl provider add <name> --kind anthropic|openai|google|openrouter"},
			{Title: "Add a machine to run agents' chats", Command: "swbctl setup machine <ssh-target>"},
			{Title: "Or open it in the Switchboard app, on your computer or Android"},
		}}}, ui.Event{Type: ui.EventDone})
		m.do(endMsg{})
	}},
	{"result-unsigned", func(m *model, c *clockT) {
		m.feed(serverPlan)
		for _, r := range serverPlan.Plan {
			m.feed(step(r.ID, "run", ""))
			c.t = c.t.Add(20 * time.Second)
			m.feed(step(r.ID, "ok", ""))
		}
		m.feed(ui.Event{Type: ui.EventStep, Step: &ui.Step{ID: "install", State: "ok", Text: "Running 0.2.0", Warnings: []string{
			"No release signature for the server's swbctl (0.2.0): release 0.2.0 not found. Machines that aren't development builds won't follow this server " +
				"until its release's swbctl.sig is beside it. If it is a release, run `swbctl release fetch --version 0.2.0`, then copy " +
				"~/.cache/switchboard/releases/0.2.0/swbctl.sig to ~/.local/bin/swbctl.sig on me@box (no restart needed)."}}})
		m.feed(ui.Event{Type: ui.EventResult, Result: &ui.Result{Values: map[string]string{"url": "https://box.tail1234.ts.net", "network": "tailscale"}, Next: []ui.NextStep{
			{Title: "Use it from this terminal", Command: "export SB_ADDR=https://box.tail1234.ts.net"},
		}}}, ui.Event{Type: ui.EventDone})
		m.do(endMsg{})
	}},
	{"failed", func(m *model, c *clockT) {
		m.midRun(c)
		m.feed(step("docker", "fail", "Docker's installer failed (see: curl -fsSL https://get.docker.com | sudo sh)."),
			ui.Event{Type: ui.EventError, Err: &ui.Failure{Message: "Docker's installer failed (see: curl -fsSL https://get.docker.com | sudo sh).", Step: "docker", Resumable: true, Command: "swbctl setup server me@box --network tailscale", Code: 1}})
		m.do(endMsg{})
	}},
	{"stopping", func(m *model, c *clockT) {
		m.midRun(c)
		m.do(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	}},
}

var sizes = [][2]int{{80, 24}, {60, 20}, {40, 12}, {39, 9}}

// colour escapes: SGR with a foreground/background colour (30–37, 38;…, 40–47, 48;…, 90–97, 100–107)
var colourSGR = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

func hasColour(s string) bool {
	for _, seq := range colourSGR.FindAllString(s, -1) {
		params := strings.Split(strings.Trim(seq[2:len(seq)-1], ";"), ";")
		for i := 0; i < len(params); i++ {
			p := strings.Split(params[i], ":")[0]
			switch {
			case p == "38" || p == "48" || p == "58":
				return true
			case len(p) == 2 && (p[0] == '3' || p[0] == '4' || p[0] == '9') && p[1] >= '0' && p[1] <= '7':
				return true
			case len(p) == 3 && p[0] == '1' && p[1] == '0':
				return true
			}
		}
	}
	return false
}

// screen is what the terminal gets: the frame through the program's colour profile.
func screen(m *model, noColor bool) string {
	var b bytes.Buffer
	prof := colorprofile.TrueColor
	if noColor {
		prof = colorprofile.Ascii
	}
	w := &colorprofile.Writer{Forward: &b, Profile: prof}
	w.WriteString(m.render())
	return b.String()
}

func TestFrames(t *testing.T) {
	for _, sc := range scenarios {
		for _, sz := range sizes {
			for _, noColor := range []bool{false, true} {
				name := fmt.Sprintf("%s-%dx%d", sc.name, sz[0], sz[1])
				if noColor {
					name += "-nocolor"
				}
				t.Run(name, func(t *testing.T) {
					m, c, _ := newTest(sz[0], sz[1], noColor)
					sc.run(m, c)
					out := screen(m, noColor)
					text := ansi.Strip(out)
					lines := strings.Split(text, "\n")
					if len(lines) > sz[1] {
						t.Errorf("%d lines in %d", len(lines), sz[1])
					}
					for i, l := range lines {
						if w := ansi.StringWidth(l); w > sz[0] {
							t.Errorf("line %d is %d wide: %q", i, w, l)
						}
					}
					if noColor && hasColour(out) {
						t.Errorf("a colour with NO_COLOR: %q", out)
					}
					if !noColor && sz[0] >= 40 && sz[1] >= 10 && !hasColour(out) {
						t.Errorf("no colour at all")
					}
					if strings.Contains(text, "hunter2") {
						t.Fatalf("the password is on the screen")
					}
					if noColor {
						// the same words as with colour: nothing depends on colour alone
						mc, cc, _ := newTest(sz[0], sz[1], false)
						sc.run(mc, cc)
						if got := ansi.Strip(screen(mc, false)); got != text {
							t.Fatalf("differs from the colour frame:\n%s\n---\n%s", text, got)
						}
						return
					}
					path := filepath.Join("testdata", "frames", name+".txt")
					if updating() {
						os.MkdirAll(filepath.Dir(path), 0o755)
						os.WriteFile(path, []byte(text+"\n"), 0o644)
						return
					}
					want, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("%v (run with -update)", err)
					}
					if string(want) != text+"\n" {
						t.Fatalf("differs from %s:\n%s", path, text)
					}
				})
			}
		}
	}
}

// The wizard's answers: a choice by keys, a typed target refused until it is right, a secret
// as bytes and the field's text dropped, Esc in the wizard stops.
func TestWizardAnswers(t *testing.T) {
	m, _, answers := newTest(80, 24, false)
	next := func() ui.Answer {
		select {
		case a := <-answers:
			return a
		case <-time.After(2 * time.Second):
			t.Fatal("no answer")
		}
		return ui.Answer{}
	}
	m.feed(ui.Event{Type: ui.EventNeed, Need: prompt("where", 0)})
	m.do(tea.KeyPressMsg{Code: tea.KeyDown})
	m.do(tea.KeyPressMsg{Code: tea.KeyEnter})
	if a := next(); a.Value != "server" {
		t.Fatalf("where: %+v", a)
	}
	m.feed(ui.Event{Type: ui.EventNeed, Need: prompt("target", 0)})
	m.typeText("me@box;id")
	if m.invalid == "" {
		t.Fatal("not refused as typed")
	}
	m.do(tea.KeyPressMsg{Code: tea.KeyEnter})
	select {
	case a := <-answers:
		t.Fatalf("an invalid target was sent: %+v", a)
	default:
	}
	for range 3 {
		m.do(tea.KeyPressMsg{Code: tea.KeyBackspace})
	}
	if m.invalid != "" {
		t.Fatalf("still invalid: %s", m.invalid)
	}
	m.do(tea.KeyPressMsg{Code: tea.KeyEnter})
	if a := next(); a.Value != "me@box" {
		t.Fatalf("target: %+v", a)
	}
	m.feed(ui.Event{Type: ui.EventNeed, Need: prompt("network", 0)})
	m.typeText("4") // (a number picks)
	if a := next(); a.Value != "local" {
		t.Fatalf("network: %+v", a)
	}
	m.feed(serverPlan, ui.Event{Type: ui.EventNeed, Need: prompt("sudo", 0)})
	m.typeText("pw x")
	m.do(tea.KeyPressMsg{Code: tea.KeyEnter})
	if a := next(); string(a.Secret) != "pw x" || a.Value != "" {
		t.Fatalf("sudo: %+v", a)
	}
	if m.value != nil || m.form != nil {
		t.Fatal("the field stays")
	}
	if strings.Join(m.asked, ",") != "where,target,network" {
		t.Fatalf("asked %v", m.asked)
	}
}

// Ctrl+C: the first stops the setup (Cancel), the second leaves at once.
func TestCtrlC(t *testing.T) {
	m, c, _ := newTest(80, 24, false)
	cancelled := 0
	m.r.Cancel = func() { cancelled++ }
	m.midRun(c)
	if _, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}); cmd != nil || cancelled != 1 || m.interrupted {
		t.Fatalf("first: cancelled %d interrupted %v", cancelled, m.interrupted)
	}
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if !m.interrupted || cmd == nil {
		t.Fatal("the second didn't leave")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("not a quit")
	}
}

// The approval link: o opens it (once by itself unless --no-open), c copies it.
func TestApprovalKeys(t *testing.T) {
	m, c, _ := newTest(80, 24, false)
	var opened, copied []string
	m.r.Open = func(u string) error { opened = append(opened, u); return nil }
	m.r.Copy = func(s string) error { copied = append(copied, s); return nil }
	m.midRun(c)
	u := "https://login.tailscale.com/a/1a2b3c4d5e6f"
	m.feed(ui.Event{Type: ui.EventAuth, Auth: &ui.Auth{URL: u}})
	m.do(tea.KeyPressMsg{Code: 'o', Text: "o"})
	m.do(tea.KeyPressMsg{Code: 'c', Text: "c"})
	if len(opened) != 2 || opened[1] != u || len(copied) != 1 || copied[0] != u {
		t.Fatalf("opened %v copied %v", opened, copied)
	}
	m2, c2, _ := newTest(80, 24, false)
	m2.r.NoOpen = true
	m2.r.Open = m.r.Open
	m2.midRun(c2)
	m2.feed(ui.Event{Type: ui.EventAuth, Auth: &ui.Auth{URL: u}})
	if len(opened) != 2 {
		t.Fatal("opened with --no-open")
	}
	// the QR on screen is the link (decoded back from the half blocks)
	if !strings.Contains(ansi.Strip(m.render()), "▀") {
		t.Fatal("no QR")
	}
}

// s signs from here only when this computer sees the device waiting.
func TestSignKey(t *testing.T) {
	m, c, answers := newTest(80, 24, false)
	m.midRun(c)
	sg := &ui.Sign{NodeKey: "nodekey:" + strings.Repeat("ab", 32), CanSignHere: true}
	m.feed(ui.Event{Type: ui.EventSign, Sign: sg})
	m.do(tea.KeyPressMsg{Code: 's', Text: "s"})
	if len(answers) != 0 {
		t.Fatal("signed before the device was seen")
	}
	s2 := *sg
	s2.Peer = "box (100.64.0.7)"
	m.feed(ui.Event{Type: ui.EventSign, Sign: &s2})
	m.do(tea.KeyPressMsg{Code: 's', Text: "s"})
	if a := <-answers; a.ID != "sign" || a.Value != "yes" {
		t.Fatalf("%+v", a)
	}
}

func TestSummaryKeepsNextSteps(t *testing.T) {
	m, _, _ := newTest(80, 24, true)
	m.done, m.result = true, &ui.Result{Next: []ui.NextStep{{Title: "Stop web and set up again"}, {Title: "Look", Command: "swbctl machine list"}}}
	if s := m.summary(); !strings.Contains(s, "  Stop web and set up again\n  Look:\n    swbctl machine list\n") {
		t.Fatalf("%q", s)
	}
}

// The summary left in the terminal: plain lines, without colour under NO_COLOR.
func TestSummary(t *testing.T) {
	for _, noColor := range []bool{false, true} {
		m, c, _ := newTest(80, 24, noColor)
		scenarios[len(scenarios)-2].run(m, c) // failed
		s := m.summary()
		if !strings.Contains(ansi.Strip(s), "✗ Docker's installer failed") || !strings.Contains(s, "    swbctl setup server me@box --network tailscale\n") {
			t.Fatalf("%q", s)
		}
		if noColor && strings.Contains(s, "\x1b") {
			t.Fatalf("escapes with NO_COLOR: %q", s)
		}
	}
}

// SB_SCREENS=<dir>: the download's progress bar as a screenshot (drawn from the model: the M4
// demo has no release download yet, so no real run shows it).
func TestDownloadScreen(t *testing.T) {
	dir := os.Getenv("SB_SCREENS")
	if dir == "" {
		t.Skip("SB_SCREENS isn't set")
	}
	for _, sc := range scenarios {
		if sc.name != "download" {
			continue
		}
		m, c, _ := newTest(80, 24, false)
		sc.run(m, c)
		scr := tuitest.New(80, 24)
		scr.Write([]byte(strings.ReplaceAll(screen(m, false), "\n", "\r\n")))
		os.WriteFile(filepath.Join(dir, "23-download-progress-model.svg"), []byte(scr.SVG(tuitest.Dark, "swbctl setup")), 0o644)
	}
}
