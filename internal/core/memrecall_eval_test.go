package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// TestRecallEval prints what recall would add to real messages, to judge by reading: set
// SB_RECALL_CORPUS to a memory folder and SB_RECALL_MSGS to a JSON list of {"text": ...}.
// (Not run otherwise.)
func TestRecallEval(t *testing.T) {
	dir, msgs := os.Getenv("SB_RECALL_CORPUS"), os.Getenv("SB_RECALL_MSGS")
	if dir == "" || msgs == "" {
		t.Skip("SB_RECALL_CORPUS and SB_RECALL_MSGS not set")
	}
	var chunks []store.MemoryChunk
	id := int64(0)
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".md") {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		b, _ := os.ReadFile(p)
		for _, c := range chunkMarkdown(rel, string(b)) {
			id++
			c.ID = id
			chunks = append(chunks, c)
		}
		return nil
	})
	x := buildRecallIndex(chunks)
	var list []struct {
		Text string `json:"text"`
	}
	b, err := os.ReadFile(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	with, total := 0, 0
	cut := 0
	_, _ = fmt.Sscan(os.Getenv("SB_RECALL_QBYTES"), &cut)
	for _, m := range list {
		if cut > 0 && len(m.Text) > cut {
			m.Text = m.Text[:cut]
		}
		hits := x.match(m.Text, nil, func(c store.MemoryChunk) bool { return !recallable(c) })
		if len(hits) > recallMax {
			hits = hits[:recallMax]
		}
		total++
		if len(hits) == 0 {
			continue
		}
		with++
		fmt.Printf("\n=== %s\n", oneLine(m.Text, 300))
		for _, h := range hits {
			fmt.Printf("  %.1f %v [%s:%d] %s\n", h.score, h.shared, h.Path, h.Line, oneLine(h.Body, 160))
		}
	}
	fmt.Printf("\n%d of %d messages recalled something (%d passages)\n", with, total, len(chunks))
}
