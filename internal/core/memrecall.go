package core

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Recall: the memory a message is about comes with it, so no agent has to think of
// searching, and none carries all of memory in its instructions. When the user writes to a
// chat, Switchboard looks up the passages of facts, notes and
// the work log (never the rules: every agent has those already, nor the archive) that share
// enough of the message's distinctive words, and adds the best few below it, under "From
// project memory". A chat gets each passage once a session (again after a clear or a
// compaction). Nothing comes when nothing matches well enough: a wrong recall costs more
// than none. Agents' tasks get none: they open with the same boilerplate, which matched
// memory at random when measured on real tasks; the coordinator passes on what applies.
//
// Matching is by words weighted by how rare they are in the project's memory (IDF): two or
// more of the message's words, rare enough together, must occur in the passage. With an
// embedding model (Settings → Models → Memory search), a passage close enough in meaning
// counts too.

const (
	recallMax        = 3    // passages at most, per message
	recallBytes      = 1800 // all of them together, at most
	recallPassageMax = 700  // one passage, at most (longer ones are cut, with where to read on)
	recallMinWords   = 2    // distinctive words a passage shares with the message, at least
	recallMinScore   = 12.0 // their weight together (summed IDF, BM25 length-normed), at least
	recallRelative   = 0.75 // and past the first, this share of the best one's, at least
	recallAnchorIDF  = 3.0  // and recallAnchors of them this rare, at least (in a few passages only)
	recallAnchors    = 2
	recallSimilarity = 0.62 // or: this close in meaning (cosine), with an embedding model
	recallQueryBytes = 1500 // what's read of a long message (its start says what it's about; a pasted log after it would match anything)
	recallLongWords  = 30   // distinctive words a message has before the bar rises
	bm25K1, bm25B    = 1.2, 0.75
)

// recallChunk is a passage as recall reads it.
type recallChunk struct {
	store.MemoryChunk
	words map[string]bool
}

// recallIndex is a project's memory as recall scores it: its passages' words and how many
// passages hold each.
type recallIndex struct {
	chunks []recallChunk
	df     map[string]int
	avg    float64 // words in a passage, on average
}

func buildRecallIndex(chunks []store.MemoryChunk) *recallIndex {
	x := &recallIndex{df: map[string]int{}}
	for _, c := range chunks {
		w := recallWords(c.Path + " " + c.Heading + " " + c.Body)
		for k := range w {
			x.df[k]++
		}
		x.chunks = append(x.chunks, recallChunk{c, w})
		x.avg += float64(len(w))
	}
	if len(x.chunks) > 0 {
		x.avg /= float64(len(x.chunks))
	}
	return x
}

// recallWords are the words of text recall compares: stemmed, without common words.
func recallWords(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range splitWords(text) {
		if len(w) < 2 || len(w) > 64 || memStopWords[w] {
			continue
		}
		if s := stem(w); !recallStopWords[s] {
			out[s] = true
		}
	}
	return out
}

// words that say nothing about what a message is about (on top of memStopWords): what's
// asked of an agent (fix, add, check...), and the filler of talk; kept stemmed
var recallStopWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`want need make sure like think please also just let know see look get got go going still
		now then yes ok okay thank thanks one two way thing something anything everything again even really maybe well good
		better new use try don dont didn doesn isn wasn aren can cant won wont should would could seem tell said say ask
		fix add check find issue problem bug change work run test set open close show current start create done ready update
		remove help other same possible not no also there first last next time all some many much more less right wrong
		http https www com github`) {
		recallStopWords[stem(w)] = true
	}
}

// idf is how much a word says about a passage (BM25's).
func (x *recallIndex) idf(w string) float64 {
	n, df := float64(len(x.chunks)), float64(x.df[w])
	return math.Log(1 + (n-df+0.5)/(df+0.5))
}

type recalled struct {
	recallChunk
	score  float64
	shared []string
}

// match scores every passage against the query's words (skip leaves some out) and gives
// those past the bar, best first; similar holds passages' similarity in meaning, when known.
func (x *recallIndex) match(query string, similar map[int64]float64, skip func(store.MemoryChunk) bool) []recalled {
	if len(query) > recallQueryBytes {
		query = query[:recallQueryBytes]
	}
	q := recallWords(query)
	// a long message shares words with anything: the bar rises with its length
	bar := recallMinScore * max(1, math.Sqrt(float64(len(q))/recallLongWords))
	var out []recalled
	for _, c := range x.chunks {
		if skip != nil && skip(c.MemoryChunk) {
			continue
		}
		r := recalled{recallChunk: c}
		anchors := 0
		// BM25's length norm: a long passage shares words with anything by chance
		norm := (bm25K1 + 1) / (1 + bm25K1*(1-bm25B+bm25B*float64(len(c.words))/max(x.avg, 1)))
		for w := range q {
			if c.words[w] {
				idf := x.idf(w)
				r.score += idf * norm
				if idf >= recallAnchorIDF {
					anchors++
				}
				r.shared = append(r.shared, w)
			}
		}
		byWords := len(r.shared) >= recallMinWords && r.score >= bar && anchors >= recallAnchors
		if sim, ok := similar[c.ID]; ok && sim >= recallSimilarity {
			r.score += 10 * sim // (meaning and words together rank first)
			byWords = true
		}
		if byWords {
			sort.Strings(r.shared)
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		if out[a].score != out[b].score {
			return out[a].score > out[b].score
		}
		return out[a].ID < out[b].ID
	})
	for i := 1; i < len(out); i++ {
		if out[i].score < recallRelative*out[0].score {
			out = out[:i]
			break
		}
	}
	return out
}

// recallable: the passages recall offers (the rules are in every agent's instructions, the
// archive holds what's no longer current).
func recallable(c store.MemoryChunk) bool {
	return c.Path != rulesFile && !strings.HasPrefix(c.Path, archiveDir)
}

// recallState: per project, the index (built again after memory changes); per chat, the
// passages it has had.
type recallState struct {
	mu    sync.Mutex
	index map[string]*recallIndex // project id -> its index (nil: build it again)
	given map[string]*recallGiven // chat id -> the passages it has had
}

// recallGiven: the passages a chat's agent has had in its session (a new session, after a
// clear, a refresh or a restart that couldn't resume, has had none).
type recallGiven struct {
	session string
	hashes  map[string]bool
	// the messages last recalled for (their ids) and what came with them: the same messages
	// delivered again (a turn that didn't start) bring the same passages
	lastKey, lastText string
}

func (e *Engine) recallIndexOf(projectID string) (*recallIndex, error) {
	e.recall.mu.Lock()
	x := e.recall.index[projectID]
	e.recall.mu.Unlock()
	if x != nil {
		return x, nil
	}
	if err := e.ensureMemoryIndex(projectID); err != nil {
		return nil, err
	}
	chunks, err := e.st.MemoryChunksOf(projectID)
	if err != nil {
		return nil, err
	}
	x = buildRecallIndex(chunks)
	e.recall.mu.Lock()
	if e.recall.index == nil {
		e.recall.index = map[string]*recallIndex{}
	}
	e.recall.index[projectID] = x
	e.recall.mu.Unlock()
	return x, nil
}

// recallChanged drops a project's recall index: its memory changed.
func (e *Engine) recallChanged(projectID string) {
	e.recall.mu.Lock()
	delete(e.recall.index, projectID)
	e.recall.mu.Unlock()
}

// recallFor is what memory brings to a chat with text (the user's messages, key their ids):
// the passages it hasn't had that bear on it, formatted to follow the message ("" when none).
func (e *Engine) recallFor(t *store.Thread, key, text string) string {
	x, err := e.recallIndexOf(t.ProjectID)
	if err != nil || len(x.chunks) == 0 || strings.TrimSpace(text) == "" {
		return ""
	}
	var similar map[int64]float64
	if e.memoryEmbedded() {
		similar = e.vectorScores(e.bgCtx, t.ProjectID, text)
	}
	e.recall.mu.Lock()
	defer e.recall.mu.Unlock()
	if e.recall.given == nil {
		e.recall.given = map[string]*recallGiven{}
	}
	g := e.recall.given[t.ID]
	if g == nil || (g.session != t.SessionID && g.session != "") {
		g = &recallGiven{hashes: map[string]bool{}}
		e.recall.given[t.ID] = g
	}
	g.session = t.SessionID
	if key != "" && key == g.lastKey {
		return g.lastText
	}
	out := e.recallMatch(x, g.hashes, text, similar)
	g.lastKey, g.lastText = key, out
	return out
}

// recallMatch: the passages of x that bear on text and aren't in had (marked had now),
// formatted ("" when none).
func (e *Engine) recallMatch(x *recallIndex, had map[string]bool, text string, similar map[int64]float64) string {
	hits := x.match(text, similar, func(c store.MemoryChunk) bool { return !recallable(c) || had[c.Hash] })
	var parts []string
	size := 0
	for _, h := range hits {
		if len(parts) == recallMax {
			break
		}
		p := formatRecalled(h.MemoryChunk)
		if size+len(p) > recallBytes && len(parts) > 0 {
			continue
		}
		parts = append(parts, p)
		size += len(p)
		had[h.Hash] = true
	}
	if len(parts) == 0 {
		return ""
	}
	return "\n\n<from-project-memory>\nFrom project memory (Switchboard found these for this message; they may be out of date: " +
		"check what you rely on, and correct memory when it's wrong):\n\n" + strings.Join(parts, "\n\n") + "\n</from-project-memory>"
}

// formatRecalled is one recalled passage: where it is, and its text (cut, with where to read on).
func formatRecalled(c store.MemoryChunk) string {
	where := c.Path
	if c.Line > 0 {
		where = fmt.Sprintf("%s:%d", c.Path, c.Line)
	}
	if c.Heading != "" && !lineEntries(c.Path) {
		where += " › " + c.Heading
	}
	body := strings.TrimSpace(c.Body)
	if len(body) > recallPassageMax {
		cutAt := strings.LastIndexAny(body[:recallPassageMax], " \n")
		if cutAt < recallPassageMax/2 {
			cutAt = recallPassageMax
		}
		body = body[:cutAt] + " … (more: memory_read " + c.Path + ")"
	}
	return "[" + where + "]\n" + body
}

// recallForgetChat drops what a chat has had recalled (it ended, or its context was cleared
// or compacted: what it was given is gone with it, or summarised away).
func (e *Engine) recallForgetChat(threadID string) {
	e.recall.mu.Lock()
	delete(e.recall.given, threadID)
	e.recall.mu.Unlock()
}
