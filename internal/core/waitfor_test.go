package core

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// wait_for is offered to chats with a shell, not to a coordinator; the loop guard and the todo
// watch count it as waiting; GET /pending says whether a message waits; an older runner that
// sends it to the server is told so.
func TestWaitForToolOnTheServer(t *testing.T) {
	a := newAdvisorSetup(t)
	h, _ := a.e.st.Thread(a.helper.ID)
	lead, _ := a.e.st.Thread(a.lead.ID)
	has := func(th *store.Thread) bool {
		for _, d := range a.e.toolsFor(th) {
			if d.Name == "wait_for" {
				return true
			}
		}
		return false
	}
	if !has(h) || has(lead) {
		t.Fatalf("offered: agent %v, coordinator %v", has(h), has(lead))
	}
	if !waitingCall.MatchString("switchboard_wait_for") || !waitingCall.MatchString("switchboard_wait_for_messages") || waitingCall.MatchString("await_format") ||
		waitingCall.MatchString("grep -rn wait_for runner/") || !waitingCall.MatchString("sleep 30; gh pr checks 3") {
		t.Fatal("waitingCall")
	}
	rt := &threadRT{id: h.ID, ch: make(chan struct{})}
	rt.ctl = a.e.ctlHandler(rt)
	pending := func() string {
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("GET", "/pending", nil))
		return strings.TrimSpace(rec.Body.String())
	}
	if p := pending(); p != `{"n":0}` {
		t.Fatalf("pending: %s", p)
	}
	_ = a.e.st.PutMail(&store.Mail{ThreadID: h.ID, FromThread: lead.ID, Kind: "message", Body: "stop"})
	if p := pending(); p != `{"n":1}` {
		t.Fatalf("pending: %s", p)
	}
	if _, err := a.e.callTool(context.Background(), rt, h, "wait_for", json.RawMessage(`{"port":8080}`)); err == nil || !strings.Contains(err.Error(), "runner is older") {
		t.Fatalf("older runner: %v", err)
	}
}

// design_kit works in the container like wait_for: offered to chats with a shell only, and an
// older runner that sends it to the server is told so. file on artifact_create is the
// runner's: a chat without a workspace that sends it is told to give the content.
func TestDesignKitToolOnTheServer(t *testing.T) {
	a := newAdvisorSetup(t)
	h, _ := a.e.st.Thread(a.helper.ID)
	lead, _ := a.e.st.Thread(a.lead.ID)
	has := func(th *store.Thread, name string) bool {
		for _, d := range a.e.toolsFor(th) {
			if d.Name == name {
				return true
			}
		}
		return false
	}
	if has(h, "design_kit") {
		t.Fatal("design_kit offered before design-canvas is loaded")
	}
	sk, err := a.e.Skill(h.ProjectID, "design-canvas", "")
	if err != nil {
		t.Fatal(err)
	}
	a.e.unlockSkillTools(h, sk)
	a.e.unlockSkillTools(lead, sk)
	if !has(h, "design_kit") || has(lead, "design_kit") || !has(lead, "artifact_create") {
		t.Fatalf("offered: agent %v, coordinator %v", has(h, "design_kit"), has(lead, "design_kit"))
	}
	rt := &threadRT{id: h.ID, ch: make(chan struct{})}
	if _, err := a.e.callTool(context.Background(), rt, h, "design_kit", json.RawMessage(`{"repo":"app"}`)); err == nil || !strings.Contains(err.Error(), "runner is older") {
		t.Fatalf("older runner: %v", err)
	}
	if _, err := a.e.callTool(context.Background(), rt, lead, "artifact_create", json.RawMessage(`{"title":"x","kind":"html","file":"/work/.scratch/c.html"}`)); err == nil || !strings.Contains(err.Error(), "give the content") {
		t.Fatalf("file without a workspace: %v", err)
	}
}
