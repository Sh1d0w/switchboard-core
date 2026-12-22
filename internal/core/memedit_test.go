package core

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type memToolEnv struct {
	t  *testing.T
	e  *Engine
	th *store.Thread
}

// newMemToolEnv calls the memory tools as an agent does (callTool, JSON arguments).
func newMemToolEnv(t *testing.T) *memToolEnv {
	t.Helper()
	e := newTestEngine(t)
	p := &store.Project{Name: "m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Role: "agent", Title: "a"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return &memToolEnv{t, e, th}
}

func (m *memToolEnv) seed(rel, content string) {
	m.t.Helper()
	if err := m.e.MemoryWrite(m.th.ProjectID, "", rel, content, "seed"); err != nil {
		m.t.Fatal(err)
	}
}

func (m *memToolEnv) tidy() {
	base, _ := git(m.e.memoryDir(m.th.ProjectID), "rev-parse", "HEAD")
	m.e.setTidyRun(m.th.ID, &tidyRun{Base: base})
}

func (m *memToolEnv) read(rel string) string {
	got, err := m.e.MemoryRead(m.th.ProjectID, rel)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		m.t.Fatal(err)
	}
	return got
}

func (m *memToolEnv) call(tool string, args map[string]any) (string, error) {
	args["reason"] = "x"
	raw, _ := json.Marshal(args)
	return m.e.callTool(context.Background(), nil, m.th, tool, raw)
}

// saved expects the call to be saved, leaving rel as want.
func (m *memToolEnv) saved(tool string, args map[string]any, want string) string {
	m.t.Helper()
	out, err := m.call(tool, args)
	if err != nil {
		m.t.Fatalf("%s %v: %v", tool, args, err)
	}
	if got := m.read(args["path"].(string)); got != want {
		m.t.Errorf("%s %v left:\n%q\nwant:\n%q", tool, args, got, want)
	}
	return out
}

// refused expects an error with all of says, the file as it was and no commit.
func (m *memToolEnv) refused(tool string, args map[string]any, says ...string) string {
	m.t.Helper()
	d := m.e.memoryDir(m.th.ProjectID)
	before := m.read(args["path"].(string))
	head, _ := git(d, "rev-parse", "HEAD")
	out, err := m.call(tool, args)
	if got := m.read(args["path"].(string)); got != before {
		m.t.Errorf("%s %v changed the file (%d → %d bytes):\n%q", tool, args, len(before), len(got), got)
	}
	if now, _ := git(d, "rev-parse", "HEAD"); now != head {
		m.t.Errorf("%s %v made a commit", tool, args)
	}
	if err == nil {
		m.t.Errorf("%s %v wasn't refused: %s", tool, args, out)
		return ""
	}
	for _, s := range says {
		if !strings.Contains(err.Error(), s) {
			m.t.Errorf("%s %v: the error doesn't say %q:\n%v", tool, args, s, err)
		}
	}
	return err.Error()
}

const editNote = "# Note\n\n- one fact here\n- two facts here\n\n\n\n- last fact here\n"

func TestMemoryEditEmptyIsRefused(t *testing.T) {
	m := newMemToolEnv(t)
	m.seed("notes/n.md", editNote)
	for _, args := range []map[string]any{
		{"new": ""},
		{"old": "", "new": ""},
		{"old": nil, "new": ""},
		{"new": " \n"},
	} {
		args["path"] = "notes/n.md"
		m.refused("memory_edit", args, "`old`", "`new`", "Nothing was written")
	}
	// only whitespace to replace: it was trimmed to nothing, and so appended a blank line
	m.refused("memory_edit", map[string]any{"path": "notes/n.md", "old": "\n\n\n", "new": ""}, "whitespace")
	m.refused("memory_edit", map[string]any{"path": "notes/n.md", "old": "\n\n\n", "new": "\n"}, "whitespace")
	// no `new`, or arguments of another type, are mistakes, not an empty text
	m.refused("memory_edit", map[string]any{"path": "notes/n.md", "old": "- one fact here"}, "`new` is required")
	m.refused("memory_edit", map[string]any{"path": "notes/n.md", "old": 7, "new": "- x"}, "`old` must be a string")
	// nor does a refused edit create the file
	m.refused("memory_edit", map[string]any{"path": "notes/none.md", "new": ""}, "Nothing was written")
}

func TestMemoryEditRemoves(t *testing.T) {
	for _, c := range []struct{ name, cur, old, want string }{
		{"a whole line", "a a\nb b\nc c\n", "b b", "a a\nc c\n"},
		{"with its line break", "a a\nb b\nc c\n", "b b\n", "a a\nc c\n"},
		{"the blank line after it stays", "a a\nb b\n\nc c\n", "b b\n", "a a\n\nc c\n"},
		{"the first line", "a a\nb b\n", "a a\n", "b b\n"},
		{"the last line", "a a\nb b\n", "b b\n", "a a\n"},
		{"the last line, no line break at the end", "a a\nb b", "\nb b", "a a"},
		{"breaks on both sides: the lines around it stay apart", "a a\nb b\nc c\n", "\nb b\n", "a a\nc c\n"},
		{"part of a line", "a a, b b\nc c\n", ", b b", "a a\nc c\n"},
		{"an indented line, whole", "- a a\n  - b b\n- c c\n", "  - b b", "- a a\n- c c\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newMemToolEnv(t)
			m.seed("notes/n.md", c.cur)
			out := m.saved("memory_edit", map[string]any{"path": "notes/n.md", "old": c.old, "new": ""}, c.want)
			if !strings.Contains(out, "\n-") {
				t.Errorf("no diff:\n%s", out)
			}
		})
	}
	m := newMemToolEnv(t)
	m.seed("notes/n.md", editNote)
	m.refused("memory_edit", map[string]any{"path": "notes/n.md", "old": "- three", "new": ""}, "isn't in notes/n.md", "Nothing was written")
	m.refused("memory_edit", map[string]any{"path": "notes/n.md", "old": "here", "new": ""}, "occurs 3 times", "Nothing was written")
}

func TestMemoryEditReplacesAndAppends(t *testing.T) {
	for _, c := range []struct{ name, cur, old, new, want string }{
		{"append", "a a\n", "", "- b b", "a a\n- b b\n"},
		{"append, line breaks around it", "a a\n", "", "\n- b b\n\n", "a a\n- b b\n"},
		{"append, no line break at the end", "a a", "", "b b", "a a\nb b\n"},
		{"append an indented line", "- a a\n", "", "  - b b", "- a a\n  - b b\n"},
		{"replace", "a a\nb b\nc c\n", "b b", "x x", "a a\nx x\nc c\n"},
		{"old's line break isn't lost", "a a\nb b\nc c\n", "b b\n", "x x", "a a\nx x\nc c\n"},
		{"nor the one before it", "a a\nb b\nc c\n", "\nb b", "x x", "a a\nx x\nc c\n"},
		{"new's line break adds no blank line", "a a\nb b\nc c\n", "b b", "x x\n", "a a\nx x\nc c\n"},
		{"the blank line after it stays", "b b\n\n## H\n", "b b\n", "x x", "x x\n\n## H\n"},
		{"and the one before it", "a a\n\nb b\n", "\nb b", "x x", "a a\n\nx x\n"},
		{"stray blank lines go", "a a\n\n\n\nb b\n", "a a\n\n\n\nb b", "a a\n\nb b", "a a\n\nb b\n"},
		{"stray blank lines after a line go", "a a\n\n\n\nb b\n", "a a\n\n\n\n", "a a", "a a\nb b\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newMemToolEnv(t)
			m.seed("notes/n.md", c.cur)
			args := map[string]any{"path": "notes/n.md", "new": c.new}
			if c.old != "" {
				args["old"] = c.old
			}
			m.saved("memory_edit", args, c.want)
		})
	}
	m := newMemToolEnv(t)
	m.saved("memory_edit", map[string]any{"path": "archive/2026.md", "new": "- A fact (2026-12-01)"}, "- A fact (2026-12-01)\n")
	m.saved("memory_edit", map[string]any{"path": "archive/2026.md", "old": "", "new": "- B fact (2026-12-01)"}, "- A fact (2026-12-01)\n- B fact (2026-12-01)\n")
}

func TestMemoryNoChangeIsNeverSaved(t *testing.T) {
	m := newMemToolEnv(t)
	m.seed("notes/n.md", editNote)
	m.refused("memory_edit", map[string]any{"path": "notes/n.md", "old": "- one fact here", "new": "- one fact here"}, "nothing would change")
	m.refused("memory_write", map[string]any{"path": "notes/n.md", "content": editNote}, "nothing would change")
	m.refused("memory_write", map[string]any{"path": "notes/empty.md", "content": ""}, "new, empty file")
	// blank lines at the end show in the diff
	out := m.saved("memory_write", map[string]any{"path": "notes/n.md", "content": editNote + "\n\n"}, editNote+"\n\n")
	if !strings.Contains(out, "+2 added") || !strings.HasSuffix(out, "\n+\n+\n") {
		t.Errorf("blank lines at the end don't show:\n%q", out)
	}
	out = m.saved("memory_write", map[string]any{"path": "notes/n.md", "content": editNote}, editNote)
	if !strings.Contains(out, "−2 removed") {
		t.Errorf("their removal doesn't show:\n%q", out)
	}
	out = m.saved("memory_write", map[string]any{"path": "notes/n.md", "content": strings.TrimSuffix(editNote, "\n")}, strings.TrimSuffix(editNote, "\n"))
	if !strings.Contains(out, "final line break") {
		t.Errorf("a change of the last line break isn't named:\n%q", out)
	}
}

func TestMemoryRefusalsShowTheAttemptedChange(t *testing.T) {
	m := newMemToolEnv(t)
	m.seed(indexFile, "# Project memory\n\n- The API listens on port 8080 (2026-11-05)\n- Tests run with make test (2026-11-05)\n")
	m.tidy()
	m.refused("memory_edit", map[string]any{"path": indexFile, "old": "- The API listens on port 8080 (2026-11-05)", "new": ""},
		"Attempted change", "\n-- The API listens on port 8080 (2026-11-05)",
		// how to retire it, with the arguments of both calls
		"archive/<year>.md", "`old` left out", "`new` empty")
	m.refused("memory_write", map[string]any{"path": indexFile, "content": "# Project memory\n\n- Tests run with make test (2026-11-05)\n"},
		"Attempted change", "\n-- The API listens on port 8080 (2026-11-05)")
	_, err := m.call("memory_edit", map[string]any{"path": indexFile, "new": "- The API listens on port 8080"})
	var d *DuplicateError
	if !errors.As(err, &d) || !strings.Contains(err.Error(), "\n+- The API listens on port 8080\n") {
		t.Errorf("a duplicate's refusal: %v", err)
	}
	// a character memory doesn't hold isn't sent back
	if out := m.refused("memory_edit", map[string]any{"path": indexFile, "new": "- hid\u200bden text"}); strings.Contains(out, "\u200b") {
		t.Errorf("the refusal repeats the invisible character: %q", out)
	}
}

const (
	verifiedLine = "Verified 2026-12-15 across PRs #118/#122/#123."
	verifiedNow  = "Verified 2026-12-15 across PRs #118/#122/#123; re-verified 2026-12-16 across #128/#129 with the merge queue on, and nothing had to be merged by hand."
	pointedNote  = "# Dependabot automation\n\nPatch updates merge themselves once checks pass.\n\n" + verifiedLine + "\n\n- `gh pr merge --auto` needs the token's workflow scope\n"
)

func newPointedNote(t *testing.T, note string) *memToolEnv {
	m := newMemToolEnv(t)
	m.seed(indexFile, "# Project memory\n\n- Dependabot merges itself (details: notes/dep.md)\n")
	m.seed("notes/dep.md", note)
	m.tidy()
	return m
}

func TestTidyNoteAmendedLine(t *testing.T) {
	m := newPointedNote(t, pointedNote)
	next := strings.Replace(pointedNote, verifiedLine, verifiedNow, 1)
	m.saved("memory_write", map[string]any{"path": "notes/dep.md", "content": next}, next)

	m = newPointedNote(t, pointedNote)
	m.saved("memory_edit", map[string]any{"path": "notes/dep.md", "old": verifiedLine, "new": verifiedNow}, next)
}

func TestTidyNoteDuplicate(t *testing.T) {
	m := newPointedNote(t, pointedNote+"\n"+verifiedLine+"\n")
	m.saved("memory_write", map[string]any{"path": "notes/dep.md", "content": pointedNote}, pointedNote)
	// the copy left goes no further
	m.refused("memory_edit", map[string]any{"path": "notes/dep.md", "old": verifiedLine + "\n", "new": ""}, verifiedLine)

	// a line that a longer one repeats in full
	m = newPointedNote(t, strings.Replace(pointedNote, verifiedLine, verifiedNow, 1)+"\n"+verifiedLine+"\n")
	m.saved("memory_edit", map[string]any{"path": "notes/dep.md", "old": "\n" + verifiedLine + "\n", "new": ""},
		strings.Replace(pointedNote, verifiedLine, verifiedNow, 1))
}

func TestTidyNoteLossIsRefusedUntilArchived(t *testing.T) {
	m := newPointedNote(t, pointedNote)
	merge := "- `gh pr merge --auto` needs the token's workflow scope"
	next := strings.Replace(strings.Replace(pointedNote, verifiedLine, verifiedNow, 1), merge+"\n", "", 1)
	write := map[string]any{"path": "notes/dep.md", "content": next}
	msg := m.refused("memory_write", write, merge, "archive/<year>.md", "Attempted change")
	facts, _, _ := strings.Cut(msg, "Attempted change")
	if strings.Contains(facts, "#118") {
		t.Errorf("the refusal names an amended line as lost:\n%s", facts)
	}
	// every lost fact is named
	m.refused("memory_write", map[string]any{"path": "notes/dep.md", "content": "# Dependabot automation\n"},
		merge, verifiedLine, "Patch updates merge themselves once checks pass.")
	// archived, but not word for word
	m.saved("memory_edit", map[string]any{"path": "archive/2026.md", "new": merge + "s"}, merge+"s\n")
	m.refused("memory_write", write, merge)
	m.saved("memory_edit", map[string]any{"path": "archive/2026.md", "new": merge}, merge+"s\n"+merge+"\n")
	m.saved("memory_write", write, next)
}

func TestNoteLinesLost(t *testing.T) {
	for _, c := range []struct {
		name, cur, next string
		lost            bool
	}{
		{"reformatted", "- Run make test first", "* Run `make test` first (2026-12-16)", false},
		{"words added inside", "- Deploy with `make deploy` on Mondays", "- Deploy with `make deploy` from main on Mondays", false},
		{"wrapped otherwise", "The queue merges one\nrequest at a time.", "The queue merges\none request at a time.", false},
		{"unwrapped", "The queue merges one\nrequest at a time.", "The queue merges one request at a time, oldest first.", false},
		{"moved under another heading", "## A\n\n- The queue merges one at a time", "## B\n\n- The queue merges one at a time", false},
		{"a negation elsewhere in the line", "- The queue merges one at a time", "- The queue merges one at a time; never two", false},
		{"a value changed", "- The API listens on port 8080", "- The API listens on port 9090", true},
		{"a date changed", "Verified 2026-12-15 across #118", "Verified 2026-12-16 across #118", true},
		{"a flag's case", "- Remove it with `git branch -D old`", "- Remove it with `git branch -d old`", true},
		{"a comparison turned", "- Needs a version <5 to build", "- Needs a version >5 to build", true},
		{"half of it gone", "- The script tags, signs and uploads", "- The script tags and signs", true},
		{"turned around", "- Run make build by hand", "- Never run make build by hand", true},
		{"turned around inside", "- The queue is needed for merges", "- The queue is not needed for merges", true},
		{"turned around after it", "- The queue is needed for merges", "- The queue is needed for merges no longer", true},
		{"its words in different facts", "- Alice owns the api", "- Alice owns the web client and Bob owns the api", true},
		{"values swapped", "- Staging uses 8080\n- Production uses 9090", "- Staging uses 9090, production uses 8080", true},
		{"separate items aren't one text", "- Use npm for the web client", "- Use npm\n- for the web client", true},
		{"a short line in another line", "- npm", "- We publish with npm", true},
		{"a short line under another heading", "## Staging\n\n- Port 8080\n\n## Production\n\n- Port 8080", "## Staging\n\n- Port 8080\n\n## Production\n", true},
		{"a list of requests grows", "- Verified across #118/#122", "- Verified across #118/#122/#123", false},
		{"one of its requests goes", "- Verified across #118/#122", "- Verified across #118/#123", true},
		{"emphasis and quotes", "- A _very_ “slow” build", "- A **very** \"slow\" build", false},
		{"a table's spaces", "| build | make app |", "|build|make app|", false},
		{"a later stamp", "- The queue merges one at a time (2026-12-01)", "- The queue merges one at a time (2026-12-16)", false},
		{"an earlier stamp", "- The key ends in winter (2026-12-16)", "- The key ends in winter (2026-12-01)", true},
		{"its stamp gone", "- The key ends in winter (2026-12-16)", "- The key ends in winter", true},
		{"turned around before a colon", "- Run make clean on prod", "- Never do this: run make clean on prod", true},
		{"turned around after a comma", "- Deploy with make app", "- Deploy with make app, never", true},
		{"called wrong", "- Run make clean on prod", "- Wrong: run make clean on prod", true},
		{"no longer so", "- The API listens on port 8080", "- Formerly the API listens on port 8080", true},
		{"hardly so", "- The queue is needed for merges", "- The queue is hardly needed for merges", true},
		{"another value first", "The API uses port 8080", "The API uses port 9090 instead of 8080", true},
		{"another value, then the old one", "The timeout is 30 seconds", "The timeout is 60 seconds, was 30 seconds", true},
		{"a checkbox ticked", "- [ ] Rotate the deploy key", "- [x] Rotate the deploy key", true},
		{"a name's case", "- Set DEBUG to see it all", "- Set debug to see it all", true},
		{"a pattern's star", "- Ignore *.log in the repository", "- Ignore .log in the repository", true},
		{"inline code between backticks in threes isn't a fence", "```make app``` builds it\n\n- The queue merges one at a time", "```make app``` builds it", true},
		{"a divider", "- The queue merges one at a time\n\n## Old\n\n---", "- The queue merges one at a time", false},
		{"a short line's repeat", "## Staging\n\n- Port 8080\n- Port 8080", "## Staging\n\n- Port 8080", false},
	} {
		if lost := lostNoteLines(c.cur, c.next, nil); (len(lost) > 0) != c.lost {
			t.Errorf("%s: lost %q, want lost: %v", c.name, lost, c.lost)
		}
	}
}

func TestMemoryEditRollsBackWhenGitFails(t *testing.T) {
	m := newMemToolEnv(t)
	m.seed("notes/n.md", editNote)
	lock := filepath.Join(m.e.memoryDir(m.th.ProjectID), ".git", "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"path": "notes/n.md", "content": editNote + "- more\n"}
	m.refused("memory_write", args, "could not be committed", "Rolled back", "\n+- more")
	m.refused("memory_edit", map[string]any{"path": "notes/new.md", "new": "- x"}, "Rolled back")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	m.saved("memory_write", args, editNote+"- more\n")
	if out, _ := git(m.e.memoryDir(m.th.ProjectID), "status", "--porcelain"); out != "" {
		t.Errorf("left uncommitted: %s", out)
	}
}

// The edit and its check work out the same text on their own, for any input.
func TestMemoryEditMatchesItsCheck(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	text := func(n int) string {
		var b strings.Builder
		for range rnd.IntN(n) {
			b.WriteString([]string{"a", "b", "\n", "\n", " ", "- "}[rnd.IntN(6)])
		}
		return b.String()
	}
	for range 200_000 {
		cur, old, new := text(12), text(5), text(5)
		got, err := applyMemoryEdit("n.md", cur, old, new)
		want, werr := rederiveMemoryEdit(cur, old, new)
		if (err != nil) != (werr != nil) || got != want {
			t.Fatalf("%q: %q → %q: %q (%v), its check: %q (%v)", cur, old, new, got, err, want, werr)
		}
	}
}
