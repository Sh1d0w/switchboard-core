package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

// The video review notes' shared fixture (docs/site/reference/fixtures/video-notes.*): the
// notes file and the message both apps must write, byte for byte. The client contract quotes
// both, so the page and the fixture can't drift apart: each is on the page whole, in its own
// fenced block, and neither file ends in a newline (the apps write none). The apps keep copies
// in their own tests (Sh1d0w/switchboard:tests/video-notes/, switchboard-android
// core/src/test/resources/video-notes/): a change here is copied there by hand, and their
// tests fail until it is.
func TestContractQuotesTheVideoNotesFixture(t *testing.T) {
	page, err := os.ReadFile("../../docs/site/reference/client-contract.md")
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) []byte {
		b, err := os.ReadFile("../../docs/site/reference/fixtures/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) == 0 || b[len(b)-1] == '\n' || bytes.ContainsRune(b, '\r') {
			t.Fatalf("%s: empty, ends in a newline or has a carriage return (the apps write none)", name)
		}
		return b
	}
	file, text := read("video-notes.sbnotes.json"), read("video-notes.txt")
	for _, q := range []struct {
		name, fence string
		b           []byte
	}{{"video-notes.sbnotes.json", "json", file}, {"video-notes.txt", "text", text}} {
		block := "```" + q.fence + "\n" + string(q.b) + "\n```\n"
		if n := bytes.Count(page, []byte(block)); n != 1 {
			t.Errorf("client-contract.md quotes %s %d times as a ```%s block, byte for byte: want 1", q.name, n, q.fence)
		}
	}
	// the two halves are of one review: the format the page describes, as many notes as the
	// message counts, the file's name as the message gives it
	var f struct {
		Sbnotes  int    `json:"sbnotes"`
		Artifact string `json:"artifact"`
		Version  int    `json:"version"`
		Title    string `json:"title"`
		Notes    []struct {
			N    int     `json:"n"`
			Mark *string `json:"mark"`
		} `json:"notes"`
	}
	if err := json.Unmarshal(file, &f); err != nil {
		t.Fatalf("video-notes.sbnotes.json: %v", err)
	}
	if f.Sbnotes != 2 || len(f.Notes) == 0 {
		t.Fatalf("the fixture is format %d with %d notes: want format 2", f.Sbnotes, len(f.Notes))
	}
	for i, n := range f.Notes {
		if n.N != i+1 || (n.Mark != nil && *n.Mark != "point" && *n.Mark != "area") {
			t.Errorf("note %d: n %d, mark %v", i+1, n.N, n.Mark)
		}
	}
	head := fmt.Sprintf("Review of [%s](artifact:%s) v%d: %d changes\n\n1. ", f.Title, f.Artifact, f.Version, len(f.Notes))
	if !bytes.HasPrefix(text, []byte(head)) {
		t.Errorf("the message doesn't start %q", head)
	}
	if !bytes.Contains(page, []byte("`sbnotes` 2")) {
		t.Error("client-contract.md doesn't name the format (`sbnotes` 2)")
	}
}
