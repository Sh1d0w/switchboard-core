package core

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// ---------- a chat with two repositories on a fake GitHub ----------

type fakePR struct {
	Draft  bool
	Merged bool
	State  string
	Refuse int // the status a merge is refused with, for want of the Workflows permission (0: merged)
}

// fakeGitHub serves the few calls the pull request tools make, for the requests given.
// Keys are "<repo>#<number>". It records what was asked of it.
type fakeGitHub struct {
	t    *testing.T
	prs  map[string]*fakePR
	call []string

	mints int // installation tokens made (a GitHub App connection)
}

func (f *fakeGitHub) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.call = append(f.call, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // repos/me/<repo>/pulls/<n>[/merge]
		key := func() string {
			if len(parts) >= 5 {
				return parts[2] + "#" + parts[4]
			}
			return ""
		}
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id":7}`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/access_tokens"):
			f.mints++
			_, _ = fmt.Fprintf(w, `{"token":"tok-%d","expires_at":%q}`, f.mints, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		case r.Method == "GET" && len(parts) == 5 && parts[3] == "pulls":
			pr := f.prs[key()]
			if pr == nil {
				w.WriteHeader(404)
				return
			}
			out, _ := json.Marshal(map[string]any{"number": 1, "node_id": "PR_" + key(), "title": "Work", "state": pr.State,
				"draft": pr.Draft, "merged": pr.Merged, "html_url": "https://github.com/me/" + parts[2] + "/pull/" + parts[4],
				"head": map[string]any{"ref": "sb/t1", "sha": "abc"}, "base": map[string]any{"ref": "main"}})
			_, _ = w.Write(out)
		case r.Method == "PUT" && len(parts) == 6 && parts[5] == "merge":
			if pr := f.prs[key()]; pr != nil && pr.Refuse != 0 {
				w.WriteHeader(pr.Refuse)
				_, _ = w.Write([]byte("{\"message\":\"refusing to allow a GitHub App to create or update workflow `.github/workflows/ci.yml` without `workflows` permission\"}"))
				return
			}
			pr := f.prs[key()]
			if pr == nil || pr.Draft { // GitHub's own answer to merging a draft: a bare 405
				w.WriteHeader(405)
				_, _ = w.Write([]byte(`{"message":"Draft pull requests cannot be merged"}`))
				return
			}
			pr.Merged, pr.State = true, "closed"
			_, _ = w.Write([]byte(`{"message":"Merged","merged":true}`))
		case r.Method == "POST" && r.URL.Path == "/graphql":
			var q struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.Unmarshal(b, &q)
			id, _ := q.Variables["id"].(string)
			pr := f.prs[strings.TrimPrefix(id, "PR_")]
			if pr == nil {
				_, _ = w.Write([]byte(`{"errors":[{"message":"Could not resolve to a node"}]}`))
				return
			}
			pr.Draft = strings.Contains(q.Query, "convertPullRequestToDraft")
			_, _ = w.Write([]byte(`{"data":{}}`))
		default:
			w.WriteHeader(404)
		}
	})
}

type prFixture struct {
	e     *Engine
	gh    *fakeGitHub
	lead  *store.Thread
	agent *store.Thread
	tool  func(t *testing.T, th *store.Thread, name string, args map[string]any) (string, bool)
}

func newPRFixture(t *testing.T, prs map[string]*fakePR) *prFixture {
	t.Helper()
	e := newTestEngine(t)
	gh := &fakeGitHub{t: t, prs: prs}
	srv := httptest.NewServer(gh.handler())
	t.Cleanup(srv.Close)
	old := githubAPI
	githubAPI = srv.URL
	t.Cleanup(func() { githubAPI = old })

	conn := &store.Connection{Kind: "github", Name: "GitHub", BaseURL: "https://github.com", Account: "me",
		Secret: json.RawMessage(`{"auth":"pat","token":"ghp_test"}`)}
	if err := e.st.PutConnection(conn); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "demo", Repos: []store.Repo{
		{Name: "app", URL: "https://github.com/me/app", Conn: conn.ID},
		{Name: "api", URL: "https://github.com/me/api", Conn: conn.ID},
	}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := e.st.CreateThread(lead); err != nil {
		t.Fatal(err)
	}
	agent := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: lead.ID, Branch: "sb/agent"}
	if err := e.st.CreateThread(agent); err != nil {
		t.Fatal(err)
	}

	// The agent's own control socket, as its runner uses it: tools really go over HTTP.
	ctls := map[string]*httptest.Server{}
	for _, th := range []*store.Thread{lead, agent} {
		s := httptest.NewServer(e.ctlHandler(&threadRT{id: th.ID}))
		t.Cleanup(s.Close)
		ctls[th.ID] = s
	}
	call := func(t *testing.T, th *store.Thread, name string, args map[string]any) (string, bool) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"name": name, "args": args})
		res, err := http.Post(ctls[th.ID].URL+"/tool", "application/json", strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out struct {
			Text  string `json:"text"`
			Error bool   `json:"is_error"`
		}
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Text, out.Error
	}
	return &prFixture{e: e, gh: gh, lead: lead, agent: agent, tool: call}
}

// startTurn is what the runner's run_started does: the messages waiting become this turn's,
// with exactly the permission they carry.
func (f *prFixture) startTurn(t *testing.T, th *store.Thread) store.Grant {
	t.Helper()
	ms, err := f.e.st.TakeMail(th.ID, 20, true)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, len(ms))
	for i, m := range ms {
		ids[i] = m.ID
	}
	g, err := f.e.st.ConfirmMail(th.ID, ids)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// question returns the inbox id and the text of the question the user is shown.
func (f *prFixture) question(t *testing.T, th *store.Thread) (string, string) {
	t.Helper()
	items, err := f.e.st.Inbox(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.ThreadID == th.ID && it.Kind == "question" && it.Answered == 0 {
			return it.ID, it.Body
		}
	}
	t.Fatal("no question waiting")
	return "", ""
}

// ---------- the sentence the user reads: that is the permission ----------

func TestAskPRLineSaysExactlyWhatYesAllows(t *testing.T) {
	ready := askPRLine(&store.AskedPR{Repo: "app", Number: 20, Action: "ready"}, "github")
	want := "Answering Yes lets this agent mark pull request #20 in app ready for review (out of draft). Nothing else: it does not merge it, and no other request, no push."
	if ready != want {
		t.Errorf("ready:\n got %q\nwant %q", ready, want)
	}
	merge := askPRLine(&store.AskedPR{Repo: "app", Number: 20, Action: "merge"}, "github")
	want = "Answering Yes lets this agent take pull request #20 in app out of draft and merge it. Nothing else: no other request, no push."
	if merge != want {
		t.Errorf("merge:\n got %q\nwant %q", merge, want)
	}
	if gl := askPRLine(&store.AskedPR{Repo: "app", Number: 3, Action: "merge"}, "gitlab"); !strings.Contains(gl, "merge request #3") {
		t.Errorf("GitLab wording: %q", gl)
	}
}

func TestAskPullRequestArguments(t *testing.T) {
	ask := func(args map[string]any) (Ask, error) {
		raw, _ := json.Marshal(args)
		_, a, err := parseAsk(raw)
		return a, err
	}
	// it is a yes/no question by nature: the default kind becomes confirm
	a, err := ask(map[string]any{"question": "Merge it?", "pull_request": map[string]any{"number": 20, "action": "merge"}})
	if err != nil || a.Kind != "confirm" || a.PR == nil || a.PR.Number != 20 || a.PR.Action != "merge" {
		t.Fatalf("confirm by default: %+v %v", a, err)
	}
	for _, c := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"another kind", map[string]any{"question": "Which?", "kind": "text", "pull_request": map[string]any{"number": 20, "action": "merge"}}, "kind confirm"},
		{"no number", map[string]any{"question": "Merge it?", "pull_request": map[string]any{"action": "merge"}}, "number"},
		{"another action", map[string]any{"question": "Close it?", "pull_request": map[string]any{"number": 20, "action": "closed"}}, "ready or merge"},
	} {
		if _, err := ask(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// ---------- the bug, end to end ----------

// An agent with an open draft request asks the user whether to take it out of draft; the
// user answers Yes; the agent may then do exactly that, once. This is the path that failed:
// the Yes was the user's own word, but only a message of theirs counted.
func TestYesToTheAgentsQuestionTakesItOutOfDraft(t *testing.T) {
	f := newPRFixture(t, map[string]*fakePR{"app#20": {Draft: true, State: "open"}, "app#21": {Draft: true, State: "open"}})
	agent := f.agent

	// the agent asks
	out, isErr := f.tool(t, agent, "ask_user", map[string]any{
		"question":     "I've opened PR #20 with the fix and reviewed it. Shall I take it out of draft?",
		"kind":         "confirm",
		"pull_request": map[string]any{"repo": "app", "number": 20, "action": "ready"},
	})
	if isErr {
		t.Fatalf("ask_user: %s", out)
	}
	id, body := f.question(t, agent)
	if !strings.Contains(body, "mark pull request #20 in app ready for review") {
		t.Fatalf("the user must read what Yes allows:\n%s", body)
	}

	// without an answer, it may not
	refused, isErr := f.tool(t, agent, "set_pull_request_state", map[string]any{"repo": "app", "number": 20, "state": "ready"})
	if !isErr || !strings.Contains(refused, "only the user") {
		t.Fatalf("ready before the answer: %q (error=%v)", refused, isErr)
	}
	if !strings.Contains(refused, "ask_user") || !strings.Contains(refused, "number: 20") {
		t.Errorf("the refusal should say how to ask: %q", refused)
	}

	// the user answers Yes (what POST /api/v1/inbox/{id}/answer does)
	if err := f.e.AnswerInbox(id, "Yes"); err != nil {
		t.Fatal(err)
	}
	g := f.startTurn(t, agent) // the answer starts the agent's next turn
	if g.Ask == nil || g.Ask.Number != 20 || g.Ask.Repo != "app" || g.Ask.Action != "ready" {
		t.Fatalf("the answer's permission: %+v", g.Ask)
	}
	if g.Push || g.PR {
		t.Fatalf("a Yes must not become a push or PR permission: %+v", g)
	}

	// it reaches that request only
	if out, isErr := f.tool(t, agent, "set_pull_request_state", map[string]any{"repo": "app", "number": 21, "state": "ready"}); !isErr || !strings.Contains(out, "only the user") {
		t.Fatalf("another request: %q (error=%v)", out, isErr)
	}
	if out, isErr := f.tool(t, agent, "set_pull_request_state", map[string]any{"repo": "api", "number": 20, "state": "ready"}); !isErr || !strings.Contains(out, "only the user") {
		t.Fatalf("the same number in another repository: %q (error=%v)", out, isErr)
	}
	if out, isErr := f.tool(t, agent, "set_pull_request_state", map[string]any{"repo": "app", "number": 20, "state": "closed"}); !isErr || !strings.Contains(out, "only the user") {
		t.Fatalf("another action: %q (error=%v)", out, isErr)
	}
	// and it is not a push permission
	if out, isErr := f.tool(t, agent, "push_branch", map[string]any{"repo": "app"}); !isErr && strings.Contains(out, "Pushed") {
		t.Fatalf("push_branch went through on a question's Yes: %q", out)
	}

	// the request the user said Yes to: allowed, once
	out, isErr = f.tool(t, agent, "set_pull_request_state", map[string]any{"repo": "app", "number": 20, "state": "ready"})
	if isErr || !strings.Contains(out, "ready for review") {
		t.Fatalf("after Yes: %q (error=%v)", out, isErr)
	}
	if f.gh.prs["app#20"].Draft {
		t.Fatal("GitHub still has it as a draft")
	}
	if _, err := f.e.st.Thread(agent.ID); err != nil {
		t.Fatal(err)
	}
	if out, isErr := f.tool(t, agent, "set_pull_request_state", map[string]any{"repo": "app", "number": 20, "state": "draft"}); isErr {
		t.Fatalf("back to draft is always allowed: %q", out)
	}
	if out, isErr := f.tool(t, agent, "set_pull_request_state", map[string]any{"repo": "app", "number": 20, "state": "ready"}); !isErr || !strings.Contains(out, "only the user") {
		t.Fatalf("one Yes is one action, not a second: %q (error=%v)", out, isErr)
	}
	// and it is gone with the turn
	f.e.st.EndGrant(agent.ID)
	if g := f.e.st.Grant(agent.ID); g.Ask != nil {
		t.Fatalf("it outlived the turn: %+v", g.Ask)
	}
}

// A No, an answer in the user's own words, and a question without a subject: none of them
// permits anything.
func TestOnlyAPlainYesPermits(t *testing.T) {
	for _, c := range []struct {
		name   string
		args   map[string]any
		answer string
	}{
		{"No", map[string]any{"question": "Take PR #20 out of draft?", "kind": "confirm", "pull_request": map[string]any{"repo": "app", "number": 20, "action": "ready"}}, "No"},
		{"their own words", map[string]any{"question": "Take PR #20 out of draft?", "kind": "confirm", "pull_request": map[string]any{"repo": "app", "number": 20, "action": "ready"}}, "yes, once CI is green"},
		{"a free answer", map[string]any{"question": "Take PR #20 out of draft?", "kind": "confirm", "pull_request": map[string]any{"repo": "app", "number": 20, "action": "ready"}}, "go ahead"},
		{"a question that names no request", map[string]any{"question": "Shall I take PR #20 out of draft and merge it?", "kind": "confirm"}, "Yes"},
		{"a choice", map[string]any{"question": "What next?", "kind": "choice", "options": []map[string]any{{"label": "Mark PR #20 ready"}, {"label": "Leave it"}}}, "Mark PR #20 ready"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPRFixture(t, map[string]*fakePR{"app#20": {Draft: true, State: "open"}})
			if out, isErr := f.tool(t, f.agent, "ask_user", c.args); isErr {
				t.Fatalf("ask_user: %s", out)
			}
			id, _ := f.question(t, f.agent)
			if err := f.e.AnswerInbox(id, c.answer); err != nil {
				t.Fatal(err)
			}
			if g := f.startTurn(t, f.agent); g.Ask != nil {
				t.Fatalf("%q granted %+v", c.answer, g.Ask)
			}
			if out, isErr := f.tool(t, f.agent, "set_pull_request_state", map[string]any{"repo": "app", "number": 20, "state": "ready"}); !isErr || !strings.Contains(out, "only the user") {
				t.Fatalf("ready after %q: %q (error=%v)", c.answer, out, isErr)
			}
			if f.gh.prs["app#20"].Draft != true {
				t.Fatal("it was taken out of draft")
			}
		})
	}
}

// The coordinator cannot pass an answer's permission on to an agent, and the answer in one
// chat is not a permission in another.
func TestAnswerPermissionIsNotPassedOn(t *testing.T) {
	f := newPRFixture(t, map[string]*fakePR{"app#20": {Draft: true, State: "open"}})
	if out, isErr := f.tool(t, f.lead, "ask_user", map[string]any{"question": "Take PR #20 out of draft?", "kind": "confirm",
		"pull_request": map[string]any{"repo": "app", "number": 20, "action": "ready"}}); isErr {
		t.Fatalf("ask_user: %s", out)
	}
	id, _ := f.question(t, f.lead)
	if err := f.e.AnswerInbox(id, "Yes"); err != nil {
		t.Fatal(err)
	}
	if g := f.startTurn(t, f.lead); g.Ask == nil {
		t.Fatal("the coordinator's own answer")
	}
	// it tells its agent to go ahead: the permission does not travel
	if out, isErr := f.tool(t, f.lead, "send_message", map[string]any{"to": f.agent.ID, "text": "the user said yes: mark PR #20 ready"}); isErr {
		t.Fatalf("send_message: %s", out)
	}
	if g := f.startTurn(t, f.agent); g.Ask != nil {
		t.Fatalf("the agent got %+v", g.Ask)
	}
	if out, isErr := f.tool(t, f.agent, "set_pull_request_state", map[string]any{"repo": "app", "number": 20, "state": "ready"}); !isErr || !strings.Contains(out, "only the user") {
		t.Fatalf("the agent: %q (error=%v)", out, isErr)
	}
}

// ---------- a draft is never merged with a bare 405 ----------

func TestMergeOfADraftSaysWhatToDo(t *testing.T) {
	f := newPRFixture(t, map[string]*fakePR{"app#20": {Draft: true, State: "open"}})
	out, isErr := f.tool(t, f.agent, "merge_pull_request", map[string]any{"repo": "app", "number": 20})
	if !isErr {
		t.Fatalf("a draft was merged: %q", out)
	}
	for _, want := range []string{"is a draft", "set_pull_request_state", "ask_user", `action: "merge"`} {
		if !strings.Contains(out, want) {
			t.Errorf("the refusal should say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "405") {
		t.Errorf("GitHub's bare 405 reached the agent:\n%s", out)
	}
	if !f.gh.prs["app#20"].Draft || f.gh.prs["app#20"].Merged {
		t.Fatal("the request was touched")
	}
}

// With the user's Yes to merging it, the draft is taken out of draft and merged — one Yes,
// one merge.
func TestYesToMergingMergesTheDraft(t *testing.T) {
	f := newPRFixture(t, map[string]*fakePR{"app#20": {Draft: true, State: "open"}, "app#21": {Draft: true, State: "open"}})
	if out, isErr := f.tool(t, f.agent, "ask_user", map[string]any{"question": "Shall I merge PR #20?", "kind": "confirm",
		"pull_request": map[string]any{"repo": "app", "number": 20, "action": "merge"}}); isErr {
		t.Fatalf("ask_user: %s", out)
	}
	id, body := f.question(t, f.agent)
	if !strings.Contains(body, "out of draft and merge it") {
		t.Fatalf("the user must read that merging takes it out of draft:\n%s", body)
	}
	if err := f.e.AnswerInbox(id, "Yes"); err != nil {
		t.Fatal(err)
	}
	f.startTurn(t, f.agent)

	// another request stays refused
	if out, isErr := f.tool(t, f.agent, "merge_pull_request", map[string]any{"repo": "app", "number": 21}); !isErr || !strings.Contains(out, "is a draft") {
		t.Fatalf("another draft: %q (error=%v)", out, isErr)
	}
	out, isErr := f.tool(t, f.agent, "merge_pull_request", map[string]any{"repo": "app", "number": 20})
	if isErr || !strings.Contains(out, "was a draft") || !strings.Contains(out, "merged it") {
		t.Fatalf("merge after Yes: %q (error=%v)", out, isErr)
	}
	if pr := f.gh.prs["app#20"]; pr.Draft || !pr.Merged {
		t.Fatalf("GitHub's state: %+v", pr)
	}
	if g := f.e.st.Grant(f.agent.ID); g.Ask != nil {
		t.Fatalf("the Yes was not spent: %+v", g.Ask)
	}
	// a Yes to merging #20 never permits marking #21 ready either
	if out, isErr := f.tool(t, f.agent, "set_pull_request_state", map[string]any{"repo": "app", "number": 21, "state": "ready"}); !isErr {
		t.Fatalf("#21 ready: %q", out)
	}
}

// A Yes to taking it out of draft is not a Yes to merging it.
func TestYesToReadyDoesNotMerge(t *testing.T) {
	f := newPRFixture(t, map[string]*fakePR{"app#20": {Draft: true, State: "open"}})
	if out, isErr := f.tool(t, f.agent, "ask_user", map[string]any{"question": "Take PR #20 out of draft?", "kind": "confirm",
		"pull_request": map[string]any{"repo": "app", "number": 20, "action": "ready"}}); isErr {
		t.Fatalf("ask_user: %s", out)
	}
	id, _ := f.question(t, f.agent)
	if err := f.e.AnswerInbox(id, "Yes"); err != nil {
		t.Fatal(err)
	}
	f.startTurn(t, f.agent)
	out, isErr := f.tool(t, f.agent, "merge_pull_request", map[string]any{"repo": "app", "number": 20})
	if !isErr || !strings.Contains(out, "is a draft") {
		t.Fatalf("merge on a ready-only Yes: %q (error=%v)", out, isErr)
	}
	if f.gh.prs["app#20"].Merged {
		t.Fatal("it was merged")
	}
}

// A request that is already merged, or closed, says so instead of failing in the API.
func TestMergeTellsWhenThereIsNothingToMerge(t *testing.T) {
	f := newPRFixture(t, map[string]*fakePR{"app#20": {Merged: true, State: "closed"}, "app#21": {State: "closed"}})
	if out, isErr := f.tool(t, f.agent, "merge_pull_request", map[string]any{"repo": "app", "number": 20}); !isErr || !strings.Contains(out, "already merged") {
		t.Fatalf("merged: %q (error=%v)", out, isErr)
	}
	if out, isErr := f.tool(t, f.agent, "merge_pull_request", map[string]any{"repo": "app", "number": 21}); !isErr || !strings.Contains(out, "closed") {
		t.Fatalf("closed: %q (error=%v)", out, isErr)
	}
}

// The user's own pull request permission for the turn still works as before, for any
// request, and merging a draft with it takes it out of draft first.
func TestTurnPermissionStillMergesADraft(t *testing.T) {
	f := newPRFixture(t, map[string]*fakePR{"app#20": {Draft: true, State: "open"}})
	if err := f.e.st.PutMail(&store.Mail{ThreadID: f.agent.ID, FromThread: f.lead.ID, Kind: "agent", Body: "merge it",
		Grant: store.Grant{PR: true}, PassedOn: true}); err != nil {
		t.Fatal(err)
	}
	f.startTurn(t, f.agent)
	out, isErr := f.tool(t, f.agent, "merge_pull_request", map[string]any{"repo": "app", "number": 20})
	if isErr || !strings.Contains(out, "was a draft") {
		t.Fatalf("with the PR permission: %q (error=%v)", out, isErr)
	}
	if pr := f.gh.prs["app#20"]; !pr.Merged {
		t.Fatalf("not merged: %+v", pr)
	}
}

// GitHub's refusal of a merge that changes a workflow names the Workflows permission, whatever
// the status it comes with, with no other guess; the next try goes out with a new token.
func TestMergeRefusedForWorkflowsSaysSo(t *testing.T) {
	f := newPRFixture(t, map[string]*fakePR{"app#20": {State: "open", Refuse: 403}, "app#21": {State: "open", Refuse: 405}, "app#22": {State: "open", Refuse: 422}})
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := f.e.repoConnection(store.Repo{URL: "https://github.com/me/app"})
	if err != nil {
		t.Fatal(err)
	}
	conn.Secret, _ = json.Marshal(githubSecret{AppID: 99, Slug: "sb-app",
		PEM: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))})
	if err := f.e.st.PutConnection(conn); err != nil {
		t.Fatal(err)
	}
	for i, n := range []int{20, 21, 22} {
		out, isErr := f.tool(t, f.agent, "merge_pull_request", map[string]any{"repo": "app", "number": n})
		if !isErr || !strings.Contains(out, "set Workflows to Read and write at") || strings.Contains(out, "Issues") || strings.Contains(out, "still be a draft") {
			t.Errorf("#%d: %q (error=%v)", n, out, isErr)
		}
		if f.gh.mints != i+1 {
			t.Errorf("#%d: %d tokens made, want a new one for each try (%d)", n, f.gh.mints, i+1)
		}
	}
}

func TestMergeDraftErrorNamesTheRequest(t *testing.T) {
	err := mergeDraftErr("app", 20, "PR", "https://github.com/me/app/pull/20")
	for _, want := range []string{"PR #20 in app is a draft", `set_pull_request_state state: "ready"`, `number: 20`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q missing from:\n%s", want, err)
		}
	}
	if e := afterReady(true, 20, "PR", fmt.Errorf("checks failed")); !strings.Contains(e.Error(), "ready for review now") {
		t.Errorf("a merge that failed after the draft was lifted: %s", e)
	}
}

// A question about merging or readying one of the project's requests carries Switchboard's
// own record of it: the request's state, its agent's run line and the reasons it gave, or that
// it hasn't reported. Coordinators dropped those caveats; the user reads them anyway.
func TestPRQuestionCarriesTheAgentsRecord(t *testing.T) {
	f := newPRFixture(t, map[string]*fakePR{"app#20": {Draft: true, State: "open"}})
	pr := &store.PullRequest{ThreadID: f.agent.ID, Repo: "app", ProjectID: f.agent.ProjectID, Kind: "pull_request", Number: 20,
		URL: "https://github.com/me/app/pull/20", Branch: "sb/agent", State: "open", Draft: true, Checks: "failing", Conflict: true}
	if err := f.e.st.PutPullRequest(pr); err != nil {
		t.Fatal(err)
	}
	ask := func(who *store.Thread) string {
		t.Helper()
		if out, isErr := f.tool(t, who, "ask_user", map[string]any{"question": "Merge PR #20? Tests pass.", "kind": "confirm",
			"pull_request": map[string]any{"repo": "app", "number": 20, "action": "merge"}}); isErr {
			t.Fatalf("ask_user: %s", out)
		}
		id, body := f.question(t, who)
		if _, err := f.e.st.CloseQuestion(id); err != nil { // (the next question is then the only one open)
			t.Fatal(err)
		}
		return body
	}
	body := ask(f.lead)
	for _, want := range []string{"Switchboard's record of this request (not the agent's summary)", "The request: draft, checks failing, conflicts with its base.",
		"hasn't reported on it yet"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	// after a report that couldn't verify everything
	f.e.Emit(f.agent.ProjectID, f.agent.ID, "agent_message", map[string]any{"from": f.agent.ID, "to": f.lead.ID, "kind": "report",
		"text":     "Fixed the cache.\n\nNot verified (the agent's reason): no device to run the app on\n\nmore",
		"run_line": "After the last file change (step 9 of 12): ran `go test ./...` (exit 0)."}, false)
	pr.Checks, pr.Conflict, pr.Draft = "passing", false, false
	_ = f.e.st.UpdatePullRequest(pr)
	body = ask(f.lead)
	for _, want := range []string{"The request: checks passing.", "Its agent's last report: After the last file change (step 9 of 12): ran `go test ./...` (exit 0).",
		"Not verified (the agent's reason): no device to run the app on"} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "more") || strings.Contains(body, "since that report") {
		t.Fatalf("the reason ran on past its paragraph, or a change since was made up:\n%s", body)
	}
	// a turn since that changed nothing (a question about its work): the report still covers it
	f.e.Emit(f.agent.ProjectID, f.agent.ID, "run_started", map[string]any{}, false)
	f.e.Emit(f.agent.ProjectID, f.agent.ID, "tool_call", map[string]any{"id": "c1", "title": "cache.go", "kind": "read", "status": "completed"}, false)
	if body = ask(f.lead); strings.Contains(body, "since that report") {
		t.Fatalf("a read since the report:\n%s", body)
	}
	// a file changed since (follow-up work): the report doesn't cover it, whoever asks
	f.e.Emit(f.agent.ProjectID, f.agent.ID, "tool_call", map[string]any{"id": "c2", "title": "cache.go", "kind": "edit", "status": "completed",
		"input": `{"filePath":"/work/app/cache.go","oldString":"a","newString":"b"}`}, false)
	for _, who := range []*store.Thread{f.lead, f.agent} {
		if body = ask(who); !strings.Contains(body, "It has changed files since that report") {
			t.Fatalf("an older report read as current (asked by %s):\n%s", who.Kind, body)
		}
	}
	// a request Switchboard doesn't know (the user's own): nothing added
	if out, isErr := f.tool(t, f.lead, "ask_user", map[string]any{"question": "Merge PR #7?", "kind": "confirm",
		"pull_request": map[string]any{"repo": "app", "number": 7, "action": "merge"}}); isErr {
		t.Fatalf("ask_user: %s", out)
	}
	items, _ := f.e.st.Inbox(true)
	found := false
	for _, it := range items {
		if it.ThreadID == f.lead.ID && strings.HasPrefix(it.Body, "Merge PR #7?") {
			found = true
			if strings.Contains(it.Body, "Switchboard's record") {
				t.Fatalf("a request it doesn't know:\n%s", it.Body)
			}
		}
	}
	if !found {
		t.Fatal("the question about #7 wasn't asked")
	}
}

// The same permission asked twice is one card, until Switchboard's record of the request
// changes: the user then gets a card with what's true now.
func TestPRQuestionAskedTwice(t *testing.T) {
	f := newPRFixture(t, map[string]*fakePR{"app#20": {State: "open"}})
	pr := &store.PullRequest{ThreadID: f.agent.ID, Repo: "app", ProjectID: f.agent.ProjectID, Kind: "pull_request", Number: 20,
		URL: "https://github.com/me/app/pull/20", Branch: "sb/agent", State: "open", Checks: "pending"}
	if err := f.e.st.PutPullRequest(pr); err != nil {
		t.Fatal(err)
	}
	ask := func() string {
		t.Helper()
		out, isErr := f.tool(t, f.lead, "ask_user", map[string]any{"question": "Merge PR #20?", "kind": "confirm",
			"pull_request": map[string]any{"repo": "app", "number": 20, "action": "merge"}})
		if isErr {
			t.Fatalf("ask_user: %s", out)
		}
		return inboxID.FindString(out)
	}
	first := ask()
	if again := ask(); again != first {
		t.Errorf("asked twice: %s and %s", first, again)
	}
	pr.Checks = "passing"
	if err := f.e.st.UpdatePullRequest(pr); err != nil {
		t.Fatal(err)
	}
	if after := ask(); after == first {
		t.Error("the old card, with checks pending, was returned after they passed")
	}
}
