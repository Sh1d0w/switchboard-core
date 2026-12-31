package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm/chatvmtest"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Dismissing a resource notice (any answer) closes it and leaves no mail behind: it has no chat.
func TestDismissResourceNotice(t *testing.T) {
	e := newTestEngine(t)
	e.resourceNotice("local", KindDocker, "kvm", "Docker for agents can't run here", "no /dev/kvm")
	items, err := e.st.Inbox(true)
	if err != nil || len(items) != 1 || items[0].Kind != "resource" {
		t.Fatalf("inbox: %v %+v", err, items)
	}
	if err := e.AnswerInbox(items[0].ID, "dismiss"); err != nil {
		t.Fatal(err)
	}
	if n, err := e.st.PendingMailCounts(); err != nil || len(n) != 0 {
		t.Fatalf("mail: %v %v", n, err)
	}
	if it, err := e.st.InboxItem(items[0].ID); err != nil || it.Answered == 0 {
		t.Fatalf("not answered: %+v %v", it, err)
	}
	if left, _ := e.st.Inbox(true); len(left) != 0 {
		t.Fatalf("still waiting: %+v", left)
	}
}

// A chat's resources summary rides its thread event: one comes when the summary changes (a
// state change, a resource gone), not with every resource update.
func TestResourceSummaryThreadEvent(t *testing.T) {
	e := newTestEngine(t)
	pr := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(pr); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: pr.ID, Kind: "chat", Title: "c", Status: "idle"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	summaries := func() []string {
		evs, _ := e.st.Events(pr.ID, th.ID, 0, 0)
		var out []string
		for _, ev := range evs {
			if ev.Type != "thread" {
				continue
			}
			var x store.Thread
			_ = json.Unmarshal(ev.Payload, &x)
			s := "-"
			for _, r := range x.Resources {
				s = r.Kind + ":" + r.State
			}
			out = append(out, s)
		}
		return out
	}
	const m = "m_1" // (a machine's report; this server's own come from its VM manager)
	e.res.mu.Lock()
	e.res.get(m).at = time.Now()
	e.res.mu.Unlock()
	r := Resource{ID: ResourceID(th.ID, KindDocker), Kind: KindDocker, ThreadID: th.ID, ProjectID: pr.ID, MachineID: m, State: ResStarting}
	e.resourceChanged(m, r)
	e.resourceChanged(m, r) // (same state: no thread event)
	r.State = ResRunning
	e.resourceChanged(m, r)
	e.resourceGone(m, r.ID)
	if got := strings.Join(summaries(), " "); got != "docker:starting docker:running -" {
		t.Fatalf("thread events' summaries: %q", got)
	}
}

// A failed VM image build is a failed shared item, with its reason; Set up again (and Prepare
// now) tries again at once, not after the pause a chat's start keeps to.
func TestSharedFailed(t *testing.T) {
	e := newTestEngine(t)
	t.Cleanup(chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierVM}))
	f := chatvmtest.New()
	cfg, err := e.vmConfig()
	if err != nil {
		t.Fatal(err)
	}
	var builds atomic.Int32
	cfg.Units, cfg.Dial, cfg.User, cfg.Group = f, f.Dial, "", ""
	cfg.Build = func(context.Context, chatvm.BuildSpec, func(string)) error {
		builds.Add(1)
		return errors.New("no room left on the disk")
	}
	if e.vms, err = chatvm.New(cfg); err != nil {
		t.Fatal(err)
	}
	if err := e.vms.Prepare(context.Background()); err == nil {
		t.Fatal("built")
	}
	items := VMShared(e.vms, e.vms.Users(), store.LocalMachine, "here")
	if len(items) != 1 || items[0].Kind != "docker-image" || items[0].State != "failed" || !strings.Contains(items[0].Reason, "no room") {
		t.Fatalf("items: %+v", items)
	}
	_ = e.vms.Prepare(context.Background()) // (a chat's start: the failure stands for a while)
	if n := builds.Load(); n != 1 {
		t.Fatalf("%d builds", n)
	}
	e.vms.RetryPrepare() // (Set up again)
	_ = e.vms.Prepare(context.Background())
	if n := builds.Load(); n != 2 {
		t.Fatalf("%d builds after Set up again", n)
	}
}
