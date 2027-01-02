package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// stageRig is an agent of a project with the given stages set, with its task and one code change.
type stageRig struct {
	branch      map[string]any // the branch's files as its runner lists them (nil: it can't tell)
	edits       int
	e           *Engine
	model       string
	prs         map[string]*store.PullRequest
	lead, agent *store.Thread
	rt          *threadRT
}

func newStageRig(t *testing.T, stages ...string) *stageRig {
	t.Helper()
	e, model, lead, agent := consultSetup(t)
	e.consultSeams = &consultSeams{start: func(string) {}} // (no container here: the test plays the stage)
	s := &stageRig{branch: map[string]any{}, e: e, model: model, lead: lead, agent: agent, rt: &threadRT{id: agent.ID, ch: make(chan struct{})}}
	s.set(t, stages...)
	if err := e.stagesAtStart(agent); err != nil {
		t.Fatal(err)
	}
	e.Emit(agent.ProjectID, agent.ID, "agent_message", map[string]any{"from": lead.ID, "to": agent.ID, "kind": "task", "text": "Add it"}, false)
	return s
}

func (s *stageRig) set(t *testing.T, stages ...string) {
	t.Helper()
	p, err := s.e.st.Project(s.agent.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	p.Stages = store.Stages{}
	for _, st := range stages {
		slot := store.StageAgent{Model: s.model}
		switch st {
		case stagePlanner:
			p.Stages.Planner = slot
		case stageTester:
			p.Stages.Tester = slot
		case stageReviewer:
			p.Stages.Reviewer = slot
		}
	}
	if err := s.e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
}

func (s *stageRig) step(id string, p map[string]any) {
	if p["status"] == nil {
		p["status"] = "completed"
	}
	s.e.Emit(s.agent.ProjectID, id, "tool_call", p, false)
}

// changed puts new content in a file of the branch, with no step that says so.
func (s *stageRig) changed(file string) {
	if s.edits++; s.branch != nil {
		s.branch[file] = fmt.Sprint(s.edits)
	}
}

// args are a call's, with what the runner adds.
func (s *stageRig) args(a map[string]any) map[string]any {
	if s.branch != nil {
		a["branch_files"], a["branch_unread"] = maps.Clone(s.branch), []any{}
	}
	return a
}

func (s *stageRig) call(th *store.Thread, name string, a map[string]any) (string, error) {
	b, _ := json.Marshal(s.args(a))
	return s.e.callTool(context.Background(), s.rt, th, name, b)
}

func (s *stageRig) edit(id, file string) {
	s.changed(file)
	s.step(id, map[string]any{"title": file, "kind": "edit", "input": `{"filePath":"/work/` + file + `"}`})
}

// todos is a chat writing its todo list; tree, changed: the work tree as its runner finds it then.
func (s *stageRig) todos(id, tree string, changed ...string) {
	s.step(id, map[string]any{"title": "todowrite", "kind": "other", "input": `{"todos":[{"content":"Test it","status":"in_progress"}]}`, "tree": tree, "tree_changed": changed})
}

func (s *stageRig) say(from string) {
	if from == "user" {
		s.e.Emit(s.agent.ProjectID, s.agent.ID, "user_message", map[string]any{"text": "go on"}, false)
		return
	}
	s.e.Emit(s.agent.ProjectID, s.agent.ID, "agent_message", map[string]any{"from": from, "to": s.agent.ID, "kind": "agent", "text": "go on"}, false)
}

// ask is request_consult with a stage; code: what the runner lists.
func (s *stageRig) ask(stage string) (string, error) {
	th, err := s.e.st.Thread(s.agent.ID)
	if err != nil {
		return "", err
	}
	out, err := s.call(th, "request_consult", map[string]any{"stage": stage, "task": "look at the change"})
	if err != nil {
		return "", err
	}
	_, id, _ := strings.Cut(out, "consult agent ")
	id, _, _ = strings.Cut(id, " ")
	return id, nil
}

func (s *stageRig) mustAsk(t *testing.T, stage string) string {
	t.Helper()
	id, err := s.ask(stage)
	if err != nil {
		t.Fatalf("%s: %v", stage, err)
	}
	return id
}

func (s *stageRig) report(id, verdict string) error {
	c, err := s.e.st.Thread(id)
	if err != nil {
		return err
	}
	if c.Role == stageReviewer {
		s.step(id, map[string]any{"title": "switchboard_skill", "kind": "other", "input": `{"name":"code-review"}`})
	} else {
		s.step(id, map[string]any{"title": "go test ./...", "kind": "execute", "exit": 0})
	}
	_, err = s.call(c, "report", map[string]any{"result": "looked at it", "verdict": verdict})
	return err
}

// run is a stage from its start to its acknowledged verdict.
func (s *stageRig) run(t *testing.T, stage, verdict string) string {
	t.Helper()
	id := s.mustAsk(t, stage)
	if err := s.report(id, verdict); err != nil {
		t.Fatalf("the %s's report: %v", stage, err)
	}
	s.e.endConsult(id, outcomeFinished, "")
	if _, err := s.e.ackConsult(s.agent, id, "adopted", "done"); err != nil {
		t.Fatal(err)
	}
	return id
}

func (s *stageRig) reported(t *testing.T) {
	t.Helper()
	if _, err := s.e.stageStates(s.agent, s.args(map[string]any{})); err != nil { // (as its report's gate)
		t.Fatal(err)
	}
	if err := s.e.stagesReported(s.agent, nil); err != nil {
		t.Fatal(err)
	}
}

// looks reads the agent's request on its host as state says: conflict, failing, passing, none
// (no checks), closed.
func (s *stageRig) looks(t *testing.T, repo, state string) {
	t.Helper()
	if s.prs == nil {
		s.prs = map[string]*store.PullRequest{}
	}
	pr := s.prs[repo]
	if pr == nil {
		pr = &store.PullRequest{ThreadID: s.agent.ID, ProjectID: s.agent.ProjectID, Repo: repo, Number: 1, Base: "main", State: "open", HeadSHA: "x"}
		if err := s.e.st.PutPullRequest(pr); err != nil {
			t.Fatal(err)
		}
		s.prs[repo] = pr
	}
	before := *pr
	pr.State, pr.Conflict, pr.Checks = "open", state == "conflict", state
	switch state {
	case "conflict":
		pr.Checks = "none"
	case "closed":
		pr.State = "closed"
	}
	if err := s.e.stagePullState(s.agent, &before, pr); err != nil {
		t.Fatal(err)
	}
	if err := s.e.st.UpdatePullRequest(pr); err != nil {
		t.Fatal(err)
	}
}

// comments: a review of the agent's request came.
func (s *stageRig) comments(t *testing.T) {
	t.Helper()
	if !s.e.tellAboutPull(s.agent, &store.PullRequest{ThreadID: s.agent.ID, Repo: "app", Number: 1, Base: "main"}, "News.", "reviews", nil, nil) {
		t.Fatal("not told")
	}
}

// merged is a clean merge of the base: a step that changes files, none of the branch's.
func (s *stageRig) merged() {
	s.edits++
	s.step(s.agent.ID, map[string]any{"title": "ls", "kind": "execute", "exit": 0, "tree": fmt.Sprint("m", s.edits), "head": "h1"})
	s.step(s.agent.ID, map[string]any{"title": "git fetch upstream && git merge upstream/main", "kind": "execute", "exit": 0, "tree": fmt.Sprint("n", s.edits), "head": "h2", "tree_changed": []string{"app/base.go"}})
}

func (s *stageRig) bothPass(t *testing.T) {
	t.Helper()
	s.run(t, stageTester, "pass")
	s.run(t, stageReviewer, "pass")
}

func (s *stageRig) fail(t *testing.T, stage string) {
	t.Helper()
	s.e.endConsult(s.mustAsk(t, stage), outcomeFailed, "its turn ended in an error (the model or the runner failed): see its chat")
}

// check asks the three callers how the stages stand and has them agree on want ("" none).
func (s *stageRig) check(t *testing.T, want string) {
	t.Helper()
	states, err := s.e.stageStates(s.agent, s.args(map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	allOK := true
	for _, st := range states {
		got = append(got, st.Stage+" "+st.State)
		allOK = allOK && st.ok()
	}
	if g := strings.Join(got, ", "); g != want {
		t.Errorf("stages: %q, want %q", g, want)
	}
	if _, err := s.e.stageGate(s.agent, s.args(map[string]any{}), "report"); (err == nil) != allOK {
		t.Errorf("report: %v, the stages ok: %v", err, allOK)
	}
	pv := &PullPreview{State: "open"}
	s.e.previewLocal(pv, &store.PullRequest{ThreadID: s.agent.ID, Repo: "app"}, &store.Project{}, s.agent.ProjectID)
	gates := map[string]PRGate{}
	for _, g := range pv.Gates {
		gates[g.Key] = g
	}
	for _, st := range states {
		if st.Stage == stagePlanner {
			continue
		}
		if g := gates[st.Stage]; g.OK != st.ok() || g.State != st.State || g.Label == "" {
			t.Errorf("the request's %s gate: %+v, the stage: %+v", st.Stage, g, st)
		}
		delete(gates, st.Stage)
	}
	for _, k := range []string{stageTester, stageReviewer} {
		if g, there := gates[k]; there {
			t.Errorf("a gate for no stage: %+v", g)
		}
	}
}

// Every state a chat's stages can be in, as report, ready for review and the request's gates
// see it.
func TestStageStates(t *testing.T) {
	sh := func(s *stageRig, title string, files ...string) { // a command, and what it left on the branch
		s.step(s.agent.ID, map[string]any{"title": "ls", "kind": "execute", "exit": 0, "tree": fmt.Sprint("a", s.edits), "head": "h1"})
		for _, f := range files {
			s.changed(f)
		}
		s.step(s.agent.ID, map[string]any{"title": title, "kind": "execute", "exit": 0, "tree": fmt.Sprint("a", s.edits), "head": "h2", "tree_changed": files})
	}
	const both = stageTester + " " + stageReviewer
	for _, c := range []struct {
		name, set string
		do        func(t *testing.T, s *stageRig)
		want      string
		listed    bool // only the branch's files tell
	}{
		{"none set", "", func(t *testing.T, s *stageRig) { s.edit(s.agent.ID, "app/main.go") }, "", false},
		{"code changed, nothing run", both, func(t *testing.T, s *stageRig) { s.edit(s.agent.ID, "app/main.go") }, "tester missing, reviewer waiting", false},
		{"no change", both, func(t *testing.T, s *stageRig) {}, "tester not_needed, reviewer not_needed", false},
		{"documentation alone", both, func(t *testing.T, s *stageRig) { s.edit(s.agent.ID, "app/README.md") }, "tester not_needed, reviewer not_needed", false},
		{"tester at work", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.mustAsk(t, stageTester)
		}, "tester running, reviewer waiting", false},
		{"tester's report unread", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			if err := s.report(s.mustAsk(t, stageTester), "pass"); err != nil {
				t.Fatal(err)
			}
		}, "tester unread, reviewer waiting", false},
		{"tester failed it", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "fail")
		}, "tester failed, reviewer waiting", false},
		{"tester passed", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
		}, "tester passed, reviewer missing", false},
		{"changed after the tester", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester stale, reviewer waiting", false},
		{"documentation after the tester", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.edit(s.agent.ID, "app/README.md")
		}, "tester passed, reviewer missing", false},
		{"both passed, then the review's fixes", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.run(t, stageReviewer, "pass")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester passed, reviewer passed", false},
		{"reviewer failed it, fixed", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.run(t, stageReviewer, "fail")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester passed, reviewer failed", false},
		{"a review that never ran doesn't keep the tester's pass", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.fail(t, stageReviewer)
			s.edit(s.agent.ID, "app/main.go")
		}, "tester stale, reviewer waiting", false},
		{"the model failed once", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.fail(t, stageTester)
		}, "tester missing, reviewer waiting", false},
		{"the model failed twice", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.fail(t, stageTester)
			s.fail(t, stageTester)
		}, "tester blocked, reviewer waiting", false},
		{"failed three rounds", stageTester, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			for i := 0; i < maxStageRuns; i++ {
				s.run(t, stageTester, "fail")
			}
		}, "tester blocked", false},
		{"the user ended it", stageTester, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			if err := s.e.EndConsult(s.mustAsk(t, stageTester)); err != nil {
				t.Fatal(err)
			}
		}, "tester blocked", false},
		{"its container stopped, twice", stageTester, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			for i := 0; i < 2; i++ {
				s.e.cutConsult(s.mustAsk(t, stageTester), "the container it ran in stopped", true)
			}
		}, "tester missing", false},
		{"reviewer alone", stageReviewer, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageReviewer, "pass")
		}, "reviewer passed", false},
		{"planner never called", stagePlanner, func(t *testing.T, s *stageRig) { s.edit(s.agent.ID, "app/main.go") }, "planner skipped", false},
		{"planner called", stagePlanner, func(t *testing.T, s *stageRig) {
			s.run(t, stagePlanner, "")
			s.edit(s.agent.ID, "app/main.go")
		}, "planner passed", false},
		{"a stage set mid-task waits for the next task", stageTester, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.set(t, stageTester, stageReviewer)
		}, "tester missing", false},
		{"a stage unset mid-task isn't asked for", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.set(t, stageReviewer)
		}, "reviewer missing", false},
		{"the verdict outlives the consult's chat", stageTester, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			id := s.run(t, stageTester, "pass")
			_ = s.e.st.DeleteSettings(consultKey(id))
		}, "tester passed", false},
		{"stages set after its report hold its next work", "", func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.reported(t)
			s.set(t, stageTester)
			s.check(t, "")
			s.say(s.lead.ID)
			s.edit(s.agent.ID, "app/other.go")
		}, "tester missing", false},
		{"more work after the report is tested again", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.run(t, stageReviewer, "pass")
			s.reported(t)
			s.looks(t, "app", "failing")
			s.edit(s.agent.ID, "app/ci.go")
			s.check(t, "tester passed, reviewer passed")
			s.looks(t, "app", "passing")
			s.say(s.lead.ID)
			s.check(t, "tester passed, reviewer passed")
			s.edit(s.agent.ID, "app/other.go")
		}, "tester missing, reviewer waiting", false},
		{"a dependency installed", both, func(t *testing.T, s *stageRig) {
			sh(s, "npm install lodash@5", "app/package.json", "app/package-lock.json")
		}, "tester missing, reviewer waiting", true},
		{"a script of the repository's rewrote code", both, func(t *testing.T, s *stageRig) {
			sh(s, "python3 tools/codemod.py", "app/main.go")
		}, "tester missing, reviewer waiting", true},
		{"another branch pulled in", both, func(t *testing.T, s *stageRig) {
			sh(s, "git pull origin sb/child", "app/main.go")
		}, "tester missing, reviewer waiting", true},
		{"a dependency installed after the tester", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			sh(s, "npm install lodash@5", "app/package.json")
		}, "tester stale, reviewer waiting", true},
		{"every change undone", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.edit(s.agent.ID, "app/main.go")
			s.branch = map[string]any{}
		}, "tester not_needed, reviewer not_needed", true},
		{"more work that changes no code", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.run(t, stageReviewer, "pass")
			s.check(t, "tester passed, reviewer passed")
			s.reported(t)
			s.say(s.lead.ID)
			s.edit(s.agent.ID, "app/README.md")
		}, "tester passed, reviewer passed", false},
		{"more work a script does", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.run(t, stageReviewer, "pass")
			s.check(t, "tester passed, reviewer passed")
			s.reported(t)
			s.say(s.lead.ID)
			sh(s, "python3 tools/codemod.py", "app/other.go")
		}, "tester missing, reviewer waiting", true},
		{"more work asked while it reported", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.run(t, stageReviewer, "pass")
			s.check(t, "tester passed, reviewer passed")
			s.say(s.lead.ID)
			if err := s.e.st.PutMail(&store.Mail{ThreadID: s.agent.ID, FromThread: s.lead.ID, Kind: "agent", Body: "also the other one"}); err != nil {
				t.Fatal(err)
			}
			s.reported(t)
			s.check(t, "tester passed, reviewer passed")
			s.edit(s.agent.ID, "app/other.go")
		}, "tester missing, reviewer waiting", false},
		{"more work of its own accord after the report", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.reported(t)
			s.check(t, "tester passed, reviewer passed")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester missing, reviewer waiting", false},
		{"a review's comments on the request", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.reported(t)
			s.comments(t)
			s.looks(t, "app", "failing")
			s.check(t, "tester passed, reviewer passed")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester missing, reviewer waiting", false},
		{"a review's comments waiting as it reported", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.comments(t)
			s.reported(t)
			s.looks(t, "app", "failing")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester missing, reviewer waiting", false},
		{"its own work, then a failing check", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.reported(t)
			s.edit(s.agent.ID, "app/other.go")
			s.looks(t, "app", "failing")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester missing, reviewer waiting", false},
		{"its own work once the checks passed", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.reported(t)
			s.looks(t, "app", "failing")
			s.edit(s.agent.ID, "app/main.go")
			s.check(t, "tester passed, reviewer passed")
			s.looks(t, "app", "passing")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester missing, reviewer waiting", false},
		{"a second request's check fails while the first passes", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.reported(t)
			s.looks(t, "api", "failing")
			s.looks(t, "app", "passing")
			s.edit(s.agent.ID, "api/main.go")
		}, "tester passed, reviewer passed", false},
		{"a tester alone, and a failing check", stageTester, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.reported(t)
			s.looks(t, "app", "conflict")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester passed", false},
		{"its request merged, then documentation", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.reported(t)
			s.say(s.lead.ID)
			s.branch = map[string]any{}
			s.edit(s.agent.ID, "app/README.md")
		}, "tester not_needed, reviewer not_needed", true},
		{"a check that was failing before its report", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.looks(t, "app", "failing")
			s.reported(t)
			s.edit(s.agent.ID, "app/ci.go")
		}, "tester passed, reviewer passed", false},
		{"its own work once a conflict is gone, where nothing checks", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.reported(t)
			s.looks(t, "app", "conflict")
			s.edit(s.agent.ID, "app/main.go")
			s.check(t, "tester passed, reviewer passed")
			s.looks(t, "app", "none")
			s.looks(t, "app", "none")
			s.edit(s.agent.ID, "app/feature.go")
		}, "tester missing, reviewer waiting", false},
		{"its own work once its request is closed", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.reported(t)
			s.looks(t, "app", "failing")
			s.looks(t, "app", "closed")
			s.edit(s.agent.ID, "app/feature.go")
		}, "tester missing, reviewer waiting", false},
		{"its own work after its request was dropped", both, func(t *testing.T, s *stageRig) { // (untrackPull: the row alone)
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.reported(t)
			s.looks(t, "app", "failing")
			s.prs["app"].State = "closed"
			if err := s.e.st.UpdatePullRequest(s.prs["app"]); err != nil {
				t.Fatal(err)
			}
			s.edit(s.agent.ID, "app/feature.go")
		}, "tester missing, reviewer waiting", false},
		{"a failing check after a review's comments were done, with no second report", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.reported(t)
			s.comments(t)
			if _, err := s.e.st.TakeMail(s.agent.ID, 10, false); err != nil {
				t.Fatal(err)
			}
			s.edit(s.agent.ID, "app/main.go")
			s.check(t, "tester missing, reviewer waiting")
			s.bothPass(t)
			s.check(t, "tester passed, reviewer passed")
			s.looks(t, "app", "failing")
			s.edit(s.agent.ID, "app/ci.go")
			s.check(t, "tester passed, reviewer passed")
			s.looks(t, "app", "passing")
			s.edit(s.agent.ID, "app/feature.go")
		}, "tester missing, reviewer waiting", false},
		{"a review done before the report, a failing check after", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.comments(t)
			if _, err := s.e.st.TakeMail(s.agent.ID, 10, false); err != nil {
				t.Fatal(err)
			}
			s.bothPass(t)
			s.reported(t)
			s.looks(t, "app", "failing")
			s.edit(s.agent.ID, "app/ci.go")
		}, "tester passed, reviewer passed", false},
		{"the base merged in after the tester", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.merged()
			s.check(t, "tester passed, reviewer missing")
			s.run(t, stageReviewer, "pass")
			s.reported(t)
			s.merged()
			s.check(t, "tester passed, reviewer passed")
			s.looks(t, "app", "failing")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester passed, reviewer passed", true},
		{"a look at its request after the base was merged in", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.reported(t)
			s.merged()
			if _, err := s.e.stageStates(s.agent, nil); err != nil {
				t.Fatal(err)
			}
			s.check(t, "tester passed, reviewer passed")
			s.looks(t, "app", "failing")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester passed, reviewer passed", true},
		{"an edit undone after the tester", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			was := s.branch["app/main.go"]
			s.run(t, stageTester, "pass")
			s.edit(s.agent.ID, "app/main.go")
			s.branch["app/main.go"] = was
		}, "tester passed, reviewer missing", true},
		{"one of two requests merged", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.edit(s.agent.ID, "api/main.go")
			s.bothPass(t)
			s.reported(t)
			delete(s.branch, "app/main.go")
			s.check(t, "tester passed, reviewer passed")
			s.edit(s.agent.ID, "api/main.go")
		}, "tester missing, reviewer waiting", true},
		{"one of two requests merged before the review", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.edit(s.agent.ID, "api/main.go")
			s.run(t, stageTester, "pass")
			delete(s.branch, "app/main.go")
		}, "tester passed, reviewer missing", true},
		{"one of two repositories taken back after the tester", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.edit(s.agent.ID, "api/main.go")
			s.run(t, stageTester, "pass")
			s.edit(s.agent.ID, "app/main.go")
			delete(s.branch, "app/main.go")
		}, "tester stale, reviewer waiting", true},
		{"a new file after a failed review", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.run(t, stageReviewer, "fail")
			s.edit(s.agent.ID, "app/feature.go")
		}, "tester stale, reviewer waiting", false},
		{"a file the reviewer didn't see", stageReviewer, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageReviewer, "pass")
			s.edit(s.agent.ID, "app/main.go")
			s.check(t, "reviewer passed")
			s.edit(s.agent.ID, "app/feature.go")
		}, "reviewer stale", false},
		{"a file neither saw", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.edit(s.agent.ID, "app/feature.go")
		}, "tester stale, reviewer waiting", false},
		{"a file neither saw, tested and reviewed", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.bothPass(t)
			s.edit(s.agent.ID, "app/feature.go")
			s.bothPass(t)
			s.edit(s.agent.ID, "app/main.go")
		}, "tester passed, reviewer passed", false},
		{"tested early and often", stageTester, func(t *testing.T, s *stageRig) {
			for i := 0; i <= maxStageRuns; i++ {
				s.edit(s.agent.ID, "app/main.go")
				s.run(t, stageTester, "pass")
			}
			s.edit(s.agent.ID, "app/main.go")
		}, "tester stale", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStageRig(t, strings.Fields(c.set)...)
			c.do(t, s)
			s.check(t, c.want)
		})
		if c.listed {
			continue
		}
		t.Run(c.name+", by its steps alone", func(t *testing.T) { // (an older runner, a repository git can't read)
			s := newStageRig(t, strings.Fields(c.set)...)
			s.branch = nil
			c.do(t, s)
			s.check(t, c.want)
		})
	}
}

// The passes of work handed over hold through a later question: until the code it handed over
// changes in a commit, whatever the steps that answered it did to the work tree.
func TestStagesOutliveAQuestion(t *testing.T) {
	seen := func(t *testing.T, s *stageRig, want string) { // (as its card and its request's preview read it)
		t.Helper()
		states, err := s.e.stageStates(s.agent, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, st := range states {
			got = append(got, st.Stage+" "+st.State)
		}
		if g := strings.Join(got, ", "); g != want {
			t.Errorf("stages: %q, want %q", g, want)
		}
	}
	const passed, again = "tester passed, reviewer passed", "tester missing, reviewer waiting"
	asked := func(t *testing.T) *stageRig {
		s := newStageRig(t, stageTester, stageReviewer)
		p, err := s.e.st.Project(s.agent.ProjectID)
		if err != nil {
			t.Fatal(err)
		}
		p.Repos = []store.Repo{{Name: "app", URL: "https://github.com/acme/app.git"}}
		if err := s.e.st.UpdateProject(p); err != nil {
			t.Fatal(err)
		}
		s.edit(s.agent.ID, "app/main.go")
		s.bothPass(t)
		s.reported(t)
		s.looks(t, "app", "passing")
		s.say("user")
		seen(t, s, passed)
		return s
	}
	t.Run("the answer merges the base in", func(t *testing.T) {
		s := asked(t)
		s.merged()
		seen(t, s, passed)
	})
	// the turn ends: its runner lists the branch's files (left: some of them not committed)
	ends := func(t *testing.T, s *stageRig, left ...string) {
		t.Helper()
		list := s.args(map[string]any{"branch_left": len(left) > 0})
		for _, f := range left {
			delete(list["branch_files"].(map[string]any), f)
		}
		b, _ := json.Marshal(list)
		rt := &threadRT{id: s.agent.ID, ch: make(chan struct{})}
		rt.ctl = s.e.ctlHandler(rt)
		if code := ctlCall(t, rt, "POST", "/branch", string(b)); code != http.StatusNoContent {
			t.Fatalf("the turn's list: %d", code)
		}
	}
	t.Run("it leaves a file uncommitted, then commits it", func(t *testing.T) {
		s := asked(t)
		s.edit(s.agent.ID, "app/try.go")
		ends(t, s, "app/try.go")
		seen(t, s, passed)
		s.looks(t, "app", "failing") // (its own work from before the check failed is no fix for it)
		s.looks(t, "app", "failing")
		ends(t, s)
		seen(t, s, again)
		s.bothPass(t)
		seen(t, s, passed)
	})
	t.Run("it commits a change", func(t *testing.T) {
		s := asked(t)
		s.merged()
		s.edit(s.agent.ID, "app/main.go")
		seen(t, s, again)             // (not told yet: it may be committed)
		s.looks(t, "app", "conflict") // (that hands nothing over)
		ends(t, s)
		seen(t, s, again)
	})
	t.Run("it starts a tester", func(t *testing.T) {
		s := asked(t)
		s.edit(s.agent.ID, "app/main.go")
		s.mustAsk(t, stageTester)
		seen(t, s, "tester running, reviewer waiting")
	})
	t.Run("asked after more work it didn't report", func(t *testing.T) {
		s := asked(t)
		s.edit(s.agent.ID, "app/more.go")
		ends(t, s)
		s.bothPass(t)
		s.say("user")
		s.merged()
		ends(t, s)
		seen(t, s, passed)
	})
	t.Run("git couldn't tell", func(t *testing.T) {
		s := asked(t)
		s.merged()
		s.branch = nil
		ends(t, s)
		seen(t, s, passed)
		s.edit(s.agent.ID, "app/main.go")
		s.branch = nil
		ends(t, s)
		seen(t, s, again)
		s.branch = map[string]any{"app/main.go": "1"} // (it took the edit back)
		ends(t, s)
		seen(t, s, passed)
	})
	t.Run("it commits what it had left, and no list comes", func(t *testing.T) {
		s := asked(t)
		s.edit(s.agent.ID, "app/try.go")
		ends(t, s, "app/try.go")
		s.step(s.agent.ID, map[string]any{"title": "ls", "kind": "execute", "exit": 0})
		seen(t, s, passed)
		s.step(s.agent.ID, map[string]any{"title": "git commit -qam try", "kind": "execute", "exit": 0})
		seen(t, s, again)
	})
	t.Run("what it merges", func(t *testing.T) {
		for cmd, want := range map[string]string{
			"cd /work/app && git fetch upstream && git merge --no-edit upstream/main 2>&1": passed,
			"git merge upstream/main | tail -3":                                            again, // (a conflict exits 0 there)
			"git merge origin/sb/t2":                                                       again,
			"git merge feature upstream/main":                                              again,
			"git merge upstream/feature-x":                                                 again,
			"git merge upstream/main || git commit -qam x":                                 again,
			"git merge -X theirs upstream/main":                                            again,
			"git commit -qam 'git merge upstream/main'":                                    again,
			"git merge upstream/main && git merge sb/other":                                again,
		} {
			s := asked(t)
			s.step(s.agent.ID, map[string]any{"title": "ls", "kind": "execute", "exit": 0, "tree": "a", "head": "h1"})
			s.step(s.agent.ID, map[string]any{"title": cmd, "kind": "execute", "exit": 0, "tree": "b", "head": "h2", "tree_changed": []string{"app/x.go"}})
			t.Log(cmd)
			seen(t, s, want)
		}
	})
	t.Run("it merges another repository's base", func(t *testing.T) {
		s := asked(t)
		p, _ := s.e.st.Project(s.agent.ProjectID)
		p.Repos = []store.Repo{{Name: "app", URL: "https://github.com/acme/app.git", Branch: "develop"}, {Name: "web", URL: "https://github.com/acme/web.git"}}
		if err := s.e.st.UpdateProject(p); err != nil {
			t.Fatal(err)
		}
		s.merged()
		seen(t, s, again)
	})
	t.Run("it pushes with an edit left, commits that and merges the base", func(t *testing.T) {
		s := asked(t)
		had := maps.Clone(s.branch)
		s.edit(s.agent.ID, "app/main.go")
		s.branch = had
		if _, err := s.e.stageStates(s.agent, s.args(map[string]any{"branch_left": true})); err != nil { // (as push_branch's)
			t.Fatal(err)
		}
		seen(t, s, passed)
		s.step(s.agent.ID, map[string]any{"title": "git commit -qam more", "kind": "execute", "exit": 0})
		seen(t, s, again)
		s.merged()
		seen(t, s, again)
	})
	// (the work tree is as it was handed over, the branch isn't)
	t.Run("it commits a change and undoes it uncommitted", func(t *testing.T) {
		for _, pushed := range []bool{false, true} {
			s := asked(t)
			s.edit(s.agent.ID, "app/main.go")
			if pushed {
				if _, err := s.e.stageStates(s.agent, s.args(map[string]any{})); err != nil {
					t.Fatal(err)
				}
			}
			s.step(s.agent.ID, map[string]any{"title": "app/main.go", "kind": "edit", "input": `{"filePath":"/work/app/main.go"}`})
			ends(t, s, "app/undone.go")
			seen(t, s, again)
		}
	})
	t.Run("it reported with a file left uncommitted on purpose", func(t *testing.T) {
		left := func(t *testing.T, undone bool) *stageRig {
			s := newStageRig(t, stageTester, stageReviewer)
			s.edit(s.agent.ID, "app/main.go")
			s.edit(s.agent.ID, "app/wip.go")
			s.bothPass(t)
			committed := maps.Clone(s.branch)
			delete(committed, "app/wip.go")
			committed["app/README.md"] = "committed" // (and edited again since)
			if undone {
				committed["app/main.go"] = "untested"
			}
			a := s.args(map[string]any{"branch_committed": committed})
			if _, err := s.e.stageStates(s.agent, a); err != nil {
				t.Fatal(err)
			}
			if err := s.e.stagesReported(s.agent, a); err != nil {
				t.Fatal(err)
			}
			if undone {
				s.branch["app/main.go"] = "untested"
			}
			ends(t, s, "app/wip.go")
			return s
		}
		s := left(t, false)
		seen(t, s, passed)
		s.say("user")
		s.merged()
		s.step(s.agent.ID, map[string]any{"title": "git commit -qm docs README.md", "kind": "execute", "exit": 0, "head": "h3"})
		ends(t, s, "app/wip.go")
		seen(t, s, passed)
		s.changed("app/main.go") // (committed by what no step shows)
		ends(t, s, "app/wip.go")
		seen(t, s, again)
		seen(t, left(t, true), again) // (the commit isn't what the stages looked at)
	})
}

// A crash between a stage's chat and its run in the asker's record: the restart puts it there.
func TestStageRunAfterCrash(t *testing.T) {
	s := newStageRig(t, stageTester)
	s.edit(s.agent.ID, "app/main.go")
	id := s.mustAsk(t, stageTester)
	if _, err := s.e.updateStages(s.agent.ID, func(r *stageRecord) { r.Runs = nil }); err != nil {
		t.Fatal(err)
	}
	s.check(t, "tester missing")
	c, _ := s.e.st.Thread(id)
	for i := 0; i < 2; i++ {
		s.e.restoreConsults([]store.Thread{*c})
	}
	if rec, _, _ := s.e.stageRec(s.agent.ID); len(rec.Runs) != 1 || rec.Runs[0].Consult != id {
		t.Errorf("its runs: %+v", rec.Runs)
	}
}

// What request_consult refuses of a stage, and what lets a blocked one run again.
func TestStageStarts(t *testing.T) {
	refused := func(t *testing.T, s *stageRig, stage, want string) {
		t.Helper()
		if _, err := s.ask(stage); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", stage, err, want)
		}
	}
	s := newStageRig(t, stageTester, stageReviewer)
	refused(t, s, stagePlanner, "no planner set")
	refused(t, s, "deployer", "stage must be")
	refused(t, s, stageTester, "changed no code")
	s.edit(s.agent.ID, "app/main.go")
	refused(t, s, stageReviewer, "runs after the tester")
	th, _ := s.e.st.Thread(s.agent.ID)
	if _, err := s.e.callTool(context.Background(), s.rt, th, "request_consult", json.RawMessage(`{"stage":"tester","task":"x","model":"Claude Opus 5.5"}`)); err == nil || !strings.Contains(err.Error(), "without model") {
		t.Errorf("a stage with a model: %v", err)
	}
	id := s.mustAsk(t, stageTester)
	c, _ := s.e.st.Thread(id)
	if rec := s.e.consultRec(id); c.Role != stageTester || c.ModelID != s.model || rec.Stage != stageTester || rec.Run == nil || rec.Initiator != "agent" {
		t.Errorf("the tester: %+v %+v", c, rec)
	}
	if ms, _ := s.e.st.TakeMail(id, 10, false); len(ms) != 1 || !strings.Contains(ms[0].Body, "this project's tester") || !strings.Contains(ms[0].Body, "look at the change") {
		t.Errorf("its task: %+v", ms)
	}
	refused(t, s, stageTester, "still working")
	if s.rt.agentConsults != 0 {
		t.Error("a stage counted toward the turn's consults")
	}
	s.e.endConsult(id, outcomeFailed, "its turn ended in an error")
	s.fail(t, stageTester)
	refused(t, s, stageTester, "blocked")
	s.say(s.lead.ID) // its coordinator: one more try
	s.fail(t, stageTester)
	refused(t, s, stageTester, "blocked")
	s.say("user") // the user: afresh
	s.fail(t, stageTester)
	s.say("user") // and before it blocks too
	s.fail(t, stageTester)
	s.run(t, stageTester, "pass")
	refused(t, s, stageTester, "nothing since needs another run")
	s.run(t, stageReviewer, "pass")
	s.check(t, "tester passed, reviewer passed")
}

// A model that can't start its stage blocks after two tries; another model set for it frees it.
func TestStageModelUnavailable(t *testing.T) {
	s := newStageRig(t, stageTester)
	good := s.model
	s.model = "gone/model"
	s.set(t, stageTester)
	s.edit(s.agent.ID, "app/main.go")
	for i := 0; i < maxStageFails; i++ {
		if _, err := s.ask(stageTester); err == nil || !strings.Contains(err.Error(), "couldn't start") {
			t.Fatalf("try %d: %v", i, err)
		}
	}
	s.check(t, "tester blocked")
	if _, err := s.e.stageGate(s.agent, nil, "report"); err == nil || !strings.Contains(err.Error(), "isn't there any more") || !strings.Contains(err.Error(), "end your turn") {
		t.Errorf("the refusal: %v", err)
	}
	s.model = good
	s.set(t, stageTester)
	s.run(t, stageTester, "pass")
	s.check(t, "tester passed")
}

// What a tester leaves behind and what the agent's reads notice while it runs aren't the
// agent's change; its own edit then is, and so is any after.
func TestStageStaleness(t *testing.T) {
	read := func(s *stageRig, tree string) {
		s.step(s.agent.ID, map[string]any{"title": "git status", "kind": "execute", "exit": 0, "tree": tree, "tree_changed": []string{"app/out.go"}})
	}
	for _, c := range []struct {
		name        string
		during      func(s *stageRig, tester string)
		after, want string
	}{
		{"the tester's leftovers", func(s *stageRig, id string) {
			s.step(id, map[string]any{"title": "go generate ./...", "kind": "execute", "exit": 0, "tree": "b", "tree_changed": []string{"app/out.go"}})
		}, "", stagePassed},
		{"the agent's read notices them", func(s *stageRig, id string) { read(s, "a"); read(s, "b") }, "", stagePassed},
		{"the agent edits meanwhile", func(s *stageRig, id string) { s.edit(s.agent.ID, "app/main.go") }, "", stageStale},
		{"the agent's todo list notices them", func(s *stageRig, id string) {
			read(s, "a")
			s.todos(s.agent.ID, "b", "app/out.go")
		}, "", stagePassed},
		{"another consult's changes after", func(s *stageRig, id string) {}, "consult", stageStale},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStageRig(t, stageTester)
			s.edit(s.agent.ID, "app/main.go")
			id := s.mustAsk(t, stageTester)
			c.during(s, id)
			if err := s.report(id, "pass"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.e.ackConsult(s.agent, id, "adopted", "ok"); err != nil {
				t.Fatal(err)
			}
			if c.after != "" {
				s.changed("app/main.go")
				s.e.Emit(s.agent.ProjectID, s.agent.ID, "consult_changes", map[string]any{"consult": "other", "edited": []string{"app/main.go"}}, false)
			}
			s.check(t, "tester "+c.want)
		})
	}
}

// A tester's pass is refused for the product's files it wrote itself, not for what the agent it
// shares the work tree with changes meanwhile, whichever of the tester's calls first sees that.
func TestTesterOwnChanges(t *testing.T) {
	// what the runner records of a patch's output: OpenCode's list, then a line per diff
	listed := func(files ...string) string {
		out := "Success. Updated the following files:"
		for _, f := range files {
			out += "\n" + f
		}
		for _, f := range files {
			out += "\ndiff /work/" + f[2:]
		}
		return out
	}
	patch := func(s *stageRig, id, file, tree string, changed ...string) {
		s.step(id, map[string]any{"title": "apply_patch", "kind": "edit", "tree": tree, "tree_changed": changed,
			"input": `{"patchText":"*** Begin Patch\n*** Update File: ` + file + `\n@@\n-a\n+b\n*** End Patch"}`})
	}
	// (a long patch, as its runner cuts the input; wrote: what its output says)
	longPatch := func(s *stageRig, id, file, wrote, tree string, changed ...string) {
		in := `{"patchText":"*** Begin Patch\n*** Update File: ` + file + `\n@@\n` + strings.Repeat(`+x\n`, 1000)
		s.step(id, map[string]any{"title": "apply_patch", "kind": "edit", "tree": tree, "tree_changed": changed, "input": in[:2000] + "\n…(2100 more chars)", "output": wrote})
	}
	for _, c := range []struct {
		name string
		do   func(s *stageRig, id string)
		own  string // the file its pass is refused for ("" it passes)
	}{
		{"its todo list", func(s *stageRig, id string) { s.todos(id, "a") }, ""},
		{"its todo list, after the agent's edit", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			s.todos(id, "b", "app/main.go")
		}, ""},
		{"the agent's todo list, then its edit", func(s *stageRig, id string) {
			s.todos(s.agent.ID, "a")
			s.edit(s.agent.ID, "app/main.go")
			s.todos(id, "b", "app/main.go")
		}, ""},
		{"a scratch file, after the agent's edit", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			s.step(id, map[string]any{"title": "x.go", "kind": "edit", "input": `{"filePath":"/work/.scratch/x.go"}`, "tree": "b", "tree_changed": []string{"app/main.go"}})
		}, ""},
		{"a patch to a scratch file, after the agent's edit", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			patch(s, id, "/tmp/opencode/x.go", "b", "app/main.go")
		}, ""},
		{"a long patch to a scratch file, after the agent's edit", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			longPatch(s, id, "/work/.scratch/x.go", listed("A .scratch/x.go"), "b", "app/main.go")
			longPatch(s, id, "/work/.scratch/x.go", "", "b")
		}, ""},
		{"a long patch to a scratch file, after the agent's shell command", func(s *stageRig, id string) {
			s.changed("app/main.go")
			longPatch(s, id, "/work/.scratch/x.go", listed("A .scratch/x.go"), "b", "app/main.go")
		}, ""},
		{"a long patch that may move a file away, with no fingerprint", func(s *stageRig, id string) {
			s.changed("app/mv.go")
			longPatch(s, id, "/work/.scratch/x.go", listed("A .scratch/x.go", "M .scratch/mv.go"), "")
		}, "apply_patch"},
		{"a long patch to a scratch file, with no fingerprint, after the agent's edit", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			longPatch(s, id, "/work/.scratch/x.go", listed("A .scratch/x.go"), "")
		}, ""},
		{"a long patch to a scratch file, after the agent's", func(s *stageRig, id string) {
			s.changed("app/other.go")
			longPatch(s, s.agent.ID, "app/main.go", listed("M app/main.go", "M app/other.go"), "b", "app/main.go", "app/other.go")
			longPatch(s, id, "/work/.scratch/x.go", listed("A .scratch/x.go"), "b", "app/main.go", "app/other.go")
		}, ""},
		{"a long patch, to a file the agent edited before", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			s.todos(id, "b", "app/main.go")
			s.changed("app/main.go")
			longPatch(s, id, "/work/.scratch/x.go", listed("A .scratch/x.go", "M app/main.go"), "c", "app/main.go")
		}, "app/main.go"},
		{"a failed edit, after the agent's", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			s.step(id, map[string]any{"title": "other.go", "kind": "edit", "status": "failed", "input": `{"filePath":"/work/app/other.go"}`, "tree": "b", "tree_changed": []string{"app/main.go"}})
		}, ""},
		{"a patch that failed halfway", func(s *stageRig, id string) {
			s.changed("app/main.go")
			s.step(id, map[string]any{"title": "apply_patch", "kind": "edit", "status": "failed", "tree": "b", "tree_changed": []string{"app/main.go"},
				"input": `{"patchText":"*** Begin Patch\n*** Update File: app/main.go\n*** Update File: app/other.go\n*** End Patch"}`})
		}, "app/main.go"},
		{"a patch that failed halfway, in a file the agent edited", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			s.changed("app/main.go")
			s.step(id, map[string]any{"title": "apply_patch", "kind": "edit", "status": "failed", "tree": "b", "tree_changed": []string{"app/main.go"},
				"output": "Failed to write app/other.go: no space left. Completed before failure: app/main.go",
				"input":  `{"patchText":"*** Begin Patch\n*** Update File: app/main.go\n*** Update File: app/other.go\n*** End Patch"}`})
		}, "app/main.go"},
		{"a patch that failed halfway, the changes grouped", func(s *stageRig, id string) {
			s.changed("app/main.go")
			s.step(id, map[string]any{"title": "apply_patch", "kind": "edit", "status": "failed", "tree": "b", "tree_changed": []string{"app/"},
				"input": `{"patchText":"*** Begin Patch\n*** Update File: app/main.go\n*** End Patch"}`})
		}, "app/main.go"},
		{"a patch that failed halfway, more changed than its runner says", func(s *stageRig, id string) {
			s.changed("app/main.go")
			s.step(id, map[string]any{"title": "apply_patch", "kind": "edit", "status": "failed", "tree": "b", "tree_changed": []string{"app/a.go"}, "tree_more": 5,
				"input": `{"patchText":"*** Begin Patch\n*** Update File: app/main.go\n*** End Patch"}`})
		}, "app/main.go"},
		{"a patch that failed halfway, with no fingerprint", func(s *stageRig, id string) {
			s.changed("app/main.go")
			s.step(id, map[string]any{"title": "apply_patch", "kind": "edit", "status": "failed",
				"output": "Failed to write app/other.go: no space left. Completed before failure: .scratch/x.go, app/main.go",
				"input":  `{"patchText":"*** Begin Patch\n*** Add File: .scratch/x.go\n*** Update File: app/main.go\n*** Update File: app/other.go\n*** End Patch"}`})
		}, "app/main.go"},
		{"a patch that moved a file away and then failed, with no fingerprint", func(s *stageRig, id string) {
			s.changed("app/mv.go")
			s.step(id, map[string]any{"title": "apply_patch", "kind": "edit", "status": "failed",
				"output": "Failed to write .scratch/y.go: no space left. Completed before failure: .scratch/mv.go",
				"input":  `{"patchText":"*** Begin Patch\n*** Update File: app/mv.go\n*** Move to: .scratch/mv.go\n*** Add File: .scratch/y.go\n*** End Patch"}`})
		}, "app/mv.go"},
		{"a patch that moved a file away and then failed, the first fingerprint skipped", func(s *stageRig, id string) {
			s.e.Emit(s.agent.ProjectID, id, "run_started", map[string]any{"tree_skipped": "timeout"}, false)
			s.changed("app/mv.go")
			s.step(id, map[string]any{"title": "apply_patch", "kind": "edit", "status": "failed", "tree": "b",
				"output": "Failed to write .scratch/y.go: no space left. Completed before failure: .scratch/mv.go",
				"input":  `{"patchText":"*** Begin Patch\n*** Update File: app/mv.go\n*** Move to: .scratch/mv.go\n*** Add File: .scratch/y.go\n*** End Patch"}`})
		}, "app/mv.go"},
		{"a long patch that may move a file away, the first fingerprint skipped", func(s *stageRig, id string) {
			s.e.Emit(s.agent.ProjectID, id, "run_started", map[string]any{"tree_skipped": "timeout"}, false)
			s.changed("app/mv.go")
			longPatch(s, id, "/work/.scratch/x.go", listed("A .scratch/x.go", "M .scratch/mv.go"), "b")
		}, "apply_patch"},
		{"a long patch, its output cut right after a line", func(s *stageRig, id string) {
			s.changed("app/product.go")
			longPatch(s, id, "/work/.scratch/x.go", "Success. Updated the following files:\nA .scratch/x.go\n\n…(900 more chars)…\ndiff /work/.scratch/y.go", "b", "app/product.go")
		}, "app/product.go"},
		{"a long patch, its output cut right after a line, with no fingerprint", func(s *stageRig, id string) {
			s.changed("app/product.go")
			longPatch(s, id, "/work/.scratch/x.go", "Success. Updated the following files:\nA .scratch/x.go\n\n…(900 more chars)…\nA .scratch/y.go\ndiff /work/.scratch/y.go", "")
		}, "apply_patch"},
		{"a long patch cut in its output too, the first fingerprint skipped", func(s *stageRig, id string) {
			s.e.Emit(s.agent.ProjectID, id, "run_started", map[string]any{"tree_skipped": "timeout"}, false)
			s.changed("app/z.go")
			longPatch(s, id, "/work/.scratch/x.go", "Success. Updated the following files:\nA .scratch/x.go\n…(5000 more chars)…\nM app/z.go", "b")
		}, "apply_patch"},
		{"a long patch to a scratch file, the first fingerprint skipped", func(s *stageRig, id string) {
			s.e.Emit(s.agent.ProjectID, id, "run_started", map[string]any{"tree_skipped": "timeout"}, false)
			s.edit(s.agent.ID, "app/main.go")
			longPatch(s, id, "/work/.scratch/x.go", listed("A .scratch/x.go"), "b")
		}, ""},
		{"a patch that wrote only a scratch file and then failed, with no fingerprint", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			s.step(id, map[string]any{"title": "apply_patch", "kind": "edit", "status": "failed",
				"output": "Failed to write app/main.go: no space left. Completed before failure: .scratch/x.go",
				"input":  `{"patchText":"*** Begin Patch\n*** Add File: .scratch/x.go\n*** Update File: app/main.go\n*** End Patch"}`})
		}, ""},
		{"a long patch that moves a file away, past the cut", func(s *stageRig, id string) {
			s.changed("app/mv.go")
			longPatch(s, id, "/work/.scratch/x.go", listed("A .scratch/x.go", "M .scratch/mv.go"), "b", "app/mv.go")
		}, "app/mv.go"},
		{"a long patch, its later files cut off", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			s.changed("app/other.go")
			longPatch(s, id, "/work/.scratch/x.go", "Success. Updated the following files:\nA .scratch/x.go\n…(5000 more chars)…\nM app/z.go\ndiff /work/app/z.go", "b", "app/main.go", "app/other.go")
		}, "app/other.go"},
		{"a copy to a scratch folder, after the agent's edit", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			s.step(id, map[string]any{"title": "D=/work/.scratch/tester; cp /work/app/main.go $D/main.go", "kind": "execute", "exit": 0, "tree": "b", "tree_changed": []string{"app/main.go"}})
		}, ""},
		{"its command, beside the agent's edit", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			s.changed("app/other.go")
			s.step(id, map[string]any{"title": "sed -i s/a/b/ /work/app/other.go", "kind": "execute", "exit": 0, "tree": "b", "tree_changed": []string{"app/main.go", "app/other.go"}})
		}, "app/other.go"},
		{"its edit of the file the agent edits", func(s *stageRig, id string) {
			s.edit(s.agent.ID, "app/main.go")
			s.edit(id, "app/main.go")
		}, "app/main.go"},
		{"its command, noticed by the agent's", func(s *stageRig, id string) {
			s.changed("app/main.go")
			s.step(id, map[string]any{"title": "sed -i s/a/b/ /work/app/main.go", "kind": "execute", "exit": 0, "tree": "b", "tree_changed": []string{"app/main.go"}})
			s.todos(s.agent.ID, "a")
			s.step(s.agent.ID, map[string]any{"title": "sed -i s/a/b/ /work/app/x_test.go", "kind": "execute", "exit": 0, "tree": "b", "tree_changed": []string{"app/main.go"}})
		}, "app/main.go"},
		{"its edit, then its todo list", func(s *stageRig, id string) { s.edit(id, "app/main.go"); s.todos(id, "b", "app/main.go") }, "app/main.go"},
		{"its patch", func(s *stageRig, id string) {
			s.changed("app/main.go")
			patch(s, id, "app/main.go", "b", "app/main.go")
		}, "app/main.go"},
		{"its command", func(s *stageRig, id string) {
			s.changed("app/main.go")
			s.step(id, map[string]any{"title": "sed -i s/a/b/ /work/app/main.go", "kind": "execute", "exit": 0, "tree": "b", "tree_changed": []string{"app/main.go"}})
		}, "app/main.go"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStageRig(t, stageTester)
			s.edit(s.agent.ID, "app/feature.go")
			id := s.mustAsk(t, stageTester)
			s.e.Emit(s.agent.ProjectID, id, "run_started", map[string]any{"tree": "a"}, false)
			c.do(s, id)
			err := s.report(id, "pass")
			if c.own == "" && err != nil {
				t.Errorf("refused: %v", err)
			}
			if c.own != "" && (err == nil || !strings.Contains(err.Error(), "its own fix: you changed "+c.own+". Report verdict \"fail\"")) {
				t.Errorf("a pass on its own change: %v", err)
			}
		})
	}
}

// A verdict has to be there and be earned.
func TestStageVerdict(t *testing.T) {
	s := newStageRig(t, stageTester, stageReviewer)
	s.edit(s.agent.ID, "app/main.go")
	id := s.mustAsk(t, stageTester)
	c, _ := s.e.st.Thread(id)
	try := func(args string) error {
		_, err := s.e.callTool(context.Background(), nil, c, "report", json.RawMessage(args))
		return err
	}
	if err := try(`{"result":"fine"}`); err == nil || !strings.Contains(err.Error(), "verdict is required") {
		t.Errorf("no verdict: %v", err)
	}
	s.step(id, map[string]any{"title": "go build ./...", "kind": "execute", "exit": 0})
	if err := try(`{"result":"fine","verdict":"pass"}`); err == nil || !strings.Contains(err.Error(), "ran nothing") {
		t.Errorf("a pass on a build: %v", err)
	}
	led := runLedger{}
	led.add(toolStep{Title: "app/main_test.go", Kind: "edit", Status: "completed", Input: `{"filePath":"/work/app/main_test.go"}`}, 1)
	if len(led.wrote) != 0 {
		t.Errorf("a test counted as the tester's own fix: %v", led.wrote)
	}
	led.add(toolStep{Title: "app/main.go", Kind: "edit", Status: "completed", Input: `{"filePath":"/work/app/main.go"}`}, 2)
	if len(led.wrote) != 1 {
		t.Errorf("its own fix: %v", led.wrote)
	}
	for _, d := range s.e.toolsFor(c) {
		if d.Name == "report" && !contains(d.InputSchema["required"].([]string), "verdict") {
			t.Error("the tester's report doesn't ask for the verdict")
		}
	}
	was := s.branch["app/main.go"]
	s.edit(id, "app/main.go")
	if err := s.report(id, "pass"); err == nil || !strings.Contains(err.Error(), "its own fix") {
		t.Errorf("a pass on its own fix: %v", err)
	}
	s.branch["app/main.go"] = was // (broken to see a test fail, and put back)
	if err := s.report(id, "pass"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.e.ackConsult(s.agent, id, "adopted", "ok"); err != nil {
		t.Fatal(err)
	}
	c, _ = s.e.st.Thread(s.mustAsk(t, stageReviewer))
	if err := try(`{"result":"fine","verdict":"pass"}`); err == nil || !strings.Contains(err.Error(), "code-review") {
		t.Errorf("a review without the skill: %v", err)
	}
}

// Plain chats and the coordinator are never held to the stages, and a project without any has
// the tools and instructions it had.
func TestStagesWhoFor(t *testing.T) {
	s := newStageRig(t, stageTester, stageReviewer)
	plain := &store.Thread{ProjectID: s.agent.ProjectID, Kind: "chat", ModelID: s.agent.ModelID}
	if err := s.e.st.CreateThread(plain); err != nil {
		t.Fatal(err)
	}
	p, _ := s.e.st.Project(s.agent.ProjectID)
	for _, c := range []struct {
		th   *store.Thread
		told bool
		held bool
	}{{s.agent, true, true}, {plain, true, false}, {s.lead, false, false}} {
		s.edit(c.th.ID, "app/main.go")
		if states, err := s.e.stageStates(c.th, nil); err != nil || (len(states) > 0) != c.held {
			t.Errorf("%s held: %v %v", c.th.Kind, states, err)
		}
		if got := s.e.stagesSection(p, c.th) != ""; got != c.told {
			t.Errorf("%s told of the stages: %v", c.th.Kind, got)
		}
	}
	hasStage := func() bool {
		for _, d := range s.e.toolsFor(s.agent) {
			if d.Name == "request_consult" {
				_, ok := d.InputSchema["properties"].(map[string]any)["stage"]
				return ok
			}
		}
		return false
	}
	if !hasStage() {
		t.Error("no stage argument with stages set")
	}
	s.set(t)
	p, _ = s.e.st.Project(s.agent.ProjectID)
	if hasStage() || s.e.stagesSection(p, s.agent) != "" {
		t.Error("stages offered with none set")
	}
	s.check(t, "")
}

// The planner is a reminder, once: at the first todo list or the first code change.
func TestPlannerNudge(t *testing.T) {
	todos := json.RawMessage(`{"items":[{"content":"a","status":"in_progress"},{"content":"b","status":"pending"},{"content":"c","status":"pending"}]}`)
	edit := json.RawMessage(`{"title":"app/main.go","kind":"edit","status":"completed","input":"{\"filePath\":\"/work/app/main.go\"}"}`)
	doc := json.RawMessage(`{"title":"README.md","kind":"edit","status":"completed","input":"{\"filePath\":\"/work/app/README.md\"}"}`)
	for _, c := range []struct {
		name, typ string
		payload   json.RawMessage
		stages    string
		want      bool
	}{
		{"todo list", "todo_update", todos, stagePlanner, true},
		{"code change", "tool_call", edit, stagePlanner, true},
		{"documentation", "tool_call", doc, stagePlanner, false},
		{"no planner", "todo_update", todos, stageTester, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStageRig(t, c.stages)
			s.e.advisorWatch(s.rt, s.agent, c.typ, c.payload, nil)
			if n := s.rt.takeNudge(); strings.Contains(n, `stage "planner"`) != c.want {
				t.Errorf("nudge: %q", n)
			}
			s.e.advisorWatch(s.rt, s.agent, "tool_call", edit, nil)
			if n := s.rt.takeNudge(); c.want && n != "" {
				t.Errorf("reminded twice: %q", n)
			}
		})
	}
	s := newStageRig(t, stagePlanner)
	s.e.advisorWatch(s.rt, s.agent, "todo_update", todos, nil)
	s.run(t, stagePlanner, "")
	if n := s.rt.takeNudge(); n != "" {
		t.Errorf("reminded of a planner just started: %q", n)
	}
	s.rt.stage = stageNudges{} // (a restart)
	s.e.advisorWatch(s.rt, s.agent, "tool_call", edit, nil)
	if n := s.rt.takeNudge(); n != "" {
		t.Errorf("reminded of a planner that ran: %q", n)
	}
}

// Parallel calls start one stage, not several.
func TestStageStartRace(t *testing.T) {
	s := newStageRig(t, stageTester)
	s.edit(s.agent.ID, "app/main.go")
	errs := make(chan error, 4)
	for i := 0; i < cap(errs); i++ {
		go func() { _, err := s.ask(stageTester); errs <- err }()
	}
	started := 0
	for i := 0; i < cap(errs); i++ {
		if err := <-errs; err == nil {
			started++
		} else if !strings.Contains(err.Error(), "still working") {
			t.Error(err)
		}
	}
	if started != 1 {
		t.Errorf("%d started", started)
	}
}

// A stage that ends its turn without a report is asked once, then it has failed.
func TestStageTurnWithoutReport(t *testing.T) {
	s := newStageRig(t, stageTester)
	s.edit(s.agent.ID, "app/main.go")
	id := s.mustAsk(t, stageTester)
	_, _ = s.e.st.TakeMail(id, 10, false)
	c, _ := s.e.st.Thread(id)
	for stop, want := range map[string]bool{"end_turn": true, "error": true, "cancelled": false} {
		if stageEndHandled(c, stop) != want || stageEndHandled(s.agent, stop) {
			t.Errorf("%s: its asker is told %v", stop, want)
		}
	}
	s.e.stageTurnEnded(c, s.e.consultRec(id))
	if ms, _ := s.e.st.TakeMail(id, 10, false); len(ms) != 1 || !strings.Contains(ms[0].Body, "verdict") {
		t.Fatalf("not asked for its report: %+v", ms)
	}
	s.e.setStatus(c, "error")
	if _, busy := s.e.helpersAtWork(s.agent); !busy {
		t.Error("its asker is told nothing is on its way while the stage is being ended")
	}
	s.e.stageTurnEnded(c, s.e.consultRec(id))
	waitFor(t, func() bool {
		c, _ := s.e.st.Thread(id)
		_, busy := s.e.helpersAtWork(s.agent) // (until its asker is told)
		return c.Consult == consultEnded && s.e.consultRec(id).Outcome != "" && !busy
	})
	s.check(t, "tester missing")
}

// A store that fails holds the gate, and says to try again.
func TestStageGateStoreFails(t *testing.T) {
	s := newStageRig(t, stageTester)
	s.edit(s.agent.ID, "app/main.go")
	s.mustAsk(t, stageTester)
	s.e.consultSeams.record = func(string) (string, error) { return "", errors.New("disk") }
	if _, err := s.e.stageGate(s.agent, nil, "report"); err == nil || !strings.Contains(err.Error(), "try again") {
		t.Errorf("the gate with the store failing: %v", err)
	}
}

// Its line with the report names every stage.
// A step whose files came grouped by directory names none: what it changed isn't known.
func TestLedgerFilesGrouped(t *testing.T) {
	for want, files := range map[string][]string{"[app/a.go]": {"app/a.go", "app/README.md"}, "[]": {"app/a.go", "app/src/"}} {
		if got := fmt.Sprint(codeFilesOf(toolStep{TreeChanged: files}, workChange{})); got != want {
			t.Errorf("%v: %s, want %s", files, got, want)
		}
	}
	for cmd, want := range map[string]bool{"git fetch upstream && git merge upstream/main": true, "cd app && git pull": true, "git merge main; git checkout x.go": false, "git merge main && ./gen.sh": false, "git revert HEAD": false} {
		if mergeOnly(cmd) != want {
			t.Errorf("%s: a merge alone: %v", cmd, !want)
		}
	}
}

// A chat deleted while its stages are read isn't given its record back.
func TestStageRecordOfADeletedChat(t *testing.T) {
	s := newStageRig(t, stageTester)
	if err := s.e.DeleteChat(s.agent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.e.updateStages(s.agent.ID, func(r *stageRecord) { r.Reported = 1 }); err == nil {
		t.Error("kept")
	}
	if v, _ := s.e.st.SettingErr(stagesKey(s.agent.ID)); v != "" {
		t.Errorf("left behind: %s", v)
	}
}

func TestStagesLine(t *testing.T) {
	got := stagesLine([]stageState{{Stage: stagePlanner, State: stageSkipped, Detail: "the agent didn't call it"}, {Stage: stageTester, State: stagePassed}})
	if want := "Stages: planner skipped (the agent didn't call it), tester passed."; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	for _, st := range []string{stagePassed, stageNotNeeded, stageMissing, stageRunning, stageUnread, stageFailed, stageStale, stageWaiting, stageBlocked} {
		if l := stageLabel(stageState{Stage: stageTester, State: st}); l == "Tester" {
			t.Error(fmt.Sprintf("no label for %s", st))
		}
	}
}

func TestPlannerStartsOnThePriorWork(t *testing.T) {
	s := newStageRig(t, stagePlanner)
	s.say("user")
	s.edit(s.agent.ID, "app/early.go")
	for i := range 40 {
		s.edit(s.agent.ID, fmt.Sprintf("app/f%02d.go", i))
	}
	id := s.mustAsk(t, stagePlanner)
	body := taskMail(t, s.e, id)
	wantParts(t, "the planner's message", body, []string{"asked you to do this", "\n\nlook at the change\n\n", "## Its task, as given\n\nAdd it\n",
		"User: go on", "- edit /work/app/: early.go, f00.go, "})
	if !strings.HasPrefix(body, strings.TrimSpace(prompt("stage-planner"))+"\n\n") || !strings.Contains(body, "Name in the report what the handover lacks") {
		t.Errorf("its instructions aren't first, or don't ask what's missing:\n%s", body)
	}
}
