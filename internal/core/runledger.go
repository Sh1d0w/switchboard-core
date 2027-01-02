package core

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The run ledger: what a helper ran after it last changed a file, read from its tool calls
// since its task came. A report carries it to the parent as the run line, a field of the mail
// of Switchboard's own that the parent reads before the agent's frame (formatMail) and the
// apps show above the report; a report on changed files with nothing run since, or with a
// check failing last, is refused once per change, at most twice a task (verifyGate). Small
// models say "verified" on a compile, or on nothing; the line says what was actually run.
//
// What changes a file: a tool call after which the work tree's fingerprint differs from the
// one before it (the runner sends it with the call: runner/tree.ts), unless the files that
// changed are only documentation or build output, the command only ran a formatter, it moved
// the checkout to other commits (git checkout <branch>, git switch, git pull: HEAD moved with
// it), or it was a run that only changed files the agent never wrote itself (a test's
// coverage report, a build's binary, a lock file: the run's output). Files in /tmp,
// /work/.scratch or ignored by git aren't in the fingerprint; a commit doesn't change it. The
// call that changed it is the change, not a run, even when it ran tests after the edit on the
// same line. Without a fingerprint (an older runner, or a work tree too big to fingerprint in
// time) the change is guessed from the call: an edit tool, or a shell command that writes
// (classifyShell), as before; so is an edit tool's change git didn't see (a file in a nested
// repository). What runs: a shell command that changed nothing (or only its own output) and
// isn't only reads (git, ls, cat, grep, find, sed -n…), housekeeping or formatters. The
// watchdog (progress.go) takes its "changed a file" from the same workState.

// toolStep is a finished tool call as the runner reports it (tool_call event).
type toolStep struct {
	Title, Kind, Status, Input, Output string
	Exit                               *int     `json:"exit"` // a shell command's (nil: not known, or it was stopped)
	TimedOut                           bool     `json:"timed_out"`
	Stopped                            bool     `json:"stopped"`      // its exit is null, not for a timeout (aborted)
	Tree                               string   `json:"tree"`         // the work tree's fingerprint after it ("" none)
	Head                               string   `json:"head"`         // the repositories' HEAD after it ("" none)
	TreeChanged                        []string `json:"tree_changed"` // the files that changed it ("repo/path", "repo/dir/" for many; capped)
	TreeMore                           int      `json:"tree_more"`    // ... and how many more (or it couldn't tell)
	TreeSkipped                        string   `json:"tree_skipped"` // why there's no fingerprint
}

// noFiles: tool calls that change no file (OpenCode's kinds; Switchboard's own tools work on
// the server). The runner sends no fingerprint after them.
var noFiles = setOf("read", "search", "fetch", "think")

func changesNoFiles(s toolStep) bool {
	return noFiles[s.Kind] || strings.HasPrefix(s.Title, "switchboard_")
}

// nextTree is the work tree's known fingerprint after a call: its own; unknown after a call
// that may have changed files and came without one (tree_skipped), so the next fingerprint
// isn't compared with one from before it (which would blame the next call for its change).
func nextTree(known string, s toolStep) string {
	switch {
	case s.Tree != "":
		return s.Tree
	case changesNoFiles(s):
		return known
	}
	return ""
}

// nextHead is nextTree for HEAD (sent with a skipped tree too).
func nextHead(known string, s toolStep) string {
	switch {
	case s.Head != "":
		return s.Head
	case changesNoFiles(s):
		return known
	}
	return ""
}

// workState is what's known of the work before a call: the work tree's fingerprint, its HEAD,
// and the paths the agent itself wrote ("repo/path": edit tools' files, and those a command
// that changed the work changed).
type workState struct {
	tree, head string
	own        map[string]bool
}

// started takes a turn's start (run_started): its fingerprint, or none known when the runner
// skipped it; one without either (a compaction's) leaves what's known.
func (w *workState) started(s toolStep) {
	if s.Tree != "" || s.TreeSkipped != "" {
		w.tree = s.Tree
	}
	if s.Head != "" || s.TreeSkipped != "" {
		w.head = s.Head
	}
}

// passed takes a call from before the task (its fingerprint only).
func (w *workState) passed(s toolStep) {
	w.tree, w.head = nextTree(w.tree, s), nextHead(w.head, s)
}

// step takes a call: what it changed, then what's known after it.
func (w *workState) step(s toolStep) workChange {
	c := changeOf(*w, s)
	if w.own == nil {
		w.own = map[string]bool{}
	}
	if c.treeMoved && !c.runOutput && !c.gitMove {
		for _, p := range s.TreeChanged {
			w.own[p] = true
		}
	}
	if c.edit && s.Status == "completed" {
		if p := ownPath(editPath(s.Title, s.Input)); p != "" {
			w.own[p] = true
		}
	}
	w.passed(s)
	return c
}

// ownPath: a file's path as the fingerprint names it ("/work/app/x.go" → "app/x.go").
func ownPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || scratchFile(p) {
		return ""
	}
	if strings.HasPrefix(p, "/") {
		return strings.TrimPrefix(path.Clean(p), "/work/")
	}
	return strings.TrimPrefix(path.Clean(p), "./")
}

// owns: one of these changed paths is (or is under, or holds) one the agent wrote.
func (w workState) owns(paths []string) bool {
	for _, p := range paths {
		for o := range w.own {
			if p == o || strings.HasSuffix(p, "/"+o) || (strings.HasSuffix(o, "/") && strings.HasPrefix(p, o)) ||
				(strings.HasSuffix(p, "/") && strings.HasPrefix(o, p)) {
				return true
			}
		}
	}
	return false
}

// workChange is what a call did to the work: the one reading, for the ledger and the watchdog.
type workChange struct {
	changed   bool        // the agent changed the work (the ledger's change)
	measured  bool        // the fingerprint says so (else it was guessed from the call)
	treeMoved bool        // the fingerprint moved (whatever moved it)
	runOutput bool        // ... and only a run's output changed: files the agent never wrote (a run, not a change)
	gitMove   bool        // the checkout moved to other commits (not the agent's change)
	edit      bool        // an edit tool
	sh        *shellClass // a shell command's reading
}

// restoreOut: git checkout said it put files back ("Updated 2 paths from the index").
var restoreOut = lazyRegexp(`Updated \d+ paths? from`)

// changeOf: what this call did to the work, from what's known before it.
func changeOf(w workState, s toolStep) workChange {
	var c workChange
	if s.Kind == "execute" {
		sh := classifyShell(s.Title, argOf(s.Input, "workdir", "cwd"))
		c.sh = &sh
	} else {
		c.edit = parseInput(s.Input).isEdit(s.Kind)
	}
	switch {
	case s.Tree != "" && w.tree != "":
		c.measured = true
		if s.Tree == w.tree {
			// git saw nothing, but an edit tool wrote a file of a repository: one git can't see
			// into (a nested repository without a commit) or ignores. The call's word stands.
			if c.edit && s.Status == "completed" {
				p := editPath(s.Title, s.Input)
				c.changed = !scratchFile(p) && changesCode(p)
			}
			break
		}
		c.treeMoved = true
		switch {
		case c.sh != nil && c.sh.formatOnly:
		case c.sh != nil && c.sh.moves && !c.sh.writes && !c.sh.headOther && !w.ownScript(c.sh.scripts) && checkoutMoved(w, s, c.sh):
			c.gitMove = true // (not with a script of the agent's on the line: what that changes is its change)
		case c.sh != nil && c.sh.runs && !c.sh.writes && s.TreeMore == 0 && len(s.TreeChanged) > 0 && !w.owns(s.TreeChanged) && !w.ownScript(c.sh.scripts):
			c.runOutput = true // (a check's output: a coverage report, a binary, a lock file)
		default:
			c.changed = codeChanged(s.TreeChanged, s.TreeMore) || (c.edit && changesCode(editPath(s.Title, s.Input)))
		}
	case changesNoFiles(s):
		c.measured = s.Tree != ""
	case s.Status != "completed":
		if done := patchDone(s.Output); c.edit && len(done) > 0 { // (a patch that failed halfway)
			c.changed = slices.ContainsFunc(append(done, mayHaveMoved(s)...), changesCode)
		}
	case c.sh != nil:
		c.changed = c.sh.writes || (c.sh.moves && restoreOut.MatchString(s.Output))
		c.gitMove = !c.changed && c.sh.moves && !c.sh.headOther && s.Head != "" && w.head != "" && s.Head != w.head
	case c.edit:
		c.changed = changesCode(editPath(s.Title, s.Input))
	}
	return c
}

// checkoutMoved: a command that changed the work tree with git checkout/switch/pull (and
// nothing else that writes or moves HEAD) moved the checkout to other commits, rather than
// putting files back (git checkout b.go): HEAD moved. Without HEAD (an older runner) its
// argument says: a path (`.`, `./x`, `dir/`, a pattern) or the files git updated or changed
// (`Updated 1 path from the index`; every changed file is it, or under it) put files back.
func checkoutMoved(w workState, s toolStep, sh *shellClass) bool {
	if s.Head != "" && w.head != "" {
		return s.Head != w.head
	}
	if restoreOut.MatchString(s.Output) {
		return false
	}
	for _, a := range sh.moveArgs {
		if namesAll(a, s.TreeChanged) {
			return false
		}
	}
	return true
}

// namesAll: every changed path ("repo/path") is the file a, or under it.
func namesAll(a string, paths []string) bool {
	a = strings.TrimSuffix(strings.TrimPrefix(path.Clean(a), "./"), "/")
	if len(paths) == 0 || a == "" {
		return false
	}
	for _, p := range paths {
		_, rel, _ := strings.Cut(strings.TrimSuffix(p, "/"), "/")
		if !(rel == a || strings.HasPrefix(rel, a+"/") || strings.HasSuffix(rel, "/"+a) || strings.Contains(rel, "/"+a+"/")) {
			return false
		}
	}
	return true
}

// ownScript: a command runs a script the agent wrote, or one outside the repositories (a
// patch script in /tmp): what it changes is the agent's change, not a check's output.
func (w workState) ownScript(scripts []string) bool {
	for _, sc := range scripts {
		if scratchFile(sc) {
			return true
		}
		if p := ownPath(sc); p != "" && w.owns([]string{p}) {
			return true
		}
	}
	return false
}

// codeChanged: the files that changed the fingerprint are more than documentation and build
// output (or the runner couldn't say which).
func codeChanged(paths []string, more int) bool {
	if more > 0 || len(paths) == 0 {
		return true
	}
	for _, p := range paths {
		if !docFile.MatchString(p) && !notCodePath(p) {
			return true
		}
	}
	return false
}

type ledgerRun struct {
	Step     int
	Cmd      string
	Exit     *int // nil: not known (an older runner, or the command was stopped)
	TimedOut bool
	Stopped  bool   // the shell tool stopped it, not for a timeout: no exit
	Failed   bool   // the tool call itself failed (stopped, refused): no verdict on the check
	Own      bool   // the exit is the check's own: nothing comes after it on the line
	AndAfter bool   // only "&& …" comes after it: an exit 0 is still the whole chain's success
	After    string // what comes right after it on the line: | || ; & && ("" nothing)
}

// verdict: "pass", "fail", "stopped" (timed out, or stopped with no exit: it shows nothing)
// or "" (can't tell: no exit from an older runner, or a pipe or list after it).
func (r ledgerRun) verdict() string {
	switch {
	case r.TimedOut, r.Stopped: // (stopped: a failed tool call too, when the runner says the shell stopped it)
		return "stopped"
	case r.Failed:
		return ""
	case r.Exit == nil:
		return ""
	case *r.Exit == 0 && (r.Own || r.AndAfter):
		return "pass"
	case *r.Exit != 0 && r.Own:
		return "fail"
	}
	return ""
}

type runLedger struct {
	Since      int64  // the task's arrival (event id)
	Steps      int    // tool calls since
	ChangeStep int    // the last file change (0: none in this task)
	ChangeID   int64  // its event id
	ChangeCmd  string // the shell command that made it ("" an edit tool)
	// FirstChangeID: the task's first file change; UIChangeID: its last change that may touch the
	// user interface (proofGate: a picture from before it is stale); ReviewID: its last load of the
	// code-review skill (reviewGate). Event ids, 0 for none.
	FirstChangeID, UIChangeID, ReviewID int64
	// UIFiles: the user-interface files the task's changes are known to touch (a change whose
	// files aren't known counts in UIChangeID, not here)
	UIFiles   []string
	UIKnownID int64 // the last change known to touch UIFiles (a picture after it shows them)
	// ChangeByGit: the last change was git's own work (git checkout -- f, stash pop, revert,
	// reset --hard, merge…): the user's "undo that" in a plain chat, not new code to verify
	ChangeByGit bool
	LastID      int64          // the newest event read
	changes     []ledgerChange // every change of the task's, oldest first (stages.go)
	headID      int64          // the newest step that may have committed something, a merge of the base aside
	oldest      int64          // the oldest event read; cut: older ones were left out
	cut         bool
	exercised   bool     // it ran something that does more than build or lint
	wrote       []string // code it wrote itself that isn't a test's
	edited      []string // ... with an edit tool, which names its files (a command's may be another writer's)
	Runs        []ledgerRun
	MovedAfter  bool // the checkout moved to other commits after the last run
	work        workState
}

// ledgerChange is one change of the chat's code: by a consult agent it asked (by), or noticed
// after a call that itself writes nothing (idle: a read, the todo list).
type ledgerChange struct {
	id    int64
	by    string
	idle  bool
	files []string // the code files it is known to have changed (none: not known, or not all)
	merge bool     // git merged another branch in, and nothing else
	base  string   // ... from the repository's own remote, as its base is: that branch of it
}

// codeFilesOf: the code files a step changed, as repo/path (nil: they aren't all known).
func codeFilesOf(s toolStep, c workChange) []string {
	files := s.TreeChanged
	if len(files) == 0 && c.edit {
		files = []string{strings.TrimPrefix(editPath(s.Title, s.Input), "/work/")}
	}
	if s.TreeMore > 0 {
		return nil
	}
	if slices.ContainsFunc(files, func(f string) bool { return strings.HasSuffix(f, "/") }) { // (grouped by directory)
		return nil
	}
	return onlyCode(files)
}

var (
	mergeCmd = regexp.MustCompile(`\bgit\b[^;&|]*\b(merge|pull)\b`)
	// (the whole line: nothing else on it may bring or commit anything, nor a pipe hide a conflict)
	baseMerge  = regexp.MustCompile(`^\s*(?:cd [\w./-]+\s*(?:&&|;)\s*)?(?:git fetch(?: [\w./-]+)*\s*(?:&&|;)\s*)?git (?:-C [\w./-]+ )?merge(?: --no-edit| --no-ff| --ff| -q| --quiet)* upstream/([\w./-]+)(?: --no-edit)?(?:\s*2>&1)?\s*$`)
	notMerging = regexp.MustCompile(`\b(revert|reset|checkout|restore|rm|mv|switch|stash|rebase|am|apply|cherry-pick)\b`)
)

func mergeOnly(cmd string) bool {
	return gitOnly(cmd) && mergeCmd.MatchString(cmd) && !notMerging.MatchString(cmd)
}

func onlyCode(files []string) (out []string) {
	for _, f := range files {
		if changesCode(f) {
			out = append(out, f)
		}
	}
	return out
}

const ledgerEvents = 2000

// lastFromParent is the event id of the newest message the helper's parent sent it: its task,
// or more work on it (0: none seen).
func (e *Engine) lastFromParent(t *store.Thread) int64 {
	var last int64
	if evs, err := e.st.RecentEvents(t.ID, []string{"agent_message"}, 200); err == nil {
		for _, ev := range evs {
			var p struct{ From, To string }
			if json.Unmarshal(ev.Payload, &p) == nil && p.To == t.ID && p.From == t.ParentID {
				last = ev.ID
			}
		}
	}
	return last
}

// taskStart is the event id of the helper's current task's arrival (0: none seen).
func (e *Engine) taskStart(t *store.Thread) int64 {
	var since int64
	if evs, err := e.st.RecentEvents(t.ID, []string{"agent_message"}, 200); err == nil {
		for _, ev := range evs {
			var p struct{ Kind, To string }
			if json.Unmarshal(ev.Payload, &p) == nil && p.Kind == "task" && p.To == t.ID {
				since = ev.ID
			}
		}
	}
	return since
}

// ledgerOf reads a helper's tool calls since its task came (and the work tree's fingerprint
// before: the turns' starts carry it too).
func (e *Engine) ledgerOf(t *store.Thread) runLedger {
	return e.ledgerSince(t, e.taskStart(t))
}

// ledgerSince: the ledger of the chat's tool calls after event `since` (a plain chat's: since the
// user's message that started the turn).
func (e *Engine) ledgerSince(t *store.Thread, since int64) runLedger {
	led, _ := e.ledgerRead(t, since)
	return led
}

// ledgerRead is ledgerSince telling the store failing.
func (e *Engine) ledgerRead(t *store.Thread, since int64) (runLedger, error) {
	led := runLedger{Since: since}
	evs, err := e.st.RecentEvents(t.ID, []string{"tool_call", "run_started", "consult_changes"}, ledgerEvents)
	if err != nil {
		return led, err
	}
	if len(evs) > 0 {
		led.oldest, led.cut = evs[0].ID, len(evs) == ledgerEvents
	}
	for _, ev := range evs {
		var s toolStep
		if json.Unmarshal(ev.Payload, &s) != nil {
			continue
		}
		switch {
		case ev.Type == "consult_changes": // a consult agent's changes to this chat's work (consult.go): its change (D7)
			if ev.ID > led.Since {
				var c struct {
					Consult     string
					Edited, Ran []string
				}
				_ = json.Unmarshal(ev.Payload, &c)
				led.consultChanged(append(c.Edited, c.Ran...), ev.ID, c.Consult)
			}
		case ev.Type == "run_started":
			led.work.started(s)
		case ev.ID <= led.Since:
			led.work.passed(s)
		default:
			led.LastID = max(led.LastID, ev.ID)
			led.Steps++
			led.add(s, ev.ID)
		}
	}
	return led, nil
}

// codeReviewLoad: the step loaded the code-review skill (named as the skill tool reads it).
func (s toolStep) codeReviewLoad() bool {
	return s.Title == "switchboard_skill" && s.Status == "completed" && strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(argOf(s.Input, "name")), "/"), "code-review")
}

// add takes one tool call (event id) into the ledger (step led.Steps).
func (led *runLedger) add(s toolStep, id int64) {
	if s.codeReviewLoad() {
		led.ReviewID = id
	}
	headWas := led.work.head
	c := led.work.step(s)
	base := ""
	if m := baseMerge.FindStringSubmatch(s.Title); m != nil && c.sh != nil && mergeOnly(s.Title) && (s.Exit == nil || *s.Exit == 0) {
		base = m[1]
	}
	if base == "" && (c.sh != nil && c.sh.headOther || s.Head != "" && headWas != "" && s.Head != headWas) {
		led.headID = id
	}
	if c.changed {
		idle := !c.edit && (c.sh == nil || !c.sh.writes && !c.sh.runs && !c.sh.moves && !c.sh.headOther)
		led.changes = append(led.changes, ledgerChange{id: id, idle: idle, files: codeFilesOf(s, c), merge: c.sh != nil && mergeOnly(s.Title), base: base})
		led.took(s, c)
	}
	if s.Status == "completed" && (s.Title == "switchboard_record" || c.sh != nil && c.sh.runs && !buildOnly(s.Title)) {
		led.exercised = true
	}
	if c.gitMove {
		led.MovedAfter = len(led.Runs) > 0
	}
	if c.changed {
		if led.FirstChangeID == 0 {
			led.FirstChangeID = id
		}
		if touchesUI(s) {
			led.UIChangeID = id
			for _, f := range uiFilesOf(s) {
				led.UIKnownID = id
				if !hasPath(led.UIFiles, f) {
					led.UIFiles = append(led.UIFiles, f)
				}
			}
		}
		led.ChangeByGit = c.sh != nil && gitOnly(s.Title)
		led.ChangeStep, led.ChangeID, led.Runs, led.ChangeCmd, led.MovedAfter = led.Steps, id, nil, "", false
		if c.sh != nil {
			led.ChangeCmd = s.Title
		}
		// (measured: the call that changed the files is the change. Guessed: a run after the
		// write on the same line checks it; one before it checks nothing of it)
		if c.measured || c.sh == nil || !c.sh.runAfterWrite {
			return
		}
	}
	if c.sh != nil && c.sh.runs {
		led.Runs = append(led.Runs, ledgerRun{Step: led.Steps, Cmd: s.Title, Exit: s.Exit, TimedOut: s.TimedOut, Stopped: s.Stopped,
			Failed: s.Status == "failed", Own: c.sh.own, AndAfter: c.sh.andAfter, After: c.sh.after})
		led.MovedAfter = false
	}
}

// consultChanged takes a consult agent's changes (its report, or its end): a change of the
// chat's own work that its checks must cover again (D7: the consult's runs don't count). The
// work tree's fingerprint from before them no longer holds.
func (led *runLedger) consultChanged(files []string, id int64, by string) {
	led.LastID = max(led.LastID, id)
	led.work.tree, led.work.head = "", ""
	if !codeChanged(files, 0) {
		return
	}
	led.changes = append(led.changes, ledgerChange{id: id, by: by, files: onlyCode(files)})
	led.Steps++ // (a step of its own: ChangeStep 0 would read as no change)
	if led.FirstChangeID == 0 {
		led.FirstChangeID = id
	}
	if s := (toolStep{Kind: "other", TreeChanged: files}); touchesUI(s) {
		led.UIChangeID = id
		for _, f := range uiFilesOf(s) {
			led.UIKnownID = id
			if !hasPath(led.UIFiles, f) {
				led.UIFiles = append(led.UIFiles, f)
			}
		}
	}
	led.ChangeStep, led.ChangeID, led.Runs, led.ChangeCmd, led.MovedAfter, led.ChangeByGit = led.Steps, id, nil, "", false, false
}

// took notes the code a change's own call wrote, tests aside; any other call only noticed another writer's.
func (led *runLedger) took(s toolStep, c workChange) {
	var named, moved []string                                          // the files an edit names; those that changed as the call ran
	compared := c.measured || len(s.TreeChanged) > 0 || s.TreeMore > 0 // (not a turn's first fingerprint after a skipped one)
	switch {
	case c.edit:
		named = []string{editPath(s.Title, s.Input)}
		if patchArg.MatchString(s.Input) {
			named, moved = patchFiles(s, compared)
		}
		if s.Status != "completed" && s.TreeMore == 0 { // (it may have written before it failed: those of its files that did change)
			for _, f := range named {
				if (workState{own: map[string]bool{workFile(f): true}}).owns(s.TreeChanged) {
					moved = append(moved, f)
				}
			}
			done := patchDone(s.Output)
			if !compared && len(done) > 0 {
				done = append(done, mayHaveMoved(s)...)
			}
			named = done
		}
	case c.sh != nil && c.sh.writes:
		moved = s.TreeChanged
	}
	note := func(to *[]string, files []string) {
		for _, f := range files {
			if changesCode(f) && !notCodePath(f) && !testFile.MatchString(f) && !testName.MatchString(f) && !hasPath(*to, f) {
				*to = append(*to, strings.TrimPrefix(f, "/work/"))
			}
		}
	}
	note(&led.edited, named)
	note(&led.wrote, named)
	note(&led.wrote, moved)
}

// patchFiles: the files a patch names, its title when its record can't say, and those that changed as it ran when they may be its own.
func patchFiles(s toolStep, compared bool) (named, moved []string) {
	title := []string{editPath(s.Title, s.Input)}
	whole := parseInput(s.Input).ok
	files, all := patchWrote(s, whole)
	mayMove := strings.Contains(s.Output, "\nM ") // (a move's output doesn't list what it took away)
	switch {
	case whole && all:
		return files, nil
	case whole, s.TreeMore > 0:
		return title, nil
	case all && !mayMove:
		return files, nil
	case compared:
		return files, s.TreeChanged
	case all:
		return append(files, title...), nil
	}
	return title, nil
}

// patchWrote: the files a patch names, and whether that's all of them (its output lists them when its long input is cut).
func patchWrote(s toolStep, whole bool) (files []string, all bool) {
	for _, f := range patchedFiles(s.Input, whole) {
		files = append(files, workFile(f))
	}
	if whole && len(files) > 0 {
		return files, true
	}
	_, list, ok := strings.Cut(s.Output, "Updated the following files:\n")
	list, _, _ = strings.Cut(list, "\ndiff ")  // (the runner's lines)
	if !ok || strings.Contains(list, "\n…(") { // (the runner cut the list)
		return files, false
	}
	list, _, _ = strings.Cut(list, "\n\n") // (a note of Switchboard's)
	named := files
	for _, l := range strings.Split(strings.TrimSpace(list), "\n") {
		if len(l) < 3 || !strings.Contains("AMD", l[:1]) || l[1] != ' ' {
			return files, false
		}
		named = append(named, workFile(l[2:]))
	}
	return named, true
}

// patchDone: the files a patch that failed says it had written.
func patchDone(output string) (files []string) {
	_, list, ok := strings.Cut(output, "Completed before failure: ")
	if !ok {
		return nil
	}
	list, _, _ = strings.Cut(list, "\n")
	for _, f := range strings.Split(list, ", ") {
		files = append(files, workFile(f))
	}
	return files
}

// mayHaveMoved: what a patch that failed halfway may have moved away: its error names only where a file went.
func mayHaveMoved(s toolStep) []string {
	if !parseInput(s.Input).ok {
		return []string{editPath(s.Title, s.Input)}
	}
	if !strings.Contains(s.Input, "*** Move to: ") {
		return nil
	}
	files, _ := patchWrote(s, true)
	return files
}

// workFile: a file as the work tree's fingerprint names it ("app/x.go"), or its whole path outside the repositories.
func workFile(p string) string {
	if !strings.HasPrefix(p, "/") {
		p = path.Join("/work", p)
	}
	if scratchFile(p) {
		return p
	}
	return strings.TrimPrefix(path.Clean(p), "/work/")
}

var testName = lazyRegexp(`(?i)(_test\.[a-z]+|(^|/)(test_[^/]+|conftest)\.py|(Test|Tests|Spec)\.(kt|java|swift|cs))$`)

// touchesUI: a file change that may touch the user interface. Not knowing which files changed
// (a long list cut short, a folder, no fingerprint) counts as touching it.
func touchesUI(s toolStep) bool {
	files := append([]string(nil), s.TreeChanged...)
	if s.Kind == "edit" {
		files = append(files, editPath(s.Title, s.Input))
	}
	if len(files) == 0 || s.TreeMore > 0 {
		return true
	}
	for _, f := range files {
		if strings.HasSuffix(f, "/") || (uiFile.MatchString(f) && !testFile.MatchString(f) && !notCodePath(f)) {
			return true
		}
	}
	return false
}

// uiFilesOf: the user-interface files a change is known to have touched.
func uiFilesOf(s toolStep) []string {
	files := append([]string(nil), s.TreeChanged...)
	if s.Kind == "edit" {
		files = append(files, editPath(s.Title, s.Input))
	}
	var ui []string
	for _, f := range files {
		if !strings.HasSuffix(f, "/") && uiFile.MatchString(f) && !testFile.MatchString(f) && !notCodePath(f) {
			ui = append(ui, strings.TrimPrefix(f, "/work/")) // (as the work tree's paths read: repo/path)
		}
	}
	return ui
}

// hasPath: f is in files, as it is or as one's repository-relative tail (an edit tool's title
// may name web/x.css where the work tree says app/web/x.css).
func hasPath(files []string, f string) bool {
	for _, g := range files {
		if g == f || strings.HasSuffix(g, "/"+f) || strings.HasSuffix(f, "/"+g) {
			return true
		}
	}
	return false
}

// gitOnly: a command line whose only writes and runs are git's (git checkout -- x.go, git stash
// pop, git revert, git reset --hard, git merge), reads and cd around them.
func gitOnly(cmd string) bool {
	cwd := ""
	git := false
	for _, seg := range splitShell(cmd) {
		sc := classifySeg(seg, &cwd)
		if !sc.writes && !sc.runs && !sc.moves && !sc.headMoves {
			continue
		}
		if f := programOf(seg); len(f) == 0 || path.Base(f[0]) != "git" {
			return false
		}
		git = true
	}
	return git
}

// programOf: a simple command's fields from its program on: keywords, a group's ( or {,
// VAR=value assignments and wrappers (env, sudo, timeout 60, nice…) left out.
func programOf(seg shellSeg) []string {
	f := shellFields(seg.text)
	for {
		n := len(f)
		for len(f) > 0 && (shellKeywords[f[0]] || strings.Trim(f[0], "({") == "" || (strings.Contains(f[0], "=") && !strings.HasPrefix(f[0], "=") && !strings.HasPrefix(f[0], "-"))) {
			f = f[1:]
		}
		if len(f) > 0 && wrapperCmds[path.Base(f[0])] {
			w := path.Base(f[0])
			f = f[1:]
			for len(f) > 0 && (strings.HasPrefix(f[0], "-") || (w == "timeout" && f[0] != "" && f[0][0] >= '0' && f[0][0] <= '9') ||
				(w == "env" && strings.Contains(f[0], "="))) {
				f = f[1:]
			}
		}
		if len(f) == n {
			break
		}
	}
	if len(f) > 0 {
		f[0] = strings.TrimLeft(f[0], "({")
	}
	return f
}

// editPath is the file an edit tool changed: its filePath, else its title (OpenCode titles an
// edit with the file's path).
func editPath(title, input string) string {
	if p := argOf(input, "filePath", "file_path", "path"); p != "" {
		return p
	}
	return title
}

var argPatterns sync.Map // name → its pattern (argOf)

// argOf is the first of these string arguments in a tool call's input, found by a pattern:
// the runner cuts a long input short, past where JSON could parse it.
func argOf(input string, names ...string) string {
	for _, n := range names {
		re, ok := argPatterns.Load(n)
		if !ok {
			re, _ = argPatterns.LoadOrStore(n, regexp.MustCompile(`"`+regexp.QuoteMeta(n)+`"\s*:\s*"((?:[^"\\]|\\.)*)"`))
		}
		if m := re.(*regexp.Regexp).FindStringSubmatch(input); m != nil {
			var s string
			if json.Unmarshal([]byte(`"`+m[1]+`"`), &s) == nil && s != "" {
				return s
			}
		}
	}
	return ""
}

// docFile: documentation (and pictures), whose change needs no run: by its extension wherever
// it is, or a project's notice files. Not build or dependency files (CMakeLists.txt,
// requirements.txt), nor code in a docs folder, nor text a program reads (programText).
var docFile = docPattern{}

type docPattern struct{}

var docLike = lazyRegexp(`(?i)\.(md|mdx|markdown|rst|adoc|asciidoc|png|jpe?g|gif|webp)$|(^|/)(CHANGELOG|LICENSE|LICENCE|NOTICE|AUTHORS|CONTRIBUTORS)(\.(md|txt|rst))?$`)

// programText: markdown in a source tree's folders (prompts, skills, templates embedded in
// the program, test data) is the program's input, and its tests check it: a change to it
// needs a run as code does. A README, a changelog or licence there, or a docs folder, is still
// documentation.
// (Paths start with the repository's name, so a folder name that's also a common
// repository's, app or lib, doesn't count.)
var programText = lazyRegexp(`(?i)(^|/)(internal|src|pkg|cmd|prompts|skills|templates|testdata|fixtures|resources)/(.*/)?[^/]+\.(md|mdx|markdown)$`)
var docOnly = lazyRegexp(`(?i)(^|/)(README[^/]*|(CHANGELOG|CHANGES|LICENSE|LICENCE|NOTICE|AUTHORS|CONTRIBUTORS|CONTRIBUTING|SECURITY)(\.[a-z]+)?|docs?/.*)$`)

func (docPattern) MatchString(p string) bool {
	if !docLike.MatchString(p) {
		return false
	}
	return !programText.MatchString(p) || docOnly.MatchString(p)
}

// changesCode: a change to this file counts (not documentation, not a scratch file outside
// the repositories; an unknown path counts).
func changesCode(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return true
	}
	return !scratchFile(p) && !docFile.MatchString(p)
}

// ---- shell commands ----

type shellClass struct {
	writes, runs  bool
	runAfterWrite bool     // the last run comes after the last write on the line
	own, andAfter bool     // of the last run: nothing after it; only && after it
	after         string   // of the last run: the operator right after it
	formatOnly    bool     // it runs formatters and nothing else that writes or runs
	moves         bool     // it may move the checkout to other commits (git checkout <ref>, switch, pull)
	moveArgs      []string // ... the arguments of its git checkouts, which could be a ref or a file
	headOther     bool     // something else on it moves HEAD (a commit, a merge, a reset…)
	scripts       []string // the script files it runs (python3 x.py, ./gen.sh)
}

type shellSeg struct {
	text, body string // body: a heredoc's lines
	op         string // what follows it: && || | ; & or "" (end)
}

// splitShell cuts a command line into simple commands at && || | ; & and newlines (outside
// quotes), with each one's heredoc body. Rough, as it only has to tell runs from reads.
func splitShell(cmd string) []shellSeg {
	var segs []shellSeg
	var cur strings.Builder
	var heredocs []string // delimiters waiting for the line's end
	var body strings.Builder
	push := func(op string) {
		if s := strings.TrimSpace(cur.String()); s != "" || body.Len() > 0 {
			segs = append(segs, shellSeg{text: s, body: body.String(), op: op})
		} else if op != "" && len(segs) > 0 && segs[len(segs)-1].op == "" {
			segs[len(segs)-1].op = op
		}
		cur.Reset()
		body.Reset()
	}
	var quote byte
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if quote != 0 {
			cur.WriteByte(c)
			if c == '\\' && quote == '"' && i+1 < len(cmd) {
				i++
				cur.WriteByte(cmd[i])
			} else if c == quote {
				quote = 0
			}
			continue
		}
		switch {
		case c == '\'' || c == '"':
			quote = c
			cur.WriteByte(c)
		case c == '\\' && i+1 < len(cmd):
			if cmd[i+1] != '\n' {
				cur.WriteByte(c)
				cur.WriteByte(cmd[i+1])
			}
			i++
		case c == '<' && strings.HasPrefix(cmd[i:], "<<") && !strings.HasPrefix(cmd[i:], "<<<"):
			j := i + 2
			if j < len(cmd) && cmd[j] == '-' {
				j++
			}
			for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
				j++
			}
			k := j
			for k < len(cmd) && !strings.ContainsRune(" \t\n;&|<>()", rune(cmd[k])) {
				k++
			}
			if d := strings.Trim(cmd[j:k], `'"`); d != "" {
				heredocs = append(heredocs, d)
			}
			cur.WriteString(cmd[i:k])
			i = k - 1
		case c == '\n':
			// heredoc bodies follow the line they were opened on
			for _, d := range heredocs {
				for i+1 < len(cmd) {
					end := strings.IndexByte(cmd[i+1:], '\n')
					line := cmd[i+1:]
					if end >= 0 {
						line = cmd[i+1 : i+1+end]
					}
					if end < 0 {
						i = len(cmd) - 1
					} else {
						i += end + 1
					}
					if strings.TrimSpace(line) == d {
						break
					}
					body.WriteString(line)
					body.WriteByte('\n')
				}
			}
			heredocs = nil
			push(";")
		case c == '&' && strings.HasPrefix(cmd[i:], "&&"):
			push("&&")
			i++
		case c == '|' && strings.HasPrefix(cmd[i:], "||"):
			push("||")
			i++
		case c == '|':
			push("|")
		case c == ';':
			push(";")
		case c == '&' && (i+1 >= len(cmd) || cmd[i+1] != '>') && (i == 0 || cmd[i-1] != '>'):
			push("&")
		default:
			cur.WriteByte(c)
		}
	}
	push("")
	if len(segs) > 0 { // (a trailing newline or ; is no list)
		segs[len(segs)-1].op = ""
	}
	return segs
}

// shellFields splits a simple command into words (quotes removed).
func shellFields(s string) []string {
	var out []string
	var cur strings.Builder
	in := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				cur.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote, in = c, true
		case c == ' ' || c == '\t' || c == '\n':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteByte(c)
			in = true
		}
	}
	if in {
		out = append(out, cur.String())
	}
	return out
}

// redirects are a simple command's output redirection targets ("> f", ">> f", "2> f", "&> f";
// not 2>&1), read outside quotes: `echo ">>> done"` and `grep ">= 3" x.go` redirect nothing.
func redirects(s string) []string {
	var out []string
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		case c == '\\':
			i++
			continue
		case c == '\'' || c == '"':
			quote = c
			continue
		case c != '>' || (i > 0 && (s[i-1] == '-' || s[i-1] == '=')):
			continue
		}
		j := i + 1
		if j < len(s) && (s[j] == '>' || s[j] == '|') {
			j++
		}
		for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
			j++
		}
		w := shellFields(wordAt(s[j:]))
		i = j - 1
		if len(w) == 1 && !strings.HasPrefix(w[0], "&") {
			out = append(out, w[0])
		}
	}
	return out
}

// wordAt is the shell word at the start of s (quotes kept).
func wordAt(s string) string {
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case strings.IndexByte(" \t\n;&|<>()", c) >= 0:
			return s[:i]
		}
	}
	return s
}

var (
	// reads: commands that look at things (not a check, not a change); also housekeeping
	readCmds = setOf("git", "ls", "cat", "grep", "egrep", "fgrep", "rg", "ag", "ack", "find", "fd", "head", "tail", "sed", "awk", "wc",
		"echo", "printf", "pwd", "which", "type", "file", "stat", "tree", "less", "more", "true", "false", ":", "sort", "uniq",
		"cut", "tr", "jq", "yq", "diff", "cmp", "du", "df", "date", "sleep", "nl", "basename", "dirname", "realpath", "readlink",
		"test", "[", "[[", "xxd", "od", "hexdump", "column", "whoami", "id", "uname", "hostname", "ps", "pgrep", "history", "man", "env",
		"mkdir", "touch", "chmod", "ln", "rmdir", "mktemp", "rm", "cd", "pushd", "popd", "export", "source", ".", "set", "unset", "alias",
		"clear", "exit", "return", "wait", "kill", "pkill", "killall", "ss", "netstat", "lsof", "free", "nproc", "top", "strings", "base64",
		"sha256sum", "md5sum", "tac", "rev", "fold", "fmt", "paste", "join", "comm", "expand", "seq", "yes", "tput", "locale",
		"for", "done", "fi", "case", "esac", "function", "gh")
	// formatters: they change files, never behaviour (no run, and a change they make doesn't count)
	formatCmds = setOf("gofmt", "goimports", "prettier", "black", "isort", "rustfmt", "clang-format", "ktlint", "shfmt", "qmlformat")
	// keywords before a command, which is what counts (for's own words are reads)
	shellKeywords = setOf("do", "then", "else", "elif", "if", "while", "until", "!")
	// wrappers: the command they run is what counts (command -v is a read: see classifySeg)
	wrapperCmds = setOf("sudo", "time", "nice", "nohup", "timeout", "env", "xvfb-run", "exec", "stdbuf", "unbuffer", "command")
	// interpreters whose inline script may write files
	scriptCmds = setOf("python", "python3", "node", "perl", "ruby", "bun", "deno")
	// git subcommands that change the work tree's files (a fast-forward too: the work changes)
	gitWrites = setOf("apply", "am", "merge", "cherry-pick", "rebase", "pull", "revert", "mv", "rm", "checkout", "restore", "switch", "reset")
	// git's options that take a value before the subcommand
	gitValueOpts = setOf("-C", "-c", "--git-dir", "--work-tree", "--namespace", "--exec-path")
	scriptWrite  = lazyRegexp(`\.write\(|write_text\(|write_bytes\(|writeFileSync|writeFile\(|appendFileSync|open\([^)]*["'][wax]b?\+?["']|os\.replace|os\.rename|shutil\.(copy|move)|renameSync`)
	// writes to the terminal, which aren't files
	stdWrite    = lazyRegexp(`\b(sys\.|process\.)?std(out|err)\.write\(`)
	inlineFlag  = lazyRegexp(`^-[a-zA-Z]*[ceE]$`)
	perlInPlace = lazyRegexp(`^-[a-zA-Z]*i`)
	// not code: build and test output, logs, archives (pictures are docFile); by extension or
	// file name, or a directory of tools' output wherever it is
	notCode = lazyRegexp(`(?i)\.(ico|bmp|mp4|webm|log|out|o|a|so|class|jar|apk|aab|zip|tar|gz|tgz|pyc|prof|cov|lcov|info|tsbuildinfo)$` +
		`|(^|/)junit[^/]*\.xml$|(^|/)(\.nyc_output|\.pytest_cache|__pycache__|node_modules)(/|$)`)
	// ... and a test report's directory: at a repository's top always; deeper, not the source
	// files in one, as a package can be named so (Go's cmd/internal/coverage). Report tools
	// write JavaScript and stylesheets for their pages (Istanbul's sorter.js, coverage.py's
	// htmlcov), never these.
	reportDir    = lazyRegexp(`(?i)(^|/)(coverage|test-results|htmlcov)(/|$)`)
	topReportDir = lazyRegexp(`(?i)^(/work/)?[^/]+/(coverage|test-results|htmlcov)(/|$)`)
	reportSource = lazyRegexp(`(?i)\.(go|py|pyi|ts|tsx|rs|java|kt|kts|swift|c|cc|cpp|cxx|h|hh|hpp|cs|fs|rb|php|scala|` +
		`dart|lua|ex|exs|zig|vue|svelte|qml|sh|bash|sql|m|mm|proto)$`)
	// ... and a build's output directory at a repository's top (build/, dist/, target/): deeper,
	// a directory of that name is often code (internal/build)
	outDir = lazyRegexp(`^(/work/)?[^/]+/(build|dist|target)(/|$)`)
)

// notCodePath: a file (a changed path "repo/path", or a path a command writes) that is build
// or test output, not code.
func notCodePath(p string) bool {
	return notCode.MatchString(p) || outDir.MatchString(p) || topReportDir.MatchString(p) || (reportDir.MatchString(p) && !reportSource.MatchString(p))
}

// argsOf: a command's arguments that aren't options or redirections (2>&1, >/dev/null, > f);
// "-" (git's previous branch, stdin) is one when keepDash.
func argsOf(args []string, keepDash bool) []string {
	var ps []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if (strings.HasPrefix(a, "-") && !(keepDash && a == "-")) || strings.ContainsAny(a, "<>") {
			if a == ">" || a == ">>" || a == "2>" || a == "2>>" || a == "&>" || a == "&>>" || a == "1>" || a == "<" {
				i++
			}
			continue
		}
		ps = append(ps, a)
	}
	return ps
}

// pathArg: a git checkout argument that can only be a path: ., ./x, ../x, /x, :/x, dir/, a
// pattern.
func pathArg(a string) bool {
	return a == "." || a == ".." || strings.HasPrefix(a, "./") || strings.HasPrefix(a, "../") || strings.HasPrefix(a, "/") ||
		strings.HasPrefix(a, ":") || strings.HasSuffix(a, "/") || strings.ContainsAny(a, "*?[")
}

var (
	// git subcommands that move HEAD by themselves (a checkout that also does isn't a move)
	gitHeadMovers = setOf("commit", "merge", "rebase", "reset", "am", "cherry-pick", "revert")
	// shells and interpreters whose first argument is the script they run
	scriptRunners = setOf("python", "python3", "node", "perl", "ruby", "bun", "deno", "sh", "bash", "zsh")
)

func setOf(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// scratchDir: a directory outside the repositories, whose files are no part of the work:
// /tmp, a home, a hidden directory under /work (.scratch), anything else outside /work.
func scratchDir(d string) bool {
	d = strings.Trim(d, `'"`)
	if strings.HasPrefix(d, "$TMPDIR") || strings.HasPrefix(d, "${TMPDIR") || strings.HasPrefix(d, "~") || strings.HasPrefix(d, "$HOME") {
		return true
	}
	if !strings.HasPrefix(d, "/") {
		return false
	}
	d = path.Clean(d)
	return !(d == "/work" || strings.HasPrefix(d, "/work/")) || strings.HasPrefix(d, "/work/.")
}

// scratchFile: a file in a scratch directory, or right in /work (the repositories are its
// directories).
func scratchFile(p string) bool {
	if !strings.HasPrefix(p, "/") {
		return scratchDir(p)
	}
	d := path.Dir(path.Clean(p))
	return d == "/work" || scratchDir(d)
}

// writesTo: a write to path p (from directory cwd, "" when not known) changes the work.
func writesTo(cwd, p string) bool {
	p = strings.Trim(p, `'"`)
	if p == "" || strings.HasPrefix(p, "&") || strings.HasPrefix(p, "/dev/") {
		return false
	}
	if !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "$") && !strings.HasPrefix(p, "~") && cwd != "" {
		p = path.Join(cwd, p)
	}
	return changesCode(p) && !notCodePath(p)
}

type segClass struct {
	writes, runs, format bool
	moves                bool   // git checkout <ref>, switch, pull
	moveArg              string // a checkout's argument: a ref, or maybe a file
	headMoves            bool   // a git command that moves HEAD (commit, merge, reset…)
	script               string // the script file it runs
}

// classifySeg says whether one simple command writes files, runs something or formats; cwd
// follows its cd.
func classifySeg(seg shellSeg, cwd *string) segClass {
	f := shellFields(seg.text)
	for len(f) > 0 && (shellKeywords[f[0]] || strings.Trim(f[0], "({") == "") { // "do go test", "if ! make"
		f = f[1:]
	}
	for len(f) > 0 && strings.Contains(f[0], "=") && !strings.HasPrefix(f[0], "=") { // FOO=bar cmd
		f = f[1:]
	}
	for len(f) > 0 && wrapperCmds[path.Base(f[0])] {
		w := path.Base(f[0])
		if w == "command" && len(f) > 1 && (f[1] == "-v" || f[1] == "-V") { // (command -v go: where it is)
			return segClass{}
		}
		f = f[1:]
		for len(f) > 0 && (strings.HasPrefix(f[0], "-") || (w == "timeout" && f[0] != "" && f[0][0] >= '0' && f[0][0] <= '9') ||
			(w == "env" && strings.Contains(f[0], "="))) {
			f = f[1:]
		}
	}
	for len(f) > 0 && strings.Trim(f[0], "({") == "" { // a group's ( or {
		f = f[1:]
	}
	if len(f) == 0 {
		return segClass{}
	}
	prog := strings.TrimLeft(f[0], "({")
	head := path.Base(prog)
	args := f[1:]
	if strings.Contains(prog, "/") && !strings.HasPrefix(prog, "/usr/") && !strings.HasPrefix(prog, "/bin/") {
		return segClass{runs: true, script: prog} // a program of the project's (./test, bin/check): a run
	}
	if head == "cd" || head == "pushd" {
		switch {
		case len(args) == 0 || strings.HasPrefix(args[0], "~"):
			*cwd = "/home"
		case strings.HasPrefix(args[0], "/") || strings.HasPrefix(args[0], "$"):
			*cwd = args[0]
		case *cwd != "":
			*cwd = path.Join(*cwd, args[0])
		}
		return segClass{}
	}
	at := func(p string) bool { return writesTo(*cwd, p) }
	inScratch := *cwd != "" && scratchDir(*cwd) // (git and scripts there touch no repository of the chat's)
	redirect := false
	for _, t := range redirects(seg.text) {
		redirect = redirect || at(t)
	}
	paths := func() []string { return argsOf(args, false) } // (the arguments that aren't flags or redirects)
	anyWrite := func(ps []string) bool {
		for _, p := range ps {
			if at(p) {
				return true
			}
		}
		return false
	}
	script := seg.text + "\n" + seg.body
	switch {
	case head == "git":
		sub, i := "", 0
		for ; i < len(args); i++ {
			a := args[i]
			if gitValueOpts[a] && i+1 < len(args) {
				if a == "-C" {
					inScratch = scratchDir(args[i+1]) || (!strings.HasPrefix(args[i+1], "/") && inScratch)
				}
				i++
				continue
			}
			if !strings.HasPrefix(a, "-") {
				sub = a
				break
			}
		}
		rest := args[min(i+1, len(args)):]
		if inScratch {
			return segClass{}
		}
		w := gitWrites[sub] || (sub == "stash" && len(rest) > 0 && (rest[0] == "pop" || rest[0] == "apply"))
		moves := gitHeadMovers[sub]
		ps := argsOf(rest, true)
		switch {
		case sub == "reset" && !containsString(rest, "--hard") && !containsString(rest, "--merge") && !containsString(rest, "--keep"):
			w = false // (only the index moves)
		case (sub == "checkout" || sub == "switch") && (containsString(rest, "-b") || containsString(rest, "-c") || containsString(rest, "-B") ||
			containsString(rest, "-C") || containsString(rest, "--orphan")):
			return segClass{} // (a new branch where it stands: the same files)
		case sub == "pull" || sub == "switch":
			// to other commits (a reviewer checking out the branch it reviews): the files change,
			// but not by the agent's own hand; HEAD moves (git switch takes no files)
			return segClass{moves: true}
		case sub == "checkout" && !containsString(rest, "--") && len(ps) == 1 && !pathArg(ps[0]):
			// a branch, or a file put back (git checkout b.go): whether HEAD moved tells (changeOf)
			if ps[0] == "-" {
				return segClass{moves: true}
			}
			return segClass{moves: true, moveArg: ps[0]}
		case sub == "checkout" && len(ps) == 0 && !containsString(rest, "-f") && !containsString(rest, "--force"):
			return segClass{} // (says where it stands)
		}
		return segClass{writes: w, headMoves: moves}
	case head == "sed" || head == "perl":
		for _, a := range args {
			if (head == "sed" && strings.HasPrefix(a, "-i")) || (head == "perl" && perlInPlace.MatchString(a)) || a == "--in-place" {
				ps := paths()
				if len(ps) < 2 {
					return segClass{writes: !inScratch}
				}
				return segClass{writes: anyWrite(ps[1:])} // (the first is the expression)
			}
		}
		if head == "sed" {
			return segClass{writes: redirect}
		}
		if hasInline(args) || seg.body != "" {
			return segClass{writes: scriptEdits(script, *cwd), runs: !scriptWrites(script)}
		}
		return segClass{runs: true}
	case head == "awk" || head == "gawk":
		return segClass{writes: redirect || (containsString(args, "-i") && containsString(args, "inplace") && !inScratch)}
	case head == "tee":
		return segClass{writes: anyWrite(paths())}
	case head == "cp" || head == "mv" || head == "install" || head == "rsync":
		ps := paths()
		return segClass{writes: len(ps) > 0 && at(ps[len(ps)-1])}
	case head == "patch":
		return segClass{writes: !inScratch}
	case formatCmds[head], head == "go" && len(args) > 0 && args[0] == "fmt", head == "cargo" && len(args) > 0 && args[0] == "fmt",
		head == "ruff" && len(args) > 0 && args[0] == "format", head == "dart" && len(args) > 0 && args[0] == "format",
		(head == "npx" || head == "bunx") && len(args) > 0 && args[0] == "prettier":
		return segClass{format: true}
	case head == "go" && len(args) > 0 && setOf("doc", "env", "list", "version", "mod", "help", "get", "clean")[args[0]]:
		return segClass{}
	case (head == "npx" || head == "bunx") && len(args) > 0 && args[0] == "eslint" && containsString(args, "--fix"):
		return segClass{format: true}
	case scriptCmds[head] && (hasInline(args) || seg.body != "" || containsString(args, "-")):
		if scriptWrites(script) {
			return segClass{writes: scriptEdits(script, *cwd)} // a script that edits files (small models edit this way)
		}
		return segClass{runs: true}
	case readCmds[head]:
		return segClass{writes: redirect}
	}
	sc := segClass{runs: true, writes: redirect}
	if ps := paths(); scriptRunners[head] && len(ps) > 0 && !strings.HasPrefix(ps[0], "-") {
		sc.script = ps[0] // (python3 /tmp/patch.py, bash gen.sh: the file it runs)
		if *cwd != "" && !strings.HasPrefix(sc.script, "/") {
			sc.script = path.Join(*cwd, sc.script)
		}
	}
	return sc
}

// scriptWrites: an inline script writes files (not to the terminal: sys.stdout.write).
func scriptWrites(script string) bool {
	return scriptWrite.MatchString(stdWrite.ReplaceAllString(script, ""))
}

// scriptEdits: an inline script that writes files changes the work, unless the files it names
// are all documentation or scratch (or it runs in a scratch directory).
var quotedPath = lazyRegexp(`["']([^"'\s{}()<>|;]+\.[A-Za-z][A-Za-z0-9]{0,9})["']`)

func scriptEdits(script, cwd string) bool {
	if !scriptWrites(script) || (cwd != "" && scratchDir(cwd)) {
		return false
	}
	named := quotedPath.FindAllStringSubmatch(script, -1)
	for _, m := range named {
		if writesTo(cwd, m[1]) {
			return true
		}
	}
	return len(named) == 0
}

func hasInline(args []string) bool {
	for _, a := range args {
		if inlineFlag.MatchString(a) {
			return true
		}
	}
	return false
}

// classifyShell: what a command line does, in order (a write then a run: the run checks it);
// cwd is where it starts ("" when not known).
func classifyShell(cmd, cwd string) shellClass {
	var c shellClass
	segs := splitShell(cmd)
	lastWrite, lastRun, formats := -1, -1, false
	for i, s := range segs {
		sc := classifySeg(s, &cwd)
		c.moves = c.moves || sc.moves
		c.headOther = c.headOther || sc.headMoves
		if sc.moveArg != "" {
			c.moveArgs = append(c.moveArgs, sc.moveArg)
		}
		if sc.script != "" {
			c.scripts = append(c.scripts, sc.script)
		}
		if sc.writes {
			c.writes, lastWrite = true, i
		}
		if sc.runs {
			c.runs, lastRun = true, i
		}
		formats = formats || sc.format
	}
	c.formatOnly = formats && !c.writes && !c.runs
	if lastRun >= 0 {
		c.runAfterWrite = lastRun > lastWrite
		c.own = lastRun == len(segs)-1 || pipefailTail(segs, lastRun)
		c.after = segs[lastRun].op
		c.andAfter = !c.own
		for _, s := range segs[lastRun : len(segs)-1] {
			if s.op != "&&" {
				c.andAfter = false
			}
		}
	}
	return c
}

// ---- what the parent reads ----

// shortCmd is a command as the run line quotes it: one line (a script's first), without a
// leading cd or a trailing comment, no backticks, clipped.
var leadingCd = lazyRegexp(`^(cd\s+\S+\s*(&&|;)\s*)+`)

func shortCmd(c string) string {
	c = strings.TrimSpace(c)
	more := false
	if i := strings.IndexByte(c, '\n'); i >= 0 {
		c, more = strings.TrimSpace(c[:i]), true
	}
	c = leadingCd.ReplaceAllString(withoutComment(c), "")
	c = strings.ReplaceAll(strings.Join(strings.Fields(c), " "), "`", "'")
	if utf8.RuneCountInString(c) > 80 {
		c, more = string([]rune(c)[:79]), true
	}
	if more {
		c += " …"
	}
	return c
}

// withoutComment: a command line without its trailing shell comment ("go test ./... # the
// fix works"): a # that starts a word, outside quotes ($#, ${#x}, a#b and a URL's #x stay).
func withoutComment(c string) string {
	var quote byte
	for i := 0; i < len(c); i++ {
		ch := c[i]
		switch {
		case quote != 0:
			if ch == '\\' && quote == '"' {
				i++
			} else if ch == quote {
				quote = 0
			}
		case ch == '\\':
			i++
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == '#' && i > 0 && (c[i-1] == ' ' || c[i-1] == '\t' || c[i-1] == ';' || c[i-1] == '&' || c[i-1] == '|'):
			return strings.TrimSpace(c[:i])
		}
	}
	return c
}

func (r ledgerRun) result() string {
	switch {
	case r.TimedOut:
		return "timed out"
	case r.Failed && r.Exit == nil:
		return "didn't finish"
	case r.Exit == nil:
		return "exit unknown"
	case r.Own:
		return fmt.Sprintf("exit %d", *r.Exit)
	case r.AndAfter && *r.Exit == 0: // (a && chain that succeeded: every part did)
		return "exit 0"
	case r.After == "|":
		return "piped: its own result unknown"
	case r.AndAfter:
		return fmt.Sprintf("exit %d of the whole line", *r.Exit)
	}
	return "its own result unknown: more follows it on the line"
}

// latestByCmd: each command's latest run, in the order of those runs.
func latestByCmd(runs []ledgerRun) []ledgerRun {
	last := map[string]int{}
	for i, r := range runs {
		last[strings.TrimSpace(r.Cmd)] = i
	}
	var out []ledgerRun
	for i, r := range runs {
		if last[strings.TrimSpace(r.Cmd)] == i {
			out = append(out, r)
		}
	}
	return out
}

// quoted is an agent's command as Switchboard's own line quotes it: masked, one line, and
// unable to close a frame or pass for a line of Switchboard's.
func quoted(c string, mask func(string) string) string {
	return "`" + unframed(agentFrames.Replace(shortCmd(mask(c)))) + "`"
}

// runLine is the line Switchboard writes about a report on files changed ("" when this task
// changed none), without its "[Switchboard]" (the mail and the event carry it as their own
// field); mask hides the project's secrets in the commands it quotes.
func (led runLedger) runLine(mask func(string) string) string {
	if led.ChangeStep == 0 {
		return ""
	}
	if len(led.Runs) == 0 {
		by := ""
		if led.ChangeCmd != "" {
			by = ", by " + quoted(led.ChangeCmd, mask)
		}
		return fmt.Sprintf("Nothing was run after the last file change (step %d of %d%s).", led.ChangeStep, led.Steps, by)
	}
	runs := latestByCmd(led.Runs)
	earlier := ""
	if len(runs) > 4 {
		earlier = fmt.Sprintf(" (and %d more before them)", len(runs)-4)
		runs = runs[len(runs)-4:]
	}
	var parts []string
	for _, r := range runs {
		parts = append(parts, fmt.Sprintf("%s (%s)", quoted(r.Cmd, mask), r.result()))
	}
	moved := ""
	if led.MovedAfter { // (a pull, a checkout of a branch after them: they checked other code)
		moved = " (the checkout moved after these runs)"
	}
	return fmt.Sprintf("After the last file change (step %d of %d): ran %s%s%s.", led.ChangeStep, led.Steps, strings.Join(parts, ", "), earlier, moved)
}

// runBrief is the run line in short for the coordinator's state note, the verdict first so a
// clip can't cut it off: "ran 3 checks after the last change: 1 exit 1 (`go test ./...`), 2
// exit 0" ("" when this task changed no file).
func (led runLedger) runBrief(mask func(string) string) string {
	if led.ChangeStep == 0 {
		return ""
	}
	if len(led.Runs) == 0 {
		return "nothing run after the last change"
	}
	runs := latestByCmd(led.Runs)
	rank := map[string]int{"fail": 0, "stopped": 1, "": 2, "pass": 3}
	type group struct {
		result, cmd string
		n, rank     int
	}
	var groups []*group
	byResult := map[string]*group{}
	for _, r := range runs {
		g := byResult[r.result()]
		if g == nil {
			g = &group{result: r.result(), cmd: r.Cmd, rank: rank[r.verdict()]}
			byResult[r.result()] = g
			groups = append(groups, g)
		}
		g.n++
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].rank < groups[j].rank })
	var parts []string
	for i, g := range groups {
		part := fmt.Sprintf("%d %s", g.n, g.result)
		if i == 0 && g.rank < 3 { // (what isn't a pass: which command)
			c := shortCmd(mask(g.cmd))
			if utf8.RuneCountInString(c) > 40 {
				c = string([]rune(c)[:39]) + "…"
			}
			part += " (`" + unframed(agentFrames.Replace(c)) + "`)"
		}
		parts = append(parts, part)
	}
	checks := "checks"
	if len(runs) == 1 {
		checks = "check"
	}
	moved := ""
	if led.MovedAfter {
		moved = "; the checkout moved after them"
	}
	return fmt.Sprintf("ran %d %s after the last change: %s%s", len(runs), checks, strings.Join(parts, ", "), moved)
}

// unverified is why the ledger doesn't show the change checked: nothing run since; a check
// whose latest run failed (a later pass of another check doesn't make it pass); or one that
// was stopped (timed out, or with no exit) with no check passing after it (it showed nothing
// either way: a narrower run that passes is what it couldn't say). "" when it's fine, or no
// file changed.
func (led runLedger) unverified() string {
	if led.ChangeStep == 0 {
		return ""
	}
	if len(led.Runs) == 0 {
		return "nothing"
	}
	last := map[string]int{}
	for i, r := range led.Runs {
		last[strings.TrimSpace(r.Cmd)] = i
	}
	passAfter := func(i int) bool {
		for _, r := range led.Runs[i+1:] {
			if r.verdict() == "pass" {
				return true
			}
		}
		return false
	}
	for i, r := range led.Runs {
		if last[strings.TrimSpace(r.Cmd)] != i {
			continue
		}
		if v := r.verdict(); v == "fail" || (v == "stopped" && !passAfter(i)) {
			return fmt.Sprintf("`%s` (%s)", shortCmd(r.Cmd), r.result())
		}
	}
	return ""
}

// buildCheck: a command that only builds, compiles, lints or type-checks: it shows the code is
// well-formed, not that it does what was asked ("a build that compiles is not verification", the
// prompts say; small models report "verified" on one). Only these, by name: a command not known
// here (make, ./check.sh, npm run e2e, node app.js, curl) may exercise the change, and counts.
// Gradle, CMake and Ninja are read by their arguments (buildTool): their tasks and targets may
// be tests. The whole command must match (it's anchored at both ends).
var buildCheck = lazyRegexp(`^(go\s+(build|vet)\b.*|staticcheck\b.*|golangci-lint\b.*|tsc(\s.*)?|vue-tsc(\s.*)?|svelte-check(\s.*)?|eslint(\s.*)?|` +
	`(npx|bunx|pnpm\s+exec|pnpm\s+dlx|yarn\s+dlx)\s+(tsc|vue-tsc|svelte-check|eslint)(\s.*)?|` +
	`(npm|pnpm|yarn|bun)\s+(run\s+)?(build|lint|typecheck|type-check|check-types|tsc)(:[\w:-]+)?(\s.*)?|` +
	`node\s+(--check|-c)\s.*|deno\s+(check|lint)\b.*|(ba)?sh\s+-n\s.*|shellcheck\s.*|` +
	`python[\d.]*\s+-m\s+(py_compile|compileall|mypy|pyflakes|flake8|pylint|ruff\s+check)\b.*|(mypy|pyright|pyflakes|flake8|pylint)(\s.*)?|ruff\s+check\b.*|` +
	`cargo\s+(build|check|clippy)\b.*|javac\s.*|kotlinc\s.*|dotnet\s+build\b.*|swift\s+build\b.*|` +
	`(gcc|g\+\+|cc|c\+\+|clang|clang\+\+)(\s.*)?\s-(c|fsyntax-only)(\s.*)?|qmllint\s.*)$`)

// buildScript: an npm script name that builds or lints, not one that tests or fixes
// ("build:test", "lint:fix").
var notBuildScript = lazyRegexp(`(?i)test|e2e|spec|fix|watch|serve|dev|start`)

var (
	gradleBuildTask = lazyRegexp(`^(assemble|compile|lint|ktlintCheck|detekt|bundle)\w*$`)
	npmScript       = lazyRegexp(`^(npm|pnpm|yarn|bun)\s+(run\s+)?(\S+)`)
)

// buildTool: for gradle, cmake and ninja, whether the arguments only build (known reports the
// program was one of them).
func buildTool(f []string) (build, known bool) {
	prog := path.Base(f[0])
	var args []string
	for _, a := range f[1:] {
		if a != "" {
			args = append(args, a)
		}
	}
	switch prog {
	case "gradlew", "gradle":
		// every task builds (assemble…, compile…, lint, ktlintCheck, detekt), at least one
		tasks := 0
		for i := 0; i < len(args); i++ {
			a := args[i]
			if strings.HasPrefix(a, "-") {
				if (a == "-p" || a == "-x" || a == "--exclude-task" || a == "--project-dir" || a == "-b" || a == "-c") && i+1 < len(args) {
					i++
				}
				continue
			}
			t := a[strings.LastIndex(a, ":")+1:]
			if !gradleBuildTask.MatchString(t) {
				return false, true
			}
			tasks++
		}
		return tasks > 0, true
	case "cmake":
		// configuring (-S, -B, -G, a source folder) or --build with no target; never --workflow,
		// -P (a script), -E (a command)
		for _, a := range args {
			if a == "--target" || a == "-t" || strings.HasPrefix(a, "--target=") || a == "--workflow" || a == "-P" || a == "-E" || a == "--install" {
				return false, true
			}
		}
		return true, true
	case "ninja":
		// bare, or flags only (-C dir, -j N): a target may be a test
		for i := 0; i < len(args); i++ {
			if a := args[i]; strings.HasPrefix(a, "-") {
				if (a == "-C" || a == "-j" || a == "-k" || a == "-l" || a == "-f") && i+1 < len(args) {
					i++
				}
				continue
			}
			return false, true
		}
		return true, true
	}
	return false, false
}

// buildOnly: every part of a command line that runs something only builds or lints (reads and
// formatters around it aside: "cd app && go build ./... 2>&1 | tail").
func buildOnly(cmd string) bool {
	cwd := ""
	any := false
	for _, seg := range splitShell(cmd) {
		if !classifySeg(seg, &cwd).runs {
			continue
		}
		f := programOf(seg)
		if len(f) == 0 {
			continue
		}
		f[0] = strings.TrimPrefix(strings.TrimPrefix(f[0], "./node_modules/.bin/"), "/usr/bin/")
		if b, known := buildTool(f); known {
			if !b {
				return false
			}
			any = true
			continue
		}
		line := strings.Join(f, " ")
		if !buildCheck.MatchString(line) {
			return false
		}
		if m := npmScript.FindStringSubmatch(line); m != nil && notBuildScript.MatchString(m[3]) {
			return false
		}
		any = true
	}
	return any
}

// builtOnly: the task changed files, and every check run after its last change only built or
// linted it (each passing: a failing one is unverified's).
func (led runLedger) builtOnly() bool {
	if led.ChangeStep == 0 || len(led.Runs) == 0 {
		return false
	}
	for _, r := range led.Runs {
		if !buildOnly(r.Cmd) {
			return false
		}
	}
	return true
}

// builtOnlyAsk: what's asked of a change only built or linted, after "…: " naming what ran.
const builtOnlyAsk = "that shows it compiles, not that it works. Run the tests that cover it, and exercise the change itself " +
	"(run the app or the command, hit the endpoint, click through the screen) and look at the result."

// verifyGate refuses the report of a helper whose branch has changes (the runner lists them)
// when it ran nothing after its last file change, or a check failed last: once per change (a
// report refused, then one after a new change, is refused again; follow-up work in the same
// helper counts as much as its first task), and at most maxVerifyAsks times a task, whatever
// changed (a check whose output keeps changing the work, misread, mustn't refuse every
// report). A reason in not_verified goes to the parent with the report instead (verifyNote).
// A helper that changed no file in this task isn't asked.
const maxVerifyAsks = 2

type verifyAsk struct {
	since, change int64 // the task (its arrival) and the change last asked about
	n             int   // refusals in that task
}

func (e *Engine) verifyGate(t *store.Thread, led runLedger, a map[string]any) error {
	files, _ := a["changed_files"].([]any)
	code := false
	for _, f := range files {
		if s, ok := f.(string); ok && changesCode(s) {
			code = true
		}
	}
	why := led.unverified()
	if why == "" && led.builtOnly() {
		why = "build"
	}
	if !code || why == "" || verifyNote(a) != "" {
		return nil
	}
	v, _ := e.verifyAsked.Load(t.ID)
	ask, _ := v.(verifyAsk)
	if ask.since != led.Since {
		ask = verifyAsk{since: led.Since}
	}
	if ask.change == led.ChangeID || ask.n >= maxVerifyAsks {
		return nil // asked about this change, or twice this task: its report goes, the run line says what was run
	}
	ask.change, ask.n = led.ChangeID, ask.n+1
	e.verifyAsked.Store(t.ID, ask)
	tail := " Run your checks again now (the build, the tests, the app: what shows this change works), look at the result, then report. " +
		"If you really can't run them here, call report again with not_verified saying exactly why (the error output, the missing tool): " +
		"your coordinator gets that with your report"
	if why == "nothing" {
		by := ""
		if led.ChangeCmd != "" {
			by = ", `" + shortCmd(led.ChangeCmd) + "`"
		}
		return fmt.Errorf("You changed files (step %d%s) after your last run of anything: nothing you ran since checks this change. "+
			"(The call that changes files is the change, even when it runs tests too: run them again on their own.)%s", led.ChangeStep, by, tail)
	}
	switch {
	case why == "build":
		return fmt.Errorf("Everything you ran after your last file change only builds or lints it (%s): %s%s",
			lastCmds(led.Runs), builtOnlyAsk, tail)
	case strings.HasSuffix(why, "(timed out)"): // (stopped by the shell tool's timeout: it says nothing about the change)
		return fmt.Errorf("Your last run of %s after your last file change: the shell tool stopped it before it finished, so it "+
			"shows neither a pass nor a failure. Run a narrower check (one package, one test: `go test -run Name ./pkg`, "+
			"`pytest path::test`) or give the shell tool a longer timeout. If it was meant to keep running (a server, `npm run dev`), "+
			"start it in the background instead (`setsid nohup … > /tmp/app.log 2>&1 &`), wait for its port, then check it.%s", why, tail)
	case strings.HasSuffix(why, "(exit unknown)"), strings.HasSuffix(why, "(didn't finish)"): // (stopped without an exit: aborted)
		return fmt.Errorf("Your last run of %s after your last file change ended without an exit code (it was stopped), so it "+
			"shows neither a pass nor a failure. Run it again, or a narrower check, and look at the result.%s", why, tail)
	}
	return fmt.Errorf("Your last run of %s failed after your last file change, and it hasn't passed since. Fix it if it's yours.%s", why, tail)
}

// lastCmds: the last two commands run, quoted, short.
func lastCmds(runs []ledgerRun) string {
	runs = latestByCmd(runs)
	if len(runs) > 2 {
		runs = runs[len(runs)-2:]
	}
	var q []string
	for _, r := range runs {
		c := shortCmd(r.Cmd)
		if utf8.RuneCountInString(c) > 50 {
			c = string([]rune(c)[:49]) + "…"
		}
		q = append(q, "`"+c+"`")
	}
	return strings.Join(q, ", ")
}

// verifyNote is what the parent reads with a report whose agent says it couldn't verify it.
func verifyNote(a map[string]any) string {
	why, _ := a["not_verified"].(string)
	if why = strings.TrimSpace(why); why == "" {
		return ""
	}
	return "\n\nNot verified (the agent's reason): " + clip(why, 1500)
}

// noCommit: words that tell an agent not to commit ("Do NOT commit", "don't commit or push",
// "without committing", "no commits", "read-only").
var noCommit = lazyRegexp(`(?i)(\bnot|n't|\bnever|\bno|\bwithout)\s+(to\s+|make\s+|making\s+|create\s+)?(any\s+)?(commit|committing|commits)\b|\bread[- ]only\b|\bno[- ]commit`)

// uncommittedGate refuses, once per message of its parent's, a report left uncommitted when neither its task nor
// the messages it was sent say not to commit: a model that forgot to commit shouldn't take the
// way out meant for tasks that forbid it. Said again, it goes through (the words may be ones
// this misses).
func (e *Engine) uncommittedGate(t *store.Thread, a map[string]any) error {
	if why, _ := a["uncommitted"].(string); strings.TrimSpace(why) == "" {
		return nil
	}
	if noCommit.MatchString(e.helperTask(t)) || noCommit.MatchString(e.userMessages(t, 20000)) {
		return nil
	}
	asked := e.lastFromParent(t) // (its task, or more work sent on it since: each asked about once)
	if prev, ok := e.uncommittedAsked.Swap(t.ID, asked); ok && prev.(int64) == asked {
		return nil
	}
	return fmt.Errorf("Your task doesn't say not to commit, and your changes aren't committed. Commit them (your branch is what gets merged), " +
		"then report. If you were told not to commit in words Switchboard missed, call report again with uncommitted quoting them")
}

// uncommittedNote: work left uncommitted on purpose (a task that said not to commit), with the
// changes the runner read, so they reach the parent before the workspace is freed. Agents told
// not to commit were refused for uncommitted changes, and 6 of 8 then committed anyway.
func uncommittedNote(a map[string]any) string {
	why, _ := a["uncommitted"].(string)
	changes, _ := a["workspace_changes"].(string)
	if why = strings.TrimSpace(why); why == "" && strings.TrimSpace(changes) == "" {
		return ""
	}
	if why == "" {
		why = "(none given)"
	}
	note := "\n\nLeft uncommitted (the agent's reason): " + clip(why, 500)
	if strings.TrimSpace(changes) != "" {
		note += "\n\nThe uncommitted changes:\n" + clip(strings.TrimSpace(changes), 14000)
	}
	return note
}

// unframed: an agent's text can't pass for Switchboard's own line: "[Switchboard" in any case
// and spacing ("[switchboard]", "[ Switchboard context refresh]") reads "(Switchboard".
var switchboardTag = lazyRegexp(`(?i)\[\s*switchboard`)

func unframed(s string) string { return switchboardTag.ReplaceAllString(s, "(Switchboard") }

// pipefailSet: a "set -o pipefail" (or "set -euo pipefail", "set -o errexit -o pipefail").
var pipefailSet = lazyRegexp(`^\s*set\s+(?:-[A-Za-z]+\s+|[A-Za-z]+\s+)*-[A-Za-z]*o\s+pipefail\b`)

// pipefailTail: the run at i is piped to the end of the line, after a "set -o pipefail" earlier
// on it: the line's exit is then the check's own unless what it's piped to fails (tail, grep…).
// The prompts ask for it, so a piped check still says how it went.
func pipefailTail(segs []shellSeg, i int) bool {
	set := false
	for _, s := range segs[:i] {
		set = set || pipefailSet.MatchString(s.text)
	}
	if !set {
		return false
	}
	for _, s := range segs[i : len(segs)-1] {
		if s.op != "|" {
			return false
		}
	}
	// what it's piped to must pass whatever the check printed: tail, tee or cat (a grep that
	// finds nothing exits 1 on a passing check; head can cut the check off with SIGPIPE)
	for _, s := range segs[i+1:] {
		if f := strings.Fields(s.text); len(f) == 0 || (f[0] != "tail" && f[0] != "tee" && f[0] != "cat") {
			return false
		}
	}
	return true
}
