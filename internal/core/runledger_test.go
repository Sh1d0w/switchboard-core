package core

import (
	"strings"
	"testing"
)

// Shell commands, told apart: what writes the work, what runs a check, and whether the exit
// is the check's own. Reads, commits, reverts, formatters and scratch files are neither.
func TestClassifyShell(t *testing.T) {
	type want struct{ writes, runs, after, own, and bool }
	for _, c := range []struct {
		cmd, cwd string
		want
	}{
		{"go test ./...", "", want{runs: true, after: true, own: true}},
		{"cd /work/app && go test ./... 2>&1 | tail -30", "", want{runs: true, after: true}},
		{"go build ./... && go vet ./...", "", want{runs: true, after: true, own: true}},
		{"go build ./... && grep -c x main.go", "", want{runs: true, after: true, and: true}},
		{"git status && git diff HEAD", "", want{}},
		{"git add -A && git commit -m 'run the tests'", "", want{}},
		{"sed -n 1,20p x.go; ls; cat y | head", "", want{}},
		{"sed -i 's/a/b/' internal/x.go && go test ./internal/...", "", want{writes: true, runs: true, after: true, own: true}},
		{"go test ./... ; sed -i 's/a/b/' x.go", "", want{writes: true, runs: true}},
		{"sed -i 's/a/b/' README.md", "", want{}},
		{"cat > internal/x.go <<'EOF'\npackage x // a && b | c; d\nEOF\ngo build ./...", "", want{writes: true, runs: true, after: true, own: true}},
		{"python3 - <<'EOF'\np='internal/x.go'\ns=open(p).read()\nopen(p,'w').write(s.replace('a','b'))\nEOF", "", want{writes: true}},
		{"python3 - <<'EOF'\np='docs/site/x.md'\nopen(p,'w').write('x')\nEOF", "", want{}},
		{"python3 -c 'import app; print(app.VERSION)'", "", want{runs: true, after: true, own: true}},
		{"cd /work/.scratch && cat > t.go <<'EOF'\nx\nEOF", "", want{}},
		{"cat > t.go <<'EOF'\nx\nEOF", "/tmp/probe", want{}},
		{"cp /work/.scratch/fixed.qml src/ChatPane.qml", "/work/app", want{writes: true}},
		{"cp src/shot.png /work/.scratch/", "", want{}},
		{"echo hi > notes.md; echo x > /tmp/y; echo ok >/dev/null", "", want{}},
		{"echo 'const x = 1' > config.go", "", want{writes: true}},
		{"echo x > run.sh", "/work", want{}},                         // (right in /work: no repository's)
		{"git merge --ff-only origin/sb/t1", "", want{writes: true}}, // (a fast-forward changes the files too)
		{"git -C /work/app merge origin/sb/t1", "", want{writes: true}},
		{"git -C /work/.scratch/pr merge x", "", want{}},
		{"set -o pipefail; go test ./... 2>&1 | tail -40", "", want{runs: true, after: true, own: true}},
		{"set -euo pipefail; cd /work/app && go test ./... 2>&1 | tee /tmp/t.log | tail -20", "", want{runs: true, after: true, own: true}},
		{"set -o pipefail; go test ./... 2>&1 | grep FAIL", "", want{runs: true, after: true}},
		{"go test ./... 2>&1 | tail -40", "", want{runs: true, after: true}},
		{"git checkout -b fix", "", want{}},
		{"git checkout sb/t1", "", want{}},
		{"git -C /work/app switch main", "", want{}},
		{"git pull --ff-only", "", want{}},
		{"git checkout -- internal/x.go", "", want{writes: true}},
		{"git checkout .", "", want{writes: true}},
		{"git checkout ./internal/x.go", "", want{writes: true}},
		{"git checkout 'internal/*.go'", "", want{writes: true}},
		{"git checkout -f", "", want{writes: true}},
		{"git checkout", "", want{}},
		{"git checkout main 2>/dev/null", "", want{}}, // (a redirection is no argument: a move, not a write)
		{"git checkout main 2>&1 | tail -3", "", want{}},
		{"git checkout -", "", want{}},
		{"git switch -", "", want{}},
		{"git checkout pr-12 && go test ./...", "", want{runs: true, after: true, own: true}},
		{"git checkout main internal/x.go", "", want{writes: true}},
		{"git reset --soft HEAD~1", "", want{}},
		{`go test ./... && echo ">>> done"`, "", want{runs: true, after: true, and: true}},
		{`grep -n ">= 3" x.go`, "", want{}},
		{`python3 -c 'import sys; sys.stdout.write("x")'`, "", want{runs: true, after: true, own: true}},
		{"command -v go && go test ./...", "", want{runs: true, after: true, own: true}},
		{"command -v go", "", want{}},
		{"git merge origin/sb/t1", "", want{writes: true}},
		{"git apply fix.patch", "/work/.scratch/pr", want{}},
		{"git stash -q && make test && git stash pop", "", want{writes: true, runs: true, and: true}},
		{"./gradlew test", "", want{runs: true, after: true, own: true}},
		{"cd bin && ./test 2>&1 | tail -5", "", want{runs: true, after: true}},
		{"rm -rf build && make", "", want{runs: true, after: true, own: true}},
		{"timeout 60 xvfb-run -a ./app --shot /tmp/x.png", "", want{runs: true, after: true, own: true}},
		{"FOO=1 env BAR=2 go test -run X ./pkg", "", want{runs: true, after: true, own: true}},
		{"gofmt -w x.go && go vet ./...", "", want{runs: true, after: true, own: true}},
		{"perl -pi -e 's/a/b/' src/main.c", "", want{writes: true}},
		{"for i in 1 2 3; do go test -count=1 ./internal/core; done", "", want{runs: true, after: true}},
		{"if ! go build ./...; then echo broken; fi", "", want{runs: true, after: true}},
		{"while ! curl -s localhost:8080/health; do sleep 1; done", "", want{runs: true, after: true}},
		{"for f in *.go; do echo $f; done", "", want{}},
	} {
		got := classifyShell(c.cmd, c.cwd)
		g := want{got.writes, got.runs, got.runAfterWrite, got.own, got.andAfter}
		if g != c.want {
			t.Errorf("%q (in %q): %+v, want %+v", c.cmd, c.cwd, g, c.want)
		}
	}
}

func exitP(n int) *int { return &n }

// The ledger: the last change of a file resets the runs; the header says what ran after it,
// with each command's latest result, at most four; unverified says what's missing.
func TestRunLedger(t *testing.T) {
	step := func(led *runLedger, kind, status, title, input string, exit *int, timedOut bool) {
		led.Steps++
		led.add(toolStep{Kind: kind, Status: status, Title: title, Input: input, Exit: exit, TimedOut: timedOut}, int64(led.Steps))
	}
	none := func(s string) string { return s }

	var led runLedger
	step(&led, "execute", "completed", "go test ./...", "", exitP(0), false)
	if led.runLine(none) != "" || led.unverified() != "" {
		t.Errorf("no change in the task: %q %q", led.runLine(none), led.unverified())
	}
	step(&led, "edit", "completed", "internal/x.go", `{"filePath":"/work/app/internal/x.go","oldString":"a"`, nil, false)
	step(&led, "execute", "completed", "git status", "", exitP(0), false)
	if h := led.runLine(none); h != "Nothing was run after the last file change (step 2 of 3)." || led.unverified() != "nothing" {
		t.Errorf("nothing run: %q %q", h, led.unverified())
	}
	step(&led, "edit", "failed", "internal/y.go", `{"filePath":"/work/app/internal/y.go"}`, nil, false) // (a failed edit changed nothing)
	step(&led, "edit", "completed", "README.md", `{"filePath":"/work/app/README.md"}`, nil, false)      // (docs don't count)
	step(&led, "edit", "completed", "", `{"filePath":"/tmp/scratch.py"}`, nil, false)
	if led.ChangeStep != 2 {
		t.Errorf("the last change is step %d, want 2", led.ChangeStep)
	}
	step(&led, "execute", "completed", "go test ./...", "", exitP(1), false)
	if w := led.unverified(); !strings.Contains(w, "go test ./...") || !strings.Contains(w, "exit 1") {
		t.Errorf("a failing test: %q", w)
	}
	step(&led, "execute", "completed", "go vet ./...", "", exitP(0), false)
	if led.unverified() == "" {
		t.Error("a passing vet covered the failing test")
	}
	step(&led, "execute", "completed", "go test ./...", "", exitP(0), false)
	if led.unverified() != "" {
		t.Errorf("the test passed again: %q", led.unverified())
	}
	step(&led, "execute", "completed", "cd /work/app && go build ./... 2>&1 | tail -3", "", exitP(0), false)
	step(&led, "execute", "completed", "make check", "", nil, true)
	step(&led, "execute", "completed", "npm test", "", nil, false)
	step(&led, "execute", "failed", "make lint", "", nil, false)
	h := led.runLine(func(s string) string { return strings.ReplaceAll(s, "check", "*****") })
	for _, want := range []string{"After the last file change (step 2 of 13): ran ", "`go build ./... 2>&1 | tail -3` (piped: its own result unknown)",
		"`make *****` (timed out)", "`npm test` (exit unknown)", "`make lint` (didn't finish)", "(and 2 more before them)."} {
		if !strings.Contains(h, want) {
			t.Errorf("header lacks %q: %s", want, h)
		}
	}
	if strings.Contains(h, "go vet") || strings.Contains(h, "/work/app") {
		t.Errorf("header: %s", h)
	}
	if w := led.unverified(); !strings.Contains(w, "make check") || !strings.Contains(w, "timed out") {
		t.Errorf("a check that timed out: %q", w)
	}
	// a script that edits, then its run on the same line
	step(&led, "execute", "completed", "sed -i 's/a/b/' x.go && go test ./...", "", exitP(0), false)
	if led.ChangeStep != led.Steps || len(led.Runs) != 1 || led.unverified() != "" {
		t.Errorf("edit && test: change %d of %d, runs %+v", led.ChangeStep, led.Steps, led.Runs)
	}
	// a shell's working directory, from its input
	step(&led, "execute", "completed", "cat > t.go <<'EOF'\nx\nEOF", `{"command":"…","cwd":"/work/.scratch/probe"}`, exitP(0), false)
	if led.ChangeStep == led.Steps {
		t.Error("a file written in a scratch directory counted")
	}
	if got := shortCmd("cd /work/app && python3 - <<'EOF'\nprint(`x`)\nEOF"); got != "python3 - <<'EOF' …" {
		t.Errorf("shortCmd: %q", got)
	}
	if got := shortCmd(strings.Repeat("x", 100)); len([]rune(got)) != 81 {
		t.Errorf("shortCmd isn't clipped: %q", got)
	}
	// a secret across the clip is masked whole (masked first, then clipped)
	var sec runLedger
	step(&sec, "edit", "completed", "x.go", `{"filePath":"/work/app/x.go"}`, nil, false)
	step(&sec, "execute", "completed", strings.Repeat("y", 74)+" TOKEN=hunter2secret ./check", "", exitP(0), false)
	if h := sec.runLine(func(s string) string { return strings.ReplaceAll(s, "hunter2secret", "*****") }); strings.Contains(h, "hunt") {
		t.Errorf("a secret's head shows: %s", h)
	}
}

// The ledger on fingerprints: a reviewer that checks out a branch and only reads has changed
// the work tree (the run line says by what); a call without a fingerprint (skipped) makes the
// known one unknown, so the test run after it isn't blamed for its change.
func TestRunLedgerFingerprints(t *testing.T) {
	var led runLedger
	led.work.tree = "t0"
	step := func(cmd, tree string, exit int, changed ...string) {
		led.Steps++
		led.add(toolStep{Kind: "execute", Status: "completed", Title: cmd, Input: `{"command":"…"}`, Exit: &exit, Tree: tree, TreeChanged: changed}, int64(led.Steps))
	}
	step("git fetch origin && git checkout pr-36", "t1", 0, "app/x.go", "app/y.go")
	step("git diff main...HEAD", "t1", 0)
	step("rg -n Evict internal/", "t1", 0)
	// (moving to someone else's commits isn't the agent's change: a reviewer that only reads
	// gets no run line and no refusal)
	if led.ChangeStep != 0 {
		t.Errorf("a reviewer's checkout counted as its change (step %d): %q", led.ChangeStep, led.runLine(func(s string) string { return s }))
	}
	led = runLedger{work: workState{tree: "t0"}}
	step("git checkout -- app/x.go", "t1", 0, "app/x.go")
	if led.ChangeStep != 1 {
		t.Errorf("restoring a file is a change: step %d", led.ChangeStep)
	}
	led = runLedger{work: workState{tree: "t0"}}
	step("python3 /tmp/patch.py", "t1", 0, "app/x.go")
	led.Steps++
	led.add(toolStep{Kind: "execute", Status: "completed", Title: "python3 /tmp/patch2.py", Input: `{"command":"…"}`}, int64(led.Steps)) // (tree_skipped)
	step("go test ./...", "t2", 0)
	// (the skipped call reads as a run: nothing in it says it writes; the test after it isn't the change)
	if led.ChangeStep != 1 || len(led.Runs) != 2 || led.Runs[1].Cmd != "go test ./..." {
		t.Errorf("after a skipped fingerprint: change at %d, runs %+v", led.ChangeStep, led.Runs)
	}
}
