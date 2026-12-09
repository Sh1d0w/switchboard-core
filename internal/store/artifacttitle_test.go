package store

import (
	"path/filepath"
	"testing"
)

// An artifact's title is stored as plain text on one line; an html artifact's without the
// entities its <title> is written with.
func TestArtifactTitle(t *testing.T) {
	for _, c := range []struct{ kind, in, want string }{
		{"html", "Shop login · mobile &amp; desktop", "Shop login · mobile & desktop"},
		{"html", "  A &lt;b&gt;\n\tB&nbsp;C &#39;x&#39; ", "A <b> B C 'x'"},
		{"html", "R&D & more", "R&D & more"},                 // (no entity: as it is)
		{"html", "&amp;amp;", "&amp;"},                       // (decoded once)
		{"markdown", "The &amp; entity", "The &amp; entity"}, // (text about markup stays)
		{"plan", " Two\nlines ", "Two lines"},
		{"html", "", ""},
	} {
		if got := ArtifactTitle(c.kind, c.in); got != c.want {
			t.Errorf("ArtifactTitle(%q, %q) = %q, want %q", c.kind, c.in, got, c.want)
		}
	}
}

// Titles stored before that, with their entities, are decoded once when the database is
// opened: html artifacts only, and never a second time (a title that says "&amp;" after it).
func TestArtifactTitlesDecodedOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProject(&Project{ID: "p", Name: "p"}); err != nil {
		t.Fatal(err)
	}
	page := &Artifact{ProjectID: "p", Kind: "html", Title: "Shop login · mobile &amp; desktop", Content: "<p>x</p>"}
	twice := &Artifact{ProjectID: "p", Kind: "html", Title: "Entities: &amp;amp;", Content: "<p>x</p>"}
	doc := &Artifact{ProjectID: "p", Kind: "markdown", Title: "The &amp; entity", Content: "x"}
	for _, a := range []*Artifact{page, twice, doc} {
		if err := s.CreateArtifact(a); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`DELETE FROM settings WHERE key='artifact_titles_unescaped'`); err != nil { // as an older version left it
		t.Fatal(err)
	}
	title := func(id string) string {
		t.Helper()
		a, err := s.ArtifactInfo(id)
		if err != nil {
			t.Fatal(err)
		}
		return a.Title
	}
	for i := 0; i < 2; i++ { // (the second opening changes nothing)
		s.Close()
		if s, err = Open(path); err != nil {
			t.Fatal(err)
		}
		if got := title(page.ID); got != "Shop login · mobile & desktop" {
			t.Errorf("opening %d: the page's title %q", i+1, got)
		}
		if got := title(twice.ID); got != "Entities: &amp;" {
			t.Errorf("opening %d: decoded more than once: %q", i+1, got)
		}
		if got := title(doc.ID); got != "The &amp; entity" {
			t.Errorf("opening %d: a markdown artifact's title %q", i+1, got)
		}
	}
	s.Close()
}
