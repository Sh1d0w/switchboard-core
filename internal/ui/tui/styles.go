package tui

import (
	"image/color"

	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
)

// A calm palette: one accent, quiet greys, and the three states. Colour is never the only
// sign of a state: every row also has its mark (✓ – ✗ and the spinner) and its words.
type palette struct {
	accent, text, dim, faint, ok, warn, fail, panel color.Color
}

func colours(dark bool) palette {
	ld := lipgloss.LightDark(dark)
	return palette{
		accent: ld(lipgloss.Color("#5B4FD9"), lipgloss.Color("#A99BFF")),
		text:   ld(lipgloss.Color("#1F2328"), lipgloss.Color("#E6E6EA")),
		dim:    ld(lipgloss.Color("#57606A"), lipgloss.Color("#9A9AA6")),
		faint:  ld(lipgloss.Color("#8C959F"), lipgloss.Color("#5F5F6B")),
		ok:     ld(lipgloss.Color("#1A7F37"), lipgloss.Color("#6FCF97")),
		warn:   ld(lipgloss.Color("#9A6700"), lipgloss.Color("#E8B455")),
		fail:   ld(lipgloss.Color("#CF222E"), lipgloss.Color("#F2777A")),
		panel:  ld(lipgloss.Color("#D0D7DE"), lipgloss.Color("#3B3B47")),
	}
}

type styles struct {
	p                                  palette
	brand, title, help, dim, faint     lipgloss.Style
	ok, warn, fail, accent, bold, code lipgloss.Style
	key, keyText                       lipgloss.Style
	panel                              lipgloss.Style
	selected, option                   lipgloss.Style
}

func newStyles(dark bool) styles {
	p := colours(dark)
	s := styles{p: p}
	s.brand = lipgloss.NewStyle().Foreground(p.accent).Bold(true)
	s.title = lipgloss.NewStyle().Foreground(p.text).Bold(true)
	s.help = lipgloss.NewStyle().Foreground(p.dim)
	s.dim = lipgloss.NewStyle().Foreground(p.dim)
	s.faint = lipgloss.NewStyle().Foreground(p.faint)
	s.ok = lipgloss.NewStyle().Foreground(p.ok)
	s.warn = lipgloss.NewStyle().Foreground(p.warn)
	s.fail = lipgloss.NewStyle().Foreground(p.fail)
	s.accent = lipgloss.NewStyle().Foreground(p.accent)
	s.bold = lipgloss.NewStyle().Foreground(p.text).Bold(true)
	s.code = lipgloss.NewStyle().Foreground(p.accent)
	s.key = lipgloss.NewStyle().Foreground(p.text).Bold(true)
	s.keyText = lipgloss.NewStyle().Foreground(p.dim)
	s.panel = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(p.panel).Padding(0, 1)
	s.selected = lipgloss.NewStyle().Foreground(p.accent).Bold(true)
	s.option = lipgloss.NewStyle().Foreground(p.text)
	return s
}

// huhTheme dresses huh's fields like the rest: no border of its own (the page has the title
// and help), the accent on the prompt and the focused button.
func huhTheme(s styles, noColor bool) huh.Theme {
	return huh.ThemeFunc(func(bool) *huh.Styles {
		t := huh.ThemeBase(true)
		f := &t.Focused
		f.Base = lipgloss.NewStyle()
		f.Card = f.Base
		f.Title = s.title
		f.Description = s.help
		f.ErrorIndicator = lipgloss.NewStyle().SetString("")
		f.ErrorMessage = lipgloss.NewStyle().SetString("")
		f.TextInput.Prompt = s.accent
		f.TextInput.Text = lipgloss.NewStyle().Foreground(s.p.text)
		f.TextInput.Placeholder = s.faint
		f.TextInput.Cursor = s.accent
		f.TextInput.CursorText = lipgloss.NewStyle()
		// the chosen button: a mark and bold, besides its colour (NO_COLOR keeps the mark)
		btn := lipgloss.NewStyle().Padding(0, 1).MarginRight(2)
		f.FocusedButton = btn.Foreground(lipgloss.Color("#FFFFFF")).Background(s.p.accent).Bold(true).
			Transform(func(t string) string { return "▸ " + t + " " })
		f.BlurredButton = btn.Foreground(s.p.dim).Background(s.p.panel).
			Transform(func(t string) string { return "  " + t + " " })
		if noColor {
			f.FocusedButton = f.FocusedButton.Underline(true)
		}
		t.Blurred = *f
		t.Help.ShortKey = s.key
		t.Help.ShortDesc = s.keyText
		return t
	})
}
