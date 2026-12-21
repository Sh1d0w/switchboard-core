package core

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// card: the open inbox question that stands for run question qid.
func (h *wfHarness) card(host, qid string) *store.InboxItem {
	h.t.Helper()
	open, err := h.e.st.OpenQuestions(host)
	if err != nil {
		h.t.Fatal(err)
	}
	for i := range open {
		if runQuestion(&open[i]) == qid {
			return &open[i]
		}
	}
	h.t.Fatalf("no open inbox card for %s: %+v", qid, open)
	return nil
}

func TestWorkflowQuestionsInInbox(t *testing.T) {
	h := newWfHarness(t)
	r := h.start(featureDevPreset(h.model, h.model, h.model))
	h.ok(h.launched("planner", 1), "planned", map[string]string{"plan": "v1"})
	h.waitStatus(r.ID, "needs_you")
	gate := h.question(r.ID, "approval")
	c := h.card(r.HostThread, gate.ID)
	var ask Ask
	_ = json.Unmarshal(c.Ask, &ask)
	if c.Body != gate.Prompt || ask.Kind != "choice" || ask.AllowOther || len(ask.Options) != 2 || ask.Options[0].Label != "Approve" || ask.Options[1].Label != "Ask for changes" {
		t.Fatalf("the gate's card: %+v %+v", c, ask)
	}
	if evs, _ := h.e.st.RecentEvents(r.HostThread, []string{"question"}, 1); len(evs) != 1 || !strings.Contains(string(evs[0].Payload), c.ID) {
		t.Fatalf("no question event for the card: %+v", evs)
	}

	// no agent waits on it: the coordinator isn't reminded of it, can't close it, and the
	// host chat's end doesn't close it
	main, _ := h.e.MainThread(h.p.ID)
	if qs := h.e.openQuestionsFor(main.ID); len(qs) != 0 {
		t.Fatalf("the coordinator is reminded of a run's question: %+v", qs)
	}
	if _, err := h.e.closeQuestion(main, c.ID, ""); err == nil || !strings.Contains(err.Error(), "workflow run") {
		t.Fatalf("close_question on a run's card: %v", err)
	}
	h.e.closeOpenQuestions(r.HostThread)
	h.card(r.HostThread, gate.ID)

	if err := h.e.AnswerInbox(c.ID, "Maybe"); err == nil {
		t.Fatal("a label that isn't an option was taken")
	}
	if err := h.e.AnswerInbox(c.ID, "Approve"); err != nil {
		t.Fatal(err)
	}
	im := h.launched("implementer", 1)
	if q, _ := h.e.st.WorkflowQuestion(gate.ID); q.Answer != "approve" || q.AnsweredBy != "user" {
		t.Fatalf("the run question after the card's answer: %+v", q)
	}
	if it, _ := h.e.st.InboxItem(c.ID); it.Answered == 0 || it.Answer != "Approve" {
		t.Fatalf("the card after its answer: %+v", it)
	}
	if n, _ := h.e.st.PendingMail(r.HostThread); n != 0 {
		t.Fatalf("the answer went to the host chat as mail: %d", n)
	}
	if err := h.e.AnswerInbox(c.ID, "Ask for changes"); err == nil {
		t.Fatal("a card was answered twice")
	}

	// a refused pass, answered in the Control Room: its card closes with the label
	for range 3 {
		_, _ = h.report(im, "built", nil, wfChecks{passed: false, dirty: true})
	}
	h.waitStatus(r.ID, "needs_you")
	ny := h.question(r.ID, "implementer")
	nc := h.card(r.HostThread, ny.ID)
	h.answer(ny, "retry", "")
	if it, _ := h.e.st.InboxItem(nc.ID); it.Answered == 0 || it.Answer != "Run it again" {
		t.Fatalf("the card after a Control Room answer: %+v", it)
	}

	// a run stopped with a question open: its card closes, unanswered
	for range 3 {
		_, _ = h.report(h.launched("implementer", 2), "built", nil, wfChecks{passed: false, dirty: true})
	}
	h.waitStatus(r.ID, "needs_you")
	sc := h.card(r.HostThread, h.question(r.ID, "implementer").ID)
	if err := h.e.CancelWorkflowRun(r.ID, "user"); err != nil {
		t.Fatal(err)
	}
	if it, _ := h.e.st.InboxItem(sc.ID); it.Answered == 0 || it.Answer != "" {
		t.Fatalf("the card of a stopped run: %+v", it)
	}
}

func TestWorkflowLoopCapCard(t *testing.T) {
	h := newWfHarness(t)
	r, im := h.throughGate()
	cur := im
	for i := 1; i <= 4; i++ {
		h.ok(cur, "built", map[string]string{"changes": "theme.go"})
		h.ok(h.launched("tester", i), "changes", map[string]string{"tests": "fails"}, "still broken")
		if i < 4 {
			cur = h.launched("implementer", i+1)
		}
	}
	h.waitStatus(r.ID, "needs_you")
	q := h.question(r.ID, "tester")
	c := h.card(r.HostThread, q.ID)
	if c.Body != q.Prompt {
		t.Fatalf("the cap's card: %+v", c)
	}
	if err := h.e.AnswerInbox(c.ID, "One more pass"); err != nil {
		t.Fatal(err)
	}
	h.launched("implementer", 5)
	h.waitStatus(r.ID, "running")
}

func TestOptionLabelsShared(t *testing.T) {
	got := optionLabels([]wfOption{{ID: "a", Label: "Go"}, {ID: "b", Label: " Go "}, {ID: "c", Label: "Stop"}, {ID: "d", Label: "  "}})
	if strings.Join(got, "|") != "Go (a)|Go (b)|Stop|d" {
		t.Fatalf("labels: %v", got)
	}
}

func wfAg(h *wfHarness, id string, outs ...string) wfBlock {
	b := wfBlock{ID: id, Kind: blockAgent, Title: id, Model: h.model, Instructions: "do " + id, Workspace: "read-only"}
	for _, o := range outs {
		b.Outcomes = append(b.Outcomes, wfOutcome{ID: o})
	}
	return b
}

// A loop's cap asked on a done step: the run reaching its end another way closes its card.
func TestWorkflowLoopCapCardAtEnd(t *testing.T) {
	h := newWfHarness(t)
	g := wfGraph{Blocks: []wfBlock{{ID: "start", Kind: blockStart, Title: "Start"}, wfAg(h, "a", "ok"), wfAg(h, "b", "ok", "changes"), wfAg(h, "c", "ok"),
		{ID: "j", Kind: blockJoin, Title: "Join", Join: "any"}, {ID: "end", Kind: blockEnd, Title: "End", Actions: []string{"report"}}},
		Edges: []wfEdge{{ID: "e1", From: "start", Outcome: "start", To: "a"}, {ID: "e2", From: "start", Outcome: "start", To: "c"},
			{ID: "e3", From: "a", Outcome: "ok", To: "b"}, {ID: "e4", From: "b", Outcome: "changes", To: "a", Back: true, Max: 1},
			{ID: "e5", From: "b", Outcome: "ok", To: "j"}, {ID: "e6", From: "c", Outcome: "ok", To: "j"}, {ID: "e7", From: "j", Outcome: "done", To: "end"}}}
	raw, _ := json.Marshal(g)
	r := h.start(raw)
	c := h.launched("c", 1)
	h.ok(h.launched("a", 1), "ok", nil)
	h.ok(h.launched("b", 1), "changes", nil)
	h.ok(h.launched("a", 2), "ok", nil)
	h.ok(h.launched("b", 2), "changes", nil)
	h.waitStatus(r.ID, "needs_you")
	q := h.question(r.ID, "b")
	card := h.card(r.HostThread, q.ID)
	h.ok(c, "ok", nil)
	h.waitStatus(r.ID, "done")
	if it, _ := h.e.st.InboxItem(card.ID); it.Answered == 0 || it.Answer != "" {
		t.Fatalf("the cap's card after the run ended: %+v", it)
	}
	if wq, _ := h.e.st.WorkflowQuestion(q.ID); !wq.Outdated {
		t.Fatalf("the cap's question after the run ended: %+v", wq)
	}
}

// A gate a loop back outdates closes its card; labels are trimmed and shared ones told apart.
func TestWorkflowGateCardOutdated(t *testing.T) {
	h := newWfHarness(t)
	g := wfGraph{Blocks: []wfBlock{{ID: "start", Kind: blockStart, Title: "Start"}, wfAg(h, "a", "ok"), wfAg(h, "c", "ok", "changes"),
		{ID: "g", Kind: blockGate, Title: "Gate", Prompt: "Go?", Outcomes: []wfOutcome{{ID: "y", Label: "Go "}, {ID: "z", Label: "Go"}, {ID: "n", Label: "No"}}},
		{ID: "end", Kind: blockEnd, Title: "End", Actions: []string{"report"}}},
		Edges: []wfEdge{{ID: "e1", From: "start", Outcome: "start", To: "a"}, {ID: "e2", From: "a", Outcome: "ok", To: "g"}, {ID: "e3", From: "a", Outcome: "ok", To: "c"},
			{ID: "e4", From: "c", Outcome: "changes", To: "a", Back: true, Max: 3}, {ID: "e5", From: "c", Outcome: "ok", To: "end"},
			{ID: "e6", From: "g", Outcome: "y", To: "end"}, {ID: "e7", From: "g", Outcome: "z", To: "end"}, {ID: "e8", From: "g", Outcome: "n", To: "end"}}}
	raw, _ := json.Marshal(g)
	r := h.start(raw)
	h.ok(h.launched("a", 1), "ok", nil)
	q := h.question(r.ID, "g")
	card := h.card(r.HostThread, q.ID)
	var ask Ask
	_ = json.Unmarshal(card.Ask, &ask)
	if len(ask.Options) != 3 || ask.Options[0].Label != "Go (y)" || ask.Options[1].Label != "Go (z)" || ask.Options[2].Label != "No" {
		t.Fatalf("the gate's labels: %+v", ask.Options)
	}
	h.ok(h.launched("c", 1), "changes", nil)
	if it, _ := h.e.st.InboxItem(card.ID); it.Answered == 0 || it.Answer != "" {
		t.Fatalf("an outdated gate's card: %+v", it)
	}
	h.ok(h.launched("a", 2), "ok", nil)
	q = h.question(r.ID, "g")
	card = h.card(r.HostThread, q.ID)
	if err := h.e.AnswerInbox(card.ID, "Go (z)"); err != nil {
		t.Fatal(err)
	}
	if wq, _ := h.e.st.WorkflowQuestion(q.ID); wq.Answer != "z" {
		t.Fatalf("a shared label's answer: %+v", wq)
	}
}

// A card whose question was settled behind its back (no card update): answering it is a
// conflict, and the card closes.
func TestWorkflowCardConflictCloses(t *testing.T) {
	h := newWfHarness(t)
	r := h.start(featureDevPreset(h.model, h.model, h.model))
	h.ok(h.launched("planner", 1), "planned", map[string]string{"plan": "v1"})
	h.waitStatus(r.ID, "needs_you")
	gate := h.question(r.ID, "approval")
	c := h.card(r.HostThread, gate.ID)
	if ok, err := h.e.st.AnswerWorkflowQuestion(gate.ID, "approve", "", "user"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	var wc wfConflict
	if err := h.e.AnswerInbox(c.ID, "Approve"); !errors.As(err, &wc) {
		t.Fatalf("answering a settled question's card: %v", err)
	}
	if it, _ := h.e.st.InboxItem(c.ID); it.Answered == 0 {
		t.Fatalf("the card stays open after a conflict: %+v", it)
	}
}
