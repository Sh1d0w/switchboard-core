package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/Sh1d0w/switchboard-core/internal/ui"
)

const margin = "  "

func (m *model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.WindowTitle = "Switchboard setup"
	if m.home() {
		v.WindowTitle = "Switchboard"
	}
	return v
}

// home says whether the screen is swbctl's home menu (`swbctl` alone), not a setup.
func (m *model) home() bool { return m.homeMenu }

// render is the whole screen, fitted to the terminal.
func (m *model) render() string {
	if m.width < ui.MinWidth || m.height < ui.MinHeight {
		return m.tiny()
	}
	var lines []string
	switch {
	case m.result != nil && m.done:
		lines = m.resultPage()
	case m.inRun():
		lines = m.checklistPage()
	default:
		lines = m.wizardPage()
	}
	if len(lines) > m.height {
		lines = lines[:m.height]
	}
	for i, l := range lines {
		lines[i] = ansi.Truncate(l, m.width, "…")
	}
	return strings.Join(lines, "\n")
}

// tiny is what fits under 40×10: where it is, in a line or two.
func (m *model) tiny() string {
	out := []string{m.st.brand.Render("Switchboard setup")}
	if m.result != nil && m.done {
		out = append(out, m.st.ok.Render("✓")+" Ready: "+m.result.Values["url"])
	} else if r := m.current(); r != nil {
		out = append(out, m.spinner.View()+" "+r.title+m.st.faint.Render(fmt.Sprintf(" (%d/%d)", m.index(r.id)+1, len(m.rows))))
	} else if m.need != nil {
		out = append(out, "Make the window larger to answer.")
	}
	if m.failure != nil {
		out = append(out, m.st.fail.Render("✗ "+m.failure.Message))
	}
	for i, l := range out {
		out[i] = ansi.Truncate(l, max(m.width, 1), "…")
	}
	if len(out) > m.height {
		out = out[:max(m.height, 1)]
	}
	return strings.Join(out, "\n")
}

func (m *model) current() *row {
	for i := range m.rows {
		if m.rows[i].state == ui.StateRun {
			return &m.rows[i]
		}
	}
	return nil
}

func (m *model) index(id string) int {
	for i, r := range m.rows {
		if r.id == id {
			return i
		}
	}
	return 0
}

// ---- pieces ----

func (m *model) header(right string) []string {
	left := m.st.brand.Render("◆ Switchboard")
	if !m.home() {
		left += m.st.dim.Render(" setup")
	}
	gap := m.width - len(margin)*2 - lipgloss.Width(left) - lipgloss.Width(right)
	line := margin + left
	if right != "" && gap >= 2 {
		line += strings.Repeat(" ", gap) + right
	}
	top := []string{""}
	if m.height < 16 {
		top = nil
	}
	return append(top, line)
}

func (m *model) footer(keys ...string) string {
	sep := m.st.faint.Render("  ·  ")
	if m.width < 60 {
		sep = "   "
	}
	line := func(short bool) string {
		var parts []string
		for i := 0; i+1 < len(keys); i += 2 {
			what := keys[i+1]
			if short { // (narrow: "open" for "open in browser")
				what, _, _ = strings.Cut(what, " ")
			}
			parts = append(parts, m.st.key.Render(keys[i])+" "+m.st.keyText.Render(what))
		}
		return margin + strings.Join(parts, sep)
	}
	if l := line(false); lipgloss.Width(l) <= m.width {
		return l
	}
	return line(true)
}

// wrap breaks s into lines of at most width cells (at spaces, or inside a long word), each
// styled, without padding.
func (m *model) wrap(s string, width int, st lipgloss.Style) []string {
	if s == "" {
		return nil
	}
	w := max(10, width)
	lines := wordWrap(s, w)
	for i, l := range lines {
		lines[i] = st.Render(l)
	}
	return lines
}

// command is a command line to copy: "$ " and the command, broken at spaces into lines
// that fit (never cut short), the further lines indented under the first.
func (m *model) command(cmd string, width int, pad string) []string {
	w := max(10, width-2)
	parts := wordWrap(cmd, w)
	out := make([]string, len(parts))
	for i, l := range parts {
		lead := m.st.faint.Render("$ ")
		if i > 0 {
			lead = "  "
		}
		out[i] = pad + lead + m.st.code.Render(l)
	}
	return out
}

// wordWrap breaks plain text at spaces into lines of at most w cells; a word longer than a
// line (a link) is broken where the line ends. Hyphens stay ("--network" is one word).
func wordWrap(s string, w int) []string {
	var out []string
	for _, para := range strings.Split(s, "\n") {
		line := ""
		for _, word := range strings.Fields(para) {
			for ansi.StringWidth(word) > w {
				if line != "" {
					out = append(out, line)
					line = ""
				}
				head := ansi.Truncate(word, w, "")
				out = append(out, head)
				word = word[len(head):]
			}
			switch {
			case line == "":
				line = word
			case ansi.StringWidth(line)+1+ansi.StringWidth(word) <= w:
				line += " " + word
			default:
				out = append(out, line)
				line = word
			}
		}
		out = append(out, line)
	}
	return out
}

func (m *model) inner() int { return m.width - 2*len(margin) }

func indent(lines []string, pad string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		if l == "" {
			out[i] = ""
		} else {
			out[i] = pad + l
		}
	}
	return out
}

func clock(d time.Duration) string {
	d = d.Round(time.Second)
	if d < 0 {
		d = 0
	}
	if d >= time.Hour {
		return fmt.Sprintf("%d:%02d:%02d", int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60)
	}
	return fmt.Sprintf("%d:%02d", int(d.Minutes()), int(d.Seconds())%60)
}

// ---- the wizard ----

var pages = []string{"Where", "Computer", "Network", "Review"}

func pageOf(id string) int {
	switch id {
	case "where":
		return 0
	case "target":
		return 1
	case "confirm":
		return 3
	}
	return 2
}

func (m *model) crumbs(cur int) string {
	if m.width < 60 {
		return m.st.dim.Render(fmt.Sprintf("Step %d of %d · ", cur+1, len(pages))) + m.st.selected.Render(pages[cur])
	}
	var parts []string
	for i, p := range pages {
		switch {
		case i < cur:
			parts = append(parts, m.st.dim.Render("✓ "+p))
		case i == cur:
			parts = append(parts, m.st.selected.Render("● "+p))
		default:
			parts = append(parts, m.st.faint.Render("○ "+p))
		}
	}
	return strings.Join(parts, m.st.faint.Render("   "))
}

func (m *model) wizardPage() []string {
	lines := m.header("")
	if m.need == nil {
		lines = append(lines, "")
		if m.failure != nil {
			lines = append(lines, indent(m.wrap(m.failure.Message, m.inner(), m.st.fail), margin)...)
		} else if m.stopping {
			lines = append(lines, margin+m.st.dim.Render("Stopping…"))
		} else if m.notice != "" {
			text := m.wrap(m.notice, m.inner()-2, m.st.title)
			lines = append(lines, margin+m.spinner.View()+" "+text[0])
			lines = append(lines, indent(text[1:], margin+"  ")...)
		} else {
			lines = append(lines, margin+m.spinner.View()+" "+m.st.dim.Render("Getting ready…"))
		}
		return lines
	}
	p := m.need
	if m.home() { // (the home menu isn't a step of the wizard)
		lines = append(lines, "")
	} else {
		lines = append(lines, margin+m.crumbs(pageOf(p.ID)), "")
	}
	roomy := m.height >= 20
	lines = append(lines, margin+m.st.title.Render(p.Title))
	if p.Help != "" && (roomy || p.Kind != ui.KindSelect) {
		lines = append(lines, indent(m.wrap(p.Help, m.inner(), m.st.help), margin)...)
	}
	lines = append(lines, "")
	var keys []string
	switch {
	case m.choice != nil:
		for i, o := range m.choice.options {
			if i == m.choice.cursor {
				lines = append(lines, margin+m.st.selected.Render("❯ "+o.Label))
			} else {
				lines = append(lines, margin+"  "+m.st.option.Render(o.Label))
			}
			if o.Help != "" && m.height >= 16 {
				lines = append(lines, indent(m.wrap(o.Help, m.inner()-2, m.st.dim), margin+"  ")...)
			}
			if roomy && i < len(m.choice.options)-1 {
				lines = append(lines, "")
			}
		}
		keys = []string{"↑/↓", "move", "enter", "choose", "ctrl+c", "quit"}
	case m.form != nil && p.Kind == ui.KindConfirm:
		lines = append(lines, m.review(p)...)
		lines = append(lines, "", margin+m.form.View())
		keys = []string{"←/→", "choose", "enter", "confirm", "ctrl+c", "quit"}
	case m.form != nil:
		lines = append(lines, indent(strings.Split(m.form.View(), "\n"), margin)...)
		lines = append(lines, m.validation(p)...)
		keys = []string{"enter", "continue", "ctrl+c", "quit"}
		if len(p.Suggestions) > 0 {
			keys = []string{"enter", "continue", "→", "complete", "ctrl+c", "quit"}
		}
	}
	// the keys at the bottom of the screen
	for len(lines) < m.height-1 {
		lines = append(lines, "")
	}
	if len(lines) > m.height-1 {
		lines = lines[:m.height-1]
	}
	return append(lines, m.footer(keys...))
}

// validation is the line under a typed field: what's wrong as it is typed, or hosts to pick.
func (m *model) validation(p *ui.Prompt) []string {
	v := ""
	if m.value != nil {
		v = strings.TrimSpace(*m.value)
	}
	var out []string
	switch {
	case p.Secret():
	case m.invalid != "":
		out = append(out, indent(m.wrap("✗ "+sentence(m.invalid), m.inner(), m.st.fail), margin)...)
	case v != "" && p.Validate != nil:
		out = append(out, margin+m.st.ok.Render("✓ ")+m.st.dim.Render("Looks right"))
	}
	if len(p.Suggestions) > 0 && v == "" {
		hosts := strings.Join(p.Suggestions, ", ")
		out = append(out, margin+ansi.Truncate(m.st.faint.Render("From your SSH config: ")+m.st.dim.Render(hosts), m.inner(), "…"))
	}
	if len(out) > 0 {
		out = append([]string{""}, out...)
	}
	return out
}

func (m *model) review(p *ui.Prompt) []string {
	var out []string
	w := 0
	for _, l := range p.Lines {
		w = max(w, lipgloss.Width(l[0]))
	}
	for _, l := range p.Lines {
		out = append(out, margin+m.st.dim.Render(fmt.Sprintf("%-*s", w+3, l[0]))+m.st.bold.Render(l[1]))
	}
	if p.Command != "" {
		out = append(out, "", margin+m.st.dim.Render("Next time, without questions:"))
		out = append(out, m.command(p.Command, m.inner(), margin)...)
	}
	return out
}

// ---- the checklist ----

var stateMarks = map[string]string{ui.StateOK: "✓", ui.StateSkip: "–", ui.StateFail: "✗", ui.StateWait: "·"}

func (m *model) rowLines(r row, titleW int) []string {
	mark := stateMarks[r.state]
	var markS, titleS, textS lipgloss.Style
	switch r.state {
	case ui.StateRun:
		mark = m.spinner.View()
		titleS, textS = m.st.bold, m.st.dim
	case ui.StateOK:
		markS, titleS, textS = m.st.ok, m.st.option, m.st.dim
	case ui.StateSkip:
		markS, titleS, textS = m.st.dim, m.st.dim, m.st.faint
	case ui.StateFail:
		markS, titleS, textS = m.st.fail, m.st.fail.Bold(true), m.st.fail
	default:
		markS, titleS, textS = m.st.faint, m.st.faint, m.st.faint
	}
	if r.state != ui.StateRun {
		mark = markS.Render(mark)
	}
	if m.stopping && r.state == ui.StateRun {
		mark = m.st.warn.Render("■")
	}
	title := ansi.Truncate(r.title, titleW, "…")
	line := margin + mark + " " + titleS.Render(title)
	pad := strings.Repeat(" ", titleW-lipgloss.Width(title)) // (only before something)
	right := ""
	if r.state == ui.StateRun && !r.started.IsZero() && !m.stopping {
		right = m.st.faint.Render(clock(m.now().Sub(r.started)))
	}
	text := r.text
	if text == r.title || (r.state == ui.StateFail && m.failure != nil && m.failure.Message == text) {
		text = "" // (the same words as the title, or the panel below says it)
	}
	if r.state == ui.StateRun && text == "" {
		text = "…"
	}
	room := m.width - lipgloss.Width(line) - len(pad) - 2 - lipgloss.Width(right) - len(margin) - 1
	if text != "" && room > 3 {
		line += pad + "  " + textS.Render(ansi.Truncate(text, room, "…"))
	} else if right != "" {
		line += pad
	}
	if right != "" {
		gap := m.width - len(margin) - lipgloss.Width(line) - lipgloss.Width(right)
		if gap >= 1 {
			line += strings.Repeat(" ", gap) + right
		}
	}
	out := []string{line}
	if p := m.progress[r.id]; p != nil && r.state == ui.StateRun {
		out = append(out, m.progressLine(p, titleW))
	}
	if p := m.progress["download"]; p != nil && r.state == ui.StateRun && r.id == "copy" {
		out = append(out, m.progressLine(p, titleW))
	}
	for _, w := range r.warnings {
		out = append(out, indent(m.wrap(w, m.inner()-4, m.st.warn), margin+"  "+m.st.warn.Render("!")+" ")...)
	}
	return out
}

func (m *model) progressLine(p *ui.Progress, titleW int) string {
	pct := 0.0
	if p.Total > 0 {
		pct = float64(p.Done) / float64(p.Total)
	}
	sizes := fmt.Sprintf("  %3.0f%%  %s of %s", pct*100, sizeOf(p.Done), sizeOf(p.Total))
	if m.width < 50 {
		sizes = fmt.Sprintf("  %3.0f%%", pct*100)
	}
	w := max(10, min(40, m.inner()-2-len(sizes)))
	m.bar.SetWidth(w)
	return margin + "  " + m.bar.ViewAs(pct) + m.st.dim.Render(sizes)
}

func sizeOf(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d B", n)
}

func (m *model) elapsed() string {
	if m.begun.IsZero() {
		return ""
	}
	end := m.now()
	if !m.ended.IsZero() {
		end = m.ended
	}
	return m.st.faint.Render(clock(end.Sub(m.begun)))
}

func (m *model) checklistPage() []string {
	lines := m.header(m.elapsed())
	lines = append(lines, "")
	titleW := 0
	for _, r := range m.rows {
		titleW = max(titleW, lipgloss.Width(r.title))
	}
	titleW = min(titleW, 30)
	if m.width < 60 {
		titleW = min(titleW, max(12, m.width/2-4))
	}
	foot := []string{""}
	if m.height < 16 {
		foot = nil
	}
	// what's left under the header and above the keys: the rows, then a blank and the panel,
	// which may take all but the running row's line
	avail := m.height - len(lines) - len(foot) - 1
	panel, keys := m.panel(avail - 2)
	if len(panel) > avail-2 {
		panel = panel[:max(avail-2, 0)]
	}
	room := avail
	if len(panel) > 0 {
		room -= len(panel) + 1
	}
	var rows [][]string
	for _, r := range m.rows {
		rows = append(rows, m.rowLines(r, titleW))
	}
	lines = append(lines, m.collapse(rows, room)...)
	if len(panel) > 0 {
		lines = append(lines, "")
		lines = append(lines, panel...)
	}
	for len(lines) < m.height-len(foot)-1 {
		lines = append(lines, "")
	}
	return append(append(lines, foot...), m.footer(keys...))
}

// collapse fits the rows into room lines: the finished ones at the top fold into one line
// ("6 steps done"), the last ones into "4 more to go"; the running step always shows.
func (m *model) collapse(rows [][]string, room int) []string {
	count := 0
	for _, r := range rows {
		count += len(r)
	}
	if count <= room {
		var out []string
		for _, r := range rows {
			out = append(out, r...)
		}
		return out
	}
	room = max(room, 1)
	first := 0
	for first < len(m.rows) && (m.rows[first].state == ui.StateOK || m.rows[first].state == ui.StateSkip) {
		first++
	}
	var head []string
	if first > 0 {
		done := m.st.ok.Render("✓") + " " + m.st.dim.Render(fmt.Sprintf("%d steps done", first))
		if first == 1 {
			done = m.st.ok.Render("✓") + " " + m.st.dim.Render(m.rows[0].title)
		}
		head = []string{margin + done}
	}
	rest := rows[first:]
	more := func(n int) string { return margin + m.st.faint.Render(fmt.Sprintf("· %d more to go", n)) }
	fit := func(head []string) ([]string, int) {
		out := append([]string{}, head...)
		for i, r := range rest {
			need := len(r)
			if i < len(rest)-1 {
				need++ // (room for the "more" line)
			}
			if len(out)+need > room {
				if len(out)+1 <= room {
					out = append(out, more(len(rest)-i))
				}
				return out, i
			}
			out = append(out, r...)
		}
		return out, len(rest)
	}
	out, shown := fit(head)
	if shown == 0 && len(rest) > 0 && len(head) > 0 {
		out, shown = fit(nil)
	}
	if shown == 0 && len(rest) > 0 { // (not even the running step whole: its first lines)
		return rest[0][:min(len(rest[0]), room)]
	}
	return out
}

// panel is what needs the person now (the sudo password, the approval link, a signature) or
// how it ended, with the keys for it.
func (m *model) panel(room int) ([]string, []string) {
	w := m.inner()
	var out []string
	keys := []string{"ctrl+c", "stop"}
	switch {
	case m.stopping && m.failure == nil:
		out = append(out, margin+m.st.warn.Render("■ Stopping…")+m.st.dim.Render(" (the setup is told to stop; ctrl+c again leaves at once)"))
		keys = []string{"ctrl+c", "leave now"}
	case m.failure != nil:
		out = append(out, m.failurePanel(w)...)
		keys = []string{"enter", "close"}
		if m.failure.Command != "" {
			keys = append(keys, "c", "copy the command")
		}
	case m.need != nil && m.form != nil:
		p := m.need
		out = append(out, margin+m.st.title.Render(p.Title))
		out = append(out, indent(m.wrap(p.Help, w, m.st.help), margin)...)
		out = append(out, "")
		out = append(out, indent(strings.Split(m.form.View(), "\n"), margin)...)
		keys = []string{"enter", "continue", "ctrl+c", "stop"}
	case m.auth != "":
		out = append(out, m.authPanel(w, room)...)
		keys = []string{"o", "open in browser", "c", "copy link", "ctrl+c", "stop"}
	case m.sign != nil:
		out = append(out, m.signPanel(w)...)
		keys = []string{"c", "copy command", "ctrl+c", "stop"}
		if m.sign.CanSignHere && m.sign.Peer != "" && !m.sign.Signing {
			keys = []string{"s", "sign from here", "c", "copy command", "ctrl+c", "stop"}
		}
	}
	if m.note != "" {
		out = append(out, "", margin+m.st.accent.Render("✓ "+m.note))
	}
	return out, keys
}

func (m *model) failurePanel(w int) []string {
	f := *m.failure
	if f.Title == "" && f.Step != "" { // (the stream names the step; its title is the plan's)
		for _, r := range m.rows {
			if r.id == f.Step {
				f.Title = r.title
			}
		}
	}
	var out []string
	if f.Code == ui.ExitInterrupted {
		head := "Stopped"
		if f.Title != "" {
			head += " at " + f.Title
		}
		out = append(out, margin+m.st.warn.Render("■ ")+m.st.bold.Render(head))
	} else {
		head := "The setup stopped"
		if f.Title != "" {
			head = "It stopped at " + f.Title
		}
		out = append(out, margin+m.st.fail.Render("✗ ")+m.st.bold.Render(head))
		out = append(out, indent(m.wrap(f.Message, w-2, lipgloss.NewStyle().Foreground(m.st.p.text)), margin+"  ")...)
	}
	if f.Resumable && f.Command == "" {
		out = append(out, "")
		out = append(out, indent(m.wrap("Nothing was removed. When you're ready, run the same command again to continue.", w, m.st.dim), margin)...)
	} else if f.Resumable {
		out = append(out, "")
		out = append(out, indent(m.wrap("Nothing was removed. When you're ready, run the same command to continue:", w, m.st.dim), margin)...)
		out = append(out, m.command(f.Command, w, margin)...)
	}
	return out
}

type piece struct {
	s  string
	st lipgloss.Style
}

func (m *model) pieces(ps []piece, w int) []string {
	var out []string
	for _, p := range ps {
		if p.s == "" {
			out = append(out, "")
			continue
		}
		out = append(out, m.wrap(p.s, w, p.st)...)
	}
	return out
}

func (m *model) authPanel(w, room int) []string {
	title := piece{"Approve this computer", m.st.title}
	link := piece{m.auth, m.st.code.Underline(true)}
	text := []piece{title, {"Open the link and approve it; this waits for you.", m.st.help}, {}, link}
	if q, err := EncodeQR([]byte(m.auth), -1); err == nil {
		code := q.HalfBlocks(1, m.dark)
		qw := lipgloss.Width(code[0])
		if right := m.pieces(append(text, piece{}, piece{"Or scan it with your phone.", m.st.dim}), w-qw-3); w-qw-3 >= 34 && len(code) <= room && len(right) <= room {
			return indent(strings.Split(lipgloss.JoinHorizontal(lipgloss.Top, m.qrStyle(code), "   ", strings.Join(right, "\n")), "\n"), margin)
		}
		if top := m.pieces(text, w); qw <= w && len(top)+1+len(code) <= room {
			return indent(append(append(top, ""), strings.Split(m.qrStyle(code), "\n")...), margin)
		}
	}
	// no room for the code: the link, and what fits of the words around it
	for _, ps := range [][]piece{
		append(text, piece{"(a larger window shows a QR code for your phone)", m.st.faint}),
		text,
		{title, link},
		{link},
	} {
		if out := m.pieces(ps, w); len(out) <= room {
			return indent(out, margin)
		}
	}
	return indent(m.pieces([]piece{link}, w), margin)
}

// qrStyle draws the code light on dark, or dark on light, as the terminal is: explicitly
// with colours when there are any.
func (m *model) qrStyle(code []string) string {
	s := strings.Join(code, "\n")
	if m.r.NoColor {
		return s
	}
	if m.dark {
		return lipgloss.NewStyle().Foreground(lipgloss.Color("#FFFFFF")).Background(lipgloss.Color("#000000")).Render(s)
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color("#000000")).Background(lipgloss.Color("#FFFFFF")).Render(s)
}

func (m *model) signPanel(w int) []string {
	s := m.sign
	out := []string{
		m.st.title.Render("Waiting for a signature"),
	}
	out = append(out, m.wrap("Tailnet Lock is on: the new computer can't reach anything until one of your signing devices signs it. On a signing device, run:", w, m.st.help)...)
	cmd := s.Command()
	if lipgloss.Width(cmd)+2 > w { // (shortened on screen; c copies all of it)
		cmd = shorten(cmd, w-2)
	}
	out = append(out, m.st.faint.Render("$ ")+m.st.code.Render(cmd))
	switch {
	case s.Signing:
		out = append(out, "", m.spinner.View()+" "+m.st.dim.Render("Signing it from this computer…"))
	case s.CanSignHere && s.Peer != "":
		out = append(out, "")
		out = append(out, m.wrap("This computer is one of your signing devices and sees it waiting as "+s.Peer+".", w, m.st.option)...)
		out = append(out, m.wrap("Press s to sign it from here, only if that's the computer you're setting up.", w, m.st.dim)...)
	case s.CanSignHere:
		out = append(out, "", m.st.faint.Render("This computer can sign it once it sees it on the tailnet…"))
	}
	if s.Error != "" {
		out = append(out, "")
		out = append(out, m.wrap("✗ "+s.Error, w, m.st.fail)...)
	}
	return indent(out, margin)
}

// shorten keeps both ends of a long command: "tailscale lock sign nodekey:abcd…ef01 …".
func shorten(s string, w int) string {
	if w < 10 || lipgloss.Width(s) <= w {
		return ansi.Truncate(s, max(w, 1), "…")
	}
	keep := (w - 1) / 2
	r := []rune(s)
	return string(r[:keep]) + "…" + string(r[len(r)-(w-1-keep):])
}

// ---- the result ----

func reach(network string) string {
	switch network {
	case "tailscale":
		return "Your own devices, on your tailnet"
	case "headscale":
		return "Devices on your Headscale network"
	case "local":
		return "Only this computer"
	case "":
		return ""
	}
	return "Devices on your mesh (" + network + ")"
}

func (m *model) resultPage() []string {
	lines := m.header(m.st.faint.Render("took ") + m.elapsed())
	lines = append(lines, "")
	v := m.result.Values
	head := "Switchboard is ready"
	if v["url"] == "" {
		head = "It's ready"
	}
	lines = append(lines, margin+m.st.ok.Render("✓ ")+m.st.title.Render(head), "")
	if u := v["url"]; u != "" {
		lines = append(lines, margin+"  "+m.st.dim.Render("Address  ")+m.st.code.Render(u))
		if r := reach(v["network"]); r != "" {
			lines = append(lines, margin+"  "+m.st.dim.Render("Reach    ")+m.st.option.Render(r))
		}
		lines = append(lines, "")
	}
	var warns []string
	for _, r := range m.rows {
		warns = append(warns, r.warnings...)
	}
	if len(warns) > 0 {
		lines = append(lines, margin+m.st.warn.Render("!")+" "+m.st.bold.Render("A few things to add later"))
		for _, w := range warns {
			lines = append(lines, indent(m.wrap(w, m.inner()-4, m.st.dim), margin+"    ")...)
		}
		lines = append(lines, "")
	}
	if len(m.result.Next) > 0 {
		lines = append(lines, margin+m.st.bold.Render("Next steps"))
		for _, n := range m.result.Next {
			lines = append(lines, indent(m.wrap(n.Title, m.inner()-2, m.st.option), margin+"  ")...)
			if n.Command != "" {
				lines = append(lines, m.command(n.Command, m.inner()-2, margin+"  ")...)
			}
		}
	}
	keys := []string{"enter", "finish"}
	if v["url"] != "" {
		keys = append(keys, "c", "copy the address")
	}
	foot := []string{"", m.footer(keys...)}
	if m.note != "" {
		foot = []string{margin + m.st.accent.Render("✓ "+m.note), m.footer(keys...)}
	}
	for len(lines) < m.height-len(foot) {
		lines = append(lines, "")
	}
	if len(lines) > m.height-len(foot) {
		lines = lines[:m.height-len(foot)]
	}
	return append(lines, foot...)
}

// summary is what stays in the terminal after the screen closes: plain lines, so it can be
// copied from.
func (m *model) summary() string {
	var b strings.Builder
	switch {
	case m.result != nil && m.done:
		v := m.result.Values
		if v["url"] != "" {
			fmt.Fprintf(&b, "%s Switchboard is ready: %s", m.st.ok.Render("✓"), v["url"])
			if r := reach(v["network"]); r != "" {
				fmt.Fprintf(&b, " (%s)", strings.ToLower(r[:1])+r[1:])
			}
			b.WriteString("\n")
		} else {
			fmt.Fprintf(&b, "%s It's ready.\n", m.st.ok.Render("✓"))
		}
		for _, r := range m.rows {
			for _, w := range r.warnings {
				fmt.Fprintf(&b, "  %s %s\n", m.st.warn.Render("!"), w)
			}
		}
		for _, n := range m.result.Next {
			if n.Command != "" {
				fmt.Fprintf(&b, "  %s:\n    %s\n", n.Title, n.Command)
			} else {
				fmt.Fprintf(&b, "  %s\n", n.Title)
			}
		}
	case m.failure != nil:
		f := m.failure
		if f.Code == ui.ExitInterrupted {
			fmt.Fprintf(&b, "%s %s\n", m.st.warn.Render("■"), f.Message)
		} else {
			fmt.Fprintf(&b, "%s %s\n", m.st.fail.Render("✗"), f.Message)
		}
		if f.Resumable {
			if f.Code != ui.ExitInterrupted {
				b.WriteString("  Nothing was removed.")
			} else {
				b.WriteString(" ")
			}
			if f.Command == "" {
				b.WriteString(" Run the same command again to continue.\n")
			} else {
				fmt.Fprintf(&b, " Run the same command again to continue:\n    %s\n", f.Command)
			}
		}
	}
	if m.r.NoColor {
		return ansi.Strip(b.String())
	}
	return b.String()
}

// sentence starts s with a capital and ends it with a full stop.
func sentence(s string) string {
	if s == "" {
		return s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}
