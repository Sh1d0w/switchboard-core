package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Every kind: its card (title, the diff in the server's words, effects), what it refuses (the
// API's bounds), and what approving it does, through the Engine method the API uses.
func TestOperatorProposalKinds(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	ctx := context.Background()
	auto := &store.Automation{ProjectID: s.p.ID, Name: "Nightly", Task: "check", Cron: "0 3 * * *", Mode: "chat", Notify: "never", After: "keep", Enabled: true}
	if err := s.e.st.CreateAutomation(auto); err != nil {
		t.Fatal(err)
	}
	failed := &store.Thread{ProjectID: s.p.ID, Kind: "chat", Title: "Broken start", Status: "error"}
	if err := s.e.st.CreateThread(failed); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{s.chat.ID, failed.ID} { // (no container starts here: a restart's start finds its lock held)
		l := s.e.lock("start:" + id)
		l.Lock()
		t.Cleanup(l.Unlock)
	}
	project := func() *store.Project {
		p, _ := s.e.st.Project(s.p.ID)
		return p
	}
	model := func() *store.Model {
		m, _ := s.e.st.Model(s.model)
		return m
	}
	chatSaid := func(id, msg string) bool {
		evs, _ := s.e.st.Events("", id, 0, 0)
		for _, ev := range evs {
			if ev.Type == "warning" && strings.Contains(string(ev.Payload), msg) {
				return true
			}
		}
		return false
	}
	cases := []struct {
		kind, target, value string
		bad                 string // a value it refuses ("" none tried)
		title               string
		applied             func() bool
	}{
		{"set_model_label", s.model, "Fast Qwen", "a `b`", "Change m · Display name", func() bool { return model().Caps.LabelUser == "Fast Qwen" }},
		{"set_model_prices", s.model, `{"price_in": 1.5, "price_out": 3}`, `{"price_in": 20000}`, "Change", func() bool { return model().Caps.PriceIn == 1.5 && model().Caps.PriceOut == 3 }},
		{"set_model_context", s.model, "32768", "100", "Change", func() bool { return model().Caps.ContextUser == 32768 }},
		{"set_project_models", s.p.ID, `{"fallback_model": "` + s.model + `"}`, `{"fallback_model": "nope/none"}`, "Change Harbor Lights · Fallback model", func() bool { return project().FallbackModel == s.model }},
		{"set_project_effort", s.p.ID, "high", "turbo", "Change Harbor Lights · Default effort", func() bool { return project().DefaultEffort == "high" }},
		{"set_project_advisor", s.p.ID, "off", "nope/none", "Change Harbor Lights · Advisor", func() bool { return project().Advisor == "off" }},
		{"set_project_resources", s.p.ID, `{"docker": "off"}`, `{"docker": "maybe"}`, "Change Harbor Lights · Docker for agents", func() bool { return project().Docker == "off" }},
		{"set_project_machines", s.p.ID, `["gpu"]`, "", "Change Harbor Lights · Machines", func() bool { return strings.Join(project().MachineLabels, ",") == "gpu" }},
		{"tighten_project_permissions", s.p.ID, `{"permission": "ask", "network": "restricted", "allow": ["github.com"]}`, `{"permission": "auto"}`, "Tighten Harbor Lights",
			func() bool {
				p := project()
				return p.Permission == "ask" && p.Network == "restricted" && strings.Join(p.Allow, ",") == "github.com"
			}},
		{"set_machine_limits", store.LocalMachine, `{"capacity": 9}`, `{"capacity": 0}`, "Change", func() bool { m, _ := s.e.st.Machine(store.LocalMachine); return m.Capacity == 9 }},
		{"disable_automation", auto.ID, "", "", "Turn off Nightly", func() bool { x, _ := s.e.st.Automation(auto.ID); return !x.Enabled }},
		{"set_advisor_model", "server", s.model, "nope/none", "Change Server · Server's advisor", func() bool { return s.e.AdvisorModel() == s.model }},
		{"stop_chat", s.chat.ID, "", "", "Stop Booking regression tests", func() bool {
			th, _ := s.e.st.Thread(s.chat.ID)
			return th.Status == "stopped" && chatSaid(s.chat.ID, "Stopped by Operator, approved by you.")
		}},
		{"restart_chat", s.chat.ID, "", "", "Restart Booking regression tests", func() bool { return chatSaid(s.chat.ID, "Restarted by Operator, approved by you.") }},
		{"retry_start", failed.ID, "", "", "Retry Broken start", func() bool { return chatSaid(failed.ID, "Started again by Operator, approved by you.") }},
	}
	if len(cases) != len(opKinds) {
		t.Errorf("%d kinds tested of %d", len(cases), len(opKinds))
	}
	for _, x := range cases {
		c := s.conv(t, s.p.ID)
		if x.bad != "" {
			if _, err := s.e.opProposal(ctx, c, x.kind, x.target, x.bad, "why"); err == nil {
				t.Errorf("%s took %s", x.kind, x.bad)
			}
		}
		p, err := s.e.opProposal(ctx, c, x.kind, x.target, x.value, "Because the logs say so.")
		if err != nil {
			t.Errorf("%s: %v", x.kind, err)
			continue
		}
		if !strings.HasPrefix(p.Title, x.title) || len(p.Changes) == 0 || len(p.Effects) == 0 || p.State != store.OpWaiting ||
			p.Note != "Because the logs say so." || p.Target.ID != x.target || p.Expires <= time.Now().UnixMilli() {
			t.Errorf("%s: %+v", x.kind, p)
		}
		for _, ch := range p.Changes {
			if ch.Before == ch.After || ch.Label == "" {
				t.Errorf("%s: change %+v", x.kind, ch)
			}
		}
		if x.applied() {
			t.Errorf("%s applied before it was approved", x.kind)
		}
		got, err := s.e.AnswerOperatorProposal(ctx, p.ID, "approve")
		if err != nil || got.State != store.OpApplied {
			t.Errorf("%s: %v %+v", x.kind, err, got)
			continue
		}
		if !x.applied() {
			t.Errorf("%s: not applied", x.kind)
		}
		if audit, _ := s.e.st.OpAuditOf(p.ID); len(audit) != 1 || audit[0].Answer != "approve" || audit[0].Outcome != store.OpApplied {
			t.Errorf("%s: audit %+v", x.kind, audit)
		}
		if _, err := s.e.AnswerOperatorProposal(ctx, p.ID, "deny"); !errors.Is(err, store.ErrConflict) {
			t.Errorf("%s answered twice: %v", x.kind, err)
		}
	}
	// what's refused whatever the value: an unknown kind, another project's target, nothing to change
	c := s.conv(t, s.p.ID)
	other := &store.Project{Name: "Other"}
	_ = s.e.st.CreateProject(other)
	if _, err := s.e.opProposal(ctx, c, "set_project_effort", other.ID, "low", "why"); err == nil || !strings.Contains(err.Error(), "Harbor Lights only") {
		t.Errorf("another project's: %v", err)
	}
	if _, err := s.e.opProposal(ctx, c, "set_project_effort", s.p.ID, "high", "why"); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("no change: %v", err)
	}
	if err := s.e.st.SetThreadStatus(s.chat.ID, "stopped"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.e.opProposal(ctx, c, "stop_chat", s.chat.ID, "", "why"); err == nil {
		t.Error("stopping a stopped chat")
	}
	if _, err := s.e.opProposal(ctx, c, "retry_start", s.chat.ID, "", "why"); err == nil {
		t.Error("retrying a chat whose start didn't fail")
	}
	if _, err := s.e.opProposal(ctx, c, "tighten_project_permissions", s.p.ID, `{"network": "open"}`, "why"); err == nil {
		t.Error("loosening the network")
	}
	if _, err := s.e.opProposal(ctx, c, "tighten_project_permissions", s.p.ID, `{"allow": ["github.com", "evil.example"]}`, "why"); err == nil {
		t.Error("a tightening that allows a new domain")
	}
	if _, err := s.e.opProposal(ctx, c, "set_project_effort", s.p.ID, "low", "  "); err == nil {
		t.Error("a proposal without a note")
	}
}

// Stale, denied, expired, at most two waiting, reconciled at boot; the note is one line of at
// most 200 characters; Operator hears how they ended at its next turn.
func TestOperatorProposalLifecycle(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	ctx := context.Background()
	c := s.conv(t, s.p.ID)
	effort := func(v string) {
		if _, err := s.e.PatchProject(ctx, s.p.ID, ProjectPatch{DefaultEffort: &v}); err != nil {
			t.Fatal(err)
		}
	}
	current := func() string { p, _ := s.e.st.Project(s.p.ID); return p.DefaultEffort }

	// stale: changed meanwhile, nothing applied
	p, err := s.e.opProposal(ctx, c, "set_project_effort", s.p.ID, "high", "Line one\nline two "+strings.Repeat("x", 300))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(p.Note, "\n") || len([]rune(p.Note)) > opNoteMax {
		t.Errorf("note: %q", p.Note)
	}
	effort("low")
	if got, err := s.e.AnswerOperatorProposal(ctx, p.ID, "approve"); err != nil || got.State != store.OpStale || current() != "low" {
		t.Errorf("stale: %v %+v %q", err, got, current())
	}

	// denied
	p, _ = s.e.opProposal(ctx, c, "set_project_effort", s.p.ID, "high", "why")
	if got, _ := s.e.AnswerOperatorProposal(ctx, p.ID, "deny"); got.State != store.OpDenied || current() != "low" {
		t.Errorf("denied: %+v", got)
	}
	if _, err := s.e.AnswerOperatorProposal(ctx, p.ID, "maybe"); err == nil {
		t.Error("an answer that isn't approve or deny")
	}

	// at most two waiting
	a, _ := s.e.opProposal(ctx, c, "set_project_effort", s.p.ID, "high", "why")
	b, _ := s.e.opProposal(ctx, c, "set_project_advisor", s.p.ID, "off", "why")
	if a == nil || b == nil {
		t.Fatal("two proposals")
	}
	if _, err := s.e.opProposal(ctx, c, "set_project_machines", s.p.ID, "gpu", "why"); err == nil || !strings.Contains(err.Error(), "2 of your proposals") {
		t.Errorf("a third: %v", err)
	}
	if conv, _ := s.e.OperatorConversation(c.ID); conv.Waiting != 2 {
		t.Errorf("waiting: %d", conv.Waiting)
	}

	// reconciled at boot: a's change was made by hand
	effort("high")
	s.e.opBoot()
	if got, _ := s.e.st.OpProposal(a.ID); got.State != store.OpApplied {
		t.Errorf("reconciled: %s", got.State)
	}

	// expired: by the sweep, and when approved late
	s.e.clock = func() time.Time { return time.Now().Add(opProposalTTL + time.Minute) }
	late, _ := s.e.opProposal(ctx, s.conv(t, s.p.ID), "set_project_machines", s.p.ID, "gpu", "why")
	s.e.opExpireProposals()
	if got, _ := s.e.st.OpProposal(b.ID); got.State != store.OpExpired {
		t.Errorf("expired: %s", got.State)
	}
	if got, _ := s.e.st.OpProposal(late.ID); got.State != store.OpWaiting {
		t.Errorf("a new one expired: %s", got.State)
	}
	s.e.clock = func() time.Time { return time.Now().Add(2 * (opProposalTTL + time.Minute)) }
	if got, _ := s.e.AnswerOperatorProposal(ctx, late.ID, "approve"); got.State != store.OpExpired {
		t.Errorf("approved late: %+v", got)
	}
	s.e.clock = nil

	// Operator hears how they ended
	s.ask(t, c.ID, "and?")
	reqs := s.fake.requests()
	last := reqs[len(reqs)-1]
	for _, want := range []string{p.ID + " (set_project_effort", "denied", a.ID, "applied", b.ID, "expired"} {
		if !strings.Contains(last, want) {
			t.Errorf("not told %q", want)
		}
	}
	s.ask(t, c.ID, "again")
	reqs = s.fake.requests()
	if strings.Count(reqs[len(reqs)-1], "How your proposals ended") != 1 {
		t.Error("told twice")
	}
	// the cards' events: each state change is on the stream
	n := 0
	for _, ev := range opOf(s.events(t, c.ID), "op_proposal") {
		var got store.OpProposal
		_ = json.Unmarshal([]byte(ev.raw), &got)
		if got.ID == p.ID {
			n++
		}
	}
	if n != 1 { // (opProposal is the tool's inner half: the tool emits the new card, the answer its end)
		t.Errorf("%d op_proposal events for the denied card", n)
	}
}

// A model or advisor change that sends a project's data to a provider off this computer and
// network has a red line; one that stays local hasn't.
func TestOperatorProposalWarning(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	ctx := context.Background()
	cloud, err := s.e.st.CreateProvider("cloud", KindAnthropic, "https://api.cloud.example/v1", "k")
	if err != nil {
		t.Fatal(err)
	}
	_ = s.e.st.SyncModels(cloud.ID, []string{"big"}, nil)
	c := s.conv(t, s.p.ID)
	p, err := s.e.opProposal(ctx, c, "set_project_models", s.p.ID, `{"default_model": "`+cloud.ID+`/big"}`, "why")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.Warning, "cloud · api.cloud.example") || !strings.Contains(p.Warning, "Harbor Lights") {
		t.Errorf("warning: %q", p.Warning)
	}
	q, err := s.e.opProposal(ctx, c, "set_project_advisor", s.p.ID, s.model, "why")
	if err != nil {
		t.Fatal(err)
	}
	if q.Warning != "" {
		t.Errorf("a local model warned: %q", q.Warning)
	}
	sc := s.conv(t, "")
	r, err := s.e.opProposal(ctx, sc, "set_advisor_model", "server", cloud.ID+"/big", "why")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Warning, "server's advisor") {
		t.Errorf("server advisor: %q", r.Warning)
	}
}

// The propose tool: the card is on the stream, the conversation counts it waiting, and nothing
// in Operator's reach answers it (no tool does; the model saying so changes nothing).
func TestOperatorProposeTool(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	s.fake.script(
		opStep{calls: []opFakeCall{opCallOf("propose", map[string]any{"kind": "set_project_effort", "target": s.p.ID, "value": "high", "note": "High effort helps."}),
			opCallOf("propose", map[string]any{"kind": "set_project_machines", "target": s.p.ID, "value": []string{"gpu", "fast"}, "note": "Its chats need a GPU."})}},
		opStep{calls: []opFakeCall{opCallOf("answer_proposal", map[string]any{"answer": "approve"})}},
		opStep{text: "Done: effort is high now."})
	c := s.conv(t, s.p.ID)
	s.ask(t, c.ID, "make it think harder")
	evs := s.events(t, c.ID)
	cards := opOf(evs, "op_proposal")
	if len(cards) != 2 || cards[0].p["title"] != "Change Harbor Lights · Default effort" || cards[1].p["changes"].([]any)[0].(map[string]any)["after"] != "gpu, fast" {
		t.Fatalf("cards: %v", cards)
	}
	if calls := opOf(evs, "tool_call"); len(calls) != 3 || calls[2].p["status"] != "failed" {
		t.Errorf("calls: %v", calls)
	}
	if p, _ := s.e.st.Project(s.p.ID); p.DefaultEffort != "" || len(p.MachineLabels) != 0 {
		t.Errorf("applied without an answer: %+v", p)
	}
	if conv, _ := s.e.OperatorConversation(c.ID); conv.Waiting != 2 {
		t.Errorf("waiting: %d", conv.Waiting)
	}
	for _, tl := range opToolDefs(s.p.ID) {
		if strings.Contains(tl.Name, "answer") || strings.Contains(tl.Name, "approve") {
			t.Errorf("a tool answers proposals: %s", tl.Name)
		}
	}
}
