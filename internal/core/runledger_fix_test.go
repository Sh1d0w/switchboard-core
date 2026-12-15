package core

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A coverage report's HTML (or any tool output) isn't a user-interface change to show.
func TestProofGateLeavesToolOutput(t *testing.T) {
	e := newTestEngine(t)
	fakeWebs(t, e, false) // (web pages are asked for only where the chat's browser runs: here, whatever this machine is)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	h := &store.Thread{ProjectID: p.ID, Kind: "sub"}
	_ = e.st.CreateThread(h)
	for _, f := range []string{"app/coverage/index.html", "app/coverage/lcov-report/src/x.ts.html", "app/test-results/report.html", "app/dist/index.html"} {
		if err := e.proofGate(h, runLedger{}, map[string]any{"changed_files": []any{f, "app/src/x.go"}}); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	if err := e.proofGate(h, runLedger{}, map[string]any{"changed_files": []any{"app/src/index.html"}}); err == nil {
		t.Error("a page of the app's own wasn't asked for")
	}
}

// A video artifact the chat delivered (switchboard_video's deliver) shows the change as a video.
func TestProofGateCountsADeliveredVideo(t *testing.T) {
	e := newTestEngine(t)
	fakeWebs(t, e, false) // (web pages are asked for only where the chat's browser runs: here, whatever this machine is)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	h := &store.Thread{ProjectID: p.ID, Kind: "sub"}
	_ = e.st.CreateThread(h)
	ui := map[string]any{"changed_files": []any{"app/src/index.html"}}
	if err := e.proofGate(h, runLedger{}, ui); err == nil {
		t.Fatal("an unshown change wasn't asked for")
	}
	e.Emit(p.ID, h.ID, "artifact", map[string]any{"id": "a1", "kind": "html", "version": 1}, false)
	if sh := e.shownSince(h, 0); sh.any() {
		t.Errorf("an html artifact counted as shown: %+v", sh)
	}
	e.Emit(p.ID, h.ID, "artifact", map[string]any{"id": "a2", "kind": "video", "version": 1}, false)
	if sh := e.shownSince(h, 0); sh.videos != 1 {
		t.Errorf("a delivered video artifact: %+v", sh)
	}
	if err := e.proofGate(h, runLedger{}, ui); err != nil {
		t.Errorf("after a delivered video: %v", err)
	}
}

// ledgerSteps drives a ledger with tool calls that carry the runner's fingerprints.
type ledgerSteps struct {
	t   *testing.T
	led runLedger
}

func newLedgerSteps(t *testing.T) *ledgerSteps {
	s := &ledgerSteps{t: t}
	s.led.work.started(toolStep{Tree: "t0", Head: "h0"})
	return s
}

func (l *ledgerSteps) add(s toolStep) {
	l.led.Steps++
	l.led.add(s, int64(l.led.Steps))
}

// sh: a shell command with its exit, the fingerprint and HEAD after it, and the paths that changed.
func (l *ledgerSteps) sh(cmd string, exit int, tree, head, out string, changed ...string) {
	l.add(toolStep{Kind: "execute", Status: "completed", Title: cmd, Input: `{"command":"…"}`, Exit: &exit, Output: out, Tree: tree, Head: head, TreeChanged: changed})
}

func (l *ledgerSteps) edit(file, tree, head string) {
	l.add(toolStep{Kind: "edit", Status: "completed", Title: file, Input: `{"filePath":"/work/app/` + file + `","oldString":"a","newString":"b"}`,
		Tree: tree, Head: head, TreeChanged: []string{"app/" + file}})
}

func (l *ledgerSteps) line() string { return l.led.runLine(func(s string) string { return s }) }

// A check that leaves output git doesn't ignore (a coverage report, a binary, a lock file)
// is a run, not a change, when the agent never wrote those files itself: re-running it
// doesn't make the report's gate refuse it again and again. What the agent wrote (an edit
// tool's file, a command's) and what a script of its own or one in /tmp changes stay changes.
func TestRunLedgerCheckOutput(t *testing.T) {
	l := newLedgerSteps(t)
	l.edit("src/cache.ts", "t1", "h0")
	l.sh("npm test -- --coverage", 0, "t2", "h0", "", "app/coverage/index.html", "app/coverage/lcov.info")
	if l.led.ChangeStep != 1 || len(l.led.Runs) != 1 || l.led.unverified() != "" {
		t.Fatalf("a coverage run: change at %d, runs %+v, %q", l.led.ChangeStep, l.led.Runs, l.led.unverified())
	}
	l.sh("npm test -- --coverage", 0, "t3", "h0", "", "app/coverage/index.html") // (again: new output)
	l.sh("go build -o server ./cmd/server", 0, "t4", "h0", "", "app/server")
	l.sh("cargo test", 0, "t5", "h0", "", "app/Cargo.lock")
	l.sh("npx jest --ci", 0, "t6", "h0", "", "app/coverage/")         // (over 100 files: a directory)
	l.sh("pytest -q", 0, "t7", "h0", "", "app/src/__pycache__/x.pyc") // (notCode anyway)
	if l.led.ChangeStep != 1 || len(l.led.Runs) != 6 || l.led.unverified() != "" {
		t.Fatalf("checks leaving output: change at %d, runs %d, %q", l.led.ChangeStep, len(l.led.Runs), l.led.unverified())
	}
	if h := l.line(); h != "After the last file change (step 1 of 7): ran `go build -o server ./cmd/server` (exit 0), `cargo test` (exit 0), `npx jest --ci` (exit 0), `pytest -q` (exit 0) (and 1 more before them)." {
		t.Errorf("the line: %s", h)
	}
	// a check that rewrites a file the agent wrote (a fixer inside make): that's a change
	l.sh("make", 0, "t8", "h0", "", "app/src/cache.ts")
	if l.led.ChangeStep != 8 {
		t.Errorf("a run that changed the agent's own file: change at %d", l.led.ChangeStep)
	}
	// a script in /tmp, or one the agent wrote, changing other files: the agent's change
	l.sh("python3 /tmp/patch.py", 0, "t9", "h0", "", "app/src/other.ts")
	if l.led.ChangeStep != 9 {
		t.Errorf("a patch script in /tmp: change at %d", l.led.ChangeStep)
	}
	l.add(toolStep{Kind: "edit", Status: "completed", Title: "fix.js", Input: `{"filePath":"/work/app/tools/fix.js","content":"x"}`, Tree: "t10", Head: "h0", TreeChanged: []string{"app/tools/fix.js"}})
	l.sh("cd /work/app && node tools/fix.js", 0, "t11", "h0", "", "app/src/third.ts")
	if l.led.ChangeStep != 11 {
		t.Errorf("a script the agent wrote: change at %d", l.led.ChangeStep)
	}
	// a writing command's own files count as the agent's
	l.sh("sed -i 's/a/b/' gen/out.go", 0, "t12", "h0", "", "app/gen/out.go")
	l.sh("./gen.sh", 0, "t13", "h0", "", "app/gen/out.go")
	if l.led.ChangeStep != 13 {
		t.Errorf("a run over a file the agent wrote with sed: change at %d", l.led.ChangeStep)
	}
	// too many paths to list: can't tell whose, a change
	l.add(toolStep{Kind: "execute", Status: "completed", Title: "npm test", Input: `{"command":"…"}`, Exit: exitP(0), Tree: "t14", Head: "h0", TreeMore: 3})
	if l.led.ChangeStep != 14 {
		t.Errorf("tree_more: change at %d", l.led.ChangeStep)
	}
}

// The gate refuses at most twice a task, whatever the change; a new task starts afresh.
func TestVerifyGateBoundedPerTask(t *testing.T) {
	e := &Engine{}
	h := &store.Thread{ID: "h1"}
	args := map[string]any{"changed_files": []any{"app/x.go"}}
	led := runLedger{Since: 10, Steps: 1, ChangeStep: 1}
	refused := 0
	for change := int64(11); change < 16; change++ {
		led.ChangeID = change
		if e.verifyGate(h, led, args) != nil {
			refused++
		}
	}
	if refused != maxVerifyAsks {
		t.Errorf("refused %d times in one task, want %d", refused, maxVerifyAsks)
	}
	led.Since, led.ChangeID = 20, 21
	if e.verifyGate(h, led, args) == nil {
		t.Error("a new task wasn't asked")
	}
	if e.verifyGate(h, led, args) != nil {
		t.Error("the same change was asked about twice")
	}
}

// A file put back (git checkout b.go, git checkout .) is a change; moving the checkout to
// other commits (HEAD moves with it) isn't, a run after it on the same line is a run, and a
// later move says the runs checked other code. Redirections aren't arguments; "-" is a ref.
func TestRunLedgerCheckoutMoves(t *testing.T) {
	l := newLedgerSteps(t)
	l.edit("a.go", "t1", "h0")
	l.edit("b.go", "t2", "h0")
	l.sh("go test ./...", 0, "t2", "h0", "ok")
	l.sh("git checkout b.go", 0, "t3", "h0", "Updated 1 path from the index", "app/b.go")
	if l.led.ChangeStep != 4 || l.led.unverified() != "nothing" {
		t.Errorf("a file put back after the test: change at %d, %q", l.led.ChangeStep, l.line())
	}
	l.sh("go test ./...", 0, "t3", "h0", "ok")
	l.sh("git checkout .", 0, "t1", "h0", "Updated 1 path from the index", "app/a.go")
	if l.led.ChangeStep != 6 {
		t.Errorf("git checkout . is a change: change at %d", l.led.ChangeStep)
	}
	l.sh("git add -A && git commit -qm x && git checkout a.go", 0, "t4", "h1", "", "app/a.go") // (HEAD moved by the commit)
	if l.led.ChangeStep != 7 {
		t.Errorf("a commit then a file put back: change at %d", l.led.ChangeStep)
	}
	l.sh("go test ./...", 0, "t4", "h1", "ok")
	l.sh("git pull origin main", 0, "t5", "h2", "Fast-forward", "app/c.go")
	if l.led.ChangeStep != 7 || !strings.HasSuffix(l.line(), "ran `go test ./...` (exit 0) (the checkout moved after these runs).") {
		t.Errorf("a pull after the runs: %q", l.line())
	}
	l.sh("git checkout pr-12 && go test ./...", 0, "t6", "h3", "", "app/d.go")
	if l.led.ChangeStep != 7 || len(l.led.Runs) != 2 || l.led.MovedAfter || strings.Contains(l.line(), "moved") {
		t.Fatalf("a checkout then a test on one line: change at %d, runs %+v, %q", l.led.ChangeStep, l.led.Runs, l.line())
	}

	// a reviewer: checks a branch out (in any of these ways) and only reads: no line
	for _, cmd := range []string{"git checkout main 2>&1 | tail -3", "git checkout main 2>/dev/null", "git checkout -", "git switch -",
		"git switch pr-3", "git -C /work/app checkout -q pr-3 >/dev/null 2>&1"} {
		r := newLedgerSteps(t)
		r.sh("git fetch origin", 0, "t0", "h0", "")
		r.sh(cmd, 0, "t1", "h1", "Switched to branch 'main'", "app/x.go", "app/y.go")
		r.sh("rg -n Evict internal/", 0, "t1", "h1", "")
		if r.led.ChangeStep != 0 || r.line() != "" {
			t.Errorf("%q read as the reviewer's change: %q", cmd, r.line())
		}
	}

	// an older runner (no HEAD): the argument and git's words tell
	for _, c := range []struct {
		cmd, out string
		changed  []string
		change   bool
	}{
		{"git checkout b.go", "", []string{"app/b.go"}, true},
		{"git checkout internal/b.go", "", []string{"app/internal/b.go"}, true},
		{"git checkout internal", "", []string{"app/internal/b.go", "app/internal/c.go"}, true},
		{"git checkout b.go", "Updated 1 path from the index", []string{"app/x.go"}, true},
		{"git checkout main", "Switched to branch 'main'", []string{"app/x.go", "app/y.go"}, false},
		{"git checkout pr-36", "", []string{"app/x.go"}, false},
	} {
		r := runLedger{work: workState{tree: "t0"}}
		r.Steps++
		r.add(toolStep{Kind: "execute", Status: "completed", Title: c.cmd, Input: `{"command":"…"}`, Exit: exitP(0), Output: c.out, Tree: "t1", TreeChanged: c.changed}, 1)
		if (r.ChangeStep == 1) != c.change {
			t.Errorf("without HEAD, %q (%q, %v): change %v, want %v", c.cmd, c.out, c.changed, r.ChangeStep == 1, c.change)
		}
	}
}

// A check the shell tool stopped (a timeout, or no exit) shows nothing: a later pass of any
// check clears it, but a later pass of another check never clears a failure. An older
// runner's run without an exit is neither.
func TestRunLedgerStoppedRuns(t *testing.T) {
	run := func(cmd string, exit *int, timedOut, stopped bool) toolStep {
		return toolStep{Kind: "execute", Status: "completed", Title: cmd, Input: `{"command":"…"}`, Exit: exit, TimedOut: timedOut, Stopped: stopped}
	}
	mk := func(steps ...toolStep) runLedger {
		var led runLedger
		led.Steps++
		led.add(toolStep{Kind: "edit", Status: "completed", Title: "x.go", Input: `{"filePath":"/work/app/x.go"}`}, 1)
		for _, s := range steps {
			led.Steps++
			led.add(s, int64(led.Steps))
		}
		return led
	}
	if w := mk(run("go test ./...", nil, true, false), run("go test -run TestX ./pkg", exitP(0), false, false)).unverified(); w != "" {
		t.Errorf("a narrower run passed after a timeout: %q", w)
	}
	if w := mk(run("go test ./...", nil, true, false)).unverified(); !strings.Contains(w, "(timed out)") {
		t.Errorf("a timeout alone: %q", w)
	}
	if w := mk(run("go test ./...", exitP(0), false, false), run("npm run dev", nil, true, false)).unverified(); !strings.Contains(w, "npm run dev") {
		t.Errorf("a timeout after a pass: %q", w)
	}
	if w := mk(run("go test ./...", exitP(1), false, false), run("go vet ./...", exitP(0), false, false)).unverified(); !strings.Contains(w, "go test ./...` (exit 1)") {
		t.Errorf("a pass of another check cleared a failure: %q", w)
	}
	if w := mk(run("npm test", nil, false, true)).unverified(); w != "`npm test` (exit unknown)" {
		t.Errorf("a run stopped without an exit: %q", w)
	}
	if w := mk(run("npm test", nil, false, true), run("npm test -- cache", exitP(0), false, false)).unverified(); w != "" {
		t.Errorf("a pass after a stopped run: %q", w)
	}
	failedStopped := run("npm test", nil, false, true)
	failedStopped.Status = "failed"
	if w := mk(failedStopped).unverified(); w != "`npm test` (didn't finish)" {
		t.Errorf("a failed tool call the shell stopped: %q", w)
	}
	if err := (&Engine{}).verifyGate(&store.Thread{ID: "c"}, mk(failedStopped), map[string]any{"changed_files": []any{"app/x.go"}}); err == nil ||
		!strings.Contains(err.Error(), "without an exit code") {
		t.Errorf("a failed, stopped run: %v", err)
	}
	if w := mk(run("npm test", nil, false, false)).unverified(); w != "" {
		t.Errorf("an older runner's run without an exit: %q", w)
	}
	e := &Engine{}
	args := map[string]any{"changed_files": []any{"app/x.go"}}
	err := e.verifyGate(&store.Thread{ID: "a"}, mk(run("npm run dev", nil, true, false)), args)
	if err == nil || !strings.Contains(err.Error(), "start it in the background") || !strings.Contains(err.Error(), "narrower check") {
		t.Errorf("a timed-out server: %v", err)
	}
	err = e.verifyGate(&store.Thread{ID: "b"}, mk(run("npm test", nil, false, true)), args)
	if err == nil || !strings.Contains(err.Error(), "without an exit code") {
		t.Errorf("a stopped run: %v", err)
	}
}

// The turn's start: a skipped fingerprint makes the known one unknown (the next isn't
// compared with one from before it); a start with neither (a compaction) keeps it.
func TestWorkStateTurnStart(t *testing.T) {
	w := workState{tree: "t0", head: "h0"}
	w.started(toolStep{})
	if w.tree != "t0" || w.head != "h0" {
		t.Errorf("a start without a fingerprint lost it: %+v", w)
	}
	w.started(toolStep{TreeSkipped: "git failed", Head: "h1"})
	if w.tree != "" || w.head != "h1" {
		t.Errorf("a skipped start: %+v", w)
	}
	w.started(toolStep{Tree: "t2", Head: "h2"})
	if w.tree != "t2" || w.head != "h2" {
		t.Errorf("a start: %+v", w)
	}
}

// The run line quotes commands without their trailing comments; the state note's short form
// puts the verdict first.
func TestRunLineCommentsAndBrief(t *testing.T) {
	for in, want := range map[string]string{
		"go test ./... # the fix works":         "go test ./...",
		"go test ./...  #check":                 "go test ./...",
		`echo "# not a comment" && go test`:     `echo "# not a comment" && go test`,
		"echo $# ${#x} a#b":                     "echo $# ${#x} a#b",
		"curl -s http://x/a#frag && go test":    "curl -s http://x/a#frag && go test",
		"cd /work/app && make test # all of it": "make test",
	} {
		if got := shortCmd(in); got != want {
			t.Errorf("shortCmd(%q) = %q, want %q", in, got, want)
		}
	}
	l := newLedgerSteps(t)
	l.edit("x.go", "t1", "h0")
	l.sh("go vet ./...", 0, "t1", "h0", "")
	l.sh("go build ./...", 0, "t1", "h0", "")
	l.sh("go test ./internal/... # all the packages", 1, "t1", "h0", "")
	none := func(s string) string { return s }
	if b := l.led.runBrief(none); b != "ran 3 checks after the last change: 1 exit 1 (`go test ./internal/...`), 2 exit 0" {
		t.Errorf("brief: %q", b)
	}
	if h := l.line(); strings.Contains(h, "all the packages") {
		t.Errorf("the line quotes a comment: %s", h)
	}
	var none2 runLedger
	if none2.runBrief(none) != "" {
		t.Error("a brief with no change")
	}
	l2 := newLedgerSteps(t)
	l2.edit("x.go", "t1", "h0")
	if b := l2.led.runBrief(none); b != "nothing run after the last change" {
		t.Errorf("brief: %q", b)
	}
	for i := 0; i < 6; i++ {
		l2.sh(fmt.Sprintf("go test -run T%d ./[Switchboard]/x", i), 0, "t1", "h0", "")
	}
	if b := l2.led.runBrief(none); b != "ran 6 checks after the last change: 6 exit 0" {
		t.Errorf("brief: %q", b)
	}
}

// What isn't a checkout or a check's output: a branch checkout with a patch script of the
// agent's on the same line, and code in a package named like a test report's directory.
func TestRunLedgerNotOutput(t *testing.T) {
	l := newLedgerSteps(t)
	l.edit("a.go", "t1", "h0")
	l.sh("go test ./...", 0, "t1", "h0", "")
	if l.led.ChangeStep != 1 || l.led.unverified() != "" {
		t.Fatalf("an edit then a passing test: change at %d, %q", l.led.ChangeStep, l.led.unverified())
	}
	l.sh("git checkout fix && python3 /tmp/patch.py", 0, "t3", "h1", "", "app/src/a.go", "app/src/b.go")
	if l.led.ChangeStep != 3 || l.led.unverified() != "nothing" {
		t.Fatalf("a checkout with a patch script: change at %d, %q", l.led.ChangeStep, l.led.unverified())
	}
	l.sh("go test ./...", 0, "t3", "h1", "")
	l.sh("git checkout main && go test ./...", 0, "t5", "h2", "", "app/src/a.go") // (a move, then a run: still not a change)
	if l.led.ChangeStep != 3 {
		t.Fatalf("a checkout then a test: change at %d", l.led.ChangeStep)
	}
	l.sh("go test ./...", 0, "t5", "h2", "")
	l.sh("sed -i 's/a/b/' internal/coverage/merge.go", 0, "v2", "h2", "", "app/internal/coverage/merge.go")
	if l.led.ChangeStep != l.led.Steps {
		t.Errorf("code in a package named coverage: change at %d of %d", l.led.ChangeStep, l.led.Steps)
	}
	for _, p := range []string{"app/coverage/index.html", "app/coverage/lcov.info", "app/test-results/report.html", "app/coverage/lcov-report/src/x.ts.html",
		"app/coverage/lcov-report/sorter.js", "app/coverage/lcov-report/prettify.js", "app/htmlcov/coverage_html_cb_6fb7b396.js",
		"app/packages/web/coverage/lcov-report/block-navigation.js", "app/coverage/src/x.go"} {
		if !notCodePath(p) {
			t.Errorf("%s taken for code", p)
		}
	}
	for _, p := range []string{"app/internal/coverage/merge.go", "app/cmd/test-results/main.py", "app/pkg/htmlcov/render.ts"} {
		if notCodePath(p) {
			t.Errorf("%s taken for output", p)
		}
	}
}
