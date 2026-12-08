package api

import (
	"encoding/json"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The user answers an agent's question over the API, as the apps do. A plain Yes to a
// question about one pull request becomes that agent's permission for that one request;
// anything else becomes nothing.
func TestAnswerYesGrantsThePullRequestItAsksAbout(t *testing.T) {
	for _, c := range []struct {
		name   string
		ask    core.Ask
		answer string
		want   *store.AskedPR
	}{
		{"Yes", core.Ask{Kind: "confirm", AllowOther: true, PR: &store.AskedPR{Repo: "p", Number: 20, Action: "ready"}}, "Yes",
			&store.AskedPR{Repo: "p", Number: 20, Action: "ready"}},
		{"No", core.Ask{Kind: "confirm", AllowOther: true, PR: &store.AskedPR{Repo: "p", Number: 20, Action: "ready"}}, "No", nil},
		{"their own words", core.Ask{Kind: "confirm", AllowOther: true, PR: &store.AskedPR{Repo: "p", Number: 20, Action: "merge"}}, "yes go ahead", nil},
		{"no request named", core.Ask{Kind: "confirm", AllowOther: true}, "Yes", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, th := attachmentAPI(t)
			h := New(a.e, a.base, nil)
			askJSON, _ := json.Marshal(c.ask)
			it := &store.InboxItem{ProjectID: th.ProjectID, ThreadID: th.ID, Kind: "question", Body: "Take PR #20 out of draft?", Ask: askJSON}
			if err := a.st.PutInbox(it); err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(map[string]string{"text": c.answer})
			if code, out := do(t, h, "POST", "/api/v1/inbox/"+it.ID+"/answer", "", string(body)); code != 200 {
				t.Fatalf("answer: %d %v", code, out)
			}
			// the answer starts the chat's next turn, with exactly what it granted
			ms, err := a.st.TakeMail(th.ID, 10, true)
			if err != nil || len(ms) != 1 {
				t.Fatalf("the answer was not delivered: %v %d", err, len(ms))
			}
			g, err := a.st.ConfirmMail(th.ID, []int64{ms[0].ID})
			if err != nil {
				t.Fatal(err)
			}
			switch {
			case c.want == nil && g.Ask != nil:
				t.Fatalf("%q granted %+v", c.answer, g.Ask)
			case c.want != nil && (g.Ask == nil || *g.Ask != *c.want):
				t.Fatalf("%q granted %+v, want %+v", c.answer, g.Ask, c.want)
			}
			if g.Push || g.PR {
				t.Fatalf("an answer must never grant push or PR: %+v", g)
			}
		})
	}
}
