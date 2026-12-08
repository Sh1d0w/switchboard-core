// Package tuitest is a small terminal for tests: it reads what a program writes to its
// terminal (text, cursor moves, erases, colours, the alternate screen) and keeps the screen
// as a grid of cells, so a test can read what a person would see, and a screenshot can be
// drawn from it. It covers what the setup's terminal UI writes, not every terminal feature.
package tuitest

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// Style is a cell's look. Colours are "" (the terminal's own) or "#rrggbb".
type Style struct {
	FG, BG                                  string
	Bold, Faint, Italic, Underline, Reverse bool
}

// Cell is one character cell.
type Cell struct {
	R rune
	S Style
}

// Screen is the terminal.
type Screen struct {
	mu        sync.Mutex
	W, H      int
	main, alt [][]Cell
	grid      *[][]Cell
	AltOn     bool
	X, Y      int
	saved     [2]int
	cur       Style
	top, bot  int // the scroll region
	pending   []byte
	CursorOff bool
	Title     string
}

// New makes a w×h screen.
func New(w, h int) *Screen {
	s := &Screen{W: w, H: h}
	s.main, s.alt = blank(w, h), blank(w, h)
	s.grid = &s.main
	s.top, s.bot = 0, h-1
	return s
}

func blank(w, h int) [][]Cell {
	g := make([][]Cell, h)
	for i := range g {
		g[i] = blankRow(w)
	}
	return g
}

func blankRow(w int) []Cell {
	r := make([]Cell, w)
	for i := range r {
		r[i] = Cell{R: ' '}
	}
	return r
}

// Resize changes the size, keeping what fits.
func (s *Screen) Resize(w, h int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fit := func(g [][]Cell) [][]Cell {
		n := blank(w, h)
		for y := 0; y < min(h, len(g)); y++ {
			copy(n[y], g[y])
		}
		return n
	}
	s.main, s.alt = fit(s.main), fit(s.alt)
	if s.AltOn {
		s.grid = &s.alt
	} else {
		s.grid = &s.main
	}
	s.W, s.H, s.top, s.bot = w, h, 0, h-1
	s.X, s.Y = min(s.X, w-1), min(s.Y, h-1)
}

// Write takes what the program wrote.
func (s *Screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := append(s.pending, p...)
	s.pending = nil
	i := 0
	for i < len(b) {
		c := b[i]
		switch {
		case c == 0x1b:
			n, ok := s.escape(b[i:])
			if !ok { // (cut in the middle: wait for the rest)
				s.pending = append([]byte{}, b[i:]...)
				return len(p), nil
			}
			i += n
		case c == '\r':
			s.X = 0
			i++
		case c == '\n':
			s.lineFeed()
			i++
		case c == '\b':
			s.X = max(s.X-1, 0)
			i++
		case c == '\t':
			s.X = min((s.X/8+1)*8, s.W-1)
			i++
		case c < 0x20 || c == 0x7f:
			i++
		default:
			r, n := utf8.DecodeRune(b[i:])
			if r == utf8.RuneError && n == 1 && !utf8.FullRune(b[i:]) {
				s.pending = append([]byte{}, b[i:]...)
				return len(p), nil
			}
			s.put(r)
			i += n
		}
	}
	return len(p), nil
}

func (s *Screen) put(r rune) {
	if s.X >= s.W {
		s.X = 0
		s.lineFeed()
	}
	(*s.grid)[s.Y][s.X] = Cell{R: r, S: s.cur}
	s.X++
}

func (s *Screen) lineFeed() {
	if s.Y == s.bot {
		s.scrollUp(1)
		return
	}
	s.Y = min(s.Y+1, s.H-1)
}

func (s *Screen) scrollUp(n int) {
	g := *s.grid
	for k := 0; k < n; k++ {
		copy(g[s.top:s.bot], g[s.top+1:s.bot+1])
		g[s.bot] = blankRow(s.W)
	}
}

func (s *Screen) scrollDown(n int) {
	g := *s.grid
	for k := 0; k < n; k++ {
		copy(g[s.top+1:s.bot+1], g[s.top:s.bot])
		g[s.top] = blankRow(s.W)
	}
}

// escape reads one escape sequence at b[0] (ESC): its length, or false if it isn't whole yet.
func (s *Screen) escape(b []byte) (int, bool) {
	if len(b) < 2 {
		return 0, false
	}
	switch b[1] {
	case '[':
		j := 2
		for j < len(b) && (b[j] < 0x40 || b[j] > 0x7e) {
			j++
		}
		if j >= len(b) {
			return 0, false
		}
		s.csi(string(b[2:j]), b[j])
		return j + 1, true
	case ']', 'P', '_', '^': // OSC, DCS, APC, PM: up to BEL or ST
		for j := 2; j < len(b); j++ {
			if b[j] == 0x07 {
				s.osc(string(b[2:j]))
				return j + 1, true
			}
			if b[j] == 0x1b && j+1 < len(b) && b[j+1] == '\\' {
				s.osc(string(b[2:j]))
				return j + 2, true
			}
		}
		return 0, false
	case '(', ')', '*', '+', '#', '%':
		if len(b) < 3 {
			return 0, false
		}
		return 3, true
	case '7':
		s.saved = [2]int{s.X, s.Y}
	case '8':
		s.X, s.Y = s.saved[0], s.saved[1]
	case 'M': // reverse index
		if s.Y == s.top {
			s.scrollDown(1)
		} else {
			s.Y = max(s.Y-1, 0)
		}
	case 'D':
		s.lineFeed()
	case 'E':
		s.X = 0
		s.lineFeed()
	case 'c':
		*s = *New(s.W, s.H)
	}
	return 2, true
}

func (s *Screen) osc(body string) {
	if strings.HasPrefix(body, "2;") || strings.HasPrefix(body, "0;") {
		s.Title = body[2:]
	}
}

func params(p string) []int {
	if p == "" {
		return nil
	}
	var out []int
	for _, f := range strings.Split(p, ";") {
		f, _, _ = strings.Cut(f, ":")
		n, _ := strconv.Atoi(f)
		out = append(out, n)
	}
	return out
}

func arg(ps []int, i, def int) int {
	if i < len(ps) && ps[i] > 0 {
		return ps[i]
	}
	return def
}

func (s *Screen) csi(p string, final byte) {
	private := strings.HasPrefix(p, "?") || strings.HasPrefix(p, ">") || strings.HasPrefix(p, "<") || strings.HasPrefix(p, "=")
	if strings.ContainsAny(p, "$ ") { // (requests and modes we don't keep)
		return
	}
	if private {
		if p[0] == '?' && (final == 'h' || final == 'l') {
			on := final == 'h'
			for _, m := range params(p[1:]) {
				switch m {
				case 1049, 1047, 47:
					if on != s.AltOn {
						s.AltOn = on
						if on {
							s.saved = [2]int{s.X, s.Y}
							s.alt = blank(s.W, s.H)
							s.grid = &s.alt
						} else {
							s.grid = &s.main
							s.X, s.Y = s.saved[0], s.saved[1]
						}
					}
				case 25:
					s.CursorOff = !on
				}
			}
		}
		return
	}
	ps := params(p)
	g := *s.grid
	switch final {
	case 'H', 'f':
		s.Y, s.X = clamp(arg(ps, 0, 1)-1, s.H), clamp(arg(ps, 1, 1)-1, s.W)
	case 'A':
		s.Y = max(s.Y-arg(ps, 0, 1), 0)
	case 'B', 'e':
		s.Y = min(s.Y+arg(ps, 0, 1), s.H-1)
	case 'C', 'a':
		s.X = min(s.X+arg(ps, 0, 1), s.W-1)
	case 'D':
		s.X = max(s.X-arg(ps, 0, 1), 0)
	case 'E':
		s.X, s.Y = 0, min(s.Y+arg(ps, 0, 1), s.H-1)
	case 'F':
		s.X, s.Y = 0, max(s.Y-arg(ps, 0, 1), 0)
	case 'G', '`':
		s.X = clamp(arg(ps, 0, 1)-1, s.W)
	case 'd':
		s.Y = clamp(arg(ps, 0, 1)-1, s.H)
	case 'K':
		from, to := s.X, s.W
		switch arg(ps, 0, 0) {
		case 1:
			from, to = 0, s.X+1
		case 2:
			from = 0
		}
		for x := from; x < min(to, s.W); x++ {
			g[s.Y][x] = Cell{R: ' ', S: Style{BG: s.cur.BG}}
		}
	case 'J':
		switch arg(ps, 0, 0) {
		case 0:
			for x := s.X; x < s.W; x++ {
				g[s.Y][x] = Cell{R: ' '}
			}
			for y := s.Y + 1; y < s.H; y++ {
				g[y] = blankRow(s.W)
			}
		case 1:
			for y := 0; y < s.Y; y++ {
				g[y] = blankRow(s.W)
			}
			for x := 0; x <= min(s.X, s.W-1); x++ {
				g[s.Y][x] = Cell{R: ' '}
			}
		default:
			for y := range g {
				g[y] = blankRow(s.W)
			}
		}
	case 'X':
		for x := s.X; x < min(s.X+arg(ps, 0, 1), s.W); x++ {
			g[s.Y][x] = Cell{R: ' ', S: Style{BG: s.cur.BG}}
		}
	case 'P':
		n := min(arg(ps, 0, 1), s.W-s.X)
		row := g[s.Y]
		copy(row[s.X:], row[s.X+n:])
		for x := s.W - n; x < s.W; x++ {
			row[x] = Cell{R: ' '}
		}
	case '@':
		n := min(arg(ps, 0, 1), s.W-s.X)
		row := g[s.Y]
		copy(row[s.X+n:], row[s.X:s.W-n])
		for x := s.X; x < s.X+n; x++ {
			row[x] = Cell{R: ' '}
		}
	case 'L', 'M':
		if s.Y < s.top || s.Y > s.bot {
			return
		}
		top := s.top
		s.top = s.Y
		if final == 'L' {
			s.scrollDown(arg(ps, 0, 1))
		} else {
			s.scrollUp(arg(ps, 0, 1))
		}
		s.top = top
	case 'S':
		s.scrollUp(arg(ps, 0, 1))
	case 'T':
		s.scrollDown(arg(ps, 0, 1))
	case 'r':
		s.top, s.bot = clamp(arg(ps, 0, 1)-1, s.H), clamp(arg(ps, 1, s.H)-1, s.H)
		s.X, s.Y = 0, 0
	case 'b': // repeat the last character, as it looked
		if s.X > 0 {
			last, cur := g[s.Y][s.X-1], s.cur
			s.cur = last.S
			for k := 0; k < arg(ps, 0, 1); k++ {
				s.put(last.R)
			}
			s.cur = cur
		}
	case 's':
		s.saved = [2]int{s.X, s.Y}
	case 'u':
		s.X, s.Y = s.saved[0], s.saved[1]
	case 'm':
		s.sgr(p)
	}
}

func clamp(v, n int) int { return max(0, min(v, n-1)) }

var basic = []string{"#000000", "#cd3131", "#0dbc79", "#e5e510", "#2472c8", "#bc3fbc", "#11a8cd", "#e5e5e5",
	"#666666", "#f14c4c", "#23d18b", "#f5f543", "#3b8eea", "#d670d6", "#29b8db", "#ffffff"}

func xterm256(n int) string {
	switch {
	case n < 16:
		return basic[n]
	case n < 232:
		n -= 16
		lv := []int{0, 95, 135, 175, 215, 255}
		return fmt.Sprintf("#%02x%02x%02x", lv[n/36], lv[n/6%6], lv[n%6])
	}
	g := 8 + (n-232)*10
	return fmt.Sprintf("#%02x%02x%02x", g, g, g)
}

func (s *Screen) sgr(p string) {
	if p == "" {
		s.cur = Style{}
		return
	}
	var ps []int
	for _, f := range strings.FieldsFunc(p, func(r rune) bool { return r == ';' || r == ':' }) {
		n, _ := strconv.Atoi(f)
		ps = append(ps, n)
	}
	for i := 0; i < len(ps); i++ {
		n := ps[i]
		switch {
		case n == 0:
			s.cur = Style{}
		case n == 1:
			s.cur.Bold = true
		case n == 2:
			s.cur.Faint = true
		case n == 3:
			s.cur.Italic = true
		case n == 4:
			s.cur.Underline = true
		case n == 7:
			s.cur.Reverse = true
		case n == 22:
			s.cur.Bold, s.cur.Faint = false, false
		case n == 23:
			s.cur.Italic = false
		case n == 24:
			s.cur.Underline = false
		case n == 27:
			s.cur.Reverse = false
		case n >= 30 && n <= 37:
			s.cur.FG = basic[n-30]
		case n >= 90 && n <= 97:
			s.cur.FG = basic[n-90+8]
		case n >= 40 && n <= 47:
			s.cur.BG = basic[n-40]
		case n >= 100 && n <= 107:
			s.cur.BG = basic[n-100+8]
		case n == 39:
			s.cur.FG = ""
		case n == 49:
			s.cur.BG = ""
		case n == 38 || n == 48 || n == 58:
			col := ""
			if i+2 < len(ps) && ps[i+1] == 5 {
				col = xterm256(ps[i+2])
				i += 2
			} else if i+4 < len(ps) && ps[i+1] == 2 {
				col = fmt.Sprintf("#%02x%02x%02x", ps[i+2], ps[i+3], ps[i+4])
				i += 4
			}
			if n == 38 {
				s.cur.FG = col
			} else if n == 48 {
				s.cur.BG = col
			}
		}
	}
}

// Text is the screen as lines of text, trailing spaces dropped.
func (s *Screen) Text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for y, row := range *s.grid {
		var l strings.Builder
		for _, c := range row {
			l.WriteRune(c.R)
		}
		b.WriteString(strings.TrimRight(l.String(), " "))
		if y < len(*s.grid)-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// Cells is a copy of the screen's cells.
func (s *Screen) Cells() [][]Cell {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]Cell, len(*s.grid))
	for y, row := range *s.grid {
		out[y] = append([]Cell{}, row...)
	}
	return out
}

// Coloured reports whether any cell has a colour of its own.
func (s *Screen) Coloured() bool {
	for _, row := range s.Cells() {
		for _, c := range row {
			if c.S.FG != "" || c.S.BG != "" {
				return true
			}
		}
	}
	return false
}
