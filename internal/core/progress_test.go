package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func stepCall(title, kind string, input map[string]any, output string) json.RawMessage {
	in, _ := json.Marshal(input)
	b, _ := json.Marshal(map[string]string{"title": title, "kind": kind, "status": "completed", "input": string(in), "output": output})
	return b
}

// shCall is a shell command (OpenCode's bash: the title is the command).
func shCall(cmd, output string) json.RawMessage {
	return stepCall(cmd, "execute", map[string]any{"command": cmd, "description": "run"}, output)
}

// editCall is an edit of path, a new change each i.
func editCall(path string, i int) json.RawMessage {
	return stepCall(path, "edit", map[string]any{"filePath": "/work/app/" + path, "oldString": fmt.Sprintf("a%d", i), "newString": fmt.Sprintf("b%d", i)},
		"Edit applied successfully.")
}

func readCall(path, output string) json.RawMessage {
	return stepCall(path, "read", map[string]any{"filePath": path}, output)
}

func fetchCall(url string) json.RawMessage {
	return stepCall(url+" (text/html)", "fetch", map[string]any{"url": url, "format": "markdown"}, "Page text about "+url)
}

// watchedHelper is an agent with a coordinator, at the start of a turn.
func watchedHelper(t *testing.T) (*advisorSetup, *store.Thread, *threadRT) {
	t.Helper()
	a := newAdvisorSetup(t) // (no advisor set: the watchdog never asks one anyway)
	h, _ := a.e.st.Thread(a.helper.ID)
	rt := &threadRT{id: h.ID, ch: make(chan struct{})}
	a.e.loopWatch(rt, h, "run_started", nil)
	return a, h, rt
}

func think(a *advisorSetup, rt *threadRT, h *store.Thread) {
	a.e.loopWatch(rt, h, "reasoning", json.RawMessage(`{"text":"Next I check the build."}`))
}

// A healthy debug session: read, grep, edit, build (the same empty output every time), run
// the tests (new failures until they pass), now and then a debug line put in and taken out
// again (the same line each time), with a thought every other round. However long it
// goes, it's never warned or stopped; at stepNoteAt calls it's told how long the turn is.
func TestProgressLeavesHealthyWorkAlone(t *testing.T) {
	a, h, rt := watchedHelper(t)
	calls := 0
	call := func(ev json.RawMessage) {
		calls++
		a.e.loopWatch(rt, h, "tool_call", ev)
		if n := rt.takeNudge(); n != "" && !(calls == stepNoteAt && strings.Contains(n, "This turn has taken 150 tool calls")) {
			t.Fatalf("call %d: %q", calls, n)
		}
	}
	for i := 0; calls < stepNoteAt+50; i++ {
		if i%2 == 0 {
			think(a, rt, h)
		}
		call(shCall(fmt.Sprintf(`grep -rn "handler%d" internal/`, i), fmt.Sprintf("internal/api/h%d.go:12: func handler%d()", i, i)))
		call(readCall(fmt.Sprintf("/work/app/internal/api/h%d.go", i), fmt.Sprintf("package api // file %d", i)))
		call(editCall(fmt.Sprintf("internal/api/h%d.go", i), i))
		if i%5 == 0 { // a debug line, run, taken out again: the same line every time
			debug := map[string]any{"filePath": "/work/app/internal/api/api.go", "oldString": "\treturn h", "newString": "\tlog.Printf(\"h=%v\", h)\n\treturn h"}
			call(stepCall("work/app/internal/api/api.go", "edit", debug, "Edit applied successfully."))
			call(shCall("cd /work/app && go test ./internal/api/ -run TestHandler", fmt.Sprintf("h=%d\n--- FAIL", i)))
			debug["oldString"], debug["newString"] = debug["newString"], debug["oldString"]
			call(stepCall("work/app/internal/api/api.go", "edit", debug, "Edit applied successfully."))
		}
		call(shCall("cd /work/app && go build ./...", ""))
		call(shCall("cd /work/app && go vet ./internal/api/", ""))
		call(shCall("cd /work/app && go test ./internal/api/", fmt.Sprintf("--- FAIL: TestHandler%d", i)))
	}
	// a frontier model reading code in a burst, without a word in between: all new answers
	for i := 0; i < 120; i++ {
		call(shCall(fmt.Sprintf("sed -n %d,%dp internal/core/engine.go", i*40, i*40+40), fmt.Sprintf("// lines %d…", i*40)))
	}
	if cancels(rt) != 0 {
		t.Error("healthy work stopped")
	}
	if errs := loopErrors(t, a.e, h); len(errs) != 0 {
		t.Errorf("errors: %q", errs)
	}
}

// The fixer's pattern: varied commands (no exact loop), nothing changed, the answers mostly
// ones it had already seen. Warned once with what was seen and what to do; still stuck after
// a fresh window, the turn is stopped and the coordinator told.
func TestProgressRepeatsWarnThenStop(t *testing.T) {
	a, h, rt := watchedHelper(t)
	seen := []string{"lib/a.dart:3: ScrollCacheExtent", "No files found", "error: Undefined name 'ScrollCacheExtent'", "lib/b.dart:9: ScrollCacheExtent", "export 'src/viewport.dart';"}
	i := 0
	stuck := func(n int) string {
		var nudge string
		for k := 0; k < n; k++ {
			i++
			if i%progressRepeatIdle == progressRepeatQuiet { // (a word now and then, not between the calls)
				think(a, rt, h)
			}
			cmd := fmt.Sprintf(`grep -rn "ScrollCacheExtent" /opt/flutter/packages/flutter/lib/src/widgets/ -m %d`, i) // (never the same call twice)
			a.e.loopWatch(rt, h, "tool_call", shCall(cmd, seen[i%len(seen)]))
			if n := rt.takeNudge(); n != "" {
				if nudge != "" {
					t.Fatalf("warned twice: %q", n)
				}
				nudge = n
			}
		}
		return nudge
	}
	if n := stuck(progressWindow - 1); n != "" || cancels(rt) != 0 {
		t.Fatalf("warned before the window filled: %q", n)
	}
	n := stuck(1)
	for _, want := range []string{"[Switchboard] You've made 40 tool calls without changing a file", "35 of the last 40 results were the same",
		"hypothesis", "confirm or refute", "switchboard_send_message", "will stop your turn"} {
		if !strings.Contains(n, want) {
			t.Fatalf("warning without %q: %q", want, n)
		}
	}
	if n := stuck(progressWindow - 1); n != "" || cancels(rt) != 0 {
		t.Fatalf("warned again, or stopped, before a fresh window: %q, %d", n, cancels(rt))
	}
	stuck(1)
	if cancels(rt) != 1 {
		t.Fatalf("not stopped: %d cancels", cancels(rt))
	}
	if errs := loopErrors(t, a.e, h); len(errs) != 1 || !strings.Contains(errs[0], "Switchboard stopped this turn: it was warned earlier in this turn, and still it made 40 tool calls") || !strings.Contains(errs[0], "(80 calls this turn)") {
		t.Errorf("why: %q", errs)
	}
	if n, _ := a.e.st.PendingMail(a.lead.ID); n != 1 {
		t.Errorf("the coordinator wasn't told: %d mails", n)
	}
	// a new turn starts afresh
	a.e.loopWatch(rt, h, "run_started", nil)
	if n := stuck(progressWindow - 1); n != "" {
		t.Errorf("a new turn didn't start afresh: %q", n)
	}
}

// Silence: a long stretch with nothing changed and no reasoning at all, only a fifth of the
// answers repeating (the fixer's first 120 calls). The same with a thought now and then is
// left alone. The user's own chat is told to tell the user, not an agent.
func TestProgressQuietStall(t *testing.T) {
	run := func(thinkEvery int) (string, int) {
		a, _, _ := watchedHelper(t)
		h, _ := a.e.st.Thread(a.own.ID)
		rt := &threadRT{id: h.ID, ch: make(chan struct{})}
		a.e.loopWatch(rt, h, "run_started", nil)
		for i := 1; i < stepNoteAt; i++ {
			if thinkEvery > 0 && i%thinkEvery == 0 {
				think(a, rt, h)
			}
			out := fmt.Sprintf("material_ui/lib/src/w%d.dart:1: export", i)
			if i%4 == 0 {
				out = "No matches" // (a quarter of them say the same)
			}
			a.e.loopWatch(rt, h, "tool_call", shCall(fmt.Sprintf(`grep -rn "export" material_ui/lib/src/w%d.dart`, i), out))
			if n := rt.takeNudge(); n != "" {
				return n, i
			}
		}
		return "", 0
	}
	n, at := run(0)
	if at != progressQuietIdle || !strings.Contains(n, "without a word of reasoning") || !strings.Contains(n, "tell the user") ||
		strings.Contains(n, "switchboard_send_message") {
		t.Errorf("at %d: %q", at, n)
	}
	if n, at := run(10); n != "" {
		t.Errorf("warned at %d with reasoning between: %q", at, n)
	}
}

// Back and forth: a change undone and made again counts, each time; a single undo (trying
// something and taking it back) doesn't, nor do edits that move on. The same for a sed
// substitution and its inverse, and a file written back to contents it had.
func TestProgressRevertedEdits(t *testing.T) {
	var p progress
	obs := func(ev json.RawMessage) stall {
		var s toolStep
		_ = json.Unmarshal(ev, &s)
		st, _ := p.observe(s)
		return st
	}
	edit := func(path, old, nw string) json.RawMessage {
		return stepCall(path, "other", map[string]any{"filePath": path, "oldString": old, "newString": nw}, "Edit applied successfully.")
	}
	write := func(path, content string) json.RawMessage {
		return stepCall(path, "edit", map[string]any{"filePath": path, "content": content}, "Wrote file successfully.")
	}
	const v1, v2 = "theme_provider: ^1.0.0", "theme_provider: ^2.0.0"
	obs(edit("/work/app/pubspec.yaml", v1, v2))
	obs(edit("/work/app/lib/main.dart", "a", "b"))
	obs(write("/work/app/lib/x.dart", "v1"))
	obs(write("/work/app/lib/x.dart", "v1")) // (the same write twice: not back to anything)
	obs(write("/work/app/lib/x.dart", "v2"))
	if st := obs(edit("/work/app/pubspec.yaml", v2, v1)); st.reverts != 0 || st.idle != 1 {
		t.Fatalf("a single undo: %d reverts (want none), idle %d (an undo isn't progress)", st.reverts, st.idle)
	}
	if st := obs(edit("/work/app/pubspec.yaml", v1, v2)); st.reverts != 1 {
		t.Fatalf("made again after it was undone: %d", st.reverts)
	}
	if _, stalled := p.stalled(); stalled {
		t.Fatal("stalled on a single change made again")
	}
	if st := obs(edit("/work/app/pubspec.yaml", v2, v1)); st.reverts != 2 {
		t.Fatalf("back and forth twice: %d", st.reverts)
	}
	if _, stalled := p.stalled(); stalled {
		t.Fatal("stalled with a change just made before")
	}
	var st stall
	for i := 0; st.idle < progressRevertIdle; i++ {
		st = obs(shCall(fmt.Sprintf("flutter analyze lib/%d", i), fmt.Sprint(i, " issues")))
	}
	if _, stalled := p.stalled(); stalled {
		t.Fatal("stalled on calls that went nowhere (that's for the other triggers)")
	}
	st = obs(edit("/work/app/pubspec.yaml", v1, v2))
	if _, stalled := p.stalled(); !stalled || st.reverts != 3 {
		t.Fatalf("back and forth again after %d calls without a change: not stalled (%d)", st.idle, st.reverts)
	}
	if w := st.what(true); w != "you've gone back and forth on your edits: 3 changes made again after they were undone" {
		t.Errorf("what: %q", w)
	}
	p = progress{}
	obs(write("/work/app/lib/x.dart", "v1"))
	obs(write("/work/app/lib/x.dart", "v2"))
	if st := obs(write("/work/app/lib/x.dart", "v1")); st.reverts != 1 {
		t.Errorf("a file written back to earlier contents: %d", st.reverts)
	}
	// the fixer's imports, swapped with sed and back, twice (its calls 168, 173, 197 and 204)
	p = progress{}
	to := `cd /work/app && sed -i "s|import 'package:flutter/services.dart';|import 'package:material_ui/src/services.dart';|" lib/a.dart lib/b.dart`
	back := `cd /work/app && sed -i "s|import 'package:material_ui/src/services.dart';|import 'package:flutter/services.dart';|" lib/a.dart lib/b.dart`
	obs(shCall(to, ""))
	obs(shCall(`cd /work/app && flutter build web 2>&1 | tail -5`, "Error: Undefined name"))
	if st := obs(shCall(back, "")); st.reverts != 0 || st.idle != 2 {
		t.Errorf("a sed substitution undone once: %d reverts, idle %d", st.reverts, st.idle)
	}
	obs(shCall(to, ""))
	if st := obs(shCall(back, "")); st.reverts != 2 {
		t.Errorf("sed back and forth twice: %d reverts", st.reverts)
	}
}

// Through loopWatch: going back and forth twice, with nothing else changed for a while, warns
// in those words.
func TestProgressRevertsWarn(t *testing.T) {
	a, h, rt := watchedHelper(t)
	sed := func(from, to string) json.RawMessage {
		return shCall(fmt.Sprintf(`cd /work/app && sed -i 's/%s/%s/' lib/main.dart`, from, to), "")
	}
	calls := []json.RawMessage{sed("ScrollCacheExtent", "CacheExtent"), shCall("flutter analyze", "1 issue"),
		sed("CacheExtent", "ScrollCacheExtent"), shCall("flutter analyze", "2 issues"), sed("ScrollCacheExtent", "CacheExtent")}
	for i := 0; i < progressRevertIdle-4; i++ { // (nothing else changed since the first sed)
		calls = append(calls, shCall(fmt.Sprintf(`grep -rn "CacheExtent" lib/src/w%d.dart`, i), fmt.Sprint("w", i)))
	}
	calls = append(calls, sed("CacheExtent", "ScrollCacheExtent"))
	for i, ev := range calls {
		a.e.loopWatch(rt, h, "tool_call", ev)
		last := i == len(calls)-1
		if n := rt.takeNudge(); (n != "") != last {
			t.Fatalf("call %d: %q", i+1, n)
		} else if last && !strings.Contains(n, "You've gone back and forth on your edits: 2 changes made again") {
			t.Errorf("warning: %q", n)
		}
	}
}

// What counts as changing files (changeOf, shared with the run ledger): with a fingerprint,
// a different one, unless only documentation or build output changed, or only a formatter
// ran; without one (an older runner), what the command or the tool says.
func TestChangeOf(t *testing.T) {
	sh := func(cmd string) toolStep {
		return toolStep{Title: cmd, Kind: "execute", Status: "completed", Input: `{"command":"…"}`}
	}
	fp := func(s toolStep, tree string, changed ...string) toolStep {
		s.Tree, s.TreeChanged = tree, changed
		return s
	}
	for _, c := range []struct {
		name          string
		known         string
		s             toolStep
		changed, meas bool
	}{
		// measured
		{"an edit via a python script", "t0", fp(sh("cat > /tmp/patch.py << 'EOF'\nopen('/work/repo/x.go','w').write(s)\nEOF\npython3 /tmp/patch.py"), "t1", "repo/x.go"), true, true},
		{"a quoted > in a test run", "t0", fp(sh(`go test ./... && echo ">>> done"`), "t0"), false, true},
		{"sys.stdout.write", "t0", fp(sh(`python3 -c 'import sys; sys.stdout.write("x")'`), "t0"), false, true},
		{"git -C … merge", "t0", fp(sh("git -C /work/repo merge x"), "t1", "repo/a.go", "repo/b.go"), true, true},
		{"only docs", "t0", fp(sh("echo x >> README.md"), "t1", "repo/README.md", "repo/docs/site/a.md"), false, true},
		{"build output", "t0", fp(sh("go test -coverprofile=c.out ./..."), "t1", "repo/c.out"), false, true},
		{"an unignored binary: the build's output", "t0", fp(sh("go build ./cmd/x"), "t1", "repo/cmd/x/x"), false, true},
		{"a formatter", "t0", fp(sh("gofmt -w internal/x.go"), "t1", "repo/internal/x.go"), false, true},
		{"too many to list", "t0", toolStep{Title: "x", Kind: "execute", Status: "completed", Tree: "t1", TreeMore: 3}, true, true},
		// (git saw nothing: a file in a nested repository, or an ignored one; the edit tool's word stands)
		{"an edit tool, same tree", "t0", fp(toolStep{Title: "x.go", Kind: "edit", Status: "completed", Input: `{"filePath":"/work/repo/x.go"}`}, "t0"), true, true},
		{"an edit tool of docs, same tree", "t0", fp(toolStep{Title: "a.md", Kind: "edit", Status: "completed", Input: `{"filePath":"/work/repo/a.md"}`}, "t0"), false, true},
		{"an edit tool in /tmp, same tree", "t0", fp(toolStep{Title: "p.py", Kind: "edit", Status: "completed", Input: `{"filePath":"/tmp/p.py"}`}, "t0"), false, true},
		{"a failed call that changed files", "t0", toolStep{Title: "sed -i s/a/b/ gen.go", Kind: "execute", Status: "failed", Tree: "t1", TreeChanged: []string{"repo/gen.go"}}, true, true},
		{"a generator's output (files the agent never wrote)", "t0", toolStep{Title: "./gen.sh", Kind: "execute", Status: "completed", Tree: "t1", TreeChanged: []string{"repo/gen.go"}}, false, true},
		{"a read", "t0", toolStep{Title: "x.go", Kind: "read", Status: "completed"}, false, false},
		// guessed (no fingerprint, or none known before it)
		{"no baseline: guessed", "", fp(sh("sed -i 's/a/b/' x.go"), "t1"), true, false},
		{"sed -i", "", sh(`cd /work/app && sed -i 's/a/b/' x.go`), true, false},
		{"heredoc into code", "", sh("cat > /work/app/lib/main.dart <<'EOF'\nx\nEOF"), true, false},
		{"notes", "", sh(`echo hi >> notes.md`), false, false},
		{"python script", "", sh("python3 - <<'EOF'\np='a.py'\ns=open(p).read()\nopen(p,'w').write(s)\nEOF"), true, false},
		{"stdout only", "", sh(`python3 -c 'import sys; sys.stdout.write("x")'`), false, false},
		{"git checkout --", "", sh(`git checkout -- lib/a.dart`), true, false},
		{"git -C merge", "", sh(`git -C /work/repo merge x`), true, false},
		{"git stash pop", "", sh(`git stash pop`), true, false},
		{"gofmt -w", "", sh(`gofmt -w internal/core/x.go`), false, false},
		{"test run", "", sh(`go test ./... 2>&1 | tail -5`), false, false},
		{"quoted > in grep", "", sh(`grep -n ">= 3" x.go`), false, false},
		{"quoted >>> in echo", "", sh(`go test ./... && echo ">>> done"`), false, false},
		{"build to null", "", sh(`go build ./... >/dev/null 2>&1`), false, false},
		{"scratch", "", sh(`cd /tmp/tsc_test && cat > lib/main.dart <<'EOF'`), false, false},
		{"edit tool", "", toolStep{Title: "x.go", Kind: "edit", Status: "completed", Input: `{"filePath":"/work/app/x.go"}`}, true, false},
		{"edit tool as other", "", toolStep{Title: "x.go", Kind: "other", Status: "completed", Input: `{"filePath":"/work/app/x.go","oldString":"a","newString":"b"}`}, true, false},
		{"edit of docs", "", toolStep{Title: "a.md", Kind: "edit", Status: "completed", Input: `{"filePath":"/work/app/docs/a.md"}`}, false, false},
	} {
		got := changeOf(workState{tree: c.known}, c.s)
		if got.changed != c.changed || got.measured != c.meas {
			t.Errorf("%s: changed %v measured %v, want %v %v", c.name, got.changed, got.measured, c.changed, c.meas)
		}
	}
}

// One escalation for both guards: told it was getting nowhere, a loop after that stops the
// turn; told it was looping, a stall after that stops it.
func TestProgressSharesEscalationWithTheLoopGuard(t *testing.T) {
	a, h, rt := watchedHelper(t)
	for i := 1; i <= progressWindow; i++ { // stalled: answers it had seen
		a.e.loopWatch(rt, h, "tool_call", shCall(fmt.Sprintf("grep -c x f%d", i), fmt.Sprint(i%3)))
	}
	if !strings.Contains(rt.takeNudge(), "without changing a file") {
		t.Fatal("no stall warning")
	}
	for i := 0; i < loopWindow; i++ {
		a.e.loopWatch(rt, h, "tool_call", []json.RawMessage{loopA, loopB}[i%2])
	}
	if cancels(rt) != 1 || rt.takeNudge() != "" {
		t.Fatalf("a loop after the stall warning: %d cancels", cancels(rt))
	}
	if errs := loopErrors(t, a.e, h); len(errs) != 1 || !strings.Contains(errs[0], "went round in a loop after it was warned earlier in this turn that it was getting nowhere") {
		t.Errorf("why: %q", errs)
	}

	a, h, rt = watchedHelper(t)
	for i := 0; i < loopWindow; i++ {
		a.e.loopWatch(rt, h, "tool_call", []json.RawMessage{loopA, loopB}[i%2])
	}
	if !strings.Contains(rt.takeNudge(), "going round in a loop") {
		t.Fatal("no loop warning")
	}
	for i := 1; i <= 2*progressWindow && cancels(rt) == 0; i++ {
		a.e.loopWatch(rt, h, "tool_call", shCall(fmt.Sprintf("grep -c y g%d", i), fmt.Sprint(i%3)))
		if n := rt.takeNudge(); n != "" {
			t.Fatalf("warned again instead of stopped: %q", n)
		}
	}
	if errs := loopErrors(t, a.e, h); cancels(rt) != 1 || len(errs) != 1 || !strings.Contains(errs[0], "it was warned earlier in this turn, and still") {
		t.Errorf("a stall after the loop warning: %d cancels, %q", cancels(rt), errs)
	}
}

// The research gate: a report after web searches with no page opened is refused once, with
// the count; the second try goes through, delivered once. A page opened, a single search, or
// a report that says the facts are unverified pass at once. Artifacts too.
func TestResearchGate(t *testing.T) {
	a, h, rt := watchedHelper(t)
	report := func(text string) error {
		_, err := a.e.callTool(context.Background(), rt, h, "report", json.RawMessage(`{"result":`+fmt.Sprintf("%q", text)+`}`))
		return err
	}
	for i := 0; i < 4; i++ {
		rt.searched()
		a.e.loopWatch(rt, h, "tool_call", stepCall("switchboard_web_search", "other", map[string]any{"query": fmt.Sprint("ram prices ", i)}, "<web-results>…</web-results>"))
	}
	err := report("DDR5 32GB costs about 95 EUR at most shops.")
	if err == nil || !strings.Contains(err.Error(), "You searched 4 times and opened no page") || !strings.Contains(err.Error(), "webfetch") {
		t.Fatalf("not refused: %v", err)
	}
	if n, _ := a.e.st.PendingMail(a.lead.ID); n != 0 {
		t.Fatal("delivered although refused")
	}
	if err := report("DDR5 32GB costs about 95 EUR at most shops."); err != nil {
		t.Fatalf("refused twice: %v", err)
	}
	if n, _ := a.e.st.PendingMail(a.lead.ID); n != 1 {
		t.Errorf("delivered %d times", n)
	}

	pass := func(name string, prep func(a *advisorSetup, h *store.Thread, rt *threadRT), text string) {
		t.Helper()
		a, h, rt := watchedHelper(t)
		rt.searched()
		prep(a, h, rt)
		if _, err := a.e.callTool(context.Background(), rt, h, "report", json.RawMessage(`{"result":`+fmt.Sprintf("%q", text)+`}`)); err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
	}
	pass("one search", func(*advisorSetup, *store.Thread, *threadRT) {}, "The flag is --wasm.")
	pass("a page opened", func(a *advisorSetup, h *store.Thread, rt *threadRT) {
		rt.searched()
		a.e.loopWatch(rt, h, "tool_call", shCall("sleep 5", "")) // (a wait, then the page: counted all the same)
		a.e.loopWatch(rt, h, "tool_call", fetchCall("https://pub.dev/packages/nylo_framework"))
	}, "nylo_framework 7.6.1 is the latest.")
	pass("curl", func(a *advisorSetup, h *store.Thread, rt *threadRT) {
		rt.searched()
		a.e.loopWatch(rt, h, "tool_call", shCall("curl -s https://pub.dev/api/packages/nylo_support | head", `{"name":"nylo_support"}`))
	}, "nylo_support 7.38.1 is the latest.")
	pass("said unverified", func(a *advisorSetup, h *store.Thread, rt *threadRT) { rt.searched() },
		"Prices (unverified search snippets): about 95 EUR.")

	// an artifact, after the todo gate: one refusal each, then it's made
	a, h, rt = watchedHelper(t)
	rt.searched()
	rt.searched()
	create := func() error {
		_, err := a.e.callTool(context.Background(), rt, h, "artifact_create", json.RawMessage(`{"title":"Laptops","kind":"markdown","content":"| model | price |"}`))
		return err
	}
	if err := create(); err == nil || !strings.Contains(err.Error(), "searched 2 times") {
		t.Fatalf("artifact not refused: %v", err)
	}
	if err := create(); err != nil {
		t.Fatalf("artifact refused twice: %v", err)
	}
	if as, _, _ := a.e.st.ListArtifacts(a.p.ID, store.ArtifactFilter{}); len(as) != 1 {
		t.Errorf("%d artifacts, want 1", len(as))
	}

	// with the todo gate: todos first, then the research gate, then delivered exactly once
	a, h, rt = watchedHelper(t)
	rt.searched()
	rt.searched()
	_ = a.e.st.SetTodos(h.ID, []byte(`[{"content":"compare prices","status":"in_progress"}]`))
	if err := report("Prices…"); err == nil || !strings.Contains(err.Error(), "todo list") {
		t.Fatalf("todo gate: %v", err)
	}
	_ = a.e.st.SetTodos(h.ID, []byte(`[{"content":"compare prices","status":"completed"}]`))
	if err := report("Prices…"); err == nil || !strings.Contains(err.Error(), "opened no page") {
		t.Fatalf("research gate after the todo gate: %v", err)
	}
	if err := report("Prices…"); err != nil {
		t.Fatal(err)
	}
	if n, _ := a.e.st.PendingMail(a.lead.ID); n != 1 {
		t.Errorf("delivered %d times", n)
	}
}

// A turn is told at stepNoteAt calls (only then), and stopped at maxStepsPerTurn.
func TestProgressStepNote(t *testing.T) {
	a, h, rt := watchedHelper(t)
	notes := 0
	for i := 1; i < maxStepsPerTurn; i++ {
		a.e.loopWatch(rt, h, "tool_call", shCall(fmt.Sprintf("cat f%d", i), fmt.Sprintf("x%d", i)))
		if n := rt.takeNudge(); n != "" {
			notes++
			if i != stepNoteAt || !strings.Contains(n, fmt.Sprintf("ends a turn at %d", maxStepsPerTurn)) || !strings.Contains(n, "switchboard_send_message") {
				t.Errorf("call %d: %q", i, n)
			}
		}
	}
	if notes != 1 || cancels(rt) != 0 {
		t.Fatalf("%d notes, %d cancels before the limit", notes, cancels(rt))
	}
	a.e.loopWatch(rt, h, "tool_call", shCall("cat last", "y"))
	if cancels(rt) != 1 {
		t.Error("not stopped at the limit")
	}
}

// With an advisor the loop warning can take a while; the calls made meanwhile don't count
// toward a stop: the watchdog starts afresh when the warning is handed over, not before.
func TestProgressStartsAfreshWithTheLoopWarning(t *testing.T) {
	old := loopWorkWait
	loopWorkWait = time.Hour // (until the workspace comes)
	t.Cleanup(func() { loopWorkWait = old })
	a := newAdvisorSetup(t)
	a.setProject(t, a.advisor)
	a.answer = "Stop grepping; ask your coordinator."
	h, _ := a.e.st.Thread(a.helper.ID)
	rt := &threadRT{id: h.ID, ch: make(chan struct{})}
	a.e.loopWatch(rt, h, "run_started", nil)
	for i := 0; i < loopWindow+2*progressWindow; i++ { // the warning is decided at 20; the advisor is slow
		a.e.loopWatch(rt, h, "tool_call", []json.RawMessage{loopA, loopB}[i%2])
	}
	if cancels(rt) != 0 || rt.takeNudge() != "" {
		t.Fatal("stopped or warned while the advisor was asked")
	}
	rt.putWork("### app\n(clean)")
	var n string
	for deadline := time.Now().Add(5 * time.Second); n == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		n = rt.takeNudge()
	}
	if !strings.Contains(n, "going round in a loop") {
		t.Fatalf("no loop warning: %q", n)
	}
	a.e.loopWatch(rt, h, "tool_call", loopA)
	if cancels(rt) != 0 {
		t.Fatal("stopped on the first call after the warning")
	}
}

// Regressions from a review of real turns, never warned: testing a phone app (tap, empty
// output; a screenshot into the same file; reading it; a thought every round), with and
// without the runner's fingerprints; and an agent reading code only through rg, without a
// word, many of its searches finding nothing and a few finding the same lines again.
func TestProgressLeavesTestingAndReadingAlone(t *testing.T) {
	withTree := func(ev json.RawMessage, tree string) json.RawMessage {
		if tree == "" {
			return ev
		}
		var m map[string]any
		_ = json.Unmarshal(ev, &m)
		m["tree"] = tree
		b, _ := json.Marshal(m)
		return b
	}
	for _, tree := range []string{"", "t0"} {
		a, h, rt := watchedHelper(t)
		a.e.loopWatch(rt, h, "run_started", json.RawMessage(`{"tree":"t0"}`))
		calls := 0
		call := func(ev json.RawMessage) {
			calls++
			a.e.loopWatch(rt, h, "tool_call", ev)
			if n := rt.takeNudge(); n != "" && !strings.Contains(n, "This turn has taken") {
				t.Fatalf("tree %q, call %d: %q", tree, calls, n)
			}
		}
		for i := 0; calls < 3*progressWindow+progressQuietIdle; i++ {
			think(a, rt, h)
			call(withTree(shCall(fmt.Sprintf("adb shell input tap 540 %d", 1200+i%3*100), ""), tree))
			call(withTree(shCall("adb exec-out screencap -p > /work/.scratch/s.png", ""), tree))
			call(readCall("/work/.scratch/s.png", "Image read successfully: /work/.scratch/s.png [image/png]"))
		}
		if cancels(rt) != 0 {
			t.Errorf("tree %q: the UI test was stopped", tree)
		}
	}

	a, h, rt := watchedHelper(t)
	for i := 1; i <= 2*progressQuietIdle; i++ {
		out := fmt.Sprintf("internal/core/f%d.go:%d: func sym%d()", i, i, i)
		switch {
		case i%6 == 0:
			out = "" // (nothing found)
		case i%6 == 3:
			out = "(no output)\n[exit 1]" // (nothing found, with the exit line the agent's plugin adds)
		case i%10 == 1:
			out = "internal/core/engine.go:40: type Engine struct" // (the same lines found again)
		}
		a.e.loopWatch(rt, h, "tool_call", shCall(fmt.Sprintf(`rg -n "sym%d" internal/`, i), out))
		if n := rt.takeNudge(); n != "" && !strings.Contains(n, "This turn has taken") {
			t.Fatalf("the rg reader, call %d: %q", i, n)
		}
	}
	if cancels(rt) != 0 {
		t.Error("the rg reader was stopped")
	}
}

// With the runner's fingerprints, a change is the work tree moving to contents it hadn't had
// this turn, whatever made it; going back to earlier contents is an undo, and doing so twice
// since the last new contents, with nothing else changed for a while, is back and forth.
func TestProgressFingerprints(t *testing.T) {
	var p progress
	p.started(toolStep{Tree: "t0"})
	obs := func(cmd, tree string, changed ...string) stall {
		st, _ := p.observe(toolStep{Title: cmd, Kind: "execute", Status: "completed", Input: `{"command":"…"}`, Output: tree, Tree: tree, TreeChanged: changed})
		return st
	}
	if st := obs("python3 /tmp/patch.py", "t1", "app/x.go"); st.idle != 0 {
		t.Fatalf("a script's edit isn't a change: idle %d", st.idle)
	}
	if st := obs(`go test ./... && echo ">>> done"`, "t1"); st.idle != 1 {
		t.Fatalf("a test run with a quoted > changed files: idle %d", st.idle)
	}
	if st := obs("echo x >> README.md", "t2", "app/README.md"); st.idle != 0 { // (the run line leaves docs out; the watchdog doesn't)
		t.Fatalf("a docs change isn't progress: idle %d", st.idle)
	}
	if st := obs("python3 /tmp/unpatch.py", "t0", "app/x.go"); st.idle != 1 || st.reverts != 0 { // (back: an undo)
		t.Fatalf("an undo: idle %d, reverts %d", st.idle, st.reverts)
	}
	if st := obs("python3 /tmp/patch.py", "t1", "app/x.go"); st.reverts != 1 {
		t.Fatalf("made again: reverts %d", st.reverts)
	}
	for i := 0; i < progressRevertIdle; i++ {
		obs(fmt.Sprintf("go test -run X%d ./...", i), "t1")
	}
	st := obs("python3 /tmp/unpatch.py", "t0", "app/x.go")
	if _, stalled := p.stalled(); !stalled || st.why != "reverts" || st.reverts != 2 {
		t.Fatalf("back and forth: %+v", st)
	}
	if st := obs("python3 /tmp/patch2.py", "t9", "app/y.go"); st.idle != 0 || st.reverts != 0 {
		t.Fatalf("new contents: %+v", st)
	}
	// comparing with and without a change through git (stash, test, pop; again later) is no
	// back and forth, however often
	p = progress{}
	p.started(toolStep{Tree: "t0"})
	obs("python3 /tmp/patch.py", "t1", "app/x.go")
	for round := 0; round < 3; round++ {
		obs("git stash", "t0", "app/x.go")
		obs("go test ./...", "t0")
		if st := obs("git stash pop", "t1", "app/x.go"); st.reverts != 0 {
			t.Fatalf("round %d: stash and pop counted as back and forth: %+v", round, st)
		}
		for i := 0; i < progressRevertIdle; i++ {
			obs(fmt.Sprintf("rg -n sym%d%d", round, i), "t1")
		}
	}
	if st, _ := p.stalled(); st.reverts != 0 || st.why == "reverts" { // (the same outputs repeat here: that's the other trigger's)
		t.Fatalf("stash and pop counted as back and forth: %+v", st)
	}
	// a call that may have changed files without a fingerprint (the runner skipped it): the
	// next fingerprint isn't blamed for its change
	p = progress{}
	p.started(toolStep{Tree: "t0"})
	obs("python3 /tmp/patch.py", "t1", "app/x.go")
	p.observe(toolStep{Title: "python3 /tmp/patch2.py", Kind: "execute", Status: "completed", Input: `{"command":"…"}`, Output: "x"})
	if st := obs("go test ./...", "t2"); st.idle != 2 { // (neither is a change: idle goes on)
		t.Fatalf("a test run after a skipped fingerprint taken for a change: idle %d", st.idle)
	}
	// a read of a file whose contents changed since it was last read is a new read
	var q progress
	read := func(out string) stall {
		st, _ := q.observe(toolStep{Title: "x.go", Kind: "read", Status: "completed", Input: `{"filePath":"/work/app/x.go"}`, Output: out})
		return st
	}
	read("v1")
	q.observe(toolStep{Title: "ls", Kind: "execute", Status: "completed", Input: `{"command":"ls"}`, Output: "x.go"})
	if st := read("v1"); st.idle != 2 {
		t.Fatalf("the same read again: idle %d", st.idle)
	}
	if st := read("v2"); st.idle != 0 {
		t.Fatalf("a read of new contents: idle %d", st.idle)
	}
}
