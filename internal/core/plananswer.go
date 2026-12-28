package core

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// AnswerPlan is the user's pick on a plan's page: option a of question q, on the version they
// saw. The pick goes to the chat as their own message, then into the plan's text (a line under
// the question), so every app shows it answered. A plan that changed since, or a question
// already answered, is store.ErrConflict: nothing is sent, and the app loads the page again.
func (e *Engine) AnswerPlan(id string, version, q, a int, threadID string) (*store.Artifact, error) {
	e.planAnswerMu.Lock()
	defer e.planAnswerMu.Unlock()
	ar, err := e.st.Artifact(id, 0)
	if err != nil {
		return nil, err
	}
	d, _, unreadable := parsePlan(ar.Content)
	if ar.Kind != "plan" || unreadable {
		return nil, fmt.Errorf("this artifact has no questions to answer")
	}
	if ar.Version != version {
		return nil, store.ErrConflict
	}
	if q < 0 || q >= len(d.Asks) || a < 0 || a >= len(d.Asks[q].Opts) {
		return nil, fmt.Errorf("this plan has no such answer")
	}
	ask := d.Asks[q]
	if ask.Answer >= 0 {
		return nil, store.ErrConflict
	}
	t, err := e.st.Thread(threadID)
	if err != nil || t.ProjectID != ar.ProjectID {
		return nil, fmt.Errorf("that chat isn't in the plan's project")
	}
	title := strings.NewReplacer("[", "(", "]", ")").Replace(ar.Title)
	text := fmt.Sprintf("Decision on [%s](artifact:%s) v%d: %s\n\n%s", title, ar.ID, version, ask.Q, ask.Opts[a].Label)
	if err := e.PostUserMessage(t.ID, text, store.Grant{}, nil); err != nil {
		return nil, err
	}
	return e.markAnswer(ar, ask.Q, ask.Opts[a].Label), nil
}

// markAnswer writes the pick into the plan. Its message is sent by now, so a failure here is no
// error: the plan stays as it is. An agent's update in between gets the mark when it still asks
// the same.
func (e *Engine) markAnswer(ar *store.Artifact, question, label string) *store.Artifact {
	for range 3 {
		d, _, unreadable := parsePlan(ar.Content)
		q, a := d.openAnswer(question, label)
		if unreadable || q < 0 {
			return ar
		}
		up, err := e.st.UpdateArtifactPage(ar.ID, ar.Version, planAnswered(ar.Content, d, q, a), "user", "", 0)
		if err == nil {
			e.Emit(up.ProjectID, up.ThreadID, "artifact", map[string]any{"id": up.ID, "title": up.Title, "kind": up.Kind, "version": up.Version, "action": "updated", "by": "user"}, false)
			return up
		}
		if !errors.Is(err, store.ErrConflict) {
			log.Printf("plan %s: marking the answer: %v", ar.ID, err)
			return ar
		}
		next, err := e.st.Artifact(ar.ID, 0)
		if err != nil {
			return ar
		}
		ar = next
	}
	return ar
}

// openAnswer finds an open question and one of its answers by their words.
func (d *planDoc) openAnswer(question, label string) (q, a int) {
	for i, x := range d.Asks {
		if x.Q == question && x.Answer < 0 {
			if j := slices.IndexFunc(x.Opts, func(o planOpt) bool { return o.Label == label }); j >= 0 {
				return i, j
			}
		}
	}
	return -1, -1
}
