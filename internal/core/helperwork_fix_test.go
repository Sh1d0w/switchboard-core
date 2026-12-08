package core

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Through the report tool: a check that leaves coverage output git doesn't ignore is a run
// (the report goes, with the line); a check whose output still reads as a change (too many
// files to list) refuses the report at most twice in the task; a reviewer that checks out a
// branch and reads gets no line; a pull after the runs is said.
func TestReportRunLineCheckOutputAndMoves(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	_ = e.st.CreateProject(p)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(lead)
	h := &store.Thread{ProjectID: p.ID, ParentID: lead.ID, Kind: "sub", Role: "backend", Status: "running"}
	_ = e.st.CreateThread(h)
	task := func(text string) {
		e.Emit(p.ID, h.ID, "agent_message", map[string]any{"from": lead.ID, "to": h.ID, "kind": "task", "text": text}, false)
		e.Emit(p.ID, h.ID, "run_started", map[string]any{"mail_ids": []int{}, "tree": "t0", "head": "h0"}, false)
	}
	sh := func(cmd, tree, head string, exit int, more int, changed ...string) {
		pl := map[string]any{"title": cmd, "kind": "execute", "status": "completed", "input": `{"command":"…"}`, "exit": exit, "tree": tree, "head": head}
		if len(changed) > 0 {
			pl["tree_changed"] = changed
		}
		if more > 0 {
			pl["tree_more"] = more
		}
		e.Emit(p.ID, h.ID, "tool_call", pl, false)
	}
	edit := func(file, tree string) {
		e.Emit(p.ID, h.ID, "tool_call", map[string]any{"title": file, "kind": "edit", "status": "completed",
			"input": `{"filePath":"/work/app/` + file + `","oldString":"a","newString":"b"}`, "tree": tree, "head": "h0", "tree_changed": []string{"app/" + file}}, false)
		// (its self-review: the report wants one after a change to code)
		e.Emit(p.ID, h.ID, "tool_call", map[string]any{"title": "switchboard_skill", "kind": "other", "status": "completed", "input": `{"name":"code-review"}`, "tree": tree, "head": "h0"}, false)
	}
	report := func() (store.Mail, error) {
		if _, err := call(t, e, h, "report", `{"result":"Done","changed_files":["app/src/x.ts"]}`); err != nil {
			return store.Mail{}, err
		}
		ms, _ := e.st.TakeMail(lead.ID, 50, false)
		return ms[len(ms)-1], nil
	}

	task("fix x")
	edit("src/x.ts", "t1")
	sh("npm test -- --coverage", "t2", "h0", 0, 0, "app/coverage/index.html", "app/coverage/lcov.info")
	if m, err := report(); err != nil || m.RunLine != "After the last file change (step 1 of 3): ran `npm test -- --coverage` (exit 0)." {
		t.Fatalf("a coverage run: %q %v", m.RunLine, err)
	}

	task("fix y")
	edit("src/x.ts", "t3")
	refused := 0
	for i := 0; i < 4; i++ {
		sh("npm test", fmt.Sprintf("u%d", i), "h0", 0, 300) // (over the cap, couldn't tell: a change each time)
		if _, err := report(); err != nil {
			refused++
		} else {
			break
		}
	}
	if refused != maxVerifyAsks {
		t.Errorf("refused %d times in the task", refused)
	}

	task("review PR 12")
	sh("git fetch origin && git checkout pr-12 2>/dev/null", "t9", "h9", 0, 0, "app/src/a.ts", "app/src/b.ts")
	sh("git diff main...HEAD", "t9", "h9", 0, 0)
	if m, err := report(); err != nil || m.RunLine != "" {
		t.Fatalf("a reviewer: %q %v", m.RunLine, err)
	}

	task("fix z")
	edit("src/x.ts", "t10")
	sh("npm test", "t10", "h9", 0, 0)
	sh("git pull origin main", "t11", "h10", 0, 0, "app/src/c.ts")
	if m, err := report(); err != nil || !strings.HasSuffix(m.RunLine, "ran `npm test` (exit 0) (the checkout moved after these runs).") {
		t.Fatalf("a pull after the runs: %q %v", m.RunLine, err)
	}
}
