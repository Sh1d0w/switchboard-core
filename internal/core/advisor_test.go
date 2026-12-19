package core

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// advisorSetup: a project with a lead, a helper (with a task) and a plain chat, on a
// self-hosted model; and an advisor model on a fake OpenAI-compatible server that answers
// `answer` and keeps what it was sent.
type advisorSetup struct {
	e                 *Engine
	p                 *store.Project
	lead, helper, own *store.Thread
	advisor           string // its model id
	mu                sync.Mutex
	sent              []map[string]any
	answer            string
}

func newAdvisorSetup(t *testing.T) *advisorSetup {
	t.Helper()
	a := &advisorSetup{e: newTestEngine(t), answer: "Go ahead, but check the migration first."}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		a.mu.Lock()
		a.sent = append(a.sent, body)
		answer := a.answer
		a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		out, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": answer}}},
			"usage": map[string]any{"prompt_tokens": 1200, "completion_tokens": 80}})
		_, _ = w.Write(out)
	}))
	t.Cleanup(srv.Close)
	pv, err := a.e.st.CreateProvider("big", "openai-compatible", srv.URL+"/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = a.e.st.SyncModels(pv.ID, []string{"wise", "worker"}, nil)
	// The models count as tested from the start: an untested one makes every wake start a
	// background capability test against the fake endpoint, and its end reloads the running
	// chats' config — a "reload" command landing in a test's control queue under its assertions
	// (the TestStaleSendNowCancelIsDropped flake). The test's own requests were recorded in
	// a.sent too, so tests counting or indexing it were exposed to the same background calls:
	// this closes that as well. The test machinery has its own tests.
	for _, n := range []string{"wise", "worker"} {
		if err := a.e.st.UpdateModelTest(pv.ID+"/"+n, func(*store.Caps) {}); err != nil {
			t.Fatal(err)
		}
	}
	a.advisor = pv.ID + "/wise"
	// the guest stood in for: its model answers through the fake server, metered as its gateway would
	a.e.adviseSeam = func(ctx context.Context, th *store.Thread, m *store.Model, system, brief string) (string, error) {
		mpv, err := a.e.st.Provider(m.ProviderID)
		if err != nil {
			return "", err
		}
		ans, used, err := completeWith(ctx, mpv, m.Name, system, brief, advisorMaxTokens)
		if err == nil {
			a.e.recordUsage(th, m, used.Normalise(mpv.Kind))
		}
		return ans, err
	}
	a.p = &store.Project{Name: "demo", DefaultModel: pv.ID + "/worker", Repos: []store.Repo{{Name: "app"}}}
	if err := a.e.st.CreateProject(a.p); err != nil {
		t.Fatal(err)
	}
	mk := func(kind, parent string) *store.Thread {
		th := &store.Thread{ProjectID: a.p.ID, Kind: kind, ParentID: parent, ModelID: pv.ID + "/worker", Role: map[bool]string{true: "backend"}[kind == "sub"]}
		if err := a.e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		return th
	}
	a.lead = mk("orchestrator", "")
	a.helper = mk("sub", a.lead.ID)
	a.own = mk("chat", "")
	a.e.Emit(a.p.ID, a.lead.ID, "subagent_started", map[string]any{"child": a.helper.ID, "role": "backend",
		"task": "Add an /images upload endpoint to the API and store the blobs."}, false)
	return a
}

func (a *advisorSetup) tools(t *testing.T, th *store.Thread) bool {
	t.Helper()
	cur, err := a.e.st.Thread(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range a.e.toolsFor(cur) {
		if d.Name == "advise" {
			return true
		}
	}
	return false
}

func (a *advisorSetup) setProject(t *testing.T, v string) {
	t.Helper()
	p, _ := a.e.st.Project(a.p.ID)
	p.Advisor = v
	if err := a.e.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
}

// Who can consult: helpers and plain chats with an advisor (the server's, or their project's),
// never the coordinator; a project can turn it off; a removed model is none.
func TestAdvisorWhoCanConsult(t *testing.T) {
	a := newAdvisorSetup(t)
	if a.tools(t, a.helper) || a.tools(t, a.own) {
		t.Fatal("no advisor anywhere, yet the tool is offered")
	}
	if err := a.e.SetAdvisorModel("nope/none"); err == nil {
		t.Error("an unknown model was accepted as the advisor")
	}
	if err := a.e.SetAdvisorModel(a.advisor); err != nil {
		t.Fatal(err)
	}
	if !a.tools(t, a.helper) || !a.tools(t, a.own) {
		t.Error("the server's advisor isn't offered to a helper and a plain chat")
	}
	if a.tools(t, a.lead) {
		t.Error("the coordinator got the advisor: it only delegates")
	}
	lead, _ := a.e.st.Thread(a.lead.ID)
	if pre := a.e.renderPreamble(a.p, lead, &store.Model{}); strings.Contains(pre, "## The advisor") || strings.Contains(pre, "switchboard_advise") {
		t.Error("the coordinator is told to consult the advisor")
	}
	helper, _ := a.e.st.Thread(a.helper.ID)
	if pre := a.e.renderPreamble(a.p, helper, &store.Model{}); !strings.Contains(pre, "## The advisor") || !strings.Contains(pre, "situation `plan`") {
		t.Error("a helper isn't told when to consult")
	}
	a.setProject(t, advisorOff)
	if a.tools(t, a.helper) || a.tools(t, a.own) {
		t.Error("turned off for the project, yet offered")
	}
	if _, err := a.e.callTool(context.Background(), nil, helper, "advise", json.RawMessage(`{"situation":"asked","question":"x"}`)); err == nil {
		t.Error("turned off, yet a call went through")
	}
	a.setProject(t, a.advisor)
	_ = a.e.SetAdvisorModel("")
	if !a.tools(t, a.helper) {
		t.Error("the project's own advisor isn't offered")
	}
	if a.e.modelInUse(a.advisor) == "" {
		t.Error("a project's advisor model can be switched off as unused")
	}
	a.setProject(t, "gone/model")
	if a.tools(t, a.helper) {
		t.Error("a removed model is offered as the advisor")
	}
}

// The advisor review gate: a chat that can consult the advisor must have the advisor model
// review code it changed before it hands it over (its instructions say so, naming the advisor's
// model id — which the consult's model chain must resolve to, or the review is dead text); a
// consult's changes are the asking chat's to review and commit, so the consult isn't gated; the
// coordinator has no advisor section, only its note that agents start their own reviewers and
// that incomplete reports go back. An advisor that can't run agents can't host a reviewer: the
// gate becomes a line saying the review isn't available, so no chat waits for a reviewer nobody
// can start.
func TestAdvisorReviewGate(t *testing.T) {
	a := newAdvisorSetup(t)
	_ = a.e.SetAdvisorModel(a.advisor)
	helper, _ := a.e.st.Thread(a.helper.ID)
	for _, th := range []*store.Thread{helper, a.own} {
		pre := a.e.renderPreamble(a.p, th, &store.Model{})
		for _, want := range []string{"the advisor model must have code-reviewed it", "not just your diff", "switchboard_request_consult", "(model id `" + a.advisor + "`"} {
			if !strings.Contains(pre, want) {
				t.Errorf("%s isn't told of the advisor review gate (%q missing)", th.ID, want)
			}
		}
	}
	// The gate's copy is true of each asker: a plain chat isn't told a report is refused (it has
	// none); an agent's is.
	if s := a.e.advisorSection(a.own); strings.Contains(s, "refused") {
		t.Errorf("a plain chat is told its report is refused: %q", s)
	}
	if s := a.e.advisorSection(helper); !strings.Contains(s, "your own report is refused") {
		t.Errorf("an agent isn't told its report is refused: %q", s)
	}
	if pre := a.e.renderPreamble(a.p, helper, &store.Model{}); !strings.Contains(pre, "Advisor review: what it found and what you fixed") {
		t.Error("the agent's report shape doesn't ask for the advisor review")
	}
	// The id the gate names must be what the consult's chain picks (named or not).
	if id, err := a.e.consultModel(helper, ""); err != nil || id != a.advisor {
		t.Errorf("the consult chain doesn't pick the advisor: id=%q err=%v", id, err)
	}
	if id, err := a.e.consultModel(helper, a.advisor); err != nil || id != a.advisor {
		t.Errorf("a consult on the advisor's id fails: id=%q err=%v", id, err)
	}
	consult := *helper
	consult.Consult = "c1"
	if s := a.e.advisorSection(&consult); strings.Contains(s, "code-reviewed") || !strings.Contains(s, "situation `plan`") {
		t.Errorf("a consult's advisor section: %q", s)
	}
	lead, _ := a.e.st.Thread(a.lead.ID)
	pre := a.e.renderPreamble(a.p, lead, &store.Model{})
	if strings.Contains(pre, "## The advisor") || strings.Contains(pre, "the advisor model must have code-reviewed it") {
		t.Error("the coordinator gets an advisor section or the review gate")
	}
	for _, want := range []string{"The advisor's review of finished work", "starts its own consult reviewer on the advisor"} {
		if !strings.Contains(pre, want) {
			t.Errorf("the coordinator isn't told %q", want)
		}
	}
	if strings.Contains(pre, "Sub-agents with instructions") {
		t.Error("the coordinator's prompt offers request_consult as its own tool")
	}
	// An advisor without tool support: no reviewer can run on it, and the gate says so instead.
	pvID := strings.TrimSuffix(a.advisor, "/wise")
	if err := a.e.st.SyncModels(pvID, []string{"wise", "worker", "quiet"}, nil); err != nil {
		t.Fatal(err)
	}
	no := false
	if err := a.e.st.UpdateModelTest(pvID+"/quiet", func(c *store.Caps) { c.Tools = &no }); err != nil {
		t.Fatal(err)
	}
	_ = a.e.SetAdvisorModel(pvID + "/quiet")
	if _, err := a.e.spawnModel(lead, pvID+"/quiet"); err == nil {
		t.Error("a spawn on a model without tool support is allowed")
	}
	for _, th := range []*store.Thread{helper, a.own} {
		pre := a.e.renderPreamble(a.p, th, &store.Model{})
		if strings.Contains(pre, "the advisor model must have code-reviewed it") {
			t.Errorf("%s is gated on an advisor that can't run agents", th.ID)
		}
		for _, want := range []string{"can't run agents", "self-review is what counts"} {
			if !strings.Contains(pre, want) {
				t.Errorf("%s isn't told the advisor review isn't available (%q missing)", th.ID, want)
			}
		}
	}
}

// A consultation: the advisor gets the record (task, the user's words, todos, failures with
// their error, its latest reasoning as its hypothesis, the workspace, its tools and rules)
// and the question last, with secrets masked; the agent gets the
// advice framed as such; the chat pays and shows a card.
func TestAdvisorConsultation(t *testing.T) {
	a := newAdvisorSetup(t)
	_ = a.e.SetAdvisorModel(a.advisor)
	_ = a.e.st.PutSecret(a.p.ID, "DB_PASSWORD", "hunter2-secret", "chat")
	h, _ := a.e.st.Thread(a.helper.ID)
	_ = a.e.st.SetTodos(h.ID, []byte(`[{"content":"Upload endpoint","status":"in_progress"},{"content":"Tests","status":"pending"}]`))
	// the task, as the helper's chat shows it (it has its own part of the brief, once)
	a.e.Emit(a.p.ID, h.ID, "agent_message", map[string]string{"from": a.lead.ID, "to": h.ID, "kind": "task",
		"text": "Add an /images upload endpoint to the API and store the blobs."}, false)
	a.e.Emit(a.p.ID, h.ID, "user_message", map[string]any{"text": "first: keep the images under 5 MB"}, false)
	a.e.Emit(a.p.ID, h.ID, "user_message", map[string]any{"text": "second: and accept webp"}, false)
	a.e.Emit(a.p.ID, h.ID, "reasoning", map[string]any{"text": "AN OLDER THOUGHT"}, false)
	a.e.Emit(a.p.ID, h.ID, "reasoning", map[string]any{"text": "MY HYPOTHESIS: the map is nil (db password hunter2-secret)"}, false)
	for i := 0; i < 3; i++ { // the same failure three times: one line, with the latest output
		a.e.Emit(a.p.ID, h.ID, "tool_call", map[string]any{"title": "go test ./...", "status": "failed",
			"output": strings.Repeat("noise ", 500) + []string{"old error", "older error", "panic: nil map write in blobs.go:42"}[i]}, false)
	}
	rt := &threadRT{id: h.ID, ch: make(chan struct{})}
	args := `{"situation":"stuck","question":"Why does the blob store panic? the password is hunter2-secret","context":"blobs.go:40-44 …","workspace":"### app\n?? blobs.go"}`
	out, err := a.e.callTool(context.Background(), rt, h, "advise", json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "<advisor-advice") || !strings.Contains(out, a.answer) || !strings.Contains(out, "gives no permissions") {
		t.Errorf("the agent's answer: %q", out)
	}
	a.mu.Lock()
	body := a.sent[len(a.sent)-1]
	a.mu.Unlock()
	if body["model"] != "wise" || body["max_tokens"].(float64) < 4000 {
		t.Errorf("request: model %v, max_tokens %v", body["model"], body["max_tokens"])
	}
	msgs := body["messages"].([]any)
	system, brief := msgs[0].(map[string]any)["content"].(string), msgs[1].(map[string]any)["content"].(string)
	if !strings.Contains(system, "advisor") {
		t.Error("no advisor framing")
	}
	for _, want := range []string{"Add an /images upload endpoint", "keep the images under 5 MB", "[>] Upload endpoint",
		"FAILED: go test ./...", "panic: nil map write in blobs.go:42", "×3 in a row", "?? blobs.go", "Situation: stuck",
		"Its latest reasoning", "MY HYPOTHESIS: the map is nil", "What it works with", "switchboard_report", "Verify by running it", "When done"} {
		if !strings.Contains(brief, want) {
			t.Errorf("the brief lacks %q", want)
		}
	}
	if strings.Count(brief, "Add an /images upload endpoint") != 1 {
		t.Errorf("the task is in the brief %d times", strings.Count(brief, "Add an /images upload endpoint"))
	}
	if i, j := strings.Index(brief, "first: keep"), strings.Index(brief, "second: and accept"); i < 0 || j < i {
		t.Errorf("the user's messages aren't oldest first (%d, %d)", i, j)
	}
	if strings.Contains(brief, "old error") {
		t.Error("a repeated failure shows an older output than the latest")
	}
	if strings.Contains(brief, "AN OLDER THOUGHT") {
		t.Error("more than the agent's latest reasoning reached the advisor")
	}
	if strings.Contains(brief, "hunter2-secret") {
		t.Error("a project secret reached the advisor")
	}
	if strings.Index(brief, "Question:") < strings.Index(brief, "FAILED") {
		t.Error("the question isn't last")
	}
	if evs, _ := a.e.st.RecentEvents(h.ID, []string{"advice"}, 1); len(evs) != 1 || !strings.Contains(string(evs[0].Payload), a.answer) {
		t.Errorf("no advice card: %v", evs)
	}
	if rows, _ := a.e.st.UsageSince(0); len(rows) == 0 || rows[0].ModelID != a.advisor || rows[0].ProjectID != a.p.ID || rows[0].Input != 1200 {
		t.Errorf("the project didn't pay for it: %+v", rows) // (summed per project and model)
	}
	// the next consultation sees the earlier advice, and only the steps after it
	a.e.Emit(a.p.ID, h.ID, "tool_call", map[string]any{"title": "edit blobs.go", "status": "completed"}, false)
	if _, err := a.e.callTool(context.Background(), rt, h, "advise", json.RawMessage(`{"situation":"asked","question":"and now?"}`)); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	brief = a.sent[len(a.sent)-1]["messages"].([]any)[1].(map[string]any)["content"].(string)
	a.mu.Unlock()
	if !strings.Contains(brief, "Your earlier advice") || !strings.Contains(brief, a.answer) || strings.Contains(brief, "FAILED: go test") ||
		!strings.Contains(brief, "edit blobs.go") {
		t.Errorf("second brief: %s", brief)
	}
	// bad calls
	for _, bad := range []string{`{"situation":"bored","question":"x"}`, `{"situation":"asked"}`} {
		if _, err := a.e.callTool(context.Background(), rt, h, "advise", json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		} else if bad == `{"situation":"asked"}` && !strings.Contains(err.Error(), `"question": "`) {
			t.Errorf("the error doesn't say what to pass: %v", err)
		}
	}
	a.mu.Lock()
	a.answer = "<think>hmm</think>  "
	a.mu.Unlock()
	if _, err := a.e.callTool(context.Background(), rt, h, "advise", json.RawMessage(`{"situation":"asked","question":"x"}`)); err == nil ||
		!strings.Contains(err.Error(), "empty") {
		t.Errorf("an empty answer: %v", err)
	}
	// a loop guard: a handful a turn
	a.mu.Lock()
	a.answer = "ok"
	a.mu.Unlock()
	var last error
	for i := 0; i < maxConsultsPerTurn; i++ {
		_, last = a.e.callTool(context.Background(), rt, h, "advise", json.RawMessage(`{"situation":"asked","question":"x"}`))
	}
	if last == nil || !strings.Contains(last.Error(), "this turn") {
		t.Errorf("no loop guard: %v", last)
	}
	rt.advisorTurnStarted()
	if _, err := a.e.callTool(context.Background(), rt, h, "advise", json.RawMessage(`{"situation":"asked","question":"x"}`)); err != nil {
		t.Errorf("a new turn: %v", err)
	}
}

// A consultation without its question (small models leave it out) asks what its situation,
// plan or context implies, rather than failing.
func TestAdvisorWithoutQuestion(t *testing.T) {
	a := newAdvisorSetup(t)
	_ = a.e.SetAdvisorModel(a.advisor)
	h, _ := a.e.st.Thread(a.helper.ID)
	for args, want := range map[string]string{
		`{"situation":"plan","plan":"1. add the column 2. migrate"}`:  "Question: Is my plan sound?",
		`{"situation":"stuck","context":"panic: nil map"}`:            "Question: I'm stuck on this",
		`{"situation":"asked","plan":"cache in memory or the store"}`: "Question: Is my plan sound?",
	} {
		rt := &threadRT{id: h.ID, ch: make(chan struct{})}
		if _, err := a.e.callTool(context.Background(), rt, h, "advise", json.RawMessage(args)); err != nil {
			t.Fatalf("%s: %v", args, err)
		}
		a.mu.Lock()
		brief := a.sent[len(a.sent)-1]["messages"].([]any)[1].(map[string]any)["content"].(string)
		a.mu.Unlock()
		if !strings.Contains(brief, want) {
			t.Errorf("%s: the brief lacks %q", args, want)
		}
	}
	if !strings.Contains(fmt.Sprint(adviseTool.InputSchema["required"]), "question") {
		t.Error("the schema doesn't ask for question")
	}
}

// Reminders: once a turn, after a new plan (a todo list with open items where there were
// none) and after three failures in a row; none without an advisor.
func TestAdvisorReminders(t *testing.T) {
	a := newAdvisorSetup(t)
	h, _ := a.e.st.Thread(a.helper.ID)
	rt := &threadRT{id: h.ID, ch: make(chan struct{})}
	plan := json.RawMessage(`{"items":[{"content":"a","status":"in_progress"},{"content":"b","status":"pending"},{"content":"c","status":"pending"}]}`)
	failed := json.RawMessage(`{"title":"make","status":"failed"}`)
	a.e.advisorWatch(rt, h, "todo_update", plan, nil)
	if rt.takeNudge() != "" {
		t.Fatal("a reminder without an advisor")
	}
	_ = a.e.SetAdvisorModel(a.advisor)
	a.e.advisorWatch(rt, h, "run_started", nil, nil)
	a.e.advisorWatch(rt, h, "todo_update", plan, []byte(`[]`))
	if n := rt.takeNudge(); !strings.Contains(n, `situation "plan"`) {
		t.Fatalf("plan: %q", n)
	}
	a.e.advisorWatch(rt, h, "todo_update", plan, []byte(`[]`))
	if rt.takeNudge() != "" {
		t.Error("reminded twice in a turn")
	}
	// ticking items off an existing plan isn't a new plan
	a.e.advisorWatch(rt, h, "run_started", nil, nil)
	a.e.advisorWatch(rt, h, "todo_update", plan, []byte(`[{"content":"a","status":"in_progress"}]`))
	if rt.takeNudge() != "" {
		t.Error("an existing plan counted as new")
	}
	for i := 0; i < 2; i++ {
		a.e.advisorWatch(rt, h, "tool_call", failed, nil)
	}
	a.e.advisorWatch(rt, h, "tool_call", json.RawMessage(`{"title":"ls","status":"completed"}`), nil)
	a.e.advisorWatch(rt, h, "tool_call", failed, nil)
	if rt.takeNudge() != "" {
		t.Error("a success between failures didn't reset the run")
	}
	a.e.advisorWatch(rt, h, "tool_call", failed, nil)
	a.e.advisorWatch(rt, h, "tool_call", failed, nil)
	if n := rt.takeNudge(); !strings.Contains(n, `situation "stuck"`) {
		t.Errorf("stuck: %q", n)
	}
	// consulting on the plan already: no reminder for it
	rt.advisorTurnStarted()
	rt.advisor.consulted = true
	a.e.advisorWatch(rt, h, "todo_update", plan, []byte(`[]`))
	if rt.takeNudge() != "" {
		t.Error("reminded after it consulted")
	}
}

// What the advisor reads of calls that succeeded: the latest ones with their output; older
// ones in a line, with the lines that report a failure (a test piped through tail exits 0,
// and its FAIL line once never reached the advisor).
func TestAdvisorSeesSuccessfulOutput(t *testing.T) {
	a := newAdvisorSetup(t)
	_ = a.e.SetAdvisorModel(a.advisor)
	h, _ := a.e.st.Thread(a.helper.ID)
	a.e.Emit(a.p.ID, h.ID, "tool_call", map[string]any{"title": "./tests bannerShots 2>&1 | tail -20", "status": "completed",
		"output": "********* Start testing of SwitchboardTests *********\nConfig: Using QtTest library 6.8.2, Qt 6.8.2 (x86_64 shared release build)\n" +
			"PASS   : initTestCase()\nno errors, 0 failed so far\nFAIL!  : bannerShots() 'h.texts().contains(\"Restart the server\")' returned FALSE.\nTotals: 2 passed, 1 failed"}, false)
	for i := 0; i < fullOutputSteps; i++ {
		a.e.Emit(a.p.ID, h.ID, "tool_call", map[string]any{"title": fmt.Sprintf("sed -n '%d,+5p' backend.cpp", i*10), "status": "completed",
			"output": fmt.Sprintf("line %d\n%s\nRECENT-OUTPUT-%d", i, strings.Repeat("code ", 60), i)}, false)
	}
	rt := &threadRT{id: h.ID, ch: make(chan struct{})}
	if _, err := a.e.callTool(context.Background(), rt, h, "advise", json.RawMessage(`{"situation":"stuck","question":"why?"}`)); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	brief := a.sent[len(a.sent)-1]["messages"].([]any)[1].(map[string]any)["content"].(string)
	a.mu.Unlock()
	if !strings.Contains(brief, "FAIL!  : bannerShots()") {
		t.Errorf("an older call's failure line is missing: %s", brief)
	}
	if strings.Contains(brief, "0 failed so far") {
		t.Error("a line saying nothing failed took a failure line's place")
	}
	for i := 0; i < fullOutputSteps; i++ {
		if !strings.Contains(brief, fmt.Sprintf("RECENT-OUTPUT-%d", i)) {
			t.Errorf("the end of a latest call's output is missing (%d)", i)
		}
	}
}

// The record keeps an excerpt of each tool output (the runner's "…(N more chars)"), the agent
// got the whole: the advisor reads such cuts as its own view, never as a read the agent didn't
// finish (it told an agent three rounds running to read a spec the agent had read). And
// after an advice, the calls before it stay in the brief by name, so "I read it above" can
// be checked.
func TestAdvisorExcerptsAreNotTheAgentsView(t *testing.T) {
	a := newAdvisorSetup(t)
	_ = a.e.SetAdvisorModel(a.advisor)
	h, _ := a.e.st.Thread(a.helper.ID)
	spec := "<section data-label=\"A\">" + strings.Repeat("spec ", 790) + "\n…(16260 more chars)" // (an old runner's record)
	a.e.Emit(a.p.ID, h.ID, "tool_call", map[string]any{"title": "switchboard_artifact_read", "input": `{"id":"ar_spec"}`,
		"status": "completed", "output": spec}, false)
	a.e.Emit(a.p.ID, h.ID, "tool_call", map[string]any{"title": "go test ./...", "status": "failed",
		"output": "=== RUN TestA\n" + strings.Repeat("ok line\n", 400) + "\n…(9000 more chars)…\n" + strings.Repeat("log\n", 100) + "--- FAIL: TestZ (0.01s)\nFAIL"}, false)
	for i := 0; i < 3; i++ {
		a.e.Emit(a.p.ID, h.ID, "tool_call", map[string]any{"title": "read", "input": `{"filePath":"/work/app/main.go"}`, "status": "completed",
			"output": strings.Repeat("A", 3000) + "\n…(18000 more chars)…\n" + strings.Repeat("Z", 1000)}, false)
	}
	a.e.Emit(a.p.ID, h.ID, "tool_call", map[string]any{"title": "write", "input": `{"content":"SECRET-ISH BODY","filePath":"/work/app/x.go"}`, "status": "completed", "output": "Wrote x.go"}, false)
	rt := &threadRT{id: h.ID, ch: make(chan struct{})}
	brief := func() (string, string) {
		t.Helper()
		if _, err := a.e.callTool(context.Background(), rt, h, "advise", json.RawMessage(`{"situation":"plan","question":"ok?"}`)); err != nil {
			t.Fatal(err)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		msgs := a.sent[len(a.sent)-1]["messages"].([]any)
		return msgs[0].(map[string]any)["content"].(string), msgs[1].(map[string]any)["content"].(string)
	}
	sys, b := brief()
	if !strings.Contains(sys, `"not shown to you" is never a sign the agent missed it`) {
		t.Errorf("the advisor isn't told the record's outputs are excerpts: %s", sys)
	}
	if strings.Contains(b, "more chars") {
		t.Errorf("a record's cut reaches the advisor unexplained: %s", b)
	}
	if !strings.Contains(b, "16260 characters not shown to you; the agent got them") {
		t.Errorf("the record's cut isn't marked as the advisor's view: %s", b)
	}
	if !strings.Contains(b, "--- FAIL: TestZ") || !strings.Contains(b, "9000 characters not shown to you") {
		t.Errorf("a failed call's end (its error) or its cut is missing: %s", b)
	}
	if !strings.Contains(b, "20500 characters not shown to you") {
		t.Errorf("a record's cut inside the brief's own isn't counted: %s", b)
	}
	if strings.Contains(b, "steps before your earlier advice") {
		t.Error("a first consultation has no earlier advice to list steps before")
	}

	a.e.Emit(a.p.ID, h.ID, "tool_call", map[string]any{"title": "write", "input": `{"path":"notes.md"}`, "status": "completed", "output": "Wrote notes.md"}, false)
	_, b = brief()
	before := b[strings.Index(b, "## Its steps before your earlier advice"):]
	before = before[:strings.Index(before, "## Its recent steps")]
	if !strings.Contains(before, "- switchboard_artifact_read ar_spec\n") || !strings.Contains(before, "- go test ./... (failed)\n") ||
		!strings.Contains(before, "- read /work/app/main.go (×3)\n") || !strings.Contains(before, "- write /work/app/x.go") {
		t.Errorf("the calls before the advice aren't named: %s", before)
	}
	if strings.Contains(before, "spec spec") || strings.Contains(before, "advise") || strings.Contains(before, "SECRET-ISH") {
		t.Errorf("the calls before the advice carry their output, or the consultation itself: %s", before)
	}
	if !strings.Contains(b, "ran: write") {
		t.Errorf("the step after the advice is missing: %s", b)
	}
}

// An agent two levels down (a raised MaxDepth): toolsFor leaves request_consult out there, and
// the gate doesn't name a tool this chat doesn't have — the self-review is what counts.
func TestAdvisorGateAtTheLastLevel(t *testing.T) {
	a := newAdvisorSetup(t)
	_ = a.e.SetAdvisorModel(a.advisor)
	deep := &store.Thread{ProjectID: a.p.ID, ParentID: a.helper.ID, Kind: "sub", ModelID: a.helper.ModelID, Role: "backend"}
	if err := a.e.st.CreateThread(deep); err != nil {
		t.Fatal(err)
	}
	if consultToolNames(a.e, deep)["request_consult"] {
		t.Error("a chat at the last level has request_consult")
	}
	if s := a.e.advisorSection(deep); !strings.Contains(s, "no reviewer can run from here") || strings.Contains(s, "switchboard_request_consult") {
		t.Errorf("the gate for a chat at the last level: %q", s)
	}
}

// At the last level no guest can start: an API advisor answers by Switchboard's own call (and
// says it can't read files); a subscription's model isn't offered there at all.
func TestAdvisorAtTheLastLevelAsksDirectly(t *testing.T) {
	a := newAdvisorSetup(t)
	_ = a.e.SetAdvisorModel(a.advisor)
	guests := 0
	seam := a.e.adviseSeam
	a.e.adviseSeam = func(ctx context.Context, th *store.Thread, m *store.Model, system, brief string) (string, error) {
		guests++
		return seam(ctx, th, m, system, brief)
	}
	deep := &store.Thread{ProjectID: a.p.ID, ParentID: a.helper.ID, Kind: "sub", ModelID: a.helper.ModelID, Role: "backend"}
	if err := a.e.st.CreateThread(deep); err != nil {
		t.Fatal(err)
	}
	if s := a.e.advisorSection(deep); !strings.Contains(s, "but not your files") {
		t.Errorf("the advisor at the last level reads files: %q", s)
	}
	out, err := a.e.callTool(context.Background(), &threadRT{id: deep.ID, ch: make(chan struct{})}, deep, "advise",
		json.RawMessage(`{"situation":"stuck","question":"Why?"}`))
	if err != nil || !strings.Contains(out, a.answer) || guests != 0 {
		t.Fatalf("advise at the last level: %q %v (guests %d)", out, err, guests)
	}
	a.mu.Lock()
	system := a.sent[len(a.sent)-1]["messages"].([]any)[0].(map[string]any)["content"].(string)
	a.mu.Unlock()
	if !strings.Contains(system, "cannot run tools or read files") {
		t.Errorf("the direct call's system: %q", clip(system, 200))
	}

	_, sub := claudeSubChat(t, a.e, "https://api.anthropic.com/v1", "sk-ant-oat01-x", "open")
	if err := a.e.SetAdvisorModel(sub.ModelID); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := a.e.advisorFor(deep); ok {
		t.Error("a subscription's model advises at the last level, where no guest can start")
	}
	if _, _, ok := a.e.advisorFor(a.helper); !ok {
		t.Error("a subscription's model doesn't advise a helper")
	}
}
