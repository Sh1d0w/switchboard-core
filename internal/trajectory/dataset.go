package trajectory

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"io"
	"math"
	"math/rand"
	"regexp"
	"slices"
	"strings"
)

const (
	nearDuplicate = 0.9 // rows at least this alike: the later one is dropped
	sameTask      = 0.7 // prompts at least this alike: one family
	sketchSize    = 256
	// A shorter prompt ("go on, and push it") says nothing of its task.
	minPromptWords = 12
)

// Dataset collects rows, then drops the repeated ones, puts the related ones in one family and
// splits by family. The rows wait in the spool, so only what compares them is in memory.
type Dataset struct {
	spool io.ReadWriteSeeker
	at    int64
	rows  []datasetRow
	seen  map[[32]byte]int // content -> its row
}

type datasetRow struct {
	at, size int64
	task     string
	links    []string
	prompts  [][]uint64
	sketch   []uint64
	family   string
	split    string
}

func NewDataset(spool io.ReadWriteSeeker) *Dataset {
	return &Dataset{spool: spool, seen: map[[32]byte]int{}}
}

// Add takes a redacted row. links name what it belongs to (its chat's tree, a pull request): rows
// that share one are in the same family. dropped says why it wasn't taken ("": it was).
func (d *Dataset) Add(t *Trajectory, links []string) (dropped string, err error) {
	t.FamilyID, t.Split = ID("family", t.TaskID), Unassigned // (Finish sets them)
	if t.Validate() != nil {
		return "invalid", nil
	}
	text := contentOf(t)
	kind := "completed "
	if !t.Outcome.Completed { // (never a repeat of one that did)
		kind = "stopped "
	}
	sum := sha256.Sum256([]byte(kind + normalizeText(text)))
	if i, ok := d.seen[sum]; ok {
		d.rows[i].links = append(d.rows[i].links, links...)
		return "exact_duplicate", nil
	}
	d.seen[sum] = len(d.rows)
	line, err := t.Marshal()
	if err != nil {
		return "", err
	}
	n, err := d.spool.Write(line)
	if err != nil {
		return "", err
	}
	set := shingles(text)
	if !t.Outcome.Completed {
		for i := range set {
			set[i] = mix(set[i])
		}
	}
	row := datasetRow{at: d.at, size: int64(n), task: t.TaskID, sketch: sketch(set, sketchSize)}
	d.at += int64(n)
	project := t.Provenance.Project
	row.links = append(row.links, links...)
	for _, m := range t.Messages {
		if m.Role != "user" {
			continue
		}
		for _, ref := range issueRefs(m.Content) {
			row.links = append(row.links, IssueLink(project, ref))
		}
		if len(strings.Fields(m.Content)) >= minPromptWords {
			row.prompts = append(row.prompts, shingles(m.Content))
		}
	}
	d.rows = append(d.rows, row)
	return "", nil
}

// IssueLink names an issue or a pull request of a project, by its number.
func IssueLink(project, number string) string { return "issue:" + project + "#" + number }

var reIssueRef = regexp.MustCompile(`(?i)/(?:issues|pull|merge_requests)/(\d+)\b|\b(?:issue|ticket|pr|mr|pull request|merge request)\s*[#!]?(\d+)\b|(?:^|[\s(\[])#(\d+)\b`)

func issueRefs(s string) []string {
	var out []string
	for _, m := range reIssueRef.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1]+m[2]+m[3])
	}
	return out
}

// contentOf is everything said and called in the row, without its ids and labels.
func contentOf(t *Trajectory) string {
	var b strings.Builder
	for _, m := range t.Messages {
		b.WriteString(m.Role + "\n" + m.Reasoning + "\n" + m.Content + "\n")
		for _, c := range m.ToolCalls {
			b.WriteString(c.Name + " " + c.Kind + " " + string(c.Arguments) + "\n")
		}
	}
	return b.String()
}

// Split is how the rows were divided. Error says why they couldn't be: every row is then
// Unassigned.
type Split struct {
	Unit       string    `json:"unit"` // family
	Seed       int64     `json:"seed"`
	EvalFrac   float64   `json:"eval_frac"`
	Train      SplitPart `json:"train"`
	Validation SplitPart `json:"validation"`
	Unassigned int       `json:"unassigned"`
	Error      string    `json:"error,omitempty"`
}

type SplitPart struct {
	Rows     int    `json:"rows"`
	Families int    `json:"families"`
	SHA256   string `json:"sha256"` // of its lines, in the file's order
}

type Result struct {
	NearDuplicates int
	Families       int
	LargestFamily  int // rows
	Split          Split
	Rows           int
	Bytes          int64
	SHA256         string
}

// Finish writes the rows that stay to w, one a line, and calls each with every one of them.
func (d *Dataset) Finish(w io.Writer, seed int64, evalFrac float64, each func(*Trajectory)) (Result, error) {
	before := len(d.rows)
	d.group()
	r := Result{NearDuplicates: before - len(d.rows), Split: Split{Unit: "family", Seed: seed, EvalFrac: evalFrac}}
	sizes := map[string]int{}
	for _, row := range d.rows {
		sizes[row.family]++
		r.LargestFamily = max(r.LargestFamily, sizes[row.family])
	}
	r.Families = len(sizes)
	splits, problem := splitFamilies(sizes, len(d.rows), seed, evalFrac)
	r.Split.Error = problem
	for _, s := range splits {
		switch s {
		case Train:
			r.Split.Train.Families++
		case Validation:
			r.Split.Validation.Families++
		}
	}

	all, train, validation := sha256.New(), sha256.New(), sha256.New()
	for _, row := range d.rows {
		line := make([]byte, row.size)
		if _, err := d.spool.Seek(row.at, io.SeekStart); err != nil {
			return r, err
		}
		if _, err := io.ReadFull(d.spool, line); err != nil {
			return r, err
		}
		var t Trajectory
		if err := json.Unmarshal(line, &t); err != nil {
			return r, err
		}
		t.FamilyID, t.Split = row.family, splits[row.family]
		line, err := t.Marshal()
		if err != nil {
			return r, err
		}
		line = append(line, '\n')
		if _, err := w.Write(line); err != nil {
			return r, err
		}
		r.Rows++
		r.Bytes += int64(len(line))
		all.Write(line)
		switch t.Split {
		case Train:
			r.Split.Train.Rows++
			train.Write(line)
		case Validation:
			r.Split.Validation.Rows++
			validation.Write(line)
		default:
			r.Split.Unassigned++
		}
		each(&t)
	}
	r.SHA256, r.Split.Train.SHA256, r.Split.Validation.SHA256 = digest(all), digest(train), digest(validation)
	return r, nil
}

func digest(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

// group puts rows that share a link, or have prompts or contents alike, in one family, then drops
// the near-repeated ones: after, so a dropped row still joins its chat to the one it repeats.
func (d *Dataset) group() {
	g := groups{}
	var sets, prompts [][]uint64
	var owner []string
	for _, row := range d.rows {
		name := "task:" + row.task
		g.find(name)
		for _, l := range row.links {
			g.join(name, l)
		}
		sets = append(sets, row.sketch)
		for _, p := range row.prompts {
			prompts, owner = append(prompts, p), append(owner, name)
		}
	}
	for i, at := range similarPairs(prompts, sameTask, func(i, j int) { g.join(owner[i], owner[j]) }) {
		g.join(owner[i], owner[at])
	}
	near := make([][]int, len(d.rows))
	first := similarPairs(sets, nearDuplicate, func(i, j int) { near[j] = append(near[j], i) })
	for i, at := range first {
		for _, j := range append(near[i], at) {
			g.join("task:"+d.rows[i].task, "task:"+d.rows[j].task)
		}
	}

	smallest := map[string]string{}
	for _, row := range d.rows {
		root := g.find("task:" + row.task)
		if s, ok := smallest[root]; !ok || row.task < s {
			smallest[root] = row.task
		}
	}
	dropped := make([]bool, len(d.rows))
	var kept []datasetRow
	for i, row := range d.rows {
		row.family = ID("family", smallest[g.find("task:"+row.task)])
		dropped[i] = first[i] != i || slices.ContainsFunc(near[i], func(j int) bool { return !dropped[j] })
		if !dropped[i] {
			kept = append(kept, row)
		}
	}
	d.rows = kept
}

// splitFamilies gives whole families to validation, in an order the seed decides, while they fit
// in evalFrac of the rows; the smallest one when none does.
func splitFamilies(sizes map[string]int, rows int, seed int64, evalFrac float64) (map[string]string, string) {
	out := map[string]string{}
	var names []string
	for f := range sizes {
		names = append(names, f)
		out[f] = Train
	}
	slices.Sort(names)
	problem := ""
	switch {
	case rows == 0:
		problem = "no trajectories: nothing to split"
	case evalFrac == 0:
		return out, ""
	case len(names) < 2:
		problem = "every trajectory belongs to one task family, and a family is never split: train and validation need two. Export more chats or projects, or set eval_frac=0 for training rows only"
	}
	if problem != "" {
		for f := range out {
			out[f] = Unassigned
		}
		return out, problem
	}
	rng := rand.New(rand.NewSource(seed))
	rng.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	room := max(1, int(math.Round(evalFrac*float64(rows))))
	left := len(names)
	for _, f := range names {
		if sizes[f] <= room && left > 1 {
			out[f] = Validation
			room -= sizes[f]
			left--
		}
	}
	if left == len(names) {
		out[slices.MinFunc(names, func(a, b string) int { return sizes[a] - sizes[b] })] = Validation
	}
	return out, ""
}
