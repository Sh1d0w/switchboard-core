package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// adviseAsync: the agent's advise call, its answer on the channel; and the guest it started.
func adviseAsync(t *testing.T, e *Engine, agent *store.Thread) (<-chan [2]string, *store.Thread) {
	t.Helper()
	done := make(chan [2]string, 1)
	go func() {
		out, err := e.callTool(context.Background(), &threadRT{id: agent.ID, ch: make(chan struct{})}, agent, "advise",
			json.RawMessage(`{"situation":"stuck","question":"Why does cache.go:40 race?"}`))
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		done <- [2]string{out, msg}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		kids, _ := e.st.Children(agent.ID)
		for i := range kids {
			if isConsult(&kids[i]) && kids[i].Consult != consultEnded && e.consultRec(kids[i].ID).Initiator == advisorInitiator {
				return done, &kids[i]
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no advisor's guest started")
	return nil, nil
}

// The advice runs as a read-only guest on the advisor's model in the agent's container: its
// brief is its task, it keeps only the tools that read, edits and commands are denied, and its
// report is the advise call's answer — not mail, no consult card, nothing to acknowledge.
func TestAdvisorGuest(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	e.consultSeams = &consultSeams{start: func(string) {}, config: (&configLog{}).add} // (no real start: with no container it fails, and could end the guest before its report)
	consultEndWait.setFor(t, 100*time.Millisecond)
	setAdvisor(t, e, agent.ProjectID, opus)
	done, g := adviseAsync(t, e, agent)
	if g.ModelID != opus || g.Kind != "sub" || g.Role != "consult" || g.ParentID != agent.ID {
		t.Errorf("guest: %+v", g)
	}
	rec := e.consultRec(g.ID)
	if !strings.Contains(rec.Task, "advisor") || !strings.Contains(rec.Task, "Why does cache.go:40 race?") || !strings.Contains(rec.Task, "read-only") {
		t.Errorf("its task: %q", clip(rec.Task, 400))
	}
	tools := consultToolNames(e, g)
	for n := range tools {
		if !advisorGuestTools[n] {
			t.Errorf("the advisor's guest has %s", n)
		}
	}
	if !tools["report"] || !tools["memory_read"] {
		t.Errorf("the advisor's guest lacks its tools: %v", tools)
	}
	p, _ := e.st.Project(g.ProjectID)
	files, err := e.agentFiles(p, g)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Permission map[string]string `json:"permission"`
	}
	_ = json.Unmarshal([]byte(files["opencode.json"]), &cfg)
	if cfg.Permission["edit"] != "deny" || cfg.Permission["shell"] != "deny" || cfg.Permission["webfetch"] != "deny" {
		t.Errorf("its permissions: %v", cfg.Permission)
	}
	if strings.Contains(e.advisorSection(g), "## The advisor") {
		t.Error("the advisor's guest is told to consult the advisor")
	}

	cur, _ := e.st.Thread(g.ID)
	out, err := e.callTool(context.Background(), nil, cur, "report", json.RawMessage(`{"result":"The lock is taken after the read: move it up."}`))
	if err != nil || !strings.Contains(out, "end your turn") {
		t.Fatalf("its report: %q %v", out, err)
	}
	var res [2]string
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		c, _ := e.st.Thread(g.ID)
		t.Fatalf("advise didn't return: %s %+v", c.Consult, e.consultRec(g.ID))
	}
	if res[1] != "" || !strings.Contains(res[0], "move it up") || !strings.Contains(res[0], "<advisor-advice") {
		t.Fatalf("advise: %q %q", res[0], res[1])
	}
	waitConsult(t, e, g.ID, consultEnded) // (in the background: its end waits on its runner)
	for i := 0; i < 250 && e.consultRec(g.ID).Outcome == ""; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if o := e.consultRec(g.ID).Outcome; o != outcomeFinished {
		t.Errorf("the guest's outcome: %q", o)
	}
	ag, _ := e.st.Thread(agent.ID)
	if us := e.unackedConsults(ag, false); len(us) != 0 {
		t.Errorf("an advice waits for an acknowledgement: %v", us)
	}
	ms, _ := e.st.TakeMail(agent.ID, 10, false)
	for _, m := range ms {
		if strings.Contains(m.Body, g.ID) {
			t.Errorf("the agent got mail about its advisor: %s", m.Body)
		}
	}
	evs, _ := e.st.Events("", agent.ID, 0, 1000)
	for _, ev := range evs {
		if ev.Type == "consult" {
			t.Errorf("a consult card for the advisor: %s", ev.Payload)
		}
	}
}

// A guest that answers in words rather than the report: its last words are the advice. One
// whose turn fails: the call says so.
func TestAdvisorGuestTurnEnds(t *testing.T) {
	e, opus, _, agent := consultSetup(t)
	e.consultSeams = &consultSeams{start: func(string) {}, config: (&configLog{}).add} // (no real start: with no container it fails, and could end the guest before its report)
	consultEndWait.setFor(t, 100*time.Millisecond)
	setAdvisor(t, e, agent.ProjectID, opus)
	done, g := adviseAsync(t, e, agent)
	waitConsult(t, e, g.ID, consultWorking)
	e.Emit(g.ProjectID, g.ID, "assistant_text", map[string]any{"text": "Check the lock order in cache.go."}, false)
	cur, _ := e.st.Thread(g.ID)
	e.consultTurnEnded(cur, "end_turn")
	if res := <-done; res[1] != "" || !strings.Contains(res[0], "Check the lock order") {
		t.Errorf("advise: %q %q", res[0], res[1])
	}

	done, g = adviseAsync(t, e, agent)
	waitConsult(t, e, g.ID, consultWorking)
	cur, _ = e.st.Thread(g.ID)
	e.consultTurnEnded(cur, "error")
	if res := <-done; res[1] == "" || !strings.Contains(res[1], "error") {
		t.Errorf("a failed guest: %q %q", res[0], res[1])
	}
}

func waitConsult(t *testing.T, e *Engine, id, state string) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if c, err := e.st.Thread(id); err == nil && c.Consult == state {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("consult %s never got %s", id, state)
}

// whileTurn's context ends when the user stops the chat, and when a new turn begins.
func TestWhileTurnEnds(t *testing.T) {
	rt := &threadRT{ch: make(chan struct{})}
	ctx, cancel := rt.whileTurn(context.Background(), 0)
	defer cancel()
	select {
	case <-ctx.Done():
		t.Fatal("ended before anything happened")
	case <-time.After(50 * time.Millisecond):
	}
	rt.push(Command{Type: "cancel"})
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("a stop didn't end it")
	}

	ctx, cancel = rt.whileTurn(context.Background(), 0)
	defer cancel()
	rt.mu.Lock()
	rt.loop.turn++
	rt.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("a new turn didn't end it")
	}
}
