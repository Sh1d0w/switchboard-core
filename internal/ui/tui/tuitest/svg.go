package tuitest

import (
	"fmt"
	"html"
	"strings"
)

// Theme is the terminal's own colours for an SVG.
type Theme struct {
	FG, BG string
}

// Dark is a calm dark terminal.
var Dark = Theme{FG: "#d8d8de", BG: "#16161c"}

const (
	cellW = 9.6
	cellH = 20.0
	pad   = 18.0
	bar   = 30.0 // the window's title bar
)

// SVG draws the screen as a terminal window: each cell at its place, block characters (the QR
// code's half blocks) as rectangles so they join exactly.
func (s *Screen) SVG(t Theme, title string) string {
	cells := s.Cells()
	w := float64(s.W)*cellW + 2*pad
	h := float64(s.H)*cellH + 2*pad + bar
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" shape-rendering="crispEdges" width="%.0f" height="%.0f" viewBox="0 0 %.0f %.0f">`+"\n", w, h, w, h)
	fmt.Fprintf(&b, `<rect width="100%%" height="100%%" rx="10" fill="%s"/>`+"\n", t.BG)
	fmt.Fprintf(&b, `<rect width="100%%" height="%.0f" rx="10" fill="#24242c"/><rect y="%.0f" width="100%%" height="10" fill="#24242c"/>`+"\n", bar, bar-10)
	for i, c := range []string{"#ff5f57", "#febc2e", "#28c840"} {
		fmt.Fprintf(&b, `<circle cx="%.0f" cy="%.0f" r="6" fill="%s"/>`, 20+float64(i)*20, bar/2, c)
	}
	fmt.Fprintf(&b, `<text x="%.0f" y="%.0f" fill="#9a9aa6" font-family="sans-serif" font-size="13" text-anchor="middle">%s</text>`+"\n", w/2, bar/2+4.5, html.EscapeString(title))
	font := `font-family="CaskaydiaMono NFM, JetBrainsMono NF, DejaVu Sans Mono, Noto Sans Mono, monospace" font-size="16"`
	ox, oy := pad, pad+bar
	for y, row := range cells {
		for x := 0; x < len(row); x++ {
			_, bg := colours(row[x].S, t)
			// backgrounds, a run at a time
			if bg != t.BG {
				x2 := x
				for x2+1 < len(row) {
					if _, b2 := colours(row[x2+1].S, t); b2 != bg {
						break
					}
					x2++
				}
				fmt.Fprintf(&b, `<rect x="%.2f" y="%.2f" width="%.2f" height="%.2f" fill="%s"/>`+"\n", ox+float64(x)*cellW, oy+float64(y)*cellH, float64(x2-x+1)*cellW+0.3, cellH+0.3, bg)
				x = x2
			}
		}
		for x, c := range row {
			fg, _ := colours(c.S, t)
			px, py := ox+float64(x)*cellW, oy+float64(y)*cellH
			switch c.R {
			case ' ':
				continue
			case '█':
				fmt.Fprintf(&b, `<rect x="%.2f" y="%.2f" width="%.2f" height="%.2f" fill="%s"/>`+"\n", px, py, cellW+0.6, cellH+0.6, fg)
				continue
			case '▀':
				fmt.Fprintf(&b, `<rect x="%.2f" y="%.2f" width="%.2f" height="%.2f" fill="%s"/>`+"\n", px, py, cellW+0.6, cellH/2+0.6, fg)
				continue
			case '▄':
				fmt.Fprintf(&b, `<rect x="%.2f" y="%.2f" width="%.2f" height="%.2f" fill="%s"/>`+"\n", px, py+cellH/2, cellW+0.6, cellH/2+0.6, fg)
				continue
			}
			attrs := ""
			if c.S.Bold {
				attrs += ` font-weight="bold"`
			}
			if c.S.Italic {
				attrs += ` font-style="italic"`
			}
			if c.S.Faint {
				attrs += ` opacity="0.6"`
			}
			if c.S.Underline {
				fmt.Fprintf(&b, `<rect x="%.2f" y="%.2f" width="%.2f" height="1.2" fill="%s"/>`, px, py+cellH-3, cellW+0.3, fg)
			}
			fmt.Fprintf(&b, `<text x="%.2f" y="%.2f" fill="%s" %s%s xml:space="preserve">%s</text>`+"\n", px, py+cellH-5.5, fg, font, attrs, html.EscapeString(string(c.R)))
		}
	}
	b.WriteString("</svg>\n")
	return b.String()
}

func colours(s Style, t Theme) (fg, bg string) {
	fg, bg = s.FG, s.BG
	if fg == "" {
		fg = t.FG
	}
	if bg == "" {
		bg = t.BG
	}
	if s.Reverse {
		fg, bg = bg, fg
	}
	return fg, bg
}
