package core

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// A memory write is verified before it's committed (the 2026-12-16 incident: a write that
// appended garbage instead of removing a line reported "Saved"): agentMemoryChange checks
// the change it computed, commitMemory reads the file back before committing, and a write
// that didn't take is rolled back to its pre-call state with a loud error.

// maxMemoryContent caps a whole-file memory write: memory is small and line-based, so a
// tidy's rework of one file goes in a single verified call (memory_write), not in many
// one-line edits.
const maxMemoryContent = 64 << 10

// verifyMemoryEdit checks that next is really old→new applied to cur. It re-derives the
// append (an independent reading of applyMemoryEdit's append branch) and checks the
// replacements' marks: after a removal the old text is gone, after a change the new text is
// there and the old one isn't (unless the new text holds it). A mismatch means the change
// didn't take — a broken apply, or garbage written in its place.
func verifyMemoryEdit(rel, cur, old, new string, next string) error {
	rel = memRel(rel)
	switch {
	case old == "":
		want := cur
		if want != "" && !strings.HasSuffix(want, "\n") {
			want += "\n"
		}
		want += strings.TrimRight(new, "\n") + "\n"
		if next != want {
			return fmt.Errorf("Not saved: the append to %s didn't take: the file would hold something else than %q at its end. Read the file, then try again", rel, cut(strings.TrimSpace(new), 80))
		}
	case new == "":
		if strings.Contains(next, old) {
			return fmt.Errorf("Not saved: the removal from %s didn't take: %q is still in the file after it was removed. Read the file, then try again", rel, cut(old, 80))
		}
	case new != old:
		if !strings.Contains(next, new) {
			return fmt.Errorf("Not saved: the change to %s didn't take: %q isn't in the file after the edit. Read the file, then try again", rel, cut(new, 80))
		}
		if strings.Contains(next, old) && !strings.Contains(new, old) {
			return fmt.Errorf("Not saved: the replacement in %s didn't take: %q is still in the file after it was replaced. Read the file, then try again", rel, cut(old, 80))
		}
	}
	return nil
}

// toolCallFragment is a fragment of the harness's own tool-call markup that leaked into an
// argument (the 2026-12-16 incident wrote `</parameter >` and `<parameter=old>` into
// MEMORY.md). Writing one into memory corrupts the file, so it's refused, not sanitised:
// the caller re-sends the call in a form it means.
var toolCallFragment = regexp.MustCompile(`(?i)<\s*/?\s*(antml:[a-z_-]+|parameter|invoke|function_calls)\b`)

// memFragmentError tells the model how to reformat a call whose arguments hold a fragment.
func memFragmentError(f string) error {
	return fmt.Errorf("Not saved: this call's arguments hold a tool-call markup fragment (%q), so the call looks malformed. "+
		"Reformat the payload and try again: break the fragment across lines or describe it in words "+
		"(for example, \"a closing parameter tag\"), or make the change in smaller calls. Nothing was written", f)
}

// memDiffSummary is what a saved memory_edit/memory_write reports: the file's size before
// and after, the lines added and removed, and a short unified diff, so a surprise is
// visible at once instead of at the next read.
func memDiffSummary(rel, before, after string, existed bool) string {
	verb := "changed"
	if !existed {
		verb = "created"
	}
	added, removed := lineCounts(before, after)
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s: %d → %d bytes, %d → %d lines (+%d added, −%d removed)\n",
		memRel(rel), verb, len(before), len(after), countLines(before), countLines(after), added, removed)
	if d := lineDiff(before, after, 2); d != "" {
		if ls := strings.Split(d, "\n"); len(ls) > 40 {
			d = strings.Join(ls[:40], "\n") + fmt.Sprintf("\n… %d more diff lines", len(ls)-40)
		}
		b.WriteString(d)
	}
	return b.String()
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// lineCounts is how many lines after holds that before doesn't (added) and the other way
// round (removed), counting a line as many times as it appears.
func lineCounts(before, after string) (added, removed int) {
	have := map[string]int{}
	for _, l := range strings.Split(before, "\n") {
		have[l]++
	}
	for _, l := range strings.Split(after, "\n") {
		if have[l] > 0 {
			have[l]--
		} else {
			added++
		}
	}
	for _, c := range have {
		removed += c
	}
	return added, removed
}

// archivedVerbatim: the line stands, word for word (spaces at its ends aside), in an
// archive/ file now. A tidy retires a fact by archiving it first, whenever that happened:
// the fact is kept, searchable, so dropping it from MEMORY.md loses nothing.
func (e *Engine) archivedVerbatim(projectID, line string) bool {
	want := strings.TrimSpace(line)
	if want == "" {
		return false
	}
	files, _ := filepath.Glob(filepath.Join(e.memoryDir(projectID), archiveDir+"*.md"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			if strings.TrimSpace(l) == want {
				return true
			}
		}
	}
	return false
}
