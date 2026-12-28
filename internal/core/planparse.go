package core

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The plan format's budget (skills/plan-format.md).
const (
	planWordsMax    = 300
	planShortMax    = 40 // In short's three lines together
	planAsksMax     = 2
	planBoxesMax    = 6
	planBoxWords    = 10
	planBarsMax     = 6
	planCaptionMax  = 10
	planChangesMax  = 7
	planChangeWords = 10
	planRisksMax    = 4
	planProofMax    = 5
	planLabelWords  = 5
	planOutMax      = 4
)

type planDoc struct {
	Title, Status     string
	Effort, PRs, Risk string
	What, Why, How    string
	Asks              []planAsk
	Pic               *planPic
	Changes           []planRow // A the area, B what changes, Size and Days
	Out               []string
	Risks             []planRow // A the level, B the risk, C the guard
	Proof             []planRow // A the check, B how it's shown
	NotesTitle        string
	NotesID           string
	NotesDetail       string

	words int // of what the reader reads: not its labels (facts, area, size, what is left out, level, how a check is shown)
}

type planAsk struct {
	Q      string
	Opts   []planOpt
	Answer int // the option the user picked, -1: open
	line   int // the source line after its last option, where the answer goes
}

type planOpt struct {
	Label, Why string
	Rec        bool
}

type planRow struct{ A, B, C, Size, Days string }

type planPic struct {
	Kind, Title string // diagram, chart, screen
	Boxes       []planBox
	Steps       [][]int // the arrow line: boxes by index, those of one step side by side
	Bars        []planRow
	SHA         string // screen: the image's blob
	Caption     string
}

type planBox struct {
	Name, Detail string
	New          bool
}

func (d *planDoc) open() (n int) {
	for _, a := range d.Asks {
		if a.Answer < 0 {
			n++
		}
	}
	return n
}

var (
	planSizes    = []string{"S", "M", "L", "XL"}
	planLevels   = []string{"low", "medium", "high"}
	planNotesRe  = lazyRegexp(`^\[([^\]]+)\]\(artifact:([\w-]+)\)(?:\s*::\s*(.+))?$`)
	planMarkupRe = lazyRegexp("`|\\*\\*|\\]\\(")
	planPathRe   = lazyRegexp(`[\w.@-]*(?:/[\w.@-]+)*\.[A-Za-z]{1,5}(?::\d+)?\b`)
	planCommaRe  = lazyRegexp(`(\d),(\d)`) // a decimal comma
	planCallRe   = lazyRegexp(`\w\(\)`)
)

// source-code extensions: a bare "store.go" is a file path in a plan, "README.md" is a name
var planCodeExt = map[string]bool{".go": true, ".ts": true, ".tsx": true, ".jsx": true, ".py": true, ".qml": true, ".kt": true, ".java": true,
	".cpp": true, ".cc": true, ".h": true, ".rs": true, ".rb": true, ".swift": true, ".sql": true, ".css": true, ".sh": true}

// behind a folder these are paths too ("docs/plan.md"); "React/Next.js" and "a.m./p.m." aren't
var planFileExt = map[string]bool{".js": true, ".mjs": true, ".vue": true, ".c": true, ".csv": true, ".md": true, ".txt": true, ".json": true, ".yml": true, ".yaml": true, ".toml": true, ".xml": true,
	".html": true, ".svg": true, ".png": true, ".gradle": true, ".kts": true, ".conf": true, ".mod": true, ".proto": true, ".service": true}

// planWords counts the words of a text: runs of letters and digits, which an apostrophe, a dot or
// a hyphen holds together ("don't", "2.5", "follow-up") up to three parts, and scripts written
// without spaces at two characters a word.
func planWords(s string) (n int) {
	joint := func(r rune) bool { return strings.ContainsRune("'’.-–", r) }
	for _, f := range strings.FieldsFunc(planCommaRe.ReplaceAllString(s, "$1.$2"), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && !joint(r) && r != '\u200c' && r != '\u200d'
	}) {
		parts := strings.FieldsFunc(f, joint)
		if len(parts) <= 3 {
			parts = []string{f}
		}
		for _, p := range parts {
			cjk, other := 0, 0
			for _, r := range p {
				switch {
				case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai):
					cjk++
				case unicode.IsLetter(r) || unicode.IsDigit(r):
					other = 1
				}
			}
			n += (cjk+1)/2 + other
		}
	}
	return n
}

func planFields(l, sep string) []string {
	f := strings.Split(l, sep)
	for i := range f {
		f[i] = strings.TrimSpace(f[i])
	}
	return f
}

// planKey: the value of a "Key: value" line, in any case.
func planKey(l, key string) (string, bool) {
	k, v, ok := strings.Cut(l, ":")
	if !ok || !strings.EqualFold(strings.TrimSpace(k), key) {
		return "", false
	}
	return strings.TrimSpace(v), true
}

// planSuffix cuts a "(word)" a label ends with.
func planSuffix(s, word string) (string, bool) {
	suffix := "(" + word + ")"
	if len(s) < len(suffix) || !strings.EqualFold(s[len(s)-len(suffix):], suffix) {
		return s, false
	}
	return strings.TrimSpace(s[:len(s)-len(suffix)]), true
}

func planPaths(s string) (n int) {
	for _, w := range strings.Fields(s) {
		if strings.Contains(w, "://") {
			continue
		}
		for _, m := range planPathRe.FindAllString(w, -1) {
			file, line, _ := strings.Cut(m, ":")
			if ext := path.Ext(file); file != ext && (planCodeExt[ext] || line != "" && ext != "" || strings.Contains(file, "/") && planFileExt[ext] && (ext != ".js" || path.Dir(file) == strings.ToLower(path.Dir(file)))) {
				n++
			}
		}
	}
	return n
}

// parsePlan reads a plan's text. unreadable: it isn't in the format (a section it doesn't have,
// a line that is no row), so there is no page for it. probs: everything an agent's plan is sent
// back for, the budget included.
func parsePlan(md string) (d *planDoc, probs []string, unreadable bool) {
	d = &planDoc{}
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	bad := func(f string, a ...any) { probs = append(probs, fmt.Sprintf(f, a...)) }
	var strayLines []string
	stray := func(i int, want string) {
		unreadable = true
		d.words += planWords(lines[i])
		if len(strayLines) < 4 {
			strayLines = append(strayLines, fmt.Sprintf("line %d (%q) isn't %s", i+1, clip(strings.TrimSpace(lines[i]), 50), want))
		}
	}
	once := func(i int, to *string, v string) {
		if *to != "" {
			stray(i, "the only one: its line is there twice")
			return
		}
		*to = v
	}
	say := func(s ...string) {
		for _, x := range s {
			d.words += planWords(x)
		}
	}
	label := func(what string, s string) {
		if n := planWords(s); n > planLabelWords {
			bad("%s has %d words (%d): %q", what, n, planLabelWords, clip(s, 40))
		}
	}
	var picLines []int
	sec, secs, pics := "", []string{}, 0
	fact := &d.Status
	fenced := false
	for i, raw := range lines {
		l := strings.TrimSpace(raw)
		if l == "" {
			continue
		}
		if strings.HasPrefix(l, "```") {
			fenced = !fenced
			stray(i, "part of a plan (no code blocks)")
			continue
		}
		if fenced {
			stray(i, "part of a plan (no code blocks)")
			continue
		}
		if h, ok := strings.CutPrefix(l, "## "); ok {
			h = strings.TrimSpace(h)
			sec = strings.ToLower(h)
			if sec == "picture" {
				pics++
			}
			secs = append(secs, h)
			continue
		}
		if v, ok := planKey(l, "Notes"); ok && sec != "in short" && sec != "picture" {
			if m := planNotesRe.FindStringSubmatch(v); m != nil && d.NotesID == "" {
				d.NotesTitle, d.NotesID, d.NotesDetail = m[1], m[2], m[3]
				if n := planWords(m[3]); n > planCaptionMax {
					bad("the notes link's line has %d words (%d)", n, planCaptionMax)
				}
			} else {
				stray(i, "`Notes: [Implementation notes](artifact:<id>)`")
			}
			continue
		}
		switch sec {
		case "":
			if t, ok := strings.CutPrefix(l, "# "); ok && d.Title == "" {
				d.Title = strings.TrimSpace(t)
				say(d.Title)
				continue
			}
			for n, f := range planFields(l, "·") {
				if v, ok := planKey(f, "Status"); ok {
					fact, f = &d.Status, v
				} else if v, ok := planKey(f, "Effort"); ok {
					fact, f = &d.Effort, v
				} else if v, ok := planKey(f, "PRs"); ok {
					fact, f = &d.PRs, v
				} else if v, ok := planKey(f, "Risk"); ok {
					fact, f = &d.Risk, v
				} else if n == 0 {
					stray(i, "`Status:`, `Effort:`, `PRs:` or `Risk:`")
					break
				} else {
					*fact += " · " + f
					continue
				}
				once(i, fact, f)
			}
		case "in short":
			if v, ok := planKey(l, "What"); ok {
				once(i, &d.What, v)
			} else if v, ok := planKey(l, "Why"); ok {
				once(i, &d.Why, v)
			} else if v, ok := planKey(l, "How"); ok {
				once(i, &d.How, v)
			} else {
				stray(i, "`What:`, `Why:` or `How:`")
			}
		case "decide":
			var ask *planAsk
			if len(d.Asks) > 0 {
				ask = &d.Asks[len(d.Asks)-1]
			}
			if q, ok := strings.CutPrefix(l, "? "); ok {
				if slices.ContainsFunc(d.Asks, func(x planAsk) bool { return strings.EqualFold(x.Q, strings.TrimSpace(q)) }) {
					stray(i, "another question: it's asked twice")
				} else {
					say(q)
				}
				d.Asks = append(d.Asks, planAsk{Q: strings.TrimSpace(q), Answer: -1})
			} else if o, ok := strings.CutPrefix(l, "- "); ok && ask != nil {
				label, why, _ := strings.Cut(o, "::")
				label, rec := planSuffix(strings.TrimSpace(label), "recommended")
				if label == "" || slices.ContainsFunc(ask.Opts, func(x planOpt) bool { return strings.EqualFold(x.Label, label) }) {
					stray(i, "an answer of its own: each needs a different label")
				} else {
					say(label, why)
				}
				ask.Opts = append(ask.Opts, planOpt{label, strings.TrimSpace(why), rec})
				ask.line = i + 1
			} else if a, ok := strings.CutPrefix(l, "= "); ok && ask != nil && ask.Answer < 0 {
				ask.Answer = slices.IndexFunc(ask.Opts, func(o planOpt) bool { return o.Label == strings.TrimSpace(a) })
				if ask.Answer < 0 {
					stray(i, "one of the question's answers")
				}
			} else {
				stray(i, "`? question` or `- answer :: why`")
			}
		case "picture":
			picLines = append(picLines, i)
		case "changes":
			if v, ok := planKey(l, "out"); ok {
				for _, o := range planFields(v, ",") {
					if o != "" {
						d.Out = append(d.Out, o)
						label("an item left out", o)
					}
				}
				continue
			}
			f := planFields(l, "|")
			if len(f) != 3 || f[0] == "" || f[1] == "" {
				stray(i, "`area | what changes | M · 2–3 d`")
				continue
			}
			size, days, _ := strings.Cut(f[2], "·")
			size = strings.ToUpper(strings.TrimSpace(size))
			if !slices.Contains(planSizes, size) {
				stray(i, "a row that ends in a size (S, M, L or XL, then the days: `M · 2–3 d`)")
				continue
			}
			d.Changes = append(d.Changes, planRow{A: f[0], B: f[1], Size: size, Days: strings.TrimSpace(days)})
			label("an area", f[0])
			label("a size", days)
			say(f[1])
			if n := planWords(f[1]); n > planChangeWords {
				bad("change %d has %d words (%d)", len(d.Changes), n, planChangeWords)
			}
		case "risks":
			f := planFields(l, "|")
			if len(f) != 3 || !slices.Contains(planLevels, strings.ToLower(f[0])) || f[1] == "" || f[2] == "" {
				stray(i, "`low, medium or high | risk | guard`")
				continue
			}
			d.Risks = append(d.Risks, planRow{A: strings.ToLower(f[0]), B: f[1], C: f[2]})
			say(f[1], f[2])
		case "proof":
			f := planFields(l, "|")
			if len(f) != 2 || f[0] == "" || f[1] == "" {
				stray(i, "`check | how it's shown`")
				continue
			}
			d.Proof = append(d.Proof, planRow{A: f[0], B: f[1]})
			label("how a check is shown", f[1])
			say(f[0])
		default:
			unreadable = true
			d.words += planWords(l)
		}
	}
	d.parsePicture(lines, picLines, stray, once, say, bad)
	for _, f := range [][2]string{{"Status", d.Status}, {"Effort", d.Effort}, {"PRs", d.PRs}} {
		label(f[0], f[1])
	}
	say(d.What, d.Why, d.How)

	// the budget, then what's missing, then the lines it can't read
	var over []string
	sections := 0
	known := map[string]int{}
	for _, s := range secs {
		k := strings.ToLower(s)
		known[k]++
		switch k {
		case "in short", "picture":
		case "decide", "changes", "risks", "proof":
			sections++
		default:
			sections++
			unreadable = true
			over = append(over, s)
		}
	}
	var budget []string
	limit := func(n, max int, what string) {
		if n > max {
			budget = append(budget, fmt.Sprintf("%d %s (%d)", n, what, max))
		}
	}
	if len(over) > 0 {
		budget = append(budget, fmt.Sprintf("%d sections (4 allowed: Decide, Changes, Risks, Proof; not %s)", sections, clip(strings.Join(over, ", "), 120)))
	}
	limit(d.words, planWordsMax, "words")
	limit(planWords(d.What)+planWords(d.Why)+planWords(d.How), planShortMax, "words in In short")
	limit(len(d.Asks), planAsksMax, "questions")
	limit(pics, 1, "pictures")
	limit(len(d.Changes), planChangesMax, "changes")
	limit(len(d.Out), planOutMax, "items left out")
	limit(len(d.Risks), planRisksMax, "risks")
	limit(len(d.Proof), planProofMax, "checks in Proof")
	limit(planPaths(md), 0, "file paths")
	limit(len(planCallRe.FindAllString(md, -1)), 0, "function names")
	marked := md
	if d.NotesID != "" { // (its own link is the one allowed)
		marked = strings.Replace(marked, "](artifact:"+d.NotesID, "", 1)
	}
	limit(len(planMarkupRe.FindAllString(marked, -1)), 0, "code, bold or link marks: every line is plain text")

	var missing []string
	need := func(v, name string) {
		if v == "" {
			missing = append(missing, name)
		}
	}
	need(d.Title, "`# title`")
	need(d.Status, "`Status:`")
	need(d.Effort, "`Effort:`")
	need(d.PRs, "`PRs:`")
	need(d.What, "`What:` in In short")
	need(d.Why, "`Why:` in In short")
	need(d.How, "`How:` in In short")
	if !slices.Contains(planLevels, strings.ToLower(d.Risk)) {
		missing = append(missing, "`Risk:` low, medium or high")
	}
	if len(d.Changes) == 0 {
		missing = append(missing, "rows in Changes")
	}
	if len(d.Proof) == 0 {
		missing = append(missing, "rows in Proof")
	}
	for name, n := range map[string]int{"Decide": len(d.Asks), "Risks": len(d.Risks), "Picture": len(picLines)} {
		if known[strings.ToLower(name)] > 0 && n == 0 {
			bad("%s is empty: leave it out", name)
		}
	}
	slices.Sort(probs)
	for k, n := range known {
		if n > 1 && k != "picture" {
			bad("%q is there %d times", k, n)
		}
	}
	for _, a := range d.Asks {
		rec := 0
		for _, o := range a.Opts {
			if o.Rec {
				rec++
			}
			if o.Label == "" || o.Why == "" {
				bad("an answer to %q has no `:: why`", clip(a.Q, 40))
			}
		}
		if len(a.Opts) < 2 || len(a.Opts) > 3 || rec != 1 {
			bad("%q needs 2 or 3 answers, one of them (recommended); it has %d, %d recommended", clip(a.Q, 40), len(a.Opts), rec)
		}
	}
	if d.Title == "" || len(d.Changes) == 0 && d.What == "" {
		unreadable = true
	}
	if len(missing) > 0 {
		probs = append(probs, "missing: "+strings.Join(missing, ", "))
	}
	return d, append(append(budget, probs...), strayLines...), unreadable
}

func (d *planDoc) parsePicture(lines []string, at []int, stray func(int, string), once func(int, *string, string), say func(...string), bad func(string, ...any)) {
	if len(at) == 0 {
		return
	}
	first := strings.TrimSpace(lines[at[0]])
	p := &planPic{}
	for _, k := range []string{"diagram", "chart", "screen"} {
		if v, ok := planKey(first, k); ok && v != "" {
			p.Kind, p.Title = k, v
		}
	}
	if p.Kind == "" {
		stray(at[0], "`diagram: title`, `chart: title` or `screen: title`")
		return
	}
	d.Pic = p
	say(p.Title)
	if n := planWords(p.Title); n > planCaptionMax {
		bad("the picture's title has %d words (%d)", n, planCaptionMax)
	}
	arrows := -1
	for _, i := range at[1:] {
		l := strings.TrimSpace(lines[i])
		switch p.Kind {
		case "diagram":
			if strings.Contains(l, "->") {
				if arrows >= 0 {
					stray(i, "needed: a diagram has one arrow line (`A -> B -> C, D`)")
					continue
				}
				arrows = i
				continue
			}
			name, detail, _ := strings.Cut(l, "::")
			name, isNew := planSuffix(strings.TrimSpace(name), "new")
			b := planBox{Name: name, Detail: strings.TrimSpace(detail), New: isNew}
			p.Boxes = append(p.Boxes, b)
			say(b.Name, b.Detail)
			if n := planWords(b.Name) + planWords(b.Detail); n > planBoxWords {
				bad("the box %q has %d words (%d)", clip(b.Name, 40), n, planBoxWords)
			}
		case "chart":
			f := planFields(l, "|")
			if len(f) != 2 || f[0] == "" {
				stray(i, "`label | value`")
				continue
			}
			_, unit, ok := planNumber(f[1])
			if !ok {
				stray(i, "a value a bar can show: a number (`1200`, `2.5` or `7–10`, no thousands separator) and its unit")
				continue
			}
			if len(p.Bars) > 0 {
				if _, first, _ := planNumber(p.Bars[0].B); !sameUnit(unit, first) {
					stray(i, fmt.Sprintf("in the unit of the first bar (%q): bars compare one unit", first))
					continue
				}
			}
			p.Bars = append(p.Bars, planRow{A: f[0], B: f[1]})
			say(f...)
		case "screen":
			if v, ok := planKey(l, "image"); ok && store.ValidBlobSHA(v) {
				once(i, &p.SHA, v)
			} else if v, ok := planKey(l, "caption"); ok {
				once(i, &p.Caption, v)
				say(v)
				if n := planWords(v); n > planCaptionMax {
					bad("the screen's caption has %d words (%d)", n, planCaptionMax)
				}
			} else {
				stray(i, "`image: <the image id attach gave>` or `caption: …`")
			}
		}
	}
	switch p.Kind {
	case "diagram":
		if n := len(p.Boxes); n > planBoxesMax {
			bad("%d boxes in the diagram (%d)", n, planBoxesMax)
		}
		if arrows < 0 {
			stray(at[0], "a whole diagram: it has no arrow line (`A -> B -> C, D`)")
			return
		}
		used := make([]bool, len(p.Boxes))
		for _, step := range planFields(lines[arrows], "->") {
			var s []int
			for _, name := range planFields(step, ",") {
				n := slices.IndexFunc(p.Boxes, func(b planBox) bool { return strings.EqualFold(b.Name, name) })
				if n < 0 || used[n] {
					stray(arrows, fmt.Sprintf("the boxes in order, each once: %q", clip(name, 40)))
					return
				}
				used[n] = true
				s = append(s, n)
			}
			p.Steps = append(p.Steps, s)
		}
		if n := slices.Index(used, false); n >= 0 {
			stray(arrows, fmt.Sprintf("complete: it leaves out the box %q", clip(p.Boxes[n].Name, 40)))
		}
	case "chart":
		if n := len(p.Bars); n < 2 {
			stray(at[0], "a whole chart: it needs 2 or more `label | value` rows")
		} else if n > planBarsMax {
			bad("%d bars in the chart (%d)", n, planBarsMax)
		}
	case "screen":
		if p.SHA == "" {
			stray(at[0], "a whole screen: it has no `image:` line")
		}
	}
}

// planAnswered is a plan's text with the user's pick written under question q.
func planAnswered(md string, d *planDoc, q, a int) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	return strings.Join(slices.Insert(lines, d.Asks[q].line, "= "+d.Asks[q].Opts[a].Label), "\n")
}

// planForged: an answer in an agent's plan that the version before doesn't have, word for word.
func planForged(d *planDoc, prev string) string {
	old, _, _ := parsePlan(prev)
	for _, a := range d.Asks {
		if a.Answer < 0 {
			continue
		}
		if !slices.ContainsFunc(old.Asks, func(o planAsk) bool {
			return o.Answer >= 0 && o.Q == a.Q && o.Opts[o.Answer].Label == a.Opts[a.Answer].Label &&
				slices.EqualFunc(o.Opts, a.Opts, func(x, y planOpt) bool { return x.Label == y.Label && x.Why == y.Why })
		}) {
			return a.Q
		}
	}
	return ""
}

func upperFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[n:]
}
