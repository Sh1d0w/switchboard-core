package core

import (
	"encoding/json"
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
	got := optionLabels([]wfOption{{ID: "a", Label: "Go"}, {ID: "b", Label: "Go"}, {ID: "c", Label: "Stop"}})
	if strings.Join(got, "|") != "Go (a)|Go (b)|Stop" {
		t.Fatalf("labels: %v", got)
	}
}
