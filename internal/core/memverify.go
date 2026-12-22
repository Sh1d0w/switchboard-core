package core

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Memory writes are verified before they're committed (the 2026-12-16 incident: a write
// reported "Saved" while the file held something else): agentMemoryChange checks the computed
// edit, commitMemory reads the file back, and a write that didn't take is rolled back.

// maxMemoryContent caps a whole-file write: memory is small and line-based, so a tidy's rework
// of one file goes in a single verified call, not in many one-line edits.
const maxMemoryContent = 64 << 10

// memLineWarnLen is the length over which a line a call writes into MEMORY.md or RULES.md earns
// a warning in the result (never a refusal): memory is one bullet per row, and a longer line is
// prose that belongs in notes/.
const memLineWarnLen = 240

// memLineWarning is the length warning a memory_write's result carries: every line of the
// content over memLineWarnLen — the whole file is what the call writes. notes/ and archive/ are
// exempt — they hold the detail and the verbatim text.
func memLineWarning(rel, written string) string {
	rel = memRel(rel) // (as safeMemPath resolves it: "./MEMORY.md" is MEMORY.md)
	if rel != indexFile && rel != rulesFile {
		return ""
	}
	var long []string
	for _, l := range strings.Split(strings.TrimRight(written, "\n"), "\n") {
		l = strings.TrimSuffix(l, "\r") // (CRLF is allowed: the \r is not part of the line)
		if utf8.RuneCountInString(l) > memLineWarnLen {
			long = append(long, l)
		}
	}
	return memLineWarn(rel, long)
}

// memLineWarningEdit is the length warning a memory_edit's result carries: the over-long lines
// it results in that the file didn't hold before — the lines it adds and the lines it rewrites
// (replacing part of a line keeps the rest of it, so only the result shows those).
func memLineWarningEdit(rel, cur, next string) string {
	rel = memRel(rel)
	if rel != indexFile && rel != rulesFile {
		return ""
	}
	had := map[string]bool{}
	for _, l := range strings.Split(cur, "\n") {
		had[strings.TrimSuffix(l, "\r")] = true
	}
	var long []string
	for _, l := range strings.Split(strings.TrimRight(next, "\n"), "\n") {
		l = strings.TrimSuffix(l, "\r")
		if !had[l] && utf8.RuneCountInString(l) > memLineWarnLen {
			long = append(long, l)
		}
	}
	return memLineWarn(rel, long)
}

// memLineWarn is the warning itself: the over-long lines of a change to MEMORY.md or RULES.md,
// pointing at notes/. It never refuses — the write stands.
func memLineWarn(rel string, long []string) string {
	if len(long) == 0 {
		return ""
	}
	longest := 0
	for _, l := range long {
		if r := utf8.RuneCountInString(l); r > longest {
			longest = r
		}
	}
	noun, verb := "line", "is"
	if len(long) != 1 {
		noun, verb = "lines", "are"
	}
	return fmt.Sprintf("Note: %d %s you wrote to %s %s over %d characters (longest: %d). Memory is one bullet per row: "+
		"move the detail into notes/<topic>.md and keep the gist and a pointer to the note. The write stands.",
		len(long), noun, rel, verb, memLineWarnLen, longest)
}

// verifyMemoryEdit checks that next is really old→new applied to cur: it re-derives the
// expected result independently of applyMemoryEdit and compares. A mismatch means the change
// didn't take as asked — a broken apply, or garbage computed in its place.
func verifyMemoryEdit(rel, cur, old, new string, next string) error {
	want, err := rederiveMemoryEdit(cur, old, new)
	if err != nil {
		return err // (applyMemoryEdit refuses the same edit: not reached when the change ran)
	}
	if next != want {
		return fmt.Errorf("Not saved: the edit to %s didn't take: the file would hold something else than the edit asks for. Read the file, then try again", memRel(rel))
	}
	return nil
}

// rederiveMemoryEdit computes what cur becomes when old becomes new, without going through
// applyMemoryEdit: an empty old appends new as a line; otherwise old (exactly once) is
// replaced, removing a whole line takes its line break with it, and a line break at old's or
// new's end neither joins lines nor adds a blank one.
func rederiveMemoryEdit(cur, old, new string) (string, error) {
	if old == "" {
		if strings.TrimSpace(new) == "" {
			return "", fmt.Errorf("`old` and `new` are both empty")
		}
		if cur != "" && !strings.HasSuffix(cur, "\n") {
			cur += "\n"
		}
		return cur + strings.Trim(new, "\n") + "\n", nil
	}
	if strings.TrimSpace(old) == "" {
		return "", fmt.Errorf("`old` is only whitespace")
	}
	if n := strings.Count(cur, old); n != 1 {
		if n == 0 {
			return "", fmt.Errorf("the text to replace isn't in the file (read it again: it may have changed)")
		}
		return "", fmt.Errorf("the text to replace occurs %d times in the file: include more of the surrounding text", n)
	}
	i := strings.Index(cur, old)
	end := i + len(old)
	br := func(at int) bool { return at >= 0 && at < len(cur) && cur[at] == '\n' }
	opens, closes := old[0] == '\n', old[len(old)-1] == '\n' // old holds the line break before, after it
	if !closes && br(end) && strings.HasSuffix(new, "\n") {
		new = new[:len(new)-1]
	}
	if new == "" {
		if (i == 0 || br(i-1)) && !closes && br(end) {
			end++ // a whole line removed: its line break goes too
		}
		if (opens || closes) && i > 0 && !br(i-1) && end < len(cur) && !br(end) {
			new = "\n"
		}
		return cur[:i] + new + cur[end:], nil
	}
	if opens && new[0] != '\n' && i > 0 {
		new = "\n" + new
	}
	if closes && new[len(new)-1] != '\n' {
		new += "\n"
	}
	return cur[:i] + new + cur[end:], nil
}

// toolCallFragment: harness tool-call markup leaked into an argument (the 2026-12-16 incident
// wrote `</parameter >` and `<parameter=old>` into MEMORY.md): refused, not sanitised — the
// caller re-sends the call in a form it means. Legitimate markup like `<parameters>` is not
// refused (the \b keeps the stem from swallowing an s).
var toolCallFragment = regexp.MustCompile(`(?i)<\s*/?\s*(antml[:_-][a-z_-]+|parameter([_-][a-z_-]+)?|invoke([_-][a-z_-]+)?|function_calls?([_-][a-z_-]+)?|tool_calls?([_-][a-z_-]+)?|argument)\b`)

// memFragmentError tells the model how to reformat a call whose arguments hold a fragment.
func memFragmentError(f string) error {
	return fmt.Errorf("Not saved: this call's arguments hold a tool-call markup fragment (%q), so the call looks malformed. "+
		"Reformat the payload and try again: break the fragment across lines or describe it in words "+
		"(for example, \"a closing parameter tag\"), or make the change in smaller calls. Nothing was written", f)
}

const maxDiffShown = 8000 // characters of a diff in a result

// memDiffSummary is what a saved memory_edit/memory_write reports: size and lines before and
// after, lines added and removed, and a short diff — a surprise is visible at once.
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
		b.WriteString(cut(d, maxDiffShown))
	} else {
		b.WriteString("Only the file's final line break changed.\n")
	}
	return b.String()
}

// withAttempt adds to a refused or failed change's error what the change would have done.
func withAttempt(err error, rel, cur, next string, existed bool) error {
	if checkOddCharacters(rel, cur, next) != nil {
		return err // (its characters aren't repeated)
	}
	return fmt.Errorf("%w\n\nAttempted change (not saved):\n%s", err, memDiffSummary(rel, cur, next, existed))
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	if strings.HasSuffix(s, "\n") {
		return strings.Count(s, "\n")
	}
	return strings.Count(s, "\n") + 1
}

// lineCounts is how many lines after holds that before doesn't (added) and the other way
// round (removed), counting a line as many times as it appears; the final line break is not a
// line (as in countLines and lineDiff), blank lines before it are.
func lineCounts(before, after string) (added, removed int) {
	have := map[string]int{}
	for _, l := range diffLines(before) {
		have[l]++
	}
	for _, l := range diffLines(after) {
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

// archivedLines: the trimmed, non-blank lines of every archive/ file, as a set. A tidy retires
// a fact by archiving it first, whenever that happened: the fact is kept, searchable, so
// dropping it from MEMORY.md loses nothing.
func (e *Engine) archivedLines(projectID string) map[string]bool {
	set := map[string]bool{}
	files, _ := filepath.Glob(filepath.Join(e.memoryDir(projectID), archiveDir+"*.md"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			if t := strings.TrimSpace(l); t != "" {
				set[t] = true
			}
		}
	}
	return set
}
