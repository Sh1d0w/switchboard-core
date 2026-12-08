package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// GitHub: draft <-> ready through GraphQL with the request's node id; close and reopen
// through REST; a merged request and a no-op say so.
func TestSetPRStateGitHub(t *testing.T) {
	var draft = true
	state, merged := "open", false
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, r.Method+" "+r.URL.Path+" "+string(b))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/me/app/pulls/7":
			out, _ := json.Marshal(map[string]any{"node_id": "PR_x7", "state": state, "draft": draft, "merged": merged, "html_url": "https://github.com/me/app/pull/7"})
			_, _ = w.Write(out)
		case r.Method == "POST" && r.URL.Path == "/graphql":
			var q struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.Unmarshal(b, &q)
			if q.Variables["id"] != "PR_x7" {
				_, _ = w.Write([]byte(`{"errors":[{"message":"Could not resolve to a node"}]}`))
				return
			}
			draft = strings.Contains(q.Query, "convertPullRequestToDraft")
			_, _ = w.Write([]byte(`{"data":{}}`))
		case r.Method == "PATCH" && r.URL.Path == "/repos/me/app/pulls/7":
			var in struct{ State string }
			_ = json.Unmarshal(b, &in)
			state = in.State
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	base := srv.URL + "/repos/me/app"
	ctx := context.Background()
	h := ghHeaders("tok", "token")
	if out, err := githubSetPRState(ctx, base, h, 7, "ready"); err != nil || draft || !strings.Contains(out, "ready for review") {
		t.Fatalf("ready: %v %q draft=%v", err, out, draft)
	}
	if out, err := githubSetPRState(ctx, base, h, 7, "ready"); err != nil || !strings.Contains(out, "already") {
		t.Errorf("ready twice: %v %q", err, out)
	}
	if _, err := githubSetPRState(ctx, base, h, 7, "draft"); err != nil || !draft {
		t.Errorf("draft: %v draft=%v", err, draft)
	}
	if _, err := githubSetPRState(ctx, base, h, 7, "closed"); err != nil || state != "closed" {
		t.Errorf("close: %v %s", err, state)
	}
	if _, err := githubSetPRState(ctx, base, h, 7, "ready"); err == nil || !strings.Contains(err.Error(), "reopen it first") {
		t.Errorf("ready while closed: %v", err)
	}
	if _, err := githubSetPRState(ctx, base, h, 7, "open"); err != nil || state != "open" {
		t.Errorf("reopen: %v %s", err, state)
	}
	merged = true
	n := len(calls)
	if _, err := githubSetPRState(ctx, base, h, 7, "closed"); err == nil || !strings.Contains(err.Error(), "merged") || len(calls) != n+1 {
		t.Errorf("merged: %v, %d calls", err, len(calls)-n)
	}
	if got := githubGraphQL("https://api.github.com/repos/me/app"); got != "https://api.github.com/graphql" {
		t.Errorf("graphql url: %s", got)
	}
}

// GitLab: a draft is a title prefix; close and reopen are state events.
func TestSetMRStateGitLab(t *testing.T) {
	title, state := "Draft: Add caching", "opened"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/merge_requests/5"):
			out, _ := json.Marshal(map[string]any{"title": title, "state": state, "draft": strings.HasPrefix(title, "Draft:"), "web_url": "https://gl.example/g/app/-/merge_requests/5"})
			_, _ = w.Write(out)
		case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/merge_requests/5"):
			var in struct {
				Title      string `json:"title"`
				StateEvent string `json:"state_event"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Title != "" {
				title = in.Title
			}
			state = map[string]string{"close": "closed", "reopen": "opened", "": state}[in.StateEvent]
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	h := map[string]string{"PRIVATE-TOKEN": "tok"}
	if _, err := gitlabSetMRState(ctx, srv.URL, h, 5, "ready"); err != nil || title != "Add caching" {
		t.Fatalf("ready: %v %q", err, title)
	}
	if _, err := gitlabSetMRState(ctx, srv.URL, h, 5, "draft"); err != nil || title != "Draft: Add caching" {
		t.Errorf("draft: %v %q", err, title)
	}
	if _, err := gitlabSetMRState(ctx, srv.URL, h, 5, "closed"); err != nil || state != "closed" {
		t.Errorf("close: %v %s", err, state)
	}
	if _, err := gitlabSetMRState(ctx, srv.URL, h, 5, "open"); err != nil || state != "opened" {
		t.Errorf("reopen: %v %s", err, state)
	}
	for _, tt := range []string{"[Draft] X", "(Draft) X", "WIP: X", "draft - X"} {
		if got := gitlabDraftPrefix.ReplaceAllString(tt, ""); got != "X" {
			t.Errorf("%q -> %q", tt, got)
		}
	}
}

// Back to draft is anyone's; ready, close and reopen need the user's say-so for the turn:
// their own words (a top-level chat) or the PR permission (passed on to an agent).
func TestSetPRStatePermission(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(lead)
	agent := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: lead.ID}
	_ = e.st.CreateThread(agent)
	for _, th := range []*store.Thread{lead, agent} {
		if err := e.prStateAllowed(th, "app", 7, "draft"); err != nil {
			t.Errorf("%s: draft refused: %v", th.Kind, err)
		}
		for _, s := range []string{"ready", "closed", "open"} {
			if err := e.prStateAllowed(th, "app", 7, s); err == nil || !strings.Contains(err.Error(), "only the user") {
				t.Errorf("%s: %s without the user: %v", th.Kind, s, err)
			}
		}
	}
	// the user writes to the coordinator: it may; the agent hears it only through a grant
	take := func(th *store.Thread, m *store.Mail) {
		t.Helper()
		if err := e.st.PutMail(m); err != nil {
			t.Fatal(err)
		}
		ms, _ := e.st.TakeMail(th.ID, 10, true)
		ids := make([]int64, len(ms))
		for i, x := range ms {
			ids[i] = x.ID
		}
		if _, err := e.st.ConfirmMail(th.ID, ids); err != nil { // (as the turn starts: run_started)
			t.Fatal(err)
		}
	}
	take(lead, &store.Mail{ThreadID: lead.ID, FromThread: "user", Kind: "user", Body: "mark #7 ready"})
	if err := e.prStateAllowed(lead, "app", 7, "ready"); err != nil {
		t.Errorf("the user's own turn: %v", err)
	}
	take(agent, &store.Mail{ThreadID: agent.ID, FromThread: lead.ID, Kind: "agent", Body: "mark it ready"})
	if err := e.prStateAllowed(agent, "app", 7, "ready"); err == nil {
		t.Error("an agent's turn without the grant")
	}
	e.st.EndGrant(agent.ID)
	take(agent, &store.Mail{ThreadID: agent.ID, FromThread: lead.ID, Kind: "agent", Body: "mark it ready", Grant: store.Grant{PR: true}, PassedOn: true}) // (as send_message passes it on)
	if err := e.prStateAllowed(agent, "app", 7, "ready"); err != nil {
		t.Errorf("an agent with the PR grant passed on: %v", err)
	}
}

// A started agent marks its own open request ready once its checks passed after its last
// change (and a UI change was shown); not another chat's request, not a coordinator's, not an
// agent under an automation, and closing or reopening its own stays the user's call.
func TestOwnRequestReady(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: "https://github.com/me/app.git", Conn: "cn_x"}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator"}
	_ = e.st.CreateThread(lead)
	agent := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: lead.ID}
	other := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: lead.ID}
	auto := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", Automation: "au_x"}
	_ = e.st.CreateThread(auto)
	underAuto := &store.Thread{ProjectID: p.ID, Kind: "sub", ParentID: auto.ID}
	for _, th := range []*store.Thread{agent, other, underAuto} {
		_ = e.st.CreateThread(th)
	}
	for i, th := range []*store.Thread{agent, lead, underAuto} {
		_ = e.st.PutPullRequest(&store.PullRequest{ThreadID: th.ID, Repo: "app", ProjectID: p.ID, Kind: "pull_request", Number: 7 + i, Draft: true})
	}
	if !e.ownRequest(agent, "app", 7) {
		t.Error("the agent's own request")
	}
	if e.ownRequest(agent, "app", 8) || e.ownRequest(other, "app", 7) || e.ownRequest(lead, "app", 8) || e.ownRequest(underAuto, "app", 9) {
		t.Error("another's request, a coordinator's, or an agent's under an automation counted as its own")
	}
	for _, s := range []string{"closed", "open"} {
		if _, err := e.setPRState(context.Background(), agent, map[string]any{"number": 7.0, "state": s}); err == nil || !strings.Contains(err.Error(), "only the user") {
			t.Errorf("%s of its own request: %v", s, err)
		}
	}

	e.Emit(p.ID, agent.ID, "agent_message", map[string]any{"from": lead.ID, "to": agent.ID, "kind": "task", "text": "fix the cache"}, false)
	tool := func(title string, extra map[string]any) {
		pl := map[string]any{"title": title, "kind": "execute", "status": "completed", "input": "{}"}
		for k, v := range extra {
			pl[k] = v
		}
		e.Emit(p.ID, agent.ID, "tool_call", pl, false)
	}
	edit := func() {
		tool("internal/cache.go", map[string]any{"kind": "edit", "input": `{"filePath":"/work/app/internal/cache.go","oldString":"a","newString":"b"}`})
	}
	code := map[string]any{"changed_files": []any{"app/internal/cache.go"}}
	if err := e.readyGate(agent, code); err != nil {
		t.Errorf("nothing changed in this task: %v", err)
	}
	if err := e.readyGate(agent, map[string]any{}); err == nil || !strings.Contains(err.Error(), "couldn't read") {
		t.Errorf("no list of changes (an older runner, or a call it didn't recognise): %v", err)
	}
	if err := e.readyGate(agent, map[string]any{"changed_files": []any{}, "uncommitted_files": []any{"app"}}); err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
		t.Errorf("uncommitted work: %v", err)
	}
	edit()
	if err := e.readyGate(agent, code); err == nil || !strings.Contains(err.Error(), "code-review") {
		t.Errorf("code never reviewed: %v", err)
	}
	tool("switchboard_skill", map[string]any{"kind": "other", "input": `{"name":"code-review","arguments":"my own work"}`})
	if err := e.readyGate(agent, code); err == nil || !strings.Contains(err.Error(), "after your last run") {
		t.Errorf("nothing run after the change: %v", err)
	}
	if err := e.readyGate(agent, map[string]any{"changed_files": []any{"app/README.md"}}); err != nil {
		t.Errorf("documentation only, nothing to run: %v", err)
	}
	tool("go test ./...", map[string]any{"exit": 1})
	if err := e.readyGate(agent, code); err == nil || !strings.Contains(err.Error(), "hasn't passed") {
		t.Errorf("a failing check: %v", err)
	}
	tool("go test ./...", map[string]any{"exit": 0})
	if err := e.readyGate(agent, code); err != nil {
		t.Errorf("verified: %v", err)
	}
	ui := map[string]any{"changed_files": []any{"app/qml/Main.qml"}}
	if err := e.readyGate(agent, ui); err == nil || !strings.Contains(err.Error(), "haven't shown it") {
		t.Errorf("a UI change never shown: %v", err)
	}
	e.Emit(p.ID, agent.ID, "media", map[string]any{"mime": "image/png"}, false)
	if err := e.readyGate(agent, ui); err != nil {
		t.Errorf("a UI change shown: %v", err)
	}
	edit() // (changed again: checked again)
	if err := e.readyGate(agent, code); err == nil {
		t.Error("a change after the last passing run")
	}
}
