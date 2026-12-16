package core

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func bootstrapInbox(t *testing.T, e *Engine) []store.InboxItem {
	t.Helper()
	items, _ := e.st.Inbox(true)
	var out []store.InboxItem
	for _, it := range items {
		if strings.Contains(it.Body, `"action":"bootstrap_save"`) {
			out = append(out, it)
		}
	}
	return out
}

// waitMail waits for the chat's next message from Switchboard that contains want.
func waitMail(t *testing.T, e *Engine, threadID, want string) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var seen []string
	for time.Now().Before(deadline) {
		ms, _ := e.st.TakeMail(threadID, 20, false)
		for _, m := range ms {
			seen = append(seen, m.Body)
			if strings.Contains(m.Body, want) {
				return m.Body
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no message with %q; got %q", want, seen)
	return ""
}

func TestBootstrapToolsProposeApproveAndBuild(t *testing.T) {
	installFakeDocker(t) // the approval rebuilds the image: never the real Docker
	e := newTestEngine(t)
	p := &store.Project{Name: "bs", Bootstrap: "apt-get update\napt-get install -y jq\n", Env: map[string]string{"JAVA_HOME": "/opt/jdk"}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	_ = e.st.PutSecret(p.ID, "NPM_TOKEN", "super-secret-value", "build")
	th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	offered := map[string]bool{}
	for _, d := range e.toolsFor(th) {
		offered[d.Name] = true
	}
	if !offered["project_bootstrap"] || !offered["project_bootstrap_save"] {
		t.Fatal("bootstrap tools not offered")
	}

	// reading: the script, secret names (never values), variables, the masked log
	p.BuildLog = "step 1\nleaked super-secret-value here\nE: boom\n"
	p.BuildStatus = "failed"
	_ = e.st.UpdateProject(p)
	out, err := tool(t, e, th, "project_bootstrap", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"apt-get install -y jq", "NPM_TOKEN", "JAVA_HOME", "E: boom", "last image build: failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("read lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "super-secret-value") {
		t.Errorf("secret value in the read:\n%s", out)
	}

	// proposing saves nothing; the card carries a diff and the build secrets' names
	next := "apt-get update\napt-get install -y jq ripgrep\n"
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": next, "reason": "add rg"}); err != nil {
		t.Fatal(err)
	}
	if q, _ := e.st.Project(p.ID); q.Bootstrap != p.Bootstrap {
		t.Fatal("saved before the user approved")
	}
	evs, _ := e.st.Events(p.ID, th.ID, 0, 100)
	var card map[string]any
	for _, ev := range evs {
		if ev.Type == "approval" {
			_ = json.Unmarshal(ev.Payload, &card)
		}
	}
	if card["action"] != "bootstrap_save" || card["op"] != "edit" || !strings.Contains(card["diff"].(string), "-apt-get install -y jq\n+apt-get install -y jq ripgrep\n") {
		t.Fatalf("card: %v", card)
	}
	if names, _ := card["build_secrets"].([]any); len(names) != 1 || names[0] != "NPM_TOKEN" {
		t.Errorf("build secrets on the card: %v", card["build_secrets"])
	}

	// a newer proposal replaces the waiting one
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": next + "rg --version\n", "reason": "verify rg"}); err != nil {
		t.Fatal(err)
	}
	items := bootstrapInbox(t, e)
	if len(items) != 1 || !strings.Contains(items[0].Body, "verify rg") {
		t.Fatalf("waiting proposals: %+v", items)
	}

	// approving builds the image first, then saves the script; the agent is told (a turn starts)
	if err := e.AnswerInbox(items[0].ID, "approve"); err != nil {
		t.Fatal(err)
	}
	waitMail(t, e, th.ID, "[Approved by the user] Saved the bootstrap script")
	if q, _ := e.st.Project(p.ID); q.Bootstrap != next+"rg --version\n" || q.BuildStatus != "ready" || q.Image == "" {
		t.Fatalf("not saved: %+v", q)
	}

	// a proposal made against a script that changed since is not saved
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "echo a\n", "reason": "r"}); err != nil {
		t.Fatal(err)
	}
	q, _ := e.st.Project(p.ID)
	q.Bootstrap = "echo user\n"
	_ = e.st.UpdateProject(q)
	items = bootstrapInbox(t, e)
	if err := e.AnswerInbox(items[0].ID, "approve"); err != nil {
		t.Fatal(err)
	}
	if q, _ := e.st.Project(p.ID); q.Bootstrap != "echo user\n" {
		t.Fatalf("stale proposal saved: %q", q.Bootstrap)
	}
	waitMail(t, e, th.ID, "changed after you proposed")

	// a new build secret since the proposal: the card didn't name it, so it's stale too
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "echo b\n", "reason": "r"}); err != nil {
		t.Fatal(err)
	}
	_ = e.st.PutSecret(p.ID, "PIP_TOKEN", "another-secret-value", "build")
	items = bootstrapInbox(t, e)
	_ = e.AnswerInbox(items[0].ID, "approve")
	waitMail(t, e, th.ID, "changed after you proposed")

	// a script that doesn't build is not saved; the agent gets this build's log, masked
	t.Setenv("FAKE_DOCKER_BUILD_FAIL", "#7 0.1 printing super-secret-value\n#7 0.2 "+base64.StdEncoding.EncodeToString([]byte("super-secret-value"))+"\n```\nE: Unable to locate package nope")
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "apt-get install -y nope\n", "reason": "r"}); err != nil {
		t.Fatal(err)
	}
	items = bootstrapInbox(t, e)
	_ = e.AnswerInbox(items[0].ID, "approve")
	msg := waitMail(t, e, th.ID, "didn't build")
	if strings.Contains(msg, "super-secret-value") || strings.Contains(msg, "c3VwZXItc2VjcmV0LXZhbHVl") || !strings.Contains(msg, "Unable to locate package") {
		t.Errorf("failure message: %s", msg)
	}
	if strings.Contains(msg, "\n```") {
		t.Errorf("log can end its quote: %s", msg)
	}
	if q, _ := e.st.Project(p.ID); q.Bootstrap != "echo user\n" {
		t.Fatalf("a failing script was saved: %q", q.Bootstrap)
	}
	t.Setenv("FAKE_DOCKER_BUILD_FAIL", "")

	// a secret's value in the script is refused (the card would show it masked)
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "echo super-secret-value\n", "reason": "r"}); err == nil {
		t.Error("a script with a secret's value was proposed")
	}
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "echo \u202ehi\n", "reason": "r"}); err == nil {
		t.Error("a script with a bidi override was proposed")
	}

	// declining, and clearing needs clear=true
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "", "reason": "r"}); err == nil {
		t.Error("empty script proposed without clear")
	}
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "", "clear": true, "reason": "drop it"}); err != nil {
		t.Fatal(err)
	}
	items = bootstrapInbox(t, e)
	if err := e.AnswerInbox(items[0].ID, "deny"); err != nil {
		t.Fatal(err)
	}
	if q, _ := e.st.Project(p.ID); q.Bootstrap != "echo user\n" {
		t.Fatal("declined proposal saved")
	}
	waitMail(t, e, th.ID, "declined")
	if out, _ := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "echo user", "reason": "r"}); !strings.Contains(out, "nothing to change") {
		t.Errorf("same script: %s", out)
	}
}

func TestBootstrapSaveNotInAutomationRuns(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "bs"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", Automation: "au_1"}
	_ = e.st.CreateThread(th)
	for _, d := range e.toolsFor(th) {
		if d.Name == "project_bootstrap_save" {
			t.Fatal("offered to an automation's run")
		}
	}
	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "echo", "reason": "r"}); err == nil {
		t.Fatal("an automation's run proposed a script")
	}
	// nor an agent that run started
	sub := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: th.ID}
	_ = e.st.CreateThread(sub)
	for _, d := range e.toolsFor(sub) {
		if d.Name == "project_bootstrap_save" {
			t.Fatal("offered to an automation run's agent")
		}
	}
}

func TestLineDiff(t *testing.T) {
	a := "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n11\n12\n"
	b := "1\n2\nthree\n4\n5\n6\n7\n8\n9\n10\n11\n12\n13\n"
	got := lineDiff(a, b, 2)
	want := "@@ -1,5 +1,5 @@\n 1\n 2\n-3\n+three\n 4\n 5\n@@ -11,2 +11,3 @@\n 11\n 12\n+13\n"
	if got != want {
		t.Errorf("diff:\n%s\nwant:\n%s", got, want)
	}
	if got := lineDiff("", "a\nb\n", 3); got != "@@ -0,0 +1,2 @@\n+a\n+b\n" {
		t.Errorf("from empty: %q", got)
	}
	if got := lineDiff("a\nb\nc\n", "a\nc\n", 3); got != "@@ -1,3 +1,2 @@\n a\n-b\n c\n" {
		t.Errorf("deletion: %q", got)
	}
	// changes closer than twice the context share one hunk
	if got := lineDiff("1\n2\n3\n4\n5\n6\n", "x\n2\n3\n4\n5\ny\n", 2); got != "@@ -1,6 +1,6 @@\n-1\n+x\n 2\n 3\n 4\n 5\n-6\n+y\n" {
		t.Errorf("merged hunk: %q", got)
	}
	if got := lineDiff("a\n", "a\n", 3); got != "" {
		t.Errorf("same: %q", got)
	}
}

// An agent waiting for its approved build hears the outcome, whatever it is, as mail that
// starts a turn (tellOutcome); its coordinator hears a success as a note (the agent's report
// starts its turn) and a failure as mail that starts one.
func TestBootstrapOutcomeStartsTheAgentsTurn(t *testing.T) {
	installFakeDocker(t)
	e := newTestEngine(t)
	p := &store.Project{Name: "bs", Bootstrap: "echo a\n"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(lead); err != nil {
		t.Fatal(err)
	}
	agent := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: lead.ID}
	if err := e.st.CreateThread(agent); err != nil {
		t.Fatal(err)
	}
	// outcome proposes script, approves it and returns the agent's mail and the lead's summary
	// once both are there (the agent's is put first)
	outcome := func(script string) (agentMail, leadMail []store.Mail) {
		t.Helper()
		if _, err := tool(t, e, agent, "project_bootstrap_save", map[string]any{"script": script, "reason": "r"}); err != nil {
			t.Fatal(err)
		}
		items := bootstrapInbox(t, e)
		if len(items) != 1 {
			t.Fatalf("waiting proposals: %d", len(items))
		}
		if err := e.AnswerInbox(items[0].ID, "approve"); err != nil {
			t.Fatal(err)
		}
		summary := "[Agent " + agent.ID + ": its bootstrap"
		deadline := time.Now().Add(20 * time.Second)
		for len(leadMail) == 0 {
			if time.Now().After(deadline) {
				t.Fatal("the coordinator got no summary")
			}
			time.Sleep(50 * time.Millisecond)
			all, _ := e.st.TakeMail(lead.ID, 20, false)
			for _, m := range all { // (the wake's own notices aside: this agent has no model)
				if strings.HasPrefix(m.Body, summary) {
					leadMail = append(leadMail, m)
				}
			}
		}
		agentMail, _ = e.st.TakeMail(agent.ID, 20, false)
		return agentMail, leadMail
	}
	kinds := func(ms []store.Mail) (out []string) {
		for _, m := range ms {
			out = append(out, m.Kind+": "+m.Body)
		}
		return out
	}

	am, lm := outcome("echo b\n")
	if len(am) != 1 || am[0].Kind != "system" || !strings.Contains(am[0].Body, "the image is ready") {
		t.Errorf("agent after a build: %q", kinds(am))
	}
	if len(lm) != 1 || lm[0].Kind != store.NoteMail || !strings.Contains(lm[0].Body, "image built") {
		t.Errorf("coordinator after a build: %q", kinds(lm))
	}

	t.Setenv("FAKE_DOCKER_BUILD_FAIL", "#7 0.1 E: Unable to locate package nope")
	am, lm = outcome("apt-get install -y nope\n")
	if len(am) != 1 || am[0].Kind != "system" || !strings.Contains(am[0].Body, "didn't build") {
		t.Errorf("agent after a failed build: %q", kinds(am))
	}
	if len(lm) != 1 || lm[0].Kind != "system" || !strings.Contains(lm[0].Body, "didn't build") {
		t.Errorf("coordinator after a failed build: %q", kinds(lm))
	}
}

// Every terminal outcome of a bootstrap approval is recorded on the item (inbox.outcome), so a
// restart can tell an answer the server stopped before carrying out.
func TestBootstrapApprovalOutcomeRecorded(t *testing.T) {
	e := newTestEngine(t)
	drainLocal(t, e)
	p := &store.Project{Name: "bs", Bootstrap: "true\n"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	m, _, _ := e.st.CreateMachine("box", nil, 4) // offline
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", MachineID: m.ID}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}

	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "apt-get install -y jq\n", "reason": "jq"}); err != nil {
		t.Fatal(err)
	}
	it := bootstrapInbox(t, e)[0]
	if err := e.AnswerInbox(it.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	waitMail(t, e, th.ID, "no machine is online")
	if got, _ := e.st.InboxItem(it.ID); got.Outcome != "saved_unbuilt" {
		t.Errorf("outcome after a saved-unbuilt approval: %q", got.Outcome)
	}

	if _, err := tool(t, e, th, "project_bootstrap_save", map[string]any{"script": "echo b\n", "reason": "r"}); err != nil {
		t.Fatal(err)
	}
	it = bootstrapInbox(t, e)[0]
	if err := e.AnswerInbox(it.ID, "deny"); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.st.InboxItem(it.ID); got.Outcome != "declined" {
		t.Errorf("outcome after a decline: %q", got.Outcome)
	}
}

// A bootstrap approval the user answered but the server stopped before carrying out (no outcome
// recorded) is settled at the next start: approved-but-not-built as interrupted, declined as
// declined, and one whose save did land as saved — the agent hears the outcome, the card doesn't
// hang on "Approved · building". A save that landed but whose image is not built (its newest
// build failed) is not told the image is ready.
func TestReconcileBootstrapApprovals(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "bs", Bootstrap: "true\n"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	p.BuildStatus = "ready" // what a landed save leaves the project as
	if err := e.st.SetProjectBuild(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	seed := func(answer, script string) string {
		body, _ := json.Marshal(map[string]string{"action": "bootstrap_save", "script": script, "base": "true\n", "reason": "r"})
		it := &store.InboxItem{ProjectID: p.ID, ThreadID: th.ID, Kind: "approval", Body: string(body)}
		if err := e.st.PutInbox(it); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.AnswerInbox(it.ID, answer); err != nil { // answered, no outcome: the stop came between
			t.Fatal(err)
		}
		return it.ID
	}
	interruptedID := seed("approve", "echo interrupted\n") // the project doesn't have it: the build never finished
	declinedID := seed("deny", "echo declined\n")
	savedID := seed("approve", "true\n") // the project already has it: the save landed before the stop

	// a second project: the proposed script is saved, but the project's newest build of it
	// failed — the chat must not be told the image is ready
	p2 := &store.Project{Name: "bs2", Bootstrap: "echo b\n"}
	if err := e.st.CreateProject(p2); err != nil {
		t.Fatal(err)
	}
	p2.BuildStatus = "failed"
	if err := e.st.SetProjectBuild(p2); err != nil {
		t.Fatal(err)
	}
	th2 := &store.Thread{ProjectID: p2.ID, Kind: "chat"}
	if err := e.st.CreateThread(th2); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"action": "bootstrap_save", "script": "echo b\n", "base": "true\n", "reason": "r"})
	it2 := &store.InboxItem{ProjectID: p2.ID, ThreadID: th2.ID, Kind: "approval", Body: string(body)}
	if err := e.st.PutInbox(it2); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.AnswerInbox(it2.ID, "approve"); err != nil {
		t.Fatal(err)
	}

	e.reconcileBootstrapApprovals()

	if got, _ := e.st.InboxItem(interruptedID); got.Outcome != "interrupted" {
		t.Errorf("approved, not built: %q", got.Outcome)
	}
	if got, _ := e.st.InboxItem(declinedID); got.Outcome != "declined" {
		t.Errorf("declined: %q", got.Outcome)
	}
	if got, _ := e.st.InboxItem(savedID); got.Outcome != "saved" {
		t.Errorf("save landed: %q", got.Outcome)
	}
	if got, _ := e.st.InboxItem(it2.ID); got.Outcome != "saved_unbuilt" {
		t.Errorf("saved, image not built: %q", got.Outcome)
	}
	// reconcile is synchronous: it told the chats all of it at once
	ms, _ := e.st.TakeMail(th.ID, 20, false)
	var bodies []string
	for _, m := range ms {
		bodies = append(bodies, m.Body)
	}
	joined := strings.Join(bodies, "\n")
	for _, want := range []string{"server stopped before the image was built", "declined", "Saved the bootstrap script"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the agent was not told %q; got %q", want, bodies)
		}
	}
	ms2, _ := e.st.TakeMail(th2.ID, 20, false)
	joined2 := ""
	for _, m := range ms2 {
		joined2 += m.Body
	}
	if strings.Contains(joined2, "the image is ready") {
		t.Errorf("a failed build was told the image is ready: %q", joined2)
	}
	if !strings.Contains(joined2, "not built") {
		t.Errorf("the agent was not told the image is not built: %q", joined2)
	}
}

// An approval whose chat is gone (a delete racing the answer) is recorded, not silently dropped:
// the answer is committed even though there is no chat to run it for. (The dedicated resolvers
// never needed the chat's record; only the generic git actions do.)
func TestAnswerApprovalGoneThread(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "bs"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	it := &store.InboxItem{ProjectID: p.ID, ThreadID: "t_gone", Kind: "approval",
		Body: `{"action":"push","repo":"origin","key":"k"}`}
	if err := e.st.PutInbox(it); err != nil {
		t.Fatal(err)
	}
	if err := e.AnswerInbox(it.ID, "deny"); err != nil {
		t.Errorf("answering a gone chat's approval was dropped: %v", err)
	}
	if got, _ := e.st.InboxItem(it.ID); got.Answer != "deny" {
		t.Errorf("the answer was not recorded: %q", got.Answer)
	}
}
