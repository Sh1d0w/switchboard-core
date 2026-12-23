package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// stageRig is an agent of a project with the given stages set, with its task and one code change.
type stageRig struct {
	e           *Engine
	model       string
	lead, agent *store.Thread
	rt          *threadRT
}

func newStageRig(t *testing.T, stages ...string) *stageRig {
	t.Helper()
	e, model, lead, agent := consultSetup(t)
	e.consultSeams = &consultSeams{start: func(string) {}} // (no container here: the test plays the stage)
	s := &stageRig{e: e, model: model, lead: lead, agent: agent, rt: &threadRT{id: agent.ID, ch: make(chan struct{})}}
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
	p["status"] = "completed"
	s.e.Emit(s.agent.ProjectID, id, "tool_call", p, false)
}

func (s *stageRig) edit(id, file string) {
	s.step(id, map[string]any{"title": file, "kind": "edit", "input": `{"filePath":"/work/` + file + `"}`})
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
	out, err := s.e.callTool(context.Background(), s.rt, th, "request_consult", json.RawMessage(`{"stage":"`+stage+`","task":"look at the change","changed_files":["app/main.go"]}`))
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
	_, err = s.e.callTool(context.Background(), nil, c, "report", json.RawMessage(`{"result":"looked at it","verdict":"`+verdict+`"}`))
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

func (s *stageRig) fail(t *testing.T, stage string) {
	t.Helper()
	s.e.endConsult(s.mustAsk(t, stage), outcomeFailed, "its turn ended in an error (the model or the runner failed): see its chat")
}

// check asks the three callers how the stages stand and has them agree on want ("" none).
func (s *stageRig) check(t *testing.T, want string) {
	t.Helper()
	files := map[string]any{"changed_files": []any{"app/main.go"}}
	states, err := s.e.stageStates(s.agent, []string{"app/main.go"}, true)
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
	if _, err := s.e.stageGate(s.agent, files, "report"); (err == nil) != allOK {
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
	const both = stageTester + " " + stageReviewer
	for _, c := range []struct {
		name, set string
		do        func(t *testing.T, s *stageRig)
		want      string
	}{
		{"none set", "", func(t *testing.T, s *stageRig) { s.edit(s.agent.ID, "app/main.go") }, ""},
		{"code changed, nothing run", both, func(t *testing.T, s *stageRig) { s.edit(s.agent.ID, "app/main.go") }, "tester missing, reviewer waiting"},
		{"no change", both, func(t *testing.T, s *stageRig) {}, "tester not_needed, reviewer not_needed"},
		{"documentation alone", both, func(t *testing.T, s *stageRig) { s.edit(s.agent.ID, "app/README.md") }, "tester not_needed, reviewer not_needed"},
		{"tester at work", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.mustAsk(t, stageTester)
		}, "tester running, reviewer waiting"},
		{"tester's report unread", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			if err := s.report(s.mustAsk(t, stageTester), "pass"); err != nil {
				t.Fatal(err)
			}
		}, "tester unread, reviewer waiting"},
		{"tester failed it", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "fail")
		}, "tester failed, reviewer waiting"},
		{"tester passed", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
		}, "tester passed, reviewer missing"},
		{"changed after the tester", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester stale, reviewer waiting"},
		{"documentation after the tester", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.edit(s.agent.ID, "app/README.md")
		}, "tester passed, reviewer missing"},
		{"both passed, then the review's fixes", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.run(t, stageReviewer, "pass")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester passed, reviewer passed"},
		{"reviewer failed it, fixed", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.run(t, stageReviewer, "fail")
			s.edit(s.agent.ID, "app/main.go")
		}, "tester passed, reviewer failed"},
		{"a review that never ran doesn't keep the tester's pass", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.fail(t, stageReviewer)
			s.edit(s.agent.ID, "app/main.go")
		}, "tester stale, reviewer waiting"},
		{"the model failed once", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.fail(t, stageTester)
		}, "tester missing, reviewer waiting"},
		{"the model failed twice", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.fail(t, stageTester)
			s.fail(t, stageTester)
		}, "tester blocked, reviewer waiting"},
		{"failed three rounds", stageTester, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			for i := 0; i < maxStageRuns; i++ {
				s.run(t, stageTester, "fail")
			}
		}, "tester blocked"},
		{"the user ended it", stageTester, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			if err := s.e.EndConsult(s.mustAsk(t, stageTester)); err != nil {
				t.Fatal(err)
			}
		}, "tester blocked"},
		{"its container stopped, twice", stageTester, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			for i := 0; i < 2; i++ {
				s.e.endConsultIn(s.mustAsk(t, stageTester), outcomeFailed, "the container it ran in stopped", true)
			}
		}, "tester missing"},
		{"reviewer alone", stageReviewer, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageReviewer, "pass")
		}, "reviewer passed"},
		{"planner never called", stagePlanner, func(t *testing.T, s *stageRig) { s.edit(s.agent.ID, "app/main.go") }, "planner skipped"},
		{"planner called", stagePlanner, func(t *testing.T, s *stageRig) {
			s.run(t, stagePlanner, "")
			s.edit(s.agent.ID, "app/main.go")
		}, "planner passed"},
		{"a stage set mid-task waits for the next task", stageTester, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.set(t, stageTester, stageReviewer)
		}, "tester missing"},
		{"a stage unset mid-task isn't asked for", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.set(t, stageReviewer)
		}, "reviewer missing"},
		{"the verdict outlives the consult's chat", stageTester, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			id := s.run(t, stageTester, "pass")
			_ = s.e.st.DeleteSettings(consultKey(id))
		}, "tester passed"},
		{"stages set after its report hold its next work", "", func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.e.stagesReported(s.agent)
			s.set(t, stageTester)
			s.check(t, "")
			s.say(s.lead.ID)
			s.edit(s.agent.ID, "app/other.go")
		}, "tester missing"},
		{"more work after the report is tested again", both, func(t *testing.T, s *stageRig) {
			s.edit(s.agent.ID, "app/main.go")
			s.run(t, stageTester, "pass")
			s.run(t, stageReviewer, "pass")
			s.e.stagesReported(s.agent)
			s.edit(s.agent.ID, "app/main.go") // (a check that failed on the request, fixed)
			s.check(t, "tester passed, reviewer passed")
			s.say(s.lead.ID)
			s.check(t, "tester passed, reviewer passed")
			s.edit(s.agent.ID, "app/other.go")
		}, "tester missing, reviewer waiting"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newStageRig(t, strings.Fields(c.set)...)
			c.do(t, s)
			s.check(t, c.want)
		})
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
	if rec := s.e.consultRec(id); c.Role != stageTester || c.ModelID != s.model || rec.Stage != stageTester || rec.Change == 0 || rec.Initiator != "agent" {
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
	refused(t, s, stageTester, "no code changed since")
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
				s.e.Emit(s.agent.ProjectID, s.agent.ID, "consult_changes", map[string]any{"consult": "other", "edited": []string{"app/main.go"}}, false)
			}
			s.check(t, "tester "+c.want)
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
		if states, err := s.e.stageStates(c.th, nil, false); err != nil || (len(states) > 0) != c.held {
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
		return c.Consult == consultEnded && s.e.consultRec(id).Outcome != ""
	})
	if _, busy := s.e.helpersAtWork(s.agent); busy {
		t.Error("an ended stage still counts as at work")
	}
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
