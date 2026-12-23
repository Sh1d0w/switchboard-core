package core

// The advisor's guest: switchboard_advise (and the loop guard on the agent's behalf) asks the
// advisor's model as a consult agent in the asking chat's container (consult.go), so every
// model that runs agents advises — a Claude subscription's through Claude Code, its token only
// ever in the gateway — and it reads the workspace for itself. Read-only: OpenCode's edit and
// shell are denied (chatPermissions), and of Switchboard's tools it keeps the ones that read
// (advisorGuestTools). It answers with switchboard_report (or its last words when its turn
// ends without one); its advice goes back as the tool's result, never as mail, so nothing waits
// for an acknowledgement and no consult card shows in the asker's chat (the advice card does).

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const advisorInitiator = "advisor" // consultRecord.Initiator of an advisor's guest

// advisorPoll: how often the asker's call looks for the advice.
var advisorPoll = newTunable(500 * time.Millisecond)

// advisorGuestTools: Switchboard's tools an advisor's guest keeps (toolsFor): what reads, and
// report, its answer.
var advisorGuestTools = setOf("report", "memory_read", "memory_search", "memory_list", "artifact_read", "artifact_list",
	"artifact_search", "skill", "web_search")

// errNoGuest: the guest can't start in this chat (what consultChecks refuses); an API model is
// then asked directly.
var errNoGuest = errors.New("no advisor's guest here")

// guestCanAdvise: m advises t as a guest: it runs agents, and t may host a consult.
func (e *Engine) guestCanAdvise(t *store.Thread, m *store.Model) bool {
	if !CanRunAgents(*m) {
		return false
	}
	_, err := e.consultChecks(t)
	return err == nil
}

// advisorGuest: t is an advisor's guest. A record that can't be read counts as one (fail
// closed: it keeps only the read-only tools).
func (e *Engine) advisorGuest(t *store.Thread) bool {
	if !isConsult(t) {
		return false
	}
	rec, err := e.consultRecErr(t.ID)
	return err != nil || rec.Initiator == advisorInitiator
}

// adviseByGuest starts the advisor's guest for t with the brief, waits for its advice (until
// ctx ends) and ends it.
func (e *Engine) adviseByGuest(ctx context.Context, t *store.Thread, m *store.Model, question, brief string) (string, error) {
	if e.adviseSeam != nil {
		return e.adviseSeam(ctx, t, m, advisorSystem+advisorReads, brief)
	}
	host, err := e.consultChecks(t)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errNoGuest, err)
	}
	if err := e.claudeForConsult(host, m.ID); err != nil {
		return "", fmt.Errorf("%w: %v", errNoGuest, err)
	}
	c := &store.Thread{ID: store.NewID("t"), ProjectID: t.ProjectID, ParentID: t.ID, Kind: "sub", Role: "consult", Title: "Advisor: " + stateLine(question, 70),
		ModelID: m.ID, Effort: e.stageEffort(t.ProjectID, "advisor", m), Repos: t.Repos, Status: "starting", Consult: consultHandover, MachineID: host.MachineID}
	// its record first: a chat that exists is never without it (advisorGuest, restoreConsults)
	e.updateConsult(c.ID, func(r *consultRecord) {
		r.Asker, r.Task, r.Asked, r.Initiator = t.ID, advisorSystem+advisorReads+"\n\n"+brief, time.Now().UnixMilli(), advisorInitiator
	})
	if err := e.st.CreateThread(c); err != nil {
		return "", err
	}
	e.Emit(c.ProjectID, c.ID, "thread", c, false)
	if !e.launchConsult(c.ID, "", "") {
		e.endConsult(c.ID, outcomeFailed, "its start didn't go through")
		return "", errors.New("its guest couldn't start (the store failed)")
	}
	for {
		select {
		case <-ctx.Done():
			why := "it took too long"
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				why = "the chat that asked it stopped waiting"
			}
			e.goBG(func() { e.endConsult(c.ID, outcomeCancelled, why) })
			return "", fmt.Errorf("no advice: %s", why)
		case <-time.After(advisorPoll.get()):
		}
		rec := e.consultRec(c.ID)
		if rec.Advice != "" { // (its end waits on its runner: the agent doesn't)
			e.goBG(func() { e.endConsult(c.ID, outcomeFinished, "") })
			return rec.Advice, nil
		}
		if cur, err := e.st.Thread(c.ID); err != nil || cur.Consult == consultEnded {
			return "", fmt.Errorf("its guest stopped: %s", cmp.Or(rec.Why, "it ended without advice"))
		}
	}
}

// advisorAnswered: the guest's report, its advice (the report tool, for an advisor's guest).
func (e *Engine) advisorAnswered(t *store.Thread, advice string) (string, error) {
	advice = strings.TrimSpace(advice)
	if advice == "" {
		return "", errors.New("result is required: your advice to the agent")
	}
	e.updateConsult(t.ID, func(r *consultRecord) { r.Advice = advice })
	e.reportStatus(t, "done")
	return "Your advice was handed to the agent. You're done: end your turn now, without another message.", nil
}

// advisorTurnEnded: the guest's turn ended without a report: its last words are its advice
// (models answer in text as often as with the tool); none, it failed.
func (e *Engine) advisorTurnEnded(c *store.Thread, stopReason string) {
	rec := e.consultRec(c.ID)
	if rec.Advice != "" {
		e.goBG(func() { e.endConsult(c.ID, outcomeFinished, "") })
		return
	}
	if stopReason == "end_turn" {
		if evs, err := e.st.RecentEvents(c.ID, []string{"assistant_text"}, 1); err == nil && len(evs) == 1 {
			var p struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(evs[0].Payload, &p) == nil && strings.TrimSpace(p.Text) != "" {
				e.updateConsult(c.ID, func(r *consultRecord) { r.Advice = strings.TrimSpace(p.Text) })
				e.goBG(func() { e.endConsult(c.ID, outcomeFinished, "") })
				return
			}
		}
	}
	why := "its turn ended without advice"
	if stopReason == "error" || stopReason == "refusal" {
		why = "its turn ended in an error (the model or the runner failed): see its chat"
	}
	e.updateConsult(c.ID, func(r *consultRecord) { r.Why = why }) // (before its end: the call reads it as soon as the chat has ended)
	e.goBG(func() { e.endConsult(c.ID, outcomeFailed, why) })
}
