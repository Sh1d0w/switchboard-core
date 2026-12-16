package core

import (
	"errors"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestParseBuildSteps(t *testing.T) {
	log := strings.Join([]string{
		"#1 [internal] load build definition from Dockerfile",
		"#2 0.105 loading build context",
		"#2 DONE 0.2s",
		"#3 0.30 [stage-0 1/2] RUN apt-get update",
		"#3 1.40 Get:1 http://deb.debian.org",
		"#3 DONE 1.5s",
		"#4 1.60 [stage-0 2/2] RUN apt-get install -y nope",
		"#4 3.456 ERROR: process \"/bin/sh -c apt-get install -y nope\" did not complete successfully: exit code: 100",
	}, "\n") + "\n"
	steps := parseBuildSteps(log, true)
	if len(steps) != 3 { // step 1 wrote no timed line: no step of its own
		t.Fatalf("steps: %+v", steps)
	}
	if steps[0].Step != 2 || steps[0].Took != 0.2 || steps[0].Lines != 2 { // DONE 0.2s is its end
		t.Errorf("step 2: %+v", steps[0])
	}
	if steps[1].Step != 3 || steps[1].Took != 1.3 || steps[1].Lines != 3 { // DONE 1.5s - the step before ended at 0.2
		t.Errorf("step 3: %+v", steps[1])
	}
	last := steps[2]
	if last.Step != 4 || last.Failed != true || !strings.Contains(last.ErrText, "exit code: 100") {
		t.Errorf("failed step: %+v", last)
	}
	if last.Took != 1.956 { // 3.456 - 1.5
		t.Errorf("step 4 took %v", last.Took)
	}
	// a log without step lines: no steps
	if steps := parseBuildSteps("E: something went wrong\n", true); len(steps) != 0 {
		t.Errorf("a log without steps: %+v", steps)
	}
}

func TestBuildExitStatus(t *testing.T) {
	if got := buildExitStatus("docker build: exit status 1"); got != 1 {
		t.Errorf("exit status: %d", got)
	}
	if got := buildExitStatus("did not complete successfully: exit code: 100"); got != 100 {
		t.Errorf("exit code: %d", got)
	}
	if got := buildExitStatus("the machine went offline"); got != 0 {
		t.Errorf("no exit status: %d", got)
	}
}

// A machine's start's build: its lines are kept as they come, the attempt ends with the start,
// and late batches never make it again.
func TestRecordStartBuildLines(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "bs"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Status: "starting"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	e.setStartPhase(th.ID, PhaseBuilding, nil)
	m := &store.Machine{ID: "mac_1", Name: "GMKtec M3"}

	e.recordStartBuildLines(m, p.ID, th.ID, []string{"#1 0.5 pulling base", "#1 DONE 0.6s"})
	at, err := e.st.LastBuildAttempt(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if at.Status != "running" || at.Machine != m.ID || at.MachineName != m.Name {
		t.Fatalf("attempt: %+v", at)
	}
	if !strings.Contains(at.Output, "#1 0.5 pulling base") {
		t.Errorf("output: %q", at.Output)
	}
	// a second batch appends to the same attempt
	e.recordStartBuildLines(m, p.ID, th.ID, []string{"#2 1.0 building"})
	at2, _ := e.st.LastBuildAttempt(th.ID)
	if at2.ID != at.ID || !strings.Contains(at2.Output, "#2 1.0 building") {
		t.Errorf("appended: %+v", at2)
	}
	// the start ends: the attempt ends with it
	e.endStartAttempt(th.ID, errors.New("build failed: exit status 1"))
	at2, _ = e.st.LastBuildAttempt(th.ID)
	if at2.Status != "failed" || !strings.Contains(at2.Error, "exit status 1") || at2.Ended == 0 {
		t.Errorf("ended: %+v", at2)
	}
	// the chat leaves "starting": its start is over, and late lines find no start to belong to
	e.endStartPhase(th)
	e.recordStartBuildLines(m, p.ID, th.ID, []string{"#3 2.0 late"})
	if at3, _ := e.st.LastBuildAttempt(th.ID); at3.ID != at.ID || strings.Contains(at3.Output, "late") {
		t.Errorf("a batch after the start ended made an attempt: %+v", at3)
	}
}

// A failed build's log is kept after the fact — the incident's gap: a proposal's build failed,
// the project keeps no log of it, and the chat now does (its attempt). The base image is built
// and cached first, so the failure is the proposed script's own build, as in the incident.
func TestFailedBuildKeepsItsLog(t *testing.T) {
	installFakeDocker(t)
	e := newTestEngine(t)
	p := &store.Project{Name: "bs", Bootstrap: "true\n"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	// a first, working approval: builds the base image (cached now) and saves
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "echo hi\n", "reason": "r"}); err != nil {
		t.Fatal(err)
	}
	if err := e.AnswerInbox(bootstrapInbox(t, e)[0].ID, "approve"); err != nil {
		t.Fatal(err)
	}
	waitMail(t, e, th.ID, "[Approved by the user] Saved the bootstrap script")

	// the proposed script that doesn't build: its build fails, and its log is kept under the chat
	t.Setenv("FAKE_DOCKER_BUILD_FAIL", "#7 0.1 E: Unable to locate package nope\n#7 0.2 the command returned exit code: 100")
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "apt-get install -y nope\n", "reason": "r"}); err != nil {
		t.Fatal(err)
	}
	if err := e.AnswerInbox(bootstrapInbox(t, e)[0].ID, "approve"); err != nil {
		t.Fatal(err)
	}
	waitMail(t, e, th.ID, "didn't build")
	at, err := e.st.LastBuildAttempt(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if at.Status != "failed" {
		t.Fatalf("status: %q (error %q)", at.Status, at.Error)
	}
	if !strings.Contains(at.Output, "Unable to locate package nope") {
		t.Errorf("the failed build's log is not kept: %q", at.Output)
	}
	if buildExitStatus(at.Error) == 0 {
		t.Errorf("the error carries no exit status: %q", at.Error)
	}
	// the project still has the working script (a failing script is never saved), and no log of
	// the failure (its own record is the saved script's), but the project's newest attempt is
	// this one: project_bootstrap reads the log from there
	if q, _ := e.st.Project(p.ID); q.Bootstrap != "echo hi\n" {
		t.Errorf("the failing script was saved: %q", q.Bootstrap)
	}
	if newest, err := e.st.LastProjectBuildAttempt(p.ID); err != nil || newest.ID != at.ID {
		t.Errorf("the project's newest attempt: %+v %v", newest, err)
	}
}

// settleBuildAttempts ends what the server's stop left running.
func TestSettleBuildAttemptsStartup(t *testing.T) {
	e := newTestEngine(t)
	a := &store.BuildAttempt{ProjectID: "p", ThreadID: "t", Status: "running", Started: 1000}
	if err := e.st.PutBuildAttempt(a); err != nil {
		t.Fatal(err)
	}
	e.settleBuildAttempts()
	got, err := e.st.BuildAttempt(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "interrupted" || !strings.Contains(got.Error, "server stopped") {
		t.Errorf("attempt after a stop: %+v", got)
	}
}
