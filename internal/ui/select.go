package ui

// View is which renderer a command uses.
type View int

const (
	ViewTUI          View = iota // the terminal UI
	ViewPlain                    // line-based text, no prompts: a missing answer fails naming its flag
	ViewPlainPrompts             // line-based text with line prompts (accessible: numbered choices, no redraw)
	ViewJSON                     // NDJSON (--json)
)

func (v View) String() string {
	switch v {
	case ViewTUI:
		return "tui"
	case ViewPlain:
		return "plain"
	case ViewPlainPrompts:
		return "plain-prompts"
	case ViewJSON:
		return "json"
	}
	return "unknown"
}

// Conditions are what the choice depends on.
type Conditions struct {
	JSON, NoInput, Yes, Plain bool // --json, --no-input, --yes, --plain
	StdinTTY, StdoutTTY       bool
	Getenv                    func(string) string // CI, TERM, SWBCTL_ACCESSIBLE
	Width, Height             int                 // the terminal's size; 0 when unknown
}

// MinWidth and MinHeight: below them the terminal UI falls back to plain.
const (
	MinWidth  = 40
	MinHeight = 10
)

// ChooseView picks the view (docs/site/reference/swbctl.md, "Setting up"):
//
//	--json                                                       → jsonui (never prompts)
//	stdin or stdout not a TTY, --no-input, --yes, CI, TERM=dumb  → plain, no prompts
//	SWBCTL_ACCESSIBLE=1 or --plain on a TTY                      → plain with line prompts
//	otherwise (a TTY)                                            → tui; under 40×10, plain with line prompts
func ChooseView(c Conditions) View {
	env := c.Getenv
	if env == nil {
		env = func(string) string { return "" }
	}
	switch {
	case c.JSON:
		return ViewJSON
	case !c.StdinTTY || !c.StdoutTTY || c.NoInput || c.Yes || env("CI") != "" || env("TERM") == "dumb":
		return ViewPlain
	case env("SWBCTL_ACCESSIBLE") == "1" || c.Plain:
		return ViewPlainPrompts
	case c.Width > 0 && c.Height > 0 && (c.Width < MinWidth || c.Height < MinHeight):
		return ViewPlainPrompts
	}
	return ViewTUI
}

// NoColor reports whether colour is off: NO_COLOR set (to anything), or --no-color.
func NoColor(flag bool, getenv func(string) string) bool {
	return flag || (getenv != nil && getenv("NO_COLOR") != "")
}
