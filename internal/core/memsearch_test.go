package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestChunkMarkdown(t *testing.T) {
	md := "# Project memory\n\nIntro line.\n\n## Testing\n\nWe use table-driven tests.\n\n### Go\n\nRun go test ./...\n\n## Deploy\n\n" +
		strings.Repeat("A long paragraph about deploying. ", 40) + "\n\nSecond paragraph.\n"
	cs := chunkMarkdown("MEMORY.md", md)
	got := map[string]store.MemoryChunk{}
	for _, c := range cs {
		got[c.Heading+"|"+c.Body[:min(10, len(c.Body))]] = c
	}
	if c, ok := got["Project memory › Testing › Go|Run go tes"]; !ok || c.Line != 11 {
		t.Errorf("nested heading chunk missing or wrong line: %+v", cs)
	}
	deploy := 0
	for _, c := range cs {
		if c.Heading == "Project memory › Deploy" {
			deploy++
		}
	}
	if deploy != 2 {
		t.Errorf("long section not split at its paragraph break: %d chunks", deploy)
	}
	if again := chunkMarkdown("MEMORY.md", md); again[0].Hash != cs[0].Hash {
		t.Error("hashes not stable")
	}
	// a "# comment" in a code block is not a heading; a huge list is split anyway
	code := chunkMarkdown("n.md", "# Setup\n\n```bash\n# install deps\nnpm ci\n```\n")
	if len(code) != 1 || code[0].Heading != "Setup" {
		t.Errorf("code fence: %+v", code)
	}
	big := chunkMarkdown("n.md", strings.Repeat("- item\n", 5000))
	for _, c := range big {
		if len(c.Body) > 3*maxChunk {
			t.Fatalf("chunk of %d bytes", len(c.Body))
		}
	}
	if skipped := chunkMarkdown("n.md", "### Deep\n\ntext\n"); skipped[0].Heading != "Deep" {
		t.Errorf("missing levels: %q", skipped[0].Heading)
	}
}

func TestFTSQueryIsSafe(t *testing.T) {
	if q := ftsQuery(`tests" OR body:* NEAR(x) -y tests`); q != `"tests" OR "or" OR "body" OR "near"*` {
		t.Errorf("got %s", q)
	}
	if q := ftsQuery(strings.Repeat("word ", 5000) + strings.Repeat("x", 100)); q != `"word"*` {
		t.Errorf("long query: %.80s", q)
	}
	var many []string
	for i := 0; i < 100; i++ {
		many = append(many, fmt.Sprintf("w%d", i))
	}
	if n := strings.Count(ftsQuery(strings.Join(many, " ")), `"`); n != 2*maxQueryTerms {
		t.Errorf("terms not capped: %d quotes", n)
	}
	if ftsQuery("?! a") != "" {
		t.Error("nothing searchable should give no query")
	}
}

func TestMemorySearchHybrid(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	_ = e.MemoryWrite(p.ID, "", "notes/testing.md", "# Testing\n\nWe always write table-driven tests in Go.\n", "")
	_ = e.MemoryWrite(p.ID, "", "notes/deploy.md", "# Deploy\n\nShip it with docker compose on the always-on box.\n", "")
	ctx := context.Background()

	// keyword search, stemmed: "tested" finds "tests"
	hits, err := e.MemorySearch(ctx, p.ID, "how is code tested", 5)
	if err != nil || len(hits) == 0 || hits[0].Path != "notes/testing.md" {
		t.Fatalf("keyword: %+v %v", hits, err)
	}

	// an embedding model that knows "release" is about deploying, a word the notes don't use
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var data []map[string]any
		for i, in := range req.Input {
			v := []float32{0, 1}
			if strings.Contains(in, "docker") || strings.Contains(in, "release") {
				v = []float32{1, 0}
			}
			data = append(data, map[string]any{"index": i, "embedding": v})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()
	pv, _ := e.st.CreateProvider("emb", KindCompatible, srv.URL+"/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"emb-1"}, nil)
	if err := e.SetEmbeddingModel(ctx, pv.ID+"/emb-1"); err != nil {
		t.Fatal(err)
	}
	var st MemorySearchStatus // the worker embeds in the background
	for i := 0; i < 200; i++ {
		if st, _ = e.MemorySearchStatus(); st.Embedded == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st.Chunks != 2 || st.Embedded != 2 { // the two notes (a new MEMORY.md has only headings)
		t.Fatalf("status %+v", st)
	}
	hits, err = e.MemorySearch(ctx, p.ID, "how do we release", 5)
	if err != nil || len(hits) == 0 || hits[0].Path != "notes/deploy.md" {
		t.Fatalf("meaning: %+v %v", hits, err)
	}

	// the embedding server goes away: keyword search still answers
	srv.Close()
	if hits, _ := e.MemorySearch(ctx, p.ID, "table-driven", 5); len(hits) == 0 || hits[0].Path != "notes/testing.md" {
		t.Errorf("fallback: %+v", hits)
	}

	// deleting a note removes it from the index
	if err := e.MemoryDelete(p.ID, "notes/deploy.md"); err != nil {
		t.Fatal(err)
	}
	if hits, _ := e.MemorySearch(ctx, p.ID, "docker compose", 5); len(hits) != 0 {
		t.Errorf("deleted note still found: %+v", hits)
	}
}

func TestFuse(t *testing.T) {
	// an item both rankings like beats one that only tops a single ranking
	if got := fuse([][]int64{{1, 2, 3}, {3, 4, 1}}, 2); got[0] != 1 && got[0] != 3 {
		t.Errorf("got %v", got)
	}
	if got := fuse([][]int64{{5, 6}, {7, 6}}, 1); got[0] != 6 {
		t.Errorf("got %v", got)
	}
}
