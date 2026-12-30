package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// What the user says in a helper's chat goes to the chat that runs that helper's work: its
// top-level ancestor (the user's own chat, or the project's main chat), never to the main
// chat for a helper of another chat.
func TestRelayGoesToTheHelpersOwnChat(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	mk := func(parent, kind string) *store.Thread {
		th := &store.Thread{ProjectID: p.ID, ParentID: parent, Kind: kind}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		return th
	}
	main := mk("", "orchestrator")
	mine := mk("", "chat")
	ofMine := mk(mine.ID, "sub")
	ofThat := mk(ofMine.ID, "sub")
	ofMain := mk(main.ID, "sub")
	got := map[string]int{} // what each chat has received so far
	pending := func(th *store.Thread) int {
		ms, _ := e.st.TakeMail(th.ID, 50, false)
		got[th.ID] += len(ms)
		return got[th.ID]
	}
	e.relayMail(ofMine, "relay", "use the blue one")
	if pending(mine) != 1 || pending(main) != 0 {
		t.Errorf("a helper of the user's chat: mail in that chat %d, in the main chat %d", pending(mine), pending(main))
	}
	e.relayMail(ofThat, "relay", "and the small one")
	if pending(mine) != 2 || pending(main) != 0 || pending(ofMine) != 0 {
		t.Errorf("a helper's helper: %d %d %d", pending(mine), pending(main), pending(ofMine))
	}
	e.relayMail(ofMain, "relay", "ship it")
	if pending(main) != 1 {
		t.Errorf("a helper of the main chat: %d", pending(main))
	}
	// a helper whose chain is broken goes nowhere
	lost := mk("t_gone", "sub")
	e.relayMail(lost, "relay", "x")
	if pending(main) != 1 || pending(mine) != 2 {
		t.Error("a helper without a parent relayed")
	}
	orphan := mk("", "sub") // (nor does one under a helper without a parent)
	e.relayMail(mk(orphan.ID, "sub"), "relay", "x")
	if pending(orphan) != 0 {
		t.Error("relayed to a helper without a parent")
	}
	// ...and, like one with no parent at all, never starts helpers (whatever the depth limit)
	e.cfg.MaxDepth = 5
	for _, h := range []*store.Thread{lost, orphan} {
		for _, d := range e.toolsFor(h) {
			if d.Name == "spawn_agent" {
				t.Errorf("a helper without its parent (%q) may start helpers", h.ParentID)
			}
		}
		if _, err := e.spawn(h, "x", "y", "", store.Grant{}); err == nil {
			t.Errorf("a helper without its parent (%q) started one", h.ParentID)
		}
	}
}

// The user's words in a helper's chat wait for the coordinator's next turn: they don't wake
// it, start a turn, or count as work waiting (the helper messages it when it needs it), and
// the helper's chat gets no line about it. They go with the next turn, framed as information.
func TestRelayWaitsForTheCoordinatorsNextTurn(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	main := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Status: "stopped"}
	if err := e.st.CreateThread(main); err != nil {
		t.Fatal(err)
	}
	helper := &store.Thread{ProjectID: p.ID, ParentID: main.ID, Kind: "sub"}
	if err := e.st.CreateThread(helper); err != nil {
		t.Fatal(err)
	}
	e.relayToCoordinator(helper, "merge it and ask for the tests to be fixed", 0)
	e.relaySummary(helper, "[Switchboard] The user sent 1 review comment to your agent x")
	if n, _ := e.st.StartingMail(main.ID); n != 0 {
		t.Errorf("a relay starts a turn: %d", n)
	}
	if n, _ := e.st.PendingMail(main.ID); n != 0 {
		t.Errorf("a relay counts as work waiting: %d", n)
	}
	if counts, _ := e.st.PendingMailCounts(); counts[main.ID] != 0 {
		t.Errorf("a relay counts as work waiting in the list: %v", counts)
	}
	if th, _ := e.st.Thread(main.ID); th.Status != "stopped" {
		t.Errorf("the coordinator was woken: %s", th.Status)
	}
	if evs, _ := e.st.RecentEvents(helper.ID, []string{"relayed"}, 5); len(evs) != 0 {
		t.Errorf("the helper's chat shows the relay: %d events", len(evs))
	}
	// the helper's own message to its coordinator is what starts its turn, with the relay
	_ = e.st.PutMail(&store.Mail{ThreadID: main.ID, FromThread: helper.ID, Kind: "agent", Body: "the user wants the tests fixed"})
	if n, _ := e.st.StartingMail(main.ID); n != 1 {
		t.Fatalf("starting mail: %d", n)
	}
	mails, _ := e.st.TakeMail(main.ID, 20, true)
	out := e.formatMail(mails, nil)
	for _, want := range []string{"merge it and ask for the tests", "for your information", "1 review comment", "the user wants the tests fixed"} {
		if !strings.Contains(out, want) {
			t.Errorf("the turn's messages miss %q: %q", want, out)
		}
	}
}

// A backlog of relays and notes never crowds out the message a turn is for: a take holds the
// messages that start a turn first, then fills up with the rest, in the order they came.
func TestRelayBacklogLeavesRoomForTheRequest(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	main := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(main); err != nil {
		t.Fatal(err)
	}
	helper := &store.Thread{ProjectID: p.ID, ParentID: main.ID, Kind: "sub"}
	if err := e.st.CreateThread(helper); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ { // (notes: relays are capped at maxWaitingRelays, notes aren't)
		_ = e.st.PutMail(&store.Mail{ThreadID: main.ID, FromThread: helper.ID, Kind: store.NoteMail, Body: "note " + strings.Repeat("x", i)})
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: main.ID, FromThread: helper.ID, Kind: "agent", Body: "the user wants the tests fixed"})
	mails, _ := e.st.TakeMail(main.ID, 20, true)
	if len(mails) != 20 || mails[len(mails)-1].Kind != "agent" {
		t.Fatalf("the request isn't in the take: %d mails, last %q", len(mails), mails[len(mails)-1].Kind)
	}
	for i := 1; i < len(mails); i++ {
		if mails[i].ID < mails[i-1].ID {
			t.Fatal("a take isn't in the order the messages came")
		}
	}
	// a long message reaches the coordinator cut (the agent has all of it)
	e.relayToCoordinator(helper, strings.Repeat("y", maxRelay*2), 0)
	rest, _ := e.st.InterjectMail(main.ID, 50)
	if last := rest[len(rest)-1].Body; len(last) > maxRelay+100 || !strings.Contains(last, "the agent has all of it") {
		t.Errorf("a long relay isn't cut: %d bytes", len(last))
	}
}

// Relays alone don't end a wait for messages; a note does (it can tell a waiting chat to stop
// waiting for an answer).
func TestRelaysDontEndAWaitButNotesDo(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	main := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(main); err != nil {
		t.Fatal(err)
	}
	helper := &store.Thread{ProjectID: p.ID, ParentID: main.ID, Kind: "sub"}
	if err := e.st.CreateThread(helper); err != nil {
		t.Fatal(err)
	}
	e.relayToCoordinator(helper, "use the blue one", 0)
	if n, _ := e.st.WaitEndingMail(main.ID); n != 0 {
		t.Errorf("a relay ends a wait: %d", n)
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: main.ID, FromThread: helper.ID, Kind: store.NoteMail, Body: "don't wait for its answer"})
	if n, _ := e.st.WaitEndingMail(main.ID); n != 1 {
		t.Errorf("a note doesn't end a wait: %d", n)
	}
}

// The user's own message to the coordinator, taken in one turn with words relayed from a
// helper's chat, is marked as theirs: bare after the relay, a small model read "can you create
// skills?" as one more line said to the helper, forwarded it there and answered the user about
// the helper's progress instead. An old relay says how old it is.
func TestOwnWordsMarkedAmongRelays(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "p"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	main := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(main); err != nil {
		t.Fatal(err)
	}
	helper := &store.Thread{ProjectID: p.ID, ParentID: main.ID, Kind: "sub", Role: "frontend"}
	if err := e.st.CreateThread(helper); err != nil {
		t.Fatal(err)
	}
	e.relayMail(helper, store.RelayMail, "how is it going is it stuck?")
	_ = e.st.PutMail(&store.Mail{ThreadID: main.ID, FromThread: "user", Kind: "user", Body: "can you create skills?"})
	mails, err := e.st.TakeMail(main.ID, 20, true)
	if err != nil || len(mails) != 2 {
		t.Fatalf("mail: %v %v", mails, err)
	}
	if mails[0].Kind != store.RelayMail || mails[1].Kind != "user" {
		t.Fatalf("order: %s, %s", mails[0].Kind, mails[1].Kind)
	}
	mails[0].Created -= (34 * time.Minute).Milliseconds() // it waited that long for the coordinator's next turn
	out := e.formatMail(markOwnWords(mails), nil)
	relay, own, ok := strings.Cut(out, "\n\n---\n\n")
	if !ok {
		t.Fatalf("one part: %q", out)
	}
	if !strings.Contains(relay, "how is it going is it stuck?") || !strings.Contains(relay, "34m ago, to that agent, not to you") {
		t.Errorf("relay: %q", relay)
	}
	if own != ownWordsMark+"can you create skills?" {
		t.Errorf("the user's own message: %q", own)
	}
	// alone, or with other messages of the user's own, a message goes as it is
	only := []store.Mail{{Kind: "user", Body: "hi"}, {Kind: "user", Body: "and this"}}
	if got := markOwnWords(only); got[0].Body != "hi" || got[1].Body != "and this" {
		t.Errorf("own messages alone were marked: %+v", got)
	}
	// marking never changes the messages it was handed (the runner confirms those by id)
	if mails[1].Body != "can you create skills?" {
		t.Errorf("the taken mail changed: %q", mails[1].Body)
	}
	// a fresh relay carries no age
	if got := relayAge(time.Now().UnixMilli()); got != "" {
		t.Errorf("fresh relay age: %q", got)
	}
}

// The user asks a model in an agent's chat (@model), and the coordinator's next turn starts for
// something else: the copy of those words names the consult that has them, and so does the state
// note. With neither, a coordinator started a second agent for work already under way.
func TestRelayedConsultIsNamedInTheNextTurn(t *testing.T) {
	e, opus, lead, agent := consultSetup(t)
	e.consultSeams = &consultSeams{start: func(string) {}} // (no container here: a real start would fail and end the consult mid-test)
	_ = e.st.SetThreadStatus(lead.ID, "stopped")
	ask := "look into the flaky test with @Claude Opus 5.5 " + strings.Repeat("y", maxRelay) // (longer than a copy may be: the line survives the cut)
	if err := e.PostUserMessageWith(agent.ID, ask, store.Grant{}, nil, []Mention{{ModelID: opus, Text: "@Claude Opus 5.5"}}); err != nil {
		t.Fatal(err)
	}
	c := e.openConsultsOf(agent.ID)
	if len(c) != 1 {
		t.Fatalf("consults: %+v", c)
	}
	id := c[0].ID
	if _, err := e.callTool(context.Background(), nil, agent, "hand_over", json.RawMessage(`{"consult":"`+id+`","summary":"suspect cache.go:40"}`)); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.st.StartingMail(lead.ID); n != 0 {
		t.Errorf("the copy starts a turn: %d", n)
	}
	if th, _ := e.st.Thread(lead.ID); th.Status != "stopped" {
		t.Errorf("the coordinator was woken: %s", th.Status)
	}

	_ = e.st.PutMail(&store.Mail{ThreadID: lead.ID, FromThread: "user", Kind: "answer", Body: "PostgreSQL"})
	if n, _ := e.st.StartingMail(lead.ID); n != 1 {
		t.Fatalf("starting mail: %d", n)
	}
	mails, _ := e.st.TakeMail(lead.ID, 20, true)
	note, words, ok := strings.Cut(e.turnPrompt(lead, mails, e.formatMail(mails, nil)), "</switchboard-note>")
	if !ok || !strings.Contains(note, "its consult agent "+id+" [Claude Opus 5.5] is working on: look into the flaky test") {
		t.Errorf("the state note:\n%s", note)
	}
	if !strings.Contains(words, "the agent has all of it)\n\n[Switchboard] Consult agent "+id+" was asked to do this in that chat. Don't start an agent for it.") ||
		!strings.Contains(words, "PostgreSQL") {
		t.Errorf("the messages:\n%s", words)
	}

	tasks := 0
	ms, _ := e.st.TakeMail(id, 20, false)
	for _, m := range ms {
		if m.Kind == "task" {
			tasks++
		}
	}
	if tasks != 1 {
		t.Errorf("the consult got its task %d times", tasks)
	}
}
