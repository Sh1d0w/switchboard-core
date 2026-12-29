package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Memory search is hybrid: BM25 over the memory's chunks (SQLite FTS5, always on) and, when
// an embedding model is set (Settings > Models > Memory search; any OpenAI-compatible
// /embeddings endpoint), cosine similarity over their vectors. The two rankings are merged
// with Reciprocal Rank Fusion. Without a model, or when it can't be reached, search is BM25
// alone.

const (
	embeddingModelKey = "memory_embedding_model"
	maxQueryTerms     = 32  // words of a query used for the keyword search
	minSimilarity     = 0.3 // vector hits below this cosine are noise
)

// ---------- chunking and indexing ----------

const maxChunk = 1200

// chunkMarkdown splits a memory file into heading-sized chunks: a heading starts a new one,
// and long sections split at paragraph breaks. Each chunk keeps its heading path.
func chunkMarkdown(path, text string) []store.MemoryChunk {
	var out []store.MemoryChunk
	var headings []string
	var body []string
	start := 0
	heading := func() string {
		var parts []string
		for _, h := range headings {
			if h != "" {
				parts = append(parts, h)
			}
		}
		return strings.Join(parts, " › ")
	}
	flush := func() {
		b := strings.TrimSpace(strings.Join(body, "\n"))
		if b != "" {
			h := heading()
			sum := sha256.Sum256([]byte(path + "\x00" + h + "\x00" + b))
			out = append(out, store.MemoryChunk{Path: path, Line: start, Heading: h, Body: b, Hash: hex.EncodeToString(sum[:16])})
		}
		body = body[:0]
	}
	// MEMORY.md, RULES.md and the archive hold an entry a line: each is a passage of its own
	// (in a block of several, the one a question is about drowns in the others)
	perLine := lineEntries(path)
	size, fenced := 0, false
	for i, line := range strings.Split(text, "\n") {
		if t := strings.TrimSpace(line); strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced // "# …" inside a code block is a comment, not a heading
		}
		if level := headingLevel(line); level > 0 && !fenced {
			flush()
			if level <= len(headings) {
				headings = headings[:level-1]
			}
			for len(headings) < level-1 {
				headings = append(headings, "")
			}
			headings = append(headings, strings.TrimSpace(strings.TrimLeft(line, "#")))
			size = 0
			continue
		}
		blank := strings.TrimSpace(line) == ""
		// split long sections at a paragraph break, and anything far too long (one huge
		// list) at a line, so every chunk fits an embedding model
		if (blank && size > maxChunk) || (size > 2*maxChunk && !fenced) {
			flush()
			size = 0
			if blank {
				continue
			}
		}
		if len(body) == 0 {
			if blank {
				continue // a chunk starts at its first text
			}
			start = i + 1
		}
		body = append(body, line)
		size += len(line) + 1
		if perLine && !fenced && !blank {
			flush()
			size = 0
		}
	}
	flush()
	return out
}

func headingLevel(line string) int {
	n := 0
	for n < len(line) && n < 6 && line[n] == '#' {
		n++
	}
	if n > 0 && n < len(line) && line[n] == ' ' {
		return n
	}
	return 0
}

// indexMemoryFile re-indexes one file after a write or delete, then embeds new chunks.
func (e *Engine) indexMemoryFile(projectID, rel string) {
	b, err := os.ReadFile(filepath.Join(e.memoryDir(projectID), rel))
	var chunks []store.MemoryChunk
	if err == nil {
		chunks = chunkMarkdown(rel, string(b))
	}
	if err := e.st.ReplaceMemoryChunks(projectID, rel, chunks); err != nil {
		log.Printf("memory index %s/%s: %v", projectID, rel, err)
	}
	e.recallChanged(projectID)
	e.kickEmbedding()
}

// ensureMemoryIndex builds a project's index from its files once per process (files may
// have changed while the daemon was off).
func (e *Engine) ensureMemoryIndex(projectID string) error {
	if _, ok := e.memIndexed.Load(projectID); ok {
		return nil
	}
	l := e.lock("memory:" + projectID)
	l.Lock()
	defer l.Unlock()
	if _, ok := e.memIndexed.Load(projectID); ok {
		return nil
	}
	files, err := e.MemoryList(projectID)
	if err != nil {
		return err
	}
	var all []store.MemoryChunk
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(e.memoryDir(projectID), f))
		if err == nil {
			all = append(all, chunkMarkdown(f, string(b))...)
		}
	}
	if err := e.st.ReplaceMemoryChunks(projectID, "", all); err != nil {
		return err
	}
	e.memIndexed.Store(projectID, true)
	e.recallChanged(projectID)
	e.kickEmbedding()
	return nil
}

// ---------- search ----------

type MemoryHit struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Heading string `json:"heading"`
	Text    string `json:"text"`
}

// MemorySearch finds the memory chunks that best answer q.
func (e *Engine) MemorySearch(ctx context.Context, projectID, q string, limit int) ([]MemoryHit, error) {
	out := []MemoryHit{}
	if strings.TrimSpace(q) == "" {
		return out, nil
	}
	if err := e.ensureMemoryIndex(projectID); err != nil {
		return nil, err
	}
	const pool = 40
	var ranked [][]int64
	if match := ftsQuery(q); match != "" {
		hits, err := e.st.SearchMemoryText(ctx, projectID, match, pool)
		if err != nil {
			return nil, err
		}
		ids := make([]int64, len(hits))
		for i, h := range hits {
			ids[i] = h.ID
		}
		ranked = append(ranked, ids)
	}
	if ids := e.vectorSearch(ctx, projectID, q, pool); len(ids) > 0 {
		ranked = append(ranked, ids)
	}
	ids := fuse(ranked, limit)
	chunks, err := e.st.MemoryChunksByID(projectID, ids)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if c, ok := chunks[id]; ok { // gone if the file was re-indexed meanwhile
			out = append(out, MemoryHit{Path: c.Path, Line: c.Line, Heading: c.Heading, Text: clip(c.Body, 3*maxChunk)})
		}
	}
	return out, nil
}

// ftsQuery turns free text into an FTS5 query: distinct words (at most maxQueryTerms),
// quoted so no FTS syntax comes from the caller, any of them; the last word also matches as
// a prefix (it may be half typed). Stemming covers other word forms.
func ftsQuery(q string) string {
	var terms []string
	seen := map[string]bool{}
	for _, w := range splitWords(q) {
		if len([]rune(w)) < 2 || seen[w] || len(w) > 64 {
			continue
		}
		seen[w] = true
		terms = append(terms, `"`+w+`"`)
		if len(terms) == maxQueryTerms {
			break
		}
	}
	if len(terms) > 0 {
		terms[len(terms)-1] += "*"
	}
	return strings.Join(terms, " OR ")
}

// splitWords is how memory text splits into words (lower case; letters, digits and _),
// for the keyword search and the duplicate check (memdedup.go).
func splitWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' })
}

// fuse merges rankings with Reciprocal Rank Fusion (k = 60).
func fuse(rankings [][]int64, limit int) []int64 {
	score := map[int64]float64{}
	for _, r := range rankings {
		for i, id := range r {
			score[id] += 1 / float64(60+i+1)
		}
	}
	ids := make([]int64, 0, len(score))
	for id := range score {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(a, b int) bool {
		if score[ids[a]] != score[ids[b]] {
			return score[ids[a]] > score[ids[b]]
		}
		return ids[a] < ids[b]
	})
	if len(ids) > limit {
		ids = ids[:limit]
	}
	return ids
}

// ---------- embeddings ----------

// embeddingModel is the model memory is embedded with, if one is set and still exists.
func (e *Engine) embeddingModel() (*store.Model, *store.Provider) {
	id := e.st.Setting(embeddingModelKey)
	if id == "" {
		return nil, nil
	}
	m, err := e.st.Model(id)
	if err != nil {
		return nil, nil
	}
	pv, err := e.st.Provider(m.ProviderID)
	if err != nil {
		return nil, nil
	}
	return m, pv
}

// memoryEmbedded: memory search has an embedding model.
func (e *Engine) memoryEmbedded() bool {
	m, _ := e.embeddingModel()
	return m != nil
}

// vectorScores are the similarities to q of a project's chunks that come close enough to
// count (minSimilarity), by chunk id (nil without a model, or when it can't be reached).
func (e *Engine) vectorScores(ctx context.Context, projectID, q string) map[int64]float64 {
	m, pv := e.embeddingModel()
	if m == nil {
		return nil
	}
	vecs, err := e.st.MemoryVectors(projectID, m.ID)
	if err != nil || len(vecs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	qv, err := embedTexts(ctx, pv, m.Name, []string{queryText(m.Name, q)})
	if err != nil || len(qv) != 1 {
		return nil
	}
	out := map[int64]float64{}
	for id, v := range vecs {
		if len(v) == len(qv[0]) {
			if sc := dot(v, qv[0]); sc >= minSimilarity {
				out[id] = sc
			}
		}
	}
	return out
}

// vectorSearch ranks a project's chunks by similarity to q (nil without a model).
func (e *Engine) vectorSearch(ctx context.Context, projectID, q string, limit int) []int64 {
	m, pv := e.embeddingModel()
	if m == nil {
		return nil
	}
	vecs, err := e.st.MemoryVectors(projectID, m.ID)
	if err != nil || len(vecs) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	qv, err := embedTexts(ctx, pv, m.Name, []string{queryText(m.Name, q)})
	if err != nil || len(qv) != 1 {
		return nil // keyword results still come back
	}
	type scored struct {
		id    int64
		score float64
	}
	var all []scored
	for id, v := range vecs {
		if len(v) != len(qv[0]) { // the model now makes vectors of another size: start over
			_ = e.st.DropMemoryVectors(m.ID, "")
			e.kickEmbedding()
			return nil
		}
		if sc := dot(v, qv[0]); sc >= minSimilarity {
			all = append(all, scored{id, sc})
		}
	}
	sort.Slice(all, func(a, b int) bool { return all[a].score > all[b].score })
	var ids []int64
	for i := 0; i < len(all) && i < limit; i++ {
		ids = append(ids, all[i].id)
	}
	return ids
}

// Some embedding models are trained with a prefix telling queries and documents apart.
func queryText(model, q string) string {
	switch m := strings.ToLower(model); {
	case strings.Contains(m, "qwen3-embedding"):
		return "Instruct: Given a question, retrieve project notes that answer it\nQuery: " + q
	case strings.Contains(m, "nomic-embed"):
		return "search_query: " + q
	case strings.Contains(m, "embeddinggemma"):
		return "task: search result | query: " + q
	}
	return q
}

func documentText(model string, c store.MemoryChunk) string {
	text := clip(c.Body, 8000) // what an embedding model reads (a long code block is cut)
	if c.Heading != "" {
		text = c.Heading + "\n" + text
	}
	switch m := strings.ToLower(model); {
	case strings.Contains(m, "nomic-embed"):
		return "search_document: " + text
	case strings.Contains(m, "embeddinggemma"):
		return "title: " + strings.TrimSuffix(c.Path, ".md") + " | text: " + text
	}
	return text
}

// kickEmbedding wakes the embedding worker (started on first use).
func (e *Engine) kickEmbedding() {
	e.embedOnce.Do(func() {
		e.embedKick = make(chan struct{}, 1)
		e.goBG(e.embedWorker)
	})
	select {
	case e.embedKick <- struct{}{}:
	default: // a pass is already due
	}
}

// embedWorker embeds every chunk the current embedding model hasn't seen, one batch at a
// time, whenever memory changes or the model does. When the provider refuses a batch, the
// chunks are tried one by one and a refused chunk waits longer each time; when the provider
// is unreachable or failing, the pass stops and is tried again later (2 minutes, doubling).
func (e *Engine) embedWorker() {
	retry := time.NewTimer(time.Hour)
	retry.Stop()
	refused := map[string]refusal{} // model + chunk hash -> when to try again
	outage := 2 * time.Minute
	for {
		select {
		case <-e.embedKick:
		case <-retry.C:
		case <-e.bgCtx.Done(): // closed
			return
		}
		failed := false
		for e.bgCtx.Err() == nil {
			m, pv := e.embeddingModel() // re-read: the model may change mid-pass
			if m == nil {
				break
			}
			chunks, err := e.st.ChunksWithoutVector(m.ID, 512)
			if err != nil {
				failed = true
				break
			}
			var todo []store.MemoryChunk
			for _, c := range chunks {
				if r, ok := refused[m.ID+c.Hash]; !ok || time.Now().After(r.until) {
					todo = append(todo, c)
				}
				if len(todo) == 32 {
					break
				}
			}
			if len(todo) == 0 {
				break
			}
			if err := e.embedBatch(m, pv, todo, refused); err != nil {
				log.Printf("memory embeddings with %s: %v (trying again in %s)", m.ID, err, outage)
				failed = true
				break
			}
		}
		if failed {
			retry.Reset(outage)
			outage = min(2*outage, 30*time.Minute)
		} else {
			outage = 2 * time.Minute
		}
	}
}

type refusal struct {
	until time.Time
	wait  time.Duration
}

var httpStatus = lazyRegexp(`HTTP (\d{3})`)

// refusedInput tells an error about the input (worth trying chunks singly) from an outage.
func refusedInput(err error) bool {
	m := httpStatus.FindStringSubmatch(err.Error())
	return m != nil && (m[1] == "400" || m[1] == "413" || m[1] == "422")
}

// embedBatch embeds chunks, one by one when the provider refuses the batch. Refused chunks
// are noted with a growing wait; an outage is returned.
func (e *Engine) embedBatch(m *store.Model, pv *store.Provider, chunks []store.MemoryChunk, refused map[string]refusal) error {
	embed := func(cs []store.MemoryChunk) error {
		texts := make([]string, len(cs))
		for i, c := range cs {
			texts[i] = documentText(m.Name, c)
		}
		ctx, cancel := context.WithTimeout(e.bgCtx, 2*time.Minute)
		defer cancel()
		vecs, err := embedTexts(ctx, pv, m.Name, texts)
		if err != nil {
			return err
		}
		for i, c := range cs {
			if err := e.st.PutMemoryVector(c.Hash, m.ID, vecs[i]); err != nil {
				return err
			}
		}
		return nil
	}
	err := embed(chunks)
	if err == nil || !refusedInput(err) {
		return err
	}
	for _, c := range chunks {
		err := embed([]store.MemoryChunk{c})
		if err == nil {
			continue
		}
		if !refusedInput(err) {
			return err
		}
		r := refused[m.ID+c.Hash]
		r.wait = min(max(2*r.wait, 10*time.Minute), 24*time.Hour)
		r.until = time.Now().Add(r.wait)
		refused[m.ID+c.Hash] = r
		log.Printf("memory embeddings with %s: %s:%d refused: %v", m.ID, c.Path, c.Line, err)
	}
	return nil
}

// embedTexts asks a provider for normalised embedding vectors.
func embedTexts(ctx context.Context, pv *store.Provider, model string, texts []string) ([][]float32, error) {
	if err := ownCallsRefused(pv.Kind); err != nil {
		return nil, err
	}
	if pv.Kind == KindAnthropic || pv.Kind == KindGoogle {
		return nil, fmt.Errorf("memory embeddings use an OpenAI-compatible /embeddings endpoint")
	}
	b, err := providerRequest(ctx, pv, "POST", "/embeddings", map[string]any{"model": model, "input": texts})
	if err != nil {
		return nil, err
	}
	var r struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	if len(r.Data) != len(texts) {
		return nil, fmt.Errorf("asked for %d embeddings, got %d", len(texts), len(r.Data))
	}
	out := make([][]float32, len(texts))
	for _, d := range r.Data {
		if d.Index < 0 || d.Index >= len(out) {
			return nil, fmt.Errorf("embedding index out of range")
		}
		out[d.Index] = d.Embedding
	}
	for i := range out {
		if len(out[i]) == 0 {
			return nil, fmt.Errorf("empty embedding")
		}
		normalise(out[i])
	}
	return out, nil
}

func normalise(v []float32) {
	var n float64
	for _, x := range v {
		n += float64(x) * float64(x)
	}
	if n = math.Sqrt(n); n > 0 {
		for i := range v {
			v[i] = float32(float64(v[i]) / n)
		}
	}
}

func dot(a, b []float32) float64 {
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

// ---------- settings ----------

type MemorySearchStatus struct {
	EmbeddingModel string `json:"embedding_model"`
	Chunks         int    `json:"chunks"`
	Embedded       int    `json:"embedded"`
}

func (e *Engine) MemorySearchStatus() (MemorySearchStatus, error) {
	st := MemorySearchStatus{EmbeddingModel: e.st.Setting(embeddingModelKey)}
	var err error
	st.Chunks, st.Embedded, err = e.st.MemoryIndexCounts(st.EmbeddingModel)
	return st, err
}

// SetEmbeddingModel picks the model memory is embedded with ("" for keyword search only),
// checks it answers, and embeds every project's memory in the background.
func (e *Engine) SetEmbeddingModel(ctx context.Context, modelID string) error {
	if modelID != "" {
		m, err := e.st.Model(modelID)
		if err != nil {
			return err
		}
		pv, err := e.st.Provider(m.ProviderID)
		if err != nil {
			return err
		}
		if _, err := embedTexts(ctx, pv, m.Name, []string{"test"}); err != nil {
			return fmt.Errorf("%s can't make embeddings: %v", m.Name, err)
		}
	}
	if err := e.st.SetSetting(embeddingModelKey, modelID); err != nil {
		return err
	}
	_ = e.st.DropMemoryVectors("", modelID) // other models' vectors are of no use now
	if modelID != "" {
		ps, _ := e.st.Projects()
		for _, p := range ps {
			_ = e.ensureMemoryIndex(p.ID)
		}
		e.kickEmbedding()
	}
	return nil
}
