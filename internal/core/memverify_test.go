package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The 2026-12-16 incident: a memory_edit reported "Saved" while the file held something
// else. A write is now verified before it's committed and rolled back on mismatch, and a
// save reports what changed.

func TestMemoryEditSummaryAndGit(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	port := "- The API listens on port 8080 (2026-11-05)"
	summary, err := e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, port, "- The API listens on port 9090 (2026-12-16)", "port moved", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"MEMORY.md changed", "6 → 6 lines", "+1 added", "−1 removed", "- The API listens on port 9090", port} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, summary)
		}
	}
	if got, _ := e.MemoryRead(p.ID, indexFile); !strings.Contains(got, "9090") || strings.Contains(got, "8080") {
		t.Errorf("memory:\n%s", got)
	}
	// every change is a commit with its reason, so the user can roll it back
	if msg, _ := git(e.memoryDir(p.ID), "log", "-1", "--format=%s"); msg != "port moved" {
		t.Errorf("commit message: %q", msg)
	}
	// a removal reports −1 and the line is gone
	summary, err = e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, "- Run the unit tests with go test ./... from the repo root (2026-11-04)\n", "", "tidy: duplicate of another", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, "−1 removed") {
		t.Errorf("summary:\n%s", summary)
	}
	if got, _ := e.MemoryRead(p.ID, indexFile); strings.Contains(got, "unit tests with go test") {
		t.Errorf("the line is still there:\n%s", got)
	}
}

// A write that didn't take (the incident's garbage appended instead of the line removed) is
// caught by the readback before it's committed, rolled back to the pre-call state, and
// reported loudly.
func TestMemoryWriteRollbackOnMismatch(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	drop := "- The API listens on port 8080 (2026-11-05)\n"
	before, _ := e.MemoryRead(p.ID, indexFile)
	head, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD")
	e.memWriteProbe = func(path string) { // (the write appends garbage instead of taking)
		_ = os.WriteFile(path, []byte(before+drop+"</parameter >\n"), 0o644)
	}
	_, err := e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, drop, "", "tidy: retire", true)
	e.memWriteProbe = nil
	if err == nil || !strings.Contains(err.Error(), "Rolled back") {
		t.Fatalf("a write that didn't take was reported fine: %v", err)
	}
	if got, _ := e.MemoryRead(p.ID, indexFile); got != before {
		t.Errorf("the file wasn't rolled back:\n%s", got)
	}
	if now, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD"); now != head {
		t.Error("a commit was made for a write that didn't take")
	}
	if st, _ := git(e.memoryDir(p.ID), "status", "--porcelain"); st != "" {
		t.Errorf("the store is left dirty: %s", st)
	}
	// a file the failed write created is removed again
	e.memWriteProbe = func(path string) { _ = os.WriteFile(path, []byte("garbage\n"), 0o644) }
	if _, err := e.AgentMemoryWriteSummary(p.ID, "th_a", "notes/gone.md", "# Gone\n", "x", true); err == nil || !strings.Contains(err.Error(), "Rolled back") {
		t.Fatalf("a created file's bad write: %v", err)
	}
	e.memWriteProbe = nil
	if _, err := os.Stat(filepath.Join(e.memoryDir(p.ID), "notes", "gone.md")); !os.IsNotExist(err) {
		t.Error("the file the failed write created is left behind")
	}
}

// The semantic check catches a change that appended garbage instead of removing the line,
// before anything is written.
func TestVerifyMemoryEditIncidentShapes(t *testing.T) {
	cur := "# Project memory\n\n- old fact\n- keep\n"
	if err := verifyMemoryEdit(indexFile, cur, "- old fact\n", "", cur+"- old fact\n- keep\n</parameter >\n"); err == nil || !strings.Contains(err.Error(), "removal") {
		t.Errorf("appended garbage instead of removing: %v", err)
	}
	if err := verifyMemoryEdit(indexFile, cur, "- old fact\n", "- new fact\n", cur+"</parameter=old>\n"); err == nil || !strings.Contains(err.Error(), "isn't in the file") {
		t.Errorf("garbage instead of the replacement: %v", err)
	}
	if err := verifyMemoryEdit(indexFile, cur, "- old fact\n", "- new fact\n", strings.Replace(cur, "- old fact\n", "- new fact\n", 1)); err != nil {
		t.Errorf("a real replacement refused: %v", err)
	}
	if err := verifyMemoryEdit(indexFile, cur, "", "- added\n", cur+"- added\n"); err != nil {
		t.Errorf("a real append refused: %v", err)
	}
	if err := verifyMemoryEdit(indexFile, cur, "", "- added\n", cur); err == nil {
		t.Error("an append that didn't take was accepted")
	}
}

// A leaked tool-call markup fragment in the payload is refused with advice to reformat, and
// never written; `old` is not scanned (a corrupted line must still be editable out).
func TestMemoryTagFragmentsRefused(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	before, _ := e.MemoryRead(p.ID, indexFile)
	for _, bad := range []string{"</parameter >", "<parameter=old>", "<antml:invoke>", "</function_calls>"} {
		if _, err := e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, "", "- note "+bad, "x", true); err == nil ||
			!strings.Contains(err.Error(), "tool-call markup fragment") || !strings.Contains(err.Error(), "Reformat") {
			t.Errorf("edit with %q: %v", bad, err)
		}
		if _, err := e.AgentMemoryWriteSummary(p.ID, "th_a", "notes/x.md", "# x\n\n- line "+bad+"\n", "x", true); err == nil || !strings.Contains(err.Error(), "tool-call markup fragment") {
			t.Errorf("write with %q: %v", bad, err)
		}
	}
	if got, _ := e.MemoryRead(p.ID, indexFile); got != before {
		t.Errorf("memory changed by a refused call:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(e.memoryDir(p.ID), "notes", "x.md")); !os.IsNotExist(err) {
		t.Error("a refused write created its file")
	}
	// the fragment in old: refused at the edit (it isn't in the file), not written
	if _, err := e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, "</parameter >", "x", "y", true); err == nil {
		t.Error("an edit of text that isn't there was accepted")
	}
	// a fragment in the path: refused, no oddly-named file
	if _, err := e.AgentMemoryWriteSummary(p.ID, "th_a", "notes</parameter >.md", "# x\n", "y", true); err == nil || !strings.Contains(err.Error(), "tool-call markup fragment") {
		t.Errorf("a write to a fragmented path: %v", err)
	}
	// a fact line holding a fragment can be removed: old isn't scanned for fragments
	frag := "- a line with </parameter > in it\n"
	if err := e.MemoryWrite(p.ID, "", indexFile, before+frag, "corrupted by the incident"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, frag, "", "tidy: remove the corrupted line", true); err != nil {
		t.Errorf("removing a corrupted line: %v", err)
	}
}

// memory_write is the validated whole-file replace a tidy's rework runs in: capped, and
// still under every guard.
func TestMemoryBulkReplace(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	big := strings.Repeat("- a fact line\n", (maxMemoryContent/14)+1)
	if _, err := e.AgentMemoryWriteSummary(p.ID, "th_a", "notes/big.md", big, "x", true); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("an over-cap write: %v", err)
	}
	whole := "# Project memory\n\n- One reworked fact (2026-12-16)\n"
	summary, err := e.AgentMemoryWriteSummary(p.ID, "th_a", indexFile, whole, "tidy: reworked in one call", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, "−3 removed") || !strings.Contains(summary, "+1 added") {
		t.Errorf("summary:\n%s", summary)
	}
	if got, _ := e.MemoryRead(p.ID, indexFile); got != whole {
		t.Errorf("memory:\n%s", got)
	}
	// the guards still hold for a whole-file replace: MEMORY.md is never emptied
	if _, err := e.AgentMemoryWriteSummary(p.ID, "th_a", indexFile, "", "tidy: empty", true); err == nil {
		t.Error("MEMORY.md was emptied")
	}
}

// A fact may leave MEMORY.md once its line stands word for word in the archive — whoever
// put it there and whenever (the tidy pattern: archive first, retire second).
func TestArchiveAllowance(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	fact := "- The service's port is set in config.go (2026-11-06)"
	_ = e.MemoryWrite(p.ID, "", indexFile, "# Project memory\n\n"+fact+"\n", "seed")
	base, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD")
	e.setTidyRun("th_tidy", &tidyRun{Base: base})
	// not archived: refused, and the refusal says how to retire it
	err := e.AgentMemoryEdit(p.ID, "th_tidy", indexFile, fact+"\n", "", "tidy: retire", true)
	if err == nil || !strings.Contains(err.Error(), "archive/<year>.md") {
		t.Fatalf("a fact dropped without archiving it: %v", err)
	}
	// archived first (whoever did it): the line may go
	if err := e.MemoryEdit(p.ID, "", "archive/2026.md", "", fact, "archived by an earlier tidy"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AgentMemoryEditSummary(p.ID, "th_tidy", indexFile, fact+"\n", "", "tidy: archived, retiring", true); err != nil {
		t.Errorf("an archived fact's removal refused: %v", err)
	}
	if got, _ := e.MemoryRead(p.ID, indexFile); strings.Contains(got, fact) {
		t.Errorf("the fact is still in MEMORY.md:\n%s", got)
	}
	// the archive holds it, verbatim
	arch, _ := e.MemoryRead(p.ID, "archive/2026.md")
	if !strings.Contains(arch, fact) {
		t.Errorf("the archive:\n%s", arch)
	}
}

// The memory store is a git repository even when the folder existed before it (the incident:
// corruption couldn't be rolled back because there was no history to roll back to).
func TestMemoryStoreIsGitEvenWhenFolderExisted(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	d := e.memoryDir(p.ID)
	if err := os.MkdirAll(filepath.Join(d, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "MEMORY.md"), []byte("# Project memory\n\n- a fact\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AgentMemoryWriteSummary(p.ID, "th_a", "notes/new.md", "# New\n", "first write in an old folder", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(d, ".git")); err != nil {
		t.Fatal("the memory folder isn't a git repository")
	}
	if msg, _ := git(d, "log", "--format=%s", "-1"); msg != "first write in an old folder" {
		t.Errorf("commit: %q", msg)
	}
	if files, _ := git(d, "show", "--name-only", "--format=", "HEAD"); !strings.Contains(files, "notes/new.md") {
		t.Errorf("HEAD holds %q", files)
	}
	// the pre-existing file is in the history too: it can be rolled back to
	if files, _ := git(d, "log", "--all", "--format=", "--name-only"); !strings.Contains(files, "MEMORY.md") {
		t.Errorf("MEMORY.md has no history:\n%s", files)
	}
}

func TestMemDiffSummaryCaps(t *testing.T) {
	var b strings.Builder
	for i := range 100 {
		b.WriteString("- line " + strings.Repeat("x", i%7) + " " + string(rune('a'+i%26)) + "\n")
	}
	before := b.String()
	after := strings.ReplaceAll(before, "- line", "* line") // every line changed: a diff of ~300 lines
	s := memDiffSummary(indexFile, before, after, true)
	if n := strings.Count(s, "\n"); n > 45 {
		t.Errorf("the diff isn't capped: %d lines", n)
	}
	if !strings.Contains(s, "more diff lines") {
		t.Errorf("the cap doesn't say: %s", s)
	}
	added, removed := lineCounts("a\nb\nc\n", "a\nc\nd\n")
	if added != 1 || removed != 1 {
		t.Errorf("lineCounts: +%d −%d", added, removed)
	}
}
