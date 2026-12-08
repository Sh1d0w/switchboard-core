package tui

import (
	"bytes"
	"fmt"
	"io"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/exp/teatest/v2"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

// The model in a real program (teatest) at 80×24, 60×20 and 40×12, with and without colour:
// a wizard answer, a resize, the run to its result, enter to close. Without colour nothing
// the program writes carries a colour.
func TestProgram(t *testing.T) {
	for _, sz := range [][2]int{{80, 24}, {60, 20}, {40, 12}} {
		for _, noColor := range []bool{false, true} {
			t.Run(fmt.Sprintf("%dx%d-nocolor=%v", sz[0], sz[1], noColor), func(t *testing.T) {
				c := &clockT{start}
				answers := make(chan ui.Answer, 8)
				m := newModel(&Renderer{NoColor: noColor, now: c.now, width: sz[0], height: sz[1]}, answers)
				prof := colorprofile.TrueColor
				if noColor {
					prof = colorprofile.Ascii
				}
				tm := teatest.NewTestModel(t, m, teatest.WithInitialTermSize(sz[0], sz[1]),
					teatest.WithProgramOptions(tea.WithColorProfile(prof)))
				var seen bytes.Buffer
				wait := func(what string) {
					t.Helper()
					teatest.WaitFor(t, io.TeeReader(tm.Output(), &seen), func(b []byte) bool { return bytes.Contains(seen.Bytes(), []byte(what)) },
						teatest.WithDuration(5*time.Second), teatest.WithCheckInterval(10*time.Millisecond))
				}
				tm.Send(eventMsg{ui.Event{Type: ui.EventNeed, Need: prompt("where", 0)}})
				wait("set up?")
				tm.Send(tea.KeyPressMsg{Code: tea.KeyDown})
				tm.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
				select {
				case a := <-answers:
					if a.Value != "server" {
						t.Fatalf("%+v", a)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("no answer")
				}
				tm.Send(tea.WindowSizeMsg{Width: sz[0] + 10, Height: sz[1] + 2})
				tm.Send(eventMsg{serverPlan})
				tm.Send(eventMsg{step("connect", "run", "")})
				wait("Connecting")
				for _, r := range serverPlan.Plan {
					tm.Send(eventMsg{step(r.ID, "ok", "")})
				}
				tm.Send(eventMsg{ui.Event{Type: ui.EventResult, Result: &ui.Result{Values: map[string]string{"url": "https://box.tail1234.ts.net", "network": "tailscale"}}}})
				tm.Send(eventMsg{ui.Event{Type: ui.EventDone}})
				tm.Send(endMsg{})
				wait("ready")
				tm.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
				tm.WaitFinished(t, teatest.WithFinalTimeout(5*time.Second))
				out, _ := io.ReadAll(tm.FinalOutput(t))
				all := append(seen.Bytes(), out...)
				if noColor && hasColour(string(all)) {
					t.Fatalf("a colour with NO_COLOR")
				}
				if !noColor && !hasColour(string(all)) {
					t.Fatalf("no colour")
				}
				fm := tm.FinalModel(t).(*model)
				if fm.width != sz[0]+10 || !fm.done {
					t.Fatalf("width %d done %v", fm.width, fm.done)
				}
			})
		}
	}
}
