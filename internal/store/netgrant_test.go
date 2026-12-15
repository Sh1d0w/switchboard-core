package store

import (
	"path/filepath"
	"testing"
	"time"
)

func netGrantStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func netGrantFixture(t *testing.T, s *Store) (*Project, *Thread) {
	t.Helper()
	p := &Project{Name: "p", Network: "restricted"}
	if err := s.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &Thread{ProjectID: p.ID, Kind: "orchestrator"}
	if err := s.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return p, th
}

func TestNetGrantLifecycle(t *testing.T) {
	s := netGrantStore(t)
	_, th := netGrantFixture(t, s)
	now := time.Now().UnixMilli()
	g, err := s.PutNetGrant(th.ID, "api.example.com", now+int64(time.Hour)/int64(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	_ = g
	if _, err := s.PutNetGrant(th.ID, "other.example", now-1); err != nil { // already expired
		t.Fatal(err)
	}
	gs, err := s.NetGrants(th.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(gs) != 1 || gs[0].Host != "api.example.com" {
		t.Fatalf("the expired grant came back: %+v", gs)
	}
	if err := s.DeleteNetGrants(th.ID); err != nil {
		t.Fatal(err)
	}
	if gs, _ := s.NetGrants(th.ID, now); len(gs) != 0 {
		t.Fatalf("the grants survived the delete: %+v", gs)
	}
}

func TestAddProjectAllow(t *testing.T) {
	s := netGrantStore(t)
	p, _ := netGrantFixture(t, s)
	list, err := s.AddProjectAllow(p.ID, "API.example.com")
	if err != nil || len(list) != 1 || list[0] != "API.example.com" {
		t.Fatalf("the first add: %v %+v", err, list)
	}
	list, err = s.AddProjectAllow(p.ID, "api.example.com") // the same host, another case: once
	if err != nil || len(list) != 1 {
		t.Fatalf("the duplicate added: %v %+v", err, list)
	}
	list, err = s.AddProjectAllow(p.ID, "two.example")
	if err != nil || len(list) != 2 {
		t.Fatalf("the second add: %v %+v", err, list)
	}
	if _, err := s.AddProjectAllow("nope", "x.example"); err != ErrNotFound {
		t.Fatalf("a missing project: %v", err)
	}
}

func TestNetGrantLogAndCooldown(t *testing.T) {
	s := netGrantStore(t)
	p, th := netGrantFixture(t, s)
	if denied, err := s.NetDeniedRecent(p.ID, "api.example.com", 0); err != nil || denied {
		t.Fatalf("a denial before any: %v %v", denied, err)
	}
	if err := s.LogNetGrant(p.ID, th.ID, "ib_1", "api.example.com", "deny"); err != nil {
		t.Fatal(err)
	}
	denied, err := s.NetDeniedRecent(p.ID, "api.example.com", time.Now().Add(-25*time.Hour).UnixMilli())
	if err != nil || !denied {
		t.Fatalf("the denial isn't seen: %v %v", denied, err)
	}
	denied, _ = s.NetDeniedRecent(p.ID, "api.example.com", time.Now().UnixMilli()) // since now: too recent a window start… (nothing after it)
	if denied {
		t.Error("a denial outside the window counts")
	}
	denied, _ = s.NetDeniedRecent(p.ID, "other.example", 0)
	if denied {
		t.Error("another host's denial counts")
	}
	if err := s.LogNetGrant(p.ID, th.ID, "ib_2", "api.example.com", "chat"); err != nil {
		t.Fatal(err)
	}
	logs, err := s.NetGrantLog(p.ID, 10)
	if err != nil || len(logs) != 2 || logs[0].InboxID != "ib_2" { // newest first
		t.Fatalf("the log: %+v %v", logs, err)
	}
}

func TestHasPendingNetworkQuestion(t *testing.T) {
	s := netGrantStore(t)
	_, th := netGrantFixture(t, s)
	plain := &InboxItem{ProjectID: th.ProjectID, ThreadID: th.ID, Kind: "question", Body: "plain?"}
	if err := s.PutInbox(plain); err != nil {
		t.Fatal(err)
	}
	pending, err := s.HasPendingNetworkQuestion(th.ID)
	if err != nil || pending {
		t.Fatalf("a plain question counts as a network one: %v %v", pending, err)
	}
	net := &InboxItem{ProjectID: th.ProjectID, ThreadID: th.ID, Kind: "question", Body: "net?",
		Ask: []byte(`{"kind":"choice","allow_other":false,"network":{"host":"api.example.com"},"options":[{"label":"Deny"},{"label":"Allow for this chat"},{"label":"Always allow"}]}`)}
	if err := s.PutInbox(net); err != nil {
		t.Fatal(err)
	}
	pending, err = s.HasPendingNetworkQuestion(th.ID)
	if err != nil || !pending {
		t.Fatalf("the network question isn't seen: %v %v", pending, err)
	}
	if _, err := s.AnswerInbox(net.ID, "Deny"); err != nil {
		t.Fatal(err)
	}
	pending, _ = s.HasPendingNetworkQuestion(th.ID)
	if pending {
		t.Error("an answered network question still counts")
	}
}

func TestPutNetworkQuestionOneCard(t *testing.T) { // the check and the insert share one lock: two asks at once can't both make a card
	s := netGrantStore(t)
	_, th := netGrantFixture(t, s)
	net := func() *InboxItem {
		return &InboxItem{ProjectID: th.ProjectID, ThreadID: th.ID, Kind: "question", Body: "net?",
			Ask: []byte(`{"kind":"choice","allow_other":false,"network":{"host":"api.example.com"}}`)}
	}
	first := net()
	if err := s.PutNetworkQuestion(first); err != nil {
		t.Fatal(err)
	}
	if err := s.PutNetworkQuestion(net()); err != ErrPendingNetworkQuestion {
		t.Fatalf("a second network question went in while one waits: %v", err)
	}
	if _, err := s.AnswerInbox(first.ID, "Deny"); err != nil {
		t.Fatal(err)
	}
	if err := s.PutNetworkQuestion(net()); err != nil {
		t.Fatalf("after the answer, a new question is refused: %v", err)
	}
}

func TestNetGrantCleanup(t *testing.T) {
	s := netGrantStore(t)
	p, th := netGrantFixture(t, s)
	if _, err := s.PutNetGrant(th.ID, "api.example.com", time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := s.LogNetGrant(p.ID, th.ID, "ib_1", "api.example.com", "chat"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteThreads([]string{th.ID}); err != nil {
		t.Fatal(err)
	}
	if gs, _ := s.NetGrants(th.ID, time.Now().UnixMilli()); len(gs) != 0 {
		t.Errorf("the grant survived the chat's delete: %+v", gs)
	}
	if logs, _ := s.NetGrantLog(p.ID, 10); len(logs) != 1 {
		t.Errorf("the audit went with the chat: %+v", logs) // (the audit stays: it's the project's record)
	}
	if _, err := s.DeleteProject(p.ID); err != nil {
		t.Fatal(err)
	}
	if logs, _ := s.NetGrantLog(p.ID, 10); len(logs) != 0 {
		t.Errorf("the audit survived the project's delete: %+v", logs)
	}
}
