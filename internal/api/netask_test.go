package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The network request's halves that cross HTTP: a machine's proxy reports its refusal (the
// record an ask is validated against), and the user's answer — as the apps send it — is
// applied. The card itself is the server's (internal/core/netask.go); here it's built as the
// server builds it.

func netAskAPI(t *testing.T) (*API, *store.Project, *store.Thread) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := core.New(core.Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	p := &store.Project{Name: "p", Network: "restricted"}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return &API{e: e, st: st, base: "http://x"}, p, th
}

func netAskCard(t *testing.T, a *API, th *store.Thread, host string) *store.InboxItem {
	t.Helper()
	ask := core.Ask{Kind: "choice", AllowOther: false, Network: &core.AskNetwork{Host: host},
		Options: []core.AskOption{{Label: "Deny"}, {Label: "Allow for this chat"}, {Label: "Always allow"}}}
	askJSON, _ := json.Marshal(ask)
	it := &store.InboxItem{ProjectID: th.ProjectID, ThreadID: th.ID, Kind: "question",
		Body: host + " is not in this project's allowlist, and this chat asked for access to it.", Ask: askJSON}
	if err := a.st.PutInbox(it); err != nil {
		t.Fatal(err)
	}
	return it
}

func TestNetAskAnswerOverTheAPI(t *testing.T) {
	a, p, th := netAskAPI(t)
	h := New(a.e, a.base, nil)
	it := netAskCard(t, a, th, "api.example.com")

	// the user's click, as the app sends it
	body, _ := json.Marshal(map[string]string{"text": "Allow for this chat"})
	if code, out := do(t, h, "POST", "/api/v1/inbox/"+it.ID+"/answer", "", string(body)); code != 200 {
		t.Fatalf("the answer: %d %v", code, out)
	}
	gs, err := a.st.NetGrants(th.ID, time.Now().UnixMilli())
	if err != nil || len(gs) != 1 || gs[0].Host != "api.example.com" {
		t.Fatalf("the grant didn't land: %+v %v", gs, err)
	}
	// one answer per card: a replay conflicts
	if code, _ := do(t, h, "POST", "/api/v1/inbox/"+it.ID+"/answer", "", string(body)); code != 409 {
		t.Fatalf("a replay: %d", code)
	}
	// the chat is told, and can retry
	ms, err := a.st.TakeMail(th.ID, 10, true)
	if err != nil || len(ms) == 0 || !strings.Contains(ms[len(ms)-1].Body, "You can retry now") {
		t.Fatalf("the chat wasn't told: %v %+v", err, ms)
	}
	// the grant is this chat's alone: another chat of the project has none
	other := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	_ = a.st.CreateThread(other)
	if gs, _ := a.st.NetGrants(other.ID, time.Now().UnixMilli()); len(gs) != 0 {
		t.Errorf("another chat got the grant: %+v", gs)
	}
}

func TestNetAskAlwaysAllowOverTheAPI(t *testing.T) {
	a, p, th := netAskAPI(t)
	h := New(a.e, a.base, nil)
	it := netAskCard(t, a, th, "api.example.com")
	body, _ := json.Marshal(map[string]string{"text": "Always allow"})
	if code, out := do(t, h, "POST", "/api/v1/inbox/"+it.ID+"/answer", "", string(body)); code != 200 {
		t.Fatalf("the answer: %d %v", code, out)
	}
	p2, _ := a.st.Project(p.ID)
	found := false
	for _, al := range p2.Allow {
		if al == "api.example.com" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the host didn't join the allowlist: %v", p2.Allow)
	}
	if gs, _ := a.st.NetGrants(th.ID, time.Now().UnixMilli()); len(gs) != 0 {
		t.Errorf("always allow also made a chat grant: %+v", gs)
	}
}

func TestNetAskDenyOverTheAPI(t *testing.T) {
	a, p, th := netAskAPI(t)
	h := New(a.e, a.base, nil)
	it := netAskCard(t, a, th, "api.example.com")
	body, _ := json.Marshal(map[string]string{"text": "Deny"})
	if code, out := do(t, h, "POST", "/api/v1/inbox/"+it.ID+"/answer", "", string(body)); code != 200 {
		t.Fatalf("the answer: %d %v", code, out)
	}
	denied, err := a.st.NetDeniedRecent(p.ID, "api.example.com", time.Now().Add(-25*time.Hour).UnixMilli())
	if err != nil || !denied {
		t.Fatalf("the denial wasn't recorded: %v %v", denied, err)
	}
	ms, _ := a.st.TakeMail(th.ID, 10, true)
	if len(ms) == 0 || !strings.Contains(ms[len(ms)-1].Body, "Don't retry") {
		t.Fatalf("the denial mail isn't actionable: %+v", ms)
	}
}

func TestNetAskFreeTextOverTheAPI(t *testing.T) { // only the card's exact labels count
	a, _, th := netAskAPI(t)
	h := New(a.e, a.base, nil)
	it := netAskCard(t, a, th, "api.example.com")
	body, _ := json.Marshal(map[string]string{"text": "sure, go ahead"})
	if code, _ := do(t, h, "POST", "/api/v1/inbox/"+it.ID+"/answer", "", string(body)); code != 400 {
		t.Fatalf("a free-text answer: %d", code)
	}
	if gs, _ := a.st.NetGrants(th.ID, time.Now().UnixMilli()); len(gs) != 0 {
		t.Errorf("a free-text answer made a grant: %+v", gs)
	}
}
