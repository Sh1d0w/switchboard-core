package store

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// opConv makes a conversation in scope.
func opConv(t *testing.T, s *Store, scope, chat string) *OpConversation {
	t.Helper()
	c := &OpConversation{Scope: scope, Chat: chat}
	if err := s.CreateOpConversation(c); err != nil {
		t.Fatal(err)
	}
	return c
}

func opEvent(t *testing.T, s *Store, c *OpConversation, typ, payload string, refs ...OpRef) *Event {
	t.Helper()
	ev := &Event{ProjectID: c.Scope, ThreadID: c.ID, Type: typ, Payload: json.RawMessage(payload)}
	if err := s.AppendOpEvents([]*Event{ev}, [][]OpRef{refs}); err != nil {
		t.Fatal(err)
	}
	return ev
}

func opPayload(t *testing.T, s *Store, id int64) map[string]any {
	t.Helper()
	var p string
	if err := s.db.QueryRow(`SELECT payload FROM op_events WHERE id=?`, id).Scan(&p); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(p), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func opProposal(t *testing.T, s *Store, c *OpConversation, kind, targetType, targetID, targetProject string) *OpProposal {
	t.Helper()
	p := &OpProposal{ConversationID: c.ID, Scope: c.Scope, Kind: kind, Title: "Change it",
		Target:  OpTarget{Type: targetType, ID: targetID, Name: "Its name"},
		Changes: []OpChange{{Field: "f", Label: "F", Before: "a", After: "b"}}, Effects: []string{"one"},
		TargetProject: targetProject, Plan: json.RawMessage(`{"x":1}`), Expires: now() + 1000}
	if err := s.AddOpProposal(p, 2); err != nil {
		t.Fatal(err)
	}
	return p
}

// A conversation's record: made, titled once by its first message, running, and listed newest
// first with its waiting proposals counted.
func TestOpConversations(t *testing.T) {
	s := testStore(t)
	a := opConv(t, s, "", "")
	b := opConv(t, s, "pj_1", "t1")
	if err := s.TouchOpConversation(a.ID, "first"); err != nil {
		t.Fatal(err)
	}
	if err := s.TouchOpConversation(a.ID, "second"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOpRunning(b.ID, true); err != nil {
		t.Fatal(err)
	}
	opProposal(t, s, b, "set_project_effort", "project", "pj_1", "pj_1")
	if _, err := s.db.Exec(`UPDATE op_conversations SET updated=1 WHERE id=?`, b.ID); err != nil { // (older, whatever the clock says)
		t.Fatal(err)
	}
	got, err := s.OpConversation(a.ID)
	if err != nil || got.Title != "first" || !strings.HasPrefix(got.ID, "op_") {
		t.Fatalf("conversation = %+v, %v; want titled by its first message", got, err)
	}
	list, err := s.OpConversations(50)
	if err != nil || len(list) != 2 || list[0].ID != a.ID {
		t.Fatalf("list = %+v, %v; want the touched one first", list, err)
	}
	if list[1].Waiting != 1 || !list[1].Running || list[1].Chat != "t1" {
		t.Fatalf("b = %+v, want running, its chat and 1 waiting", list[1])
	}
	run, err := s.OpRunningConversations()
	if err != nil || len(run) != 1 || run[0].ID != b.ID {
		t.Fatalf("running = %+v, %v", run, err)
	}
	if _, err := s.OpConversation("op_none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v, want ErrNotFound", err)
	}
}

// Operator's events have their own id sequence, page as a chat's do, and stay out of the
// chats' event table.
func TestOpEventsOwnSequence(t *testing.T) {
	s := testStore(t)
	c := opConv(t, s, "", "")
	var ids []int64
	for i := range 5 {
		ev := opEvent(t, s, c, "assistant_text", `{"text":"`+strings.Repeat("x", i)+`"}`)
		ids = append(ids, ev.ID)
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			t.Fatalf("ids %v don't increase", ids)
		}
	}
	if last, err := s.LastOpEventID(); err != nil || last != ids[4] {
		t.Fatalf("last = %d, %v; want %d", last, err, ids[4])
	}
	page, err := s.OpEvents(c.ID, EventsQuery{Last: 2, Before: ids[4]})
	if err != nil || len(page) != 2 || page[0].ID != ids[2] || page[1].ID != ids[3] {
		t.Fatalf("last 2 before the newest = %+v, %v", page, err)
	}
	if page[0].ThreadID != c.ID || page[0].ProjectID != "" {
		t.Fatalf("envelope = %+v: want thread_id the conversation, project_id its scope", page[0])
	}
	since, err := s.OpEvents(c.ID, EventsQuery{Since: ids[2]})
	if err != nil || len(since) != 2 {
		t.Fatalf("since = %d events, %v; want 2", len(since), err)
	}
	stream, err := s.OpStreamEvents(ids[0], 10)
	if err != nil || len(stream) != 4 {
		t.Fatalf("stream = %d events, %v; want 4", len(stream), err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the chats' events table has %d rows, %v; want none", n, err)
	}
}

// The model's messages keep their order; messages sent during a turn wait in the queue and are
// taken once.
func TestOpMessagesAndQueue(t *testing.T) {
	s := testStore(t)
	c := opConv(t, s, "", "")
	ms := []*OpMessage{{Body: json.RawMessage(`{"role":"user","text":"hi"}`)}, {Body: json.RawMessage(`{"role":"assistant","text":"hello"}`)}}
	if err := s.AppendOpMessages(c.ID, ms); err != nil {
		t.Fatal(err)
	}
	got, err := s.OpMessages(c.ID, ms[0].ID)
	if err != nil || len(got) != 1 || !strings.Contains(string(got[0].Body), "hello") {
		t.Fatalf("after the first = %+v, %v", got, err)
	}
	for _, text := range []string{"one", "two"} {
		if err := s.QueueOpMessage(c.ID, OpQueued{Text: text}, 100); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.QueueOpMessage(c.ID, OpQueued{Text: "three"}, 2); !errors.Is(err, ErrOpQueueFull) {
		t.Errorf("a third message with room for two: %v", err)
	}
	if err := s.QueueOpMessage("op_none", OpQueued{Text: "x"}, 2); !errors.Is(err, ErrNotFound) {
		t.Errorf("a message to no conversation: %v", err)
	}
	q, err := s.TakeOpQueue(c.ID)
	if err != nil || len(q) != 2 || q[0].Text != "one" || q[1].Text != "two" {
		t.Fatalf("queue = %+v, %v", q, err)
	}
	if q, _ := s.TakeOpQueue(c.ID); len(q) != 0 {
		t.Fatalf("taken twice: %+v", q)
	}
}

// At most two proposals wait per conversation; one is answered once, with an audit row; how it
// ended is told to Operator once.
func TestOpProposalLifecycle(t *testing.T) {
	s := testStore(t)
	c := opConv(t, s, "", "")
	a := opProposal(t, s, c, "set_model_label", "model", "pv/m", "")
	opProposal(t, s, c, "set_model_label", "model", "pv/n", "")
	third := &OpProposal{ConversationID: c.ID, Kind: "set_model_label", Plan: json.RawMessage(`{}`)}
	if err := s.AddOpProposal(third, 2); !errors.Is(err, ErrOpTooManyWaiting) {
		t.Fatalf("a third waiting: %v, want ErrOpTooManyWaiting", err)
	}
	if err := s.AddOpProposal(&OpProposal{ConversationID: "op_gone", Plan: json.RawMessage(`{}`)}, 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("for a conversation that's gone: %v, want ErrNotFound", err)
	}
	p, err := s.ResolveOpProposal(a.ID, OpApplied, "approve", "", "")
	if err != nil || p.State != OpApplied || p.Resolved == 0 {
		t.Fatalf("resolved = %+v, %v", p, err)
	}
	if _, err := s.ResolveOpProposal(a.ID, OpDenied, "deny", "", ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("answered twice: %v, want ErrConflict", err)
	}
	if _, err := s.ResolveOpProposal("opp_none", OpDenied, "deny", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no such proposal: %v, want ErrNotFound", err)
	}
	audit, err := s.OpAuditOf(a.ID)
	if err != nil || len(audit) != 1 || audit[0].Answer != "approve" || audit[0].Outcome != OpApplied {
		t.Fatalf("audit = %+v, %v", audit, err)
	}
	untold, err := s.OpUntold(c.ID)
	if err != nil || len(untold) != 1 || untold[0].ID != a.ID {
		t.Fatalf("untold = %+v, %v", untold, err)
	}
	if err := s.MarkOpTold([]string{a.ID}); err != nil {
		t.Fatal(err)
	}
	if untold, _ := s.OpUntold(c.ID); len(untold) != 0 {
		t.Fatalf("told twice: %+v", untold)
	}
	due, err := s.OpWaitingBefore(now() + 2000)
	if err != nil || len(due) != 1 {
		t.Fatalf("expiring = %+v, %v; want the one still waiting", due, err)
	}
	waiting, err := s.OpProposals(OpWaiting)
	if err != nil || len(waiting) != 1 || waiting[0].Changes[0].After != "b" {
		t.Fatalf("waiting = %+v, %v", waiting, err)
	}
}

// Deleting a conversation takes its transcript, messages and proposals; a waiting proposal is
// audited as cancelled.
func TestDeleteOpConversations(t *testing.T) {
	s := testStore(t)
	a := opConv(t, s, "", "")
	b := opConv(t, s, "", "")
	opEvent(t, s, a, "user_message", `{"text":"hi"}`)
	opEvent(t, s, b, "user_message", `{"text":"hi"}`)
	p := opProposal(t, s, a, "set_model_label", "model", "pv/m", "")
	cancelled, _, err := s.DeleteOpConversations([]string{a.ID})
	if err != nil || len(cancelled) != 1 || cancelled[0].ID != p.ID {
		t.Fatalf("cancelled = %+v, %v", cancelled, err)
	}
	if audit, _ := s.OpAuditOf(p.ID); len(audit) != 1 || audit[0].Outcome != OpCancelled {
		t.Fatalf("audit = %+v, want a cancelled row", audit)
	}
	if _, err := s.OpConversation(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted conversation: %v", err)
	}
	if evs, _ := s.OpEvents(b.ID, EventsQuery{}); len(evs) != 1 {
		t.Fatalf("the other conversation lost its events: %+v", evs)
	}
	if _, _, err := s.DeleteOpConversations(nil); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.OpConversations(50); len(list) != 0 {
		t.Fatalf("after deleting all: %+v", list)
	}
}

// Deleting a chat removes what Operator stored of it: the tool steps that read it keep their
// place as "removed" lines, the model's copy of their results goes too, a waiting proposal about
// it is cancelled, and a conversation opened about it forgets it.
func TestDeleteChatReachesOperator(t *testing.T) {
	s := testStore(t)
	p := &Project{Name: "P"}
	if err := s.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &Thread{ProjectID: p.ID, Kind: "chat", Title: "Booking"}
	if err := s.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	c := opConv(t, s, p.ID, th.ID)
	ref := OpRef{ProjectID: p.ID, ChatID: th.ID}
	user := opEvent(t, s, c, "user_message", `{"text":"why?","chat":"`+th.ID+`"}`)
	read := opEvent(t, s, c, "tool_call", `{"id":"c1","title":"Read transcript · Booking","kind":"operator","status":"completed","input":"{}","output":"SECRET TRANSCRIPT"}`, ref)
	other := opEvent(t, s, c, "tool_call", `{"id":"c2","title":"List machines","kind":"operator","status":"completed","input":"{}","output":"pier"}`)
	m := &OpMessage{Body: json.RawMessage(`{"role":"tool","text":"SECRET TRANSCRIPT","call_id":"c1"}`), Refs: []OpRef{ref}}
	if err := s.AppendOpMessages(c.ID, []*OpMessage{m}); err != nil {
		t.Fatal(err)
	}
	prop := opProposal(t, s, c, "stop_chat", "chat", th.ID, p.ID)
	if _, err := s.DeleteThreads([]string{th.ID}); err != nil {
		t.Fatal(err)
	}
	got := opPayload(t, s, read.ID)
	if got["title"] != opRemovedChat || got["output"] != "" || got["input"] != "" || got["id"] != "c1" || got["status"] != "completed" {
		t.Fatalf("the step that read it = %v, want a removed line in its place", got)
	}
	if got := opPayload(t, s, other.ID); got["output"] != "pier" {
		t.Fatalf("a step about something else = %v, want it kept", got)
	}
	if got := opPayload(t, s, user.ID); got["chat"] != nil || got["text"] != "why?" {
		t.Fatalf("the message about it = %v, want its chat dropped", got)
	}
	msgs, _ := s.OpMessages(c.ID, 0)
	if len(msgs) != 1 || strings.Contains(string(msgs[0].Body), "SECRET") || !strings.Contains(string(msgs[0].Body), opRemovedChat) {
		t.Fatalf("the model's copy = %+v, want the removed line", msgs)
	}
	pp, _ := s.OpProposal(prop.ID)
	if pp.State != OpCancelled || pp.Target.Name != "" {
		t.Fatalf("proposal about it = %+v, want cancelled without its name", pp)
	}
	if cc, _ := s.OpConversation(c.ID); cc.Chat != "" {
		t.Fatalf("conversation still names the chat: %+v", cc)
	}
	var refs int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM op_refs WHERE chat_id=?`, th.ID).Scan(&refs); err != nil || refs != 0 {
		t.Fatalf("%d refs to the chat left, %v", refs, err)
	}
}

// Deleting a project removes its conversations whole, and what other (server) conversations
// stored of it: their records become "removed" lines, proposals about it are cancelled without
// its name, and the audit forgets it.
func TestDeleteProjectReachesOperator(t *testing.T) {
	s := testStore(t)
	p := &Project{Name: "Harbor"}
	if err := s.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	own := opConv(t, s, p.ID, "")
	opEvent(t, s, own, "user_message", `{"text":"hi"}`)
	server := opConv(t, s, "", "")
	ref := OpRef{ProjectID: p.ID}
	settings := opEvent(t, s, server, "tool_call", `{"id":"c1","title":"Project settings · Harbor","kind":"operator","status":"completed","input":"{}","output":"Harbor's settings"}`, ref)
	post := opEvent(t, s, server, "op_feed_post", `{"item_id":"fi_1","project_id":"`+p.ID+`","kind":"reminder","title":"Check Harbor"}`, ref)
	prop := opProposal(t, s, server, "set_project_effort", "project", p.ID, p.ID)
	if _, err := s.ResolveOpProposal(prop.ID, OpApplied, "approve", "", ""); err != nil {
		t.Fatal(err)
	}
	waiting := opProposal(t, s, server, "set_project_stage", "project", p.ID, p.ID)
	if _, err := s.DeleteProject(p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpConversation(own.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("its own conversation: %v, want gone", err)
	}
	if evs, _ := s.OpEvents(own.ID, EventsQuery{}); len(evs) != 0 {
		t.Fatalf("its own conversation's events: %+v", evs)
	}
	if got := opPayload(t, s, settings.ID); got["title"] != opRemovedProject || got["output"] != "" {
		t.Fatalf("a read of it = %v", got)
	}
	if got := opPayload(t, s, post.ID); got["project_id"] != "" || got["title"] != opRemovedProject || got["kind"] != "reminder" {
		t.Fatalf("a post to it = %v", got)
	}
	w, _ := s.OpProposal(waiting.ID)
	if w.State != OpCancelled || w.Target.ID != "" || w.Target.Name != "" {
		t.Fatalf("waiting proposal = %+v, want cancelled without its target", w)
	}
	if a, _ := s.OpProposal(prop.ID); a.State != OpApplied || a.Target.Name != "" {
		t.Fatalf("applied proposal = %+v, want applied, its name gone", a)
	}
	if audit, _ := s.OpAuditOf(prop.ID); len(audit) != 0 {
		t.Fatalf("audit = %+v, want the project's rows gone", audit)
	}
}

// Operator's requests count toward its daily tokens and show as their own row of the usage
// report.
func TestOpUsage(t *testing.T) {
	s := testStore(t)
	for _, u := range []Usage{
		{ThreadID: "op_1", ModelID: "pv/m", Input: 100, Cached: 20, CacheWrite: 5, Output: 10},
		{ProjectID: "pj_1", ThreadID: "t1", ModelID: "pv/m", Input: 1000, Output: 100},
	} {
		if err := s.AddUsage(u); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.OpTokensSince(0); err != nil || n != 135 {
		t.Fatalf("Operator's tokens = %d, %v; want 135", n, err)
	}
	// (read before every step: by its own index, not through every chat's usage of the day)
	var plan string
	rows0, err := s.db.Query(`EXPLAIN QUERY PLAN SELECT SUM(input+cached+cache_write+output) FROM usage WHERE ts>=? AND project_id='' AND thread_id LIKE 'op\_%' ESCAPE '\'`, 0)
	if err != nil {
		t.Fatal(err)
	}
	for rows0.Next() {
		var a, b, c int
		var detail string
		if err := rows0.Scan(&a, &b, &c, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	rows0.Close()
	if !strings.Contains(plan, "usage_no_project") {
		t.Errorf("Operator's tokens are read by: %s", plan)
	}
	rows, err := s.UsageSince(0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("usage = %+v, %v", rows, err)
	}
	for _, r := range rows {
		if r.Operator != (r.ProjectID == "") {
			t.Fatalf("row %+v: operator should mark Operator's own", r)
		}
	}
}
