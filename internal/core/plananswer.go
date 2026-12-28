package core

import (
	"errors"
	"fmt"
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
	// sent: from here the pick is only marked. An agent's update in between gets the mark when it
	// still asks the same
	for range 3 {
		up, err := e.st.UpdateArtifactPage(ar.ID, ar.Version, planAnswered(ar.Content, d, q, a), "user", "", 0)
		if err == nil {
			e.Emit(up.ProjectID, up.ThreadID, "artifact", map[string]any{"id": up.ID, "title": up.Title, "kind": up.Kind, "version": up.Version, "action": "updated", "by": "user"}, false)
			return up, nil
		}
		if !errors.Is(err, store.ErrConflict) {
			return nil, err
		}
		if ar, err = e.st.Artifact(id, 0); err != nil {
			return nil, err
		}
		d, _, unreadable = parsePlan(ar.Content)
		if q, a = d.sameAsk(ask, a); unreadable || q < 0 {
			break
		}
	}
	return ar, nil
}

// sameAsk finds an open question and one of its answers again in another version of the plan.
func (d *planDoc) sameAsk(ask planAsk, a int) (int, int) {
	for i, x := range d.Asks {
		if x.Q != ask.Q || x.Answer >= 0 {
			continue
		}
		for j, o := range x.Opts {
			if o.Label == ask.Opts[a].Label {
				return i, j
			}
		}
	}
	return -1, -1
}
