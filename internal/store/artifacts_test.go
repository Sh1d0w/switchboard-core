package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func mkArtifact(t *testing.T, s *Store, project, thread, kind, title, content string) *Artifact {
	t.Helper()
	a := &Artifact{ProjectID: project, ThreadID: thread, Kind: kind, Title: title, Content: content, Author: thread}
	if err := s.CreateArtifact(a); err != nil {
		t.Fatal(err)
	}
	return a
}

func titles(as []Artifact) string {
	var out []string
	for _, a := range as {
		out = append(out, a.Title)
	}
	return strings.Join(out, ",")
}

func TestArtifactSearchMatchesTitleAndContentInAnyCase(t *testing.T) {
	s := openTest(t)
	for i, a := range []*Artifact{
		mkArtifact(t, s, "p1", "c1", "plan", "Auth plan", "# Rollout\nWe add rate limiting to the API."),
		mkArtifact(t, s, "p1", "c1", "markdown", "Notes", "Über die ÄPFEL: the Gateway sends retries."),
		mkArtifact(t, s, "p1", "c2", "mermaid", "Flow", "graph TD\n  A-->B"),
	} {
		s.db.Exec(`UPDATE artifacts SET updated=? WHERE id=?`, 1000*(i+1), a.ID)
	}
	mkArtifact(t, s, "p2", "c9", "plan", "Auth plan elsewhere", "rate limiting") // another project

	for q, want := range map[string]string{
		"auth":            "Auth plan",
		"RATE limiting":   "Auth plan", // content, any case, all words
		"auth gateway":    "",          // every word must appear
		"äpfel":           "Notes",     // non-ASCII case folding
		"gateway RETRIES": "Notes",     // words anywhere in the content
		"":                "Flow,Notes,Auth plan",
	} {
		got, total, err := s.ListArtifacts("p1", ArtifactFilter{Query: q})
		if err != nil {
			t.Fatal(err)
		}
		if titles(got) != want || total != len(got) {
			t.Errorf("q=%q: %q (total %d), want %q", q, titles(got), total, want)
		}
	}
	got, _, _ := s.ListArtifacts("p1", ArtifactFilter{Query: "limiting"})
	if len(got) != 1 || !strings.Contains(got[0].Snippet, "rate limiting to the API") {
		t.Errorf("snippet around the match: %+v", got)
	}
	if got[0].Content != "" {
		t.Error("lists carry no content")
	}
	got, _, _ = s.ListArtifacts("p1", ArtifactFilter{Query: "auth"}) // a title match: the first line of prose
	if got[0].Snippet != "We add rate limiting to the API." {
		t.Errorf("first-line snippet = %q", got[0].Snippet)
	}
}

func TestArtifactSnippets(t *testing.T) {
	for _, c := range []struct{ content, kind, want string }{
		{"# Title\n\n## Sub\nThe first real line.\nMore.", "markdown", "The first real line."},
		{"# Only a heading", "plan", "Only a heading"},
		{"<!doctype html><html><head><title>T</title><style>p{}</style></head><body><h1>Load</h1><p>x</p></body></html>", "html", "Load"},
		{"```go\npackage main\n```", "markdown", "package main"},
		{"# comment in a script\necho hi", "code", "comment in a script"},
	} {
		if got := firstLine(c.content, c.kind); got != c.want {
			t.Errorf("firstLine(%q) = %q, want %q", c.content, got, c.want)
		}
	}
	snip, ok := matchArtifact("t", "# Heading\n## Limits\nwe LIMIT requests", "markdown", []string{"limit"})
	if !ok || strings.Contains(snip, "#") || !strings.Contains(snip, "Limits we LIMIT requests") {
		t.Errorf("match snippet = %q", snip)
	}
}

func TestArtifactListFiltersSortsAndPages(t *testing.T) {
	s := openTest(t)
	a := mkArtifact(t, s, "p", "c1", "plan", "b plan", "short")
	b := mkArtifact(t, s, "p", "c2", "markdown", "A doc", strings.Repeat("x", 500))
	c := mkArtifact(t, s, "p", "c1", "code", "c code", "mid size text")
	// spread the times
	for i, x := range []*Artifact{a, b, c} {
		s.db.Exec(`UPDATE artifacts SET created=?, updated=? WHERE id=?`, 1000*(i+1), 1000*(3-i), x.ID)
	}
	if _, err := s.UpdateArtifact(a.ID, 1, "short v2", "user", ""); err != nil {
		t.Fatal(err)
	}
	s.db.Exec(`UPDATE artifacts SET updated=3500 WHERE id=?`, a.ID)

	check := func(f ArtifactFilter, want string, wantTotal int) {
		t.Helper()
		got, total, err := s.ListArtifacts("p", f)
		if err != nil {
			t.Fatal(err)
		}
		if titles(got) != want || total != wantTotal {
			t.Errorf("%+v: %q (total %d), want %q (%d)", f, titles(got), total, want, wantTotal)
		}
	}
	check(ArtifactFilter{}, "b plan,A doc,c code", 3)
	check(ArtifactFilter{Sort: "created"}, "c code,A doc,b plan", 3)
	check(ArtifactFilter{Sort: "title"}, "A doc,b plan,c code", 3) // case-insensitive, ascending
	check(ArtifactFilter{Sort: "title", Order: "desc"}, "c code,b plan,A doc", 3)
	check(ArtifactFilter{Sort: "size"}, "A doc,c code,b plan", 3)
	check(ArtifactFilter{Kinds: []string{"plan", "code"}}, "b plan,c code", 2)
	check(ArtifactFilter{ThreadID: "c2"}, "A doc", 1)
	check(ArtifactFilter{UpdatedBefore: 2500}, "A doc,c code", 2)
	check(ArtifactFilter{UpdatedAfter: 1500}, "b plan,A doc", 2)
	check(ArtifactFilter{Limit: 2}, "b plan,A doc", 3)
	check(ArtifactFilter{Limit: 2, Offset: 2}, "c code", 3)
	check(ArtifactFilter{Offset: 9}, "", 3)
	if _, _, err := s.ListArtifacts("p", ArtifactFilter{Sort: "bogus"}); err == nil {
		t.Error("unknown sort accepted")
	}

	got, _, _ := s.ListArtifacts("p", ArtifactFilter{ThreadID: "c1", Kinds: []string{"plan"}})
	if g := got[0]; g.Versions != 2 || g.Size != int64(len("short v2")) || g.Author != "user" || g.ThreadID != "c1" || g.Snippet != "short v2" {
		t.Errorf("row details: %+v", g)
	}
}

func TestDeleteArtifactsIsScopedAndAllOrNothing(t *testing.T) {
	s := openTest(t)
	a := mkArtifact(t, s, "p1", "c1", "plan", "mine", "v1")
	s.UpdateArtifact(a.ID, 1, "v2", "user", "")
	other := mkArtifact(t, s, "p2", "c2", "plan", "theirs", "x")

	// another project's id (alone or mixed in) deletes nothing
	for _, ids := range [][]string{{other.ID}, {a.ID, other.ID}, {a.ID, "ar_missing"}} {
		if _, _, err := s.DeleteArtifacts("p1", ids); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%v: err %v, want not found", ids, err)
		}
	}
	if _, err := s.Artifact(a.ID, 0); err != nil {
		t.Fatal("a failed batch deleted something")
	}
	if _, err := s.Artifact(other.ID, 0); err != nil {
		t.Fatal("another project's artifact was deleted")
	}
	deleted, _, err := s.DeleteArtifacts("p1", []string{a.ID, a.ID})
	if err != nil || len(deleted) != 1 || deleted[0].Title != "mine" {
		t.Fatalf("delete: %v %+v", err, deleted)
	}
	if _, err := s.Artifact(a.ID, 0); !errors.Is(err, ErrNotFound) {
		t.Error("still there")
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM artifact_versions WHERE artifact_id=?`, a.ID).Scan(&n)
	if n != 0 {
		t.Errorf("%d versions left", n)
	}
}

func TestDeleteArtifactsReturnsOnlyBlobsNothingElseUses(t *testing.T) {
	s := openTest(t)
	sha := func(c string) string { return strings.Repeat(c, 64) }
	only, shared, inChat, uploaded := sha("a"), sha("b"), sha("c"), sha("d")
	for _, x := range []string{only, shared, inChat, uploaded} {
		if err := s.PutBlob(&Blob{SHA: x, Mime: "image/png", Size: 1, Name: "x.png", ProjectID: "p"}); err != nil {
			t.Fatal(err)
		}
	}
	doomed := mkArtifact(t, s, "p", "c", "markdown", "doomed", "![a](blob:"+only+")")
	s.UpdateArtifact(doomed.ID, 1, "![b](blob:"+shared+") ![c](blob:"+inChat+") ![d](blob:"+uploaded+")", "user", "")
	if err := s.PutUpload("c", uploaded, "d.png"); err != nil { // waiting in the composer, not sent yet
		t.Fatal(err)
	}
	mkArtifact(t, s, "p", "c", "markdown", "keeper", "uses "+shared)
	if err := s.AppendEvent(&Event{ProjectID: "p", ThreadID: "c", Type: "media", Payload: []byte(`{"sha":"` + inChat + `"}`)}); err != nil {
		t.Fatal(err)
	}
	_, orphans, err := s.DeleteArtifacts("p", []string{doomed.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(orphans) != 1 || orphans[0] != only {
		t.Fatalf("orphans = %v, want only the blob nothing else uses", orphans)
	}
	if _, err := s.Blob(only); err == nil {
		t.Error("orphan blob row kept")
	}
	for _, x := range []string{shared, inChat, uploaded} {
		if _, err := s.Blob(x); err != nil {
			t.Errorf("blob %s… still used was removed", x[:4])
		}
	}
}

func TestArtifactSizeIsCapped(t *testing.T) {
	s := openTest(t)
	big := strings.Repeat("x", MaxArtifactSize+1)
	if err := s.CreateArtifact(&Artifact{ProjectID: "p", ThreadID: "c", Kind: "markdown", Title: "big", Content: big}); err == nil {
		t.Error("created an artifact over the cap")
	}
	a := mkArtifact(t, s, "p", "c", "markdown", "small", "x")
	if _, err := s.UpdateArtifact(a.ID, 1, big, "user", ""); err == nil {
		t.Error("updated an artifact over the cap")
	}
	// a search reads only the start of a large one
	far := strings.Repeat("y", maxScan) + " needle"
	mkArtifact(t, s, "p", "c", "markdown", "large", far)
	if got, _, _ := s.ListArtifacts("p", ArtifactFilter{Query: "needle"}); len(got) != 0 {
		t.Error("search read past the scan cap")
	}
}

// The pages saved before Artifact.Canvas existed are taken at their word once, by the marks
// the server's build leaves; nothing else is.
func TestArtifactCanvasBackfill(t *testing.T) {
	s := openTest(t)
	built := "<html><head>\n<meta name=\"switchboard-canvas\" content=\"2\">\n</head><body><!--sb-artboards--><section></section><!--/sb-artboards--></body></html>"
	mk := func(kind, content string) string {
		a := &Artifact{ProjectID: "p", ThreadID: "t", Kind: kind, Title: "x", Content: content, Author: "t"}
		if err := s.CreateArtifact(a); err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	page, source, md, plain := mk("html", built), mk("html", `<meta name="switchboard-canvas" content="1">`), mk("markdown", built), mk("html", "<p>x</p>")
	var then string
	for _, m := range migrations {
		if strings.Contains(m.add, "artifact_versions ADD COLUMN canvas") {
			then = m.then
		}
	}
	if then == "" {
		t.Fatal("no migration adds artifact_versions.canvas")
	}
	if _, err := s.db.Exec(then); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int{page: 2, source: 0, md: 0, plain: 0} {
		if a, err := s.Artifact(id, 0); err != nil || a.Canvas != want {
			t.Errorf("%s: canvas %d, want %d (%v)", id, a.Canvas, want, err)
		}
	}
}
