package core

import (
	"errors"
	"fmt"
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
	for _, want := range []string{"MEMORY.md changed", "5 → 5 lines", "+1 added", "−1 removed", "- The API listens on port 9090", port} {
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

// A rollback that itself fails is reported as such — never as "Rolled back" — and nothing is
// committed either way, so the git history keeps the last good state.
func TestRestoreMemoryFileAndLoudRollbackFailure(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	pth := filepath.Join(e.memoryDir(p.ID), "notes", "probe.md")
	if err := os.WriteFile(pth, []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.restoreMemoryFile(pth, []byte("old\n"), true); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(pth); string(got) != "old\n" {
		t.Errorf("restore: %q", got)
	}
	if err := e.restoreMemoryFile(pth, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pth); !os.IsNotExist(err) {
		t.Error("the created file is left behind")
	}
	if err := e.restoreMemoryFile(pth, nil, false); err != nil {
		t.Errorf("restoring an absent file: %v", err)
	}
	head, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD")
	// the write took, but the file is now a folder: it can neither be read back nor restored
	e.memWriteProbe = func(path string) {
		_ = os.Remove(path)
		_ = os.Mkdir(path, 0o755)
	}
	_, err := e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, "- The API listens on port 8080 (2026-11-05)\n", "", "tidy: retire", true)
	e.memWriteProbe = nil
	if err == nil || !strings.Contains(err.Error(), "rolling it back failed too") || !strings.Contains(err.Error(), "Nothing was committed") {
		t.Fatalf("a failed rollback was reported as fine: %v", err)
	}
	if now, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD"); now != head {
		t.Error("a commit was made for a write that didn't take")
	}
	// the restore itself didn't take: the restored content is garbage, and the error says so
	if err := e.MemoryWrite(p.ID, "", "notes/restore.md", "# Keep\n", "seed"); err != nil {
		t.Fatal(err)
	}
	e.memWriteProbe = func(path string) { _ = os.WriteFile(path, []byte("garbage\n"), 0o644) }
	e.memRestoreProbe = func(path string) { _ = os.WriteFile(path, []byte("still garbage\n"), 0o644) }
	_, err = e.AgentMemoryWriteSummary(p.ID, "th_a", "notes/restore.md", "# reworked\n", "x", true)
	e.memWriteProbe = nil
	e.memRestoreProbe = nil
	if err == nil || !strings.Contains(err.Error(), "rolling it back failed too") || !strings.Contains(err.Error(), "previous content") {
		t.Fatalf("a restore that didn't take was reported as fine: %v", err)
	}
	// a file the rollback should have removed is back: likewise loud
	e.memWriteProbe = func(path string) { _ = os.WriteFile(path, []byte("garbage\n"), 0o644) }
	e.memRestoreProbe = func(path string) { _ = os.WriteFile(path, []byte("back\n"), 0o644) }
	_, err = e.AgentMemoryWriteSummary(p.ID, "th_a", "notes/gone.md", "# Gone\n", "x", true)
	e.memWriteProbe = nil
	e.memRestoreProbe = nil
	if err == nil || !strings.Contains(err.Error(), "rolling it back failed too") || !strings.Contains(err.Error(), "still there") {
		t.Fatalf("a resurrected file was reported as fine: %v", err)
	}
}

// A failed os.WriteFile — which can leave the file truncated — restores the previous state
// (verified) and commits nothing.
func TestWriteFailureRestores(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	before, _ := e.MemoryRead(p.ID, indexFile)
	head, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD")
	e.memPreWriteProbe = func(path string) error { // (the write fails half-way, leaving partial content)
		_ = os.WriteFile(path, []byte("partial\n"), 0o644)
		return errors.New("disk full")
	}
	_, err := e.AgentMemoryWriteSummary(p.ID, "th_a", indexFile, "# reworked\n", "x", true)
	e.memPreWriteProbe = nil
	if err == nil || !strings.Contains(err.Error(), "could not be written") || !strings.Contains(err.Error(), "as it was before") {
		t.Fatalf("a failed write was reported as fine: %v", err)
	}
	if got, _ := e.MemoryRead(p.ID, indexFile); got != before {
		t.Errorf("the truncated file wasn't restored:\n%s", got)
	}
	if now, _ := git(e.memoryDir(p.ID), "rev-parse", "HEAD"); now != head {
		t.Error("a commit was made for a write that failed")
	}
	if st, _ := git(e.memoryDir(p.ID), "status", "--porcelain"); st != "" {
		t.Errorf("the store is left dirty: %s", st)
	}
}

// The check catches a change that computed something other than the edit — garbage appended
// instead of the line removed, a truncated file — before anything is written, and never
// refuses an edit that really took (partial-line ones included: an overlap would fool a
// presence check into refusing them).
func TestVerifyMemoryEditIncidentShapes(t *testing.T) {
	cur := "# Project memory\n\n- old fact\n- keep\n"
	if err := verifyMemoryEdit(indexFile, cur, "- old fact\n", "", cur+"- old fact\n- keep\n</parameter >\n"); err == nil {
		t.Error("appended garbage instead of removing was accepted")
	}
	if err := verifyMemoryEdit(indexFile, cur, "- old fact\n", "- new fact\n", cur+"</parameter=old>\n"); err == nil {
		t.Error("garbage instead of the replacement was accepted")
	}
	// a truncated file holds the new text and none of the old, but isn't the edit
	if err := verifyMemoryEdit(indexFile, cur, "- old fact\n", "- new fact\n", "# Project memory\n\n- new fact\n"); err == nil {
		t.Error("a truncated result was accepted")
	}
	if err := verifyMemoryEdit(indexFile, cur, "", "- added\n", cur); err == nil {
		t.Error("an append that didn't take was accepted")
	}
	// edits that really took, including the overlaps a presence check refuses
	for _, c := range []struct{ cur, old, new string }{
		{cur, "- old fact\n", "- new fact\n"},
		{cur, "", "- added\n"},
		{"aabb", "ab", "a"}, // ("aab" still holds "ab")
		{"aabbb", "ab", ""}, // ("abb" still holds "ab")
		{"keep\nold line\nmore\n", "old line", "OLD LINE"},
		{"# Project memory\n\n- a fact\n", "- a fact\n", ""}, // a whole line to the end of the file
	} {
		next, err := applyMemoryEdit(indexFile, c.cur, c.old, c.new)
		if err != nil {
			t.Fatalf("applyMemoryEdit(%q, %q, %q): %v", c.cur, c.old, c.new, err)
		}
		if err := verifyMemoryEdit(indexFile, c.cur, c.old, c.new, next); err != nil {
			t.Errorf("a real edit refused (cur=%q old=%q new=%q): %v", c.cur, c.old, c.new, err)
		}
	}
}

// A leaked tool-call markup fragment in the payload is refused with advice to reformat, and
// never written; `old` is not scanned (a corrupted line must still be editable out).
func TestMemoryTagFragmentsRefused(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	before, _ := e.MemoryRead(p.ID, indexFile)
	for _, bad := range []string{"</parameter >", "<parameter=old>", "<antml:invoke>", "</function_calls>", "<function_call>", "<antml_parameter>", "<tool_call>", "<argument>", "<parameter_name>", "<function_call_output>", "<invoke_tool>"} {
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
	// markup that isn't a tool call is fine: a fact may record an API's own payload
	if _, err := e.AgentMemoryWriteSummary(p.ID, "th_a", "notes/api.md", "# x\n\n- the body takes <parameters> as-is\n", "x", true); err != nil {
		t.Errorf("a fact recording <parameters> was refused: %v", err)
	}
	// payload and path are scanned apart: "<" in the payload plus a path starting "parameter"
	// is not a fragment that spans the two
	if _, err := e.AgentMemoryWriteSummary(p.ID, "th_a", "parameter.md", "# x\n\n- a lone < is fine\n", "x", true); err != nil {
		t.Errorf("a lone < with a parameter-ish path was refused: %v", err)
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
	seeded := "# Project memory\n\n- a fact\n"
	if err := os.WriteFile(filepath.Join(d, "MEMORY.md"), []byte(seeded), 0o644); err != nil {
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
	// the pre-existing file survives initialise, templates aside, and is in the history: there
	// is something to roll back to
	if got, _ := os.ReadFile(filepath.Join(d, "MEMORY.md")); string(got) != seeded {
		t.Errorf("ensureMemory overwrote the pre-existing MEMORY.md:\n%s", got)
	}
	if hist, _ := git(d, "show", "HEAD:MEMORY.md"); !strings.Contains(hist, "- a fact") {
		t.Errorf("the pre-existing content isn't in the history:\n%s", hist)
	}
}

// A pre-git folder from the old layout (MEMORY.md with a rules section, no RULES.md): the
// rules are split out before the files are committed, not left in MEMORY.md behind a blank
// RULES.md template (migrateMemoryLayout skips folders without .git, and would skip this one
// for good once a blank RULES.md existed).
func TestPreGitOldLayoutRulesSplit(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	d := e.memoryDir(p.ID)
	if err := os.MkdirAll(filepath.Join(d, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := "# Project memory\n\n## Rules\n\n- Never force-push a shared branch (2026-11-01)\n\n## Facts\n\n- a fact\n"
	if err := os.WriteFile(filepath.Join(d, "MEMORY.md"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AgentMemoryWriteSummary(p.ID, "th_a", "notes/new.md", "# New\n", "first write in an old-layout folder", true); err != nil {
		t.Fatal(err)
	}
	rules, _ := os.ReadFile(filepath.Join(d, "RULES.md"))
	if !strings.Contains(string(rules), "Never force-push a shared branch") {
		t.Errorf("the rule isn't in RULES.md:\n%s", rules)
	}
	mem, _ := os.ReadFile(filepath.Join(d, "MEMORY.md"))
	if strings.Contains(string(mem), "Never force-push") || !strings.Contains(string(mem), "- a fact") {
		t.Errorf("MEMORY.md:\n%s", mem)
	}
	if hist, _ := git(d, "show", "HEAD:RULES.md"); !strings.Contains(hist, "Never force-push") {
		t.Errorf("the rule isn't in the history:\n%s", hist)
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
	// a trailing newline is not an extra line (as in countLines and lineDiff)
	if a, r := lineCounts("a", "a\n"); a != 0 || r != 0 {
		t.Errorf("trailing newline: +%d −%d", a, r)
	}
	if a, r := lineCounts("", "a\n"); a != 1 || r != 0 {
		t.Errorf("empty → one line: +%d −%d", a, r)
	}
	if a, r := lineCounts("a\n", ""); a != 0 || r != 1 {
		t.Errorf("one line → empty: +%d −%d", a, r)
	}
}

// A line over the length guideline earns a warning in the result, never a refusal: the write
// stands and the warning points at notes/. A memory_edit's warning covers the lines it results
// in (replacing part of a line keeps the rest of it); lines the file already held and files
// other than MEMORY.md and RULES.md don't warn.
func TestMemoryLineWarning(t *testing.T) {
	e := newTestEngine(t)
	p := newMemProject(t, e)
	over := fmt.Sprintf("over %d characters", memLineWarnLen)

	// at and under the guideline: saved, no warning
	for _, n := range []int{memLineWarnLen - 1, memLineWarnLen} {
		summary, err := e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, "", strings.Repeat("w", n), "x", true)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(summary, over) {
			t.Errorf("a line of %d warned:\n%s", n, summary)
		}
	}

	// one over: the warning comes with the summary, and the write stands
	tooLong := strings.Repeat("w", memLineWarnLen+1)
	summary, err := e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, "", tooLong, "x", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1 line", "MEMORY.md", over, "notes/", "The write stands."} {
		if !strings.Contains(summary, want) {
			t.Errorf("the warning lacks %q:\n%s", want, summary)
		}
	}
	if got, _ := e.MemoryRead(p.ID, indexFile); !strings.Contains(got, tooLong) {
		t.Errorf("the warned line wasn't saved:\n%s", got)
	}

	// two over-long lines in one edit: counted
	summary, err = e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, "", strings.Repeat("x", memLineWarnLen+10)+"\n"+strings.Repeat("y", memLineWarnLen+20)+"\n", "x", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, "2 lines") || !strings.Contains(summary, "are over") {
		t.Errorf("the warning doesn't count two lines:\n%s", summary)
	}

	// a memory_write warns too: the whole content is what it writes
	summary, err = e.AgentMemoryWriteSummary(p.ID, "th_a", indexFile, "# Project memory\n\n- short (2026-12-17)\n"+strings.Repeat("z", memLineWarnLen+5)+"\n", "x", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, "1 line") || !strings.Contains(summary, over) {
		t.Errorf("a long line in a memory_write didn't warn:\n%s", summary)
	}

	// notes/ holds the detail: no warning there
	summary, err = e.AgentMemoryWriteSummary(p.ID, "th_a", "notes/detail.md", "# Detail\n\n"+strings.Repeat("d", memLineWarnLen+10)+"\n", "x", true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(summary, over) {
		t.Errorf("a long line in notes/ warned:\n%s", summary)
	}

	// a long line already in the file doesn't warn when the edit didn't write it
	if err := e.MemoryWrite(p.ID, "", indexFile, memBase+strings.Repeat("v", memLineWarnLen+20)+"\n", "seed"); err != nil {
		t.Fatal(err)
	}
	summary, err = e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, "- The API listens on port 8080 (2026-11-05)", "- The API listens on port 9090 (2026-12-17)", "port moved", false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(summary, over) {
		t.Errorf("the file's own long line warned:\n%s", summary)
	}

	// a substring replacement that results in an over-long line warns, though its new is short
	if err := e.MemoryWrite(p.ID, "", indexFile, memBase+"head-"+strings.Repeat("x", 200)+"-tail\n", "seed"); err != nil {
		t.Fatal(err)
	}
	summary, err = e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, "-tail", strings.Repeat("n", 60), "extend the line", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, over) || !strings.Contains(summary, "longest: 265") {
		t.Errorf("a partial-line edit that results in an over-long line didn't warn:\n%s", summary)
	}

	// shortening an over-long line below the guideline doesn't warn
	if err := e.MemoryWrite(p.ID, "", indexFile, memBase+strings.Repeat("a", 300)+"\n", "seed"); err != nil {
		t.Fatal(err)
	}
	summary, err = e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, strings.Repeat("a", 250), strings.Repeat("a", 40), "shorten", false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(summary, over) {
		t.Errorf("shortening an over-long line warned:\n%s", summary)
	}

	// CRLF is allowed: the trailing \r is not counted as part of the line
	summary, err = e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, "", strings.Repeat("c", memLineWarnLen)+"\r\n", "crlf", true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(summary, over) {
		t.Errorf("a CRLF line at the guideline warned:\n%s", summary)
	}
	summary, err = e.AgentMemoryEditSummary(p.ID, "th_a", indexFile, "", strings.Repeat("c", memLineWarnLen+1)+"\r\n", "crlf", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, over) || !strings.Contains(summary, "longest: 241") {
		t.Errorf("a CRLF line over the guideline didn't warn, or counted the \\r:\n%s", summary)
	}

	// the path check resolves like the write path: ./MEMORY.md is MEMORY.md; other files are exempt
	summary, err = e.AgentMemoryWriteSummary(p.ID, "th_a", "./MEMORY.md", "# Project memory\n\n"+strings.Repeat("p", memLineWarnLen+1)+"\n", "x", true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, over) {
		t.Errorf("./MEMORY.md didn't warn:\n%s", summary)
	}
	for _, rel := range []string{"notes/MEMORY.md", "archive/MEMORY.md"} {
		summary, err = e.AgentMemoryWriteSummary(p.ID, "th_a", rel, "# x\n\n"+strings.Repeat("p", memLineWarnLen+1)+"\n", "x", true)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(summary, over) {
			t.Errorf("%s warned:\n%s", rel, summary)
		}
	}

	// RULES.md warns too, in a turn of the user's
	agent := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(agent); err != nil {
		t.Fatal(err)
	}
	grantTurn(t, e, agent.ID, store.Grant{})
	summary, err = e.AgentMemoryEditSummary(p.ID, agent.ID, rulesFile, rulesBase, rulesBase+"- "+strings.Repeat("r", memLineWarnLen+1)+"\n", "x", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, "RULES.md") || !strings.Contains(summary, over) {
		t.Errorf("a long line in RULES.md didn't warn:\n%s", summary)
	}
}
