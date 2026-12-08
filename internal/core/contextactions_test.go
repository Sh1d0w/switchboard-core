package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// contextChat is a chat whose agent had a conversation: a session, and a transcript.
func contextChat(t *testing.T, e *Engine, kind, parent string) *store.Thread {
	t.Helper()
	ps, _ := e.st.Projects()
	var p *store.Project
	if len(ps) > 0 {
		p = &ps[0]
	} else {
		pv, _ := e.st.CreateProvider("local", "openai-compatible", "http://127.0.0.1:1/v1", "")
		_ = e.st.SyncModels(pv.ID, []string{"m"}, nil)
		p = &store.Project{Name: "demo", DefaultModel: pv.ID + "/m"}
		if err := e.st.CreateProject(p); err != nil {
			t.Fatal(err)
		}
	}
	th := &store.Thread{ProjectID: p.ID, Kind: kind, ParentID: parent, ModelID: p.DefaultModel, Status: "idle"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetThreadField(th.ID, "session_id", "ses_old")
	e.Emit(th.ProjectID, th.ID, "user_message", map[string]string{"text": "OLDWORDS from before"}, false)
	e.Emit(th.ProjectID, th.ID, "assistant_text", map[string]string{"text": "OLDREPLY"}, false)
	th, _ = e.st.Thread(th.ID)
	return th
}

func eventTypes(t *testing.T, e *Engine, th *store.Thread) []string {
	t.Helper()
	evs, err := e.st.Events(th.ProjectID, th.ID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		out = append(out, ev.Type)
	}
	return out
}

func countOf(list []string, s string) (n int) {
	for _, x := range list {
		if x == s {
			n++
		}
	}
	return n
}

// A chat whose agent isn't running: /clear is the server's alone. The session to resume
// goes, so does a handoff brief still waiting, the transcript is marked, and what the agent
// is told on a later handoff starts at the mark.
func TestClearContextOfAChatNotRunning(t *testing.T) {
	e := newTestEngine(t)
	th := contextChat(t, e, "chat", "")
	_ = e.st.PutMail(&store.Mail{ThreadID: th.ID, FromThread: "system", Kind: "system", Body: e.handoffBrief(th.ID)})
	if !strings.Contains(e.handoffBrief(th.ID), "OLDWORDS") {
		t.Fatal("the brief before the clear lacks the conversation")
	}
	e.statsMu.Lock()
	e.stats[th.ID] = ChatStats{Model: th.ModelID, Context: 50_000, Limit: 100_000, Compact: 2}
	e.statsMu.Unlock()
	_ = e.st.SetTodos(th.ID, []byte(`[{"content":"old step","status":"pending","priority":"low"}]`))

	res, err := e.ClearContext(th.ID)
	if err != nil || res.AfterTurn {
		t.Fatalf("clear: %+v %v", res, err)
	}
	if items := e.todosOf(th); len(items) != 0 {
		t.Errorf("todos after the clear: %+v", items)
	}
	if n := countOf(eventTypes(t, e, th), "todo_update"); n != 1 {
		t.Errorf("%d todo_update events", n)
	}
	if cur, _ := e.st.Thread(th.ID); cur.SessionID != "" {
		t.Errorf("the session to resume is still %q", cur.SessionID)
	}
	if n, _ := e.st.PendingMail(th.ID); n != 0 {
		t.Errorf("%d messages still wait (the handoff brief carries the old conversation)", n)
	}
	if n := countOf(eventTypes(t, e, th), contextCleared); n != 1 {
		t.Errorf("%d context_cleared lines", n)
	}
	if s, _ := e.Stats(th.ID); s.Context != 0 || s.Compact != 2 || !s.cleared {
		t.Errorf("stats after the clear %+v", s)
	}
	if b := e.handoffBrief(th.ID); b != "" {
		t.Errorf("the brief right after the clear: %q", b)
	}
	e.Emit(th.ProjectID, th.ID, "user_message", map[string]string{"text": "NEWWORDS"}, false)
	if b := e.handoffBrief(th.ID); !strings.Contains(b, "NEWWORDS") || strings.Contains(b, "OLDWORDS") || strings.Contains(b, "OLDREPLY") {
		t.Errorf("the brief after the clear: %q", b)
	}
	// nothing to compact: no session and no agent running
	if _, err := e.CompactContext(th.ID); !errors.Is(err, store.ErrConflict) {
		t.Errorf("compact after the clear: %v", err)
	}
	if _, err := e.ClearContext("nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an unknown chat: %v", err)
	}
}

// A running chat: the runner gets the commands, holds them while a turn runs, and reports
// back. A compaction is a turn of its own the server does nothing else for.
func TestContextActionsGoToTheRunner(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	lead := contextChat(t, e, "orchestrator", "")
	th := contextChat(t, e, "sub", lead.ID) // an agent: a turn that ends without reporting tells its parent
	rt, err := e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	runningBox(fake, e, th.ID)
	next := func(idle bool) (Command, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		q := "/next?idle=0"
		if idle {
			q = "/next?idle=1"
		}
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("GET", q, nil).WithContext(ctx))
		var c Command
		if rec.Code != 200 || json.NewDecoder(rec.Body).Decode(&c) != nil {
			return c, false
		}
		return c, true
	}
	events := func(evs ...string) {
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", "/events", strings.NewReader("["+strings.Join(evs, ",")+"]")))
		if rec.Code != 204 {
			t.Fatalf("events: %d %s", rec.Code, rec.Body)
		}
	}

	// idle: compacted now
	res, err := e.CompactContext(th.ID)
	if err != nil || res.AfterTurn {
		t.Fatalf("compact: %+v %v", res, err)
	}
	if _, err := e.CompactContext(th.ID); err != nil { // asked twice: one waits
		t.Fatal(err)
	}
	if c, ok := next(true); !ok || c.Type != "compact" {
		t.Fatalf("the runner got %+v %v", c, ok)
	}
	if c, ok := next(true); ok {
		t.Fatalf("a second command %+v", c)
	}
	// the compaction's turn: working, and back as it was after it
	_ = e.st.PutMail(&store.Mail{ThreadID: th.ID, FromThread: "user", Kind: "user", Body: "later"})
	events(`{"type":"run_started","payload":{"mail_ids":[],"compact":true}}`)
	if cur, _ := e.st.Thread(th.ID); cur.Status != "running" {
		t.Errorf("status while compacting %q", cur.Status)
	}
	if res, _ := e.CompactContext(th.ID); !res.AfterTurn {
		t.Error("a compaction under way isn't the chat at work")
	}
	next(true) // (that second compaction, taken)
	events(`{"type":"assistant_text","payload":{"text":"## Objective"}}`,
		`{"type":"run_finished","payload":{"stop_reason":"end_turn","compact":true}}`)
	if cur, _ := e.st.Thread(th.ID); cur.Status != "idle" {
		t.Errorf("status after compacting %q", cur.Status)
	}
	if n, _ := e.st.PendingMail(lead.ID); n != 0 {
		t.Error("the compaction's end told the parent its agent ended its turn silently")
	}
	if n, _ := e.st.PendingMail(th.ID); n != 1 {
		t.Error("the user's message waiting was taken by the compaction")
	}
	_ = e.st.DropMail(th.ID)

	// at work: the clear waits for the turn's end, and the transcript is marked when the
	// runner says the session was started afresh
	events(`{"type":"run_started","payload":{"mail_ids":[]}}`,
		`{"type":"todo_update","payload":{"call":"c1","items":[{"content":"OLDPLAN step","status":"in_progress","priority":"high"},{"content":"OLDPLAN done","status":"completed","priority":"low"}]}}`)
	res, err = e.ClearContext(th.ID)
	if err != nil || !res.AfterTurn {
		t.Fatalf("clear at work: %+v %v", res, err)
	}
	if cur, _ := e.st.Thread(th.ID); cur.SessionID != "" {
		t.Error("the session to resume stayed")
	}
	if c, ok := next(false); !ok || c.Type != "clear" {
		t.Fatalf("the busy runner got %+v %v", c, ok)
	}
	if n := countOf(eventTypes(t, e, th), contextCleared); n != 0 {
		t.Error("marked before the runner cleared it")
	}
	if len(e.todosOf(th)) != 2 {
		t.Error("the todo list went before the turn ended")
	}
	// the turn still at work rewrites its list before it ends: that one goes too
	events(`{"type":"todo_update","payload":{"call":"c2","items":[{"content":"OLDPLAN step","status":"completed","priority":"high"},{"content":"OLDPLAN next","status":"pending","priority":"low"}]}}`,
		`{"type":"run_finished","payload":{"stop_reason":"end_turn"}}`,
		`{"type":"session","payload":{"id":"ses_new"}}`,
		`{"type":"runner","payload":{"state":"cleared"}}`)
	types := eventTypes(t, e, th)
	if countOf(types, contextCleared) != 1 || types[len(types)-1] != contextCleared {
		t.Errorf("events %v", types)
	}
	// the list is emptied for every app (a todo_update with no items, before the line) and
	// for the agent: its instructions, read with every request, no longer list the items
	if items := e.todosOf(th); len(items) != 0 {
		t.Errorf("todos after the clear: %+v", items)
	}
	if raw, _ := e.st.Todos(th.ID); string(raw) != "[]" {
		t.Errorf("stored todos %s", raw)
	}
	if types[len(types)-2] != "todo_update" {
		t.Errorf("no todo_update before the line: %v", types)
	} else if evs, _ := e.st.RecentEvents(th.ID, []string{"todo_update"}, 1); len(evs) != 1 || !strings.Contains(string(evs[0].Payload), `"items":[]`) {
		t.Errorf("the last todo_update %s", evs[0].Payload)
	}
	md, err := os.ReadFile(filepath.Join(e.cfgDir(th.ID), "AGENTS.md"))
	if err != nil {
		t.Fatalf("the instructions weren't rewritten: %v", err)
	}
	if strings.Contains(string(md), "OLDPLAN") || strings.Contains(string(md), "Your open todos") {
		t.Error("the agent's instructions still list the cleared todos")
	}
	// a second ack writes nothing more
	events(`{"type":"runner","payload":{"state":"cleared"}}`)
	if n := countOf(eventTypes(t, e, th), "todo_update"); n != 3 {
		t.Errorf("%d todo_update events, want 3 (two of the turn, one of the clear)", n)
	}
	if cur, _ := e.st.Thread(th.ID); cur.SessionID != "ses_new" {
		t.Errorf("session %q", cur.SessionID)
	}
	// a fresh session: nothing to compact until the agent takes a step
	if _, err := e.CompactContext(th.ID); !errors.Is(err, store.ErrConflict) {
		t.Errorf("compact right after a clear: %v", err)
	}
}

// An older runner ignores commands it doesn't know: they wait for the renewed runner while
// the rest go through.
func TestOldRunnerKeepsTheNewCommands(t *testing.T) {
	rt := &threadRT{id: "t", ch: make(chan struct{})}
	rt.setOldRunner(true)
	rt.push(Command{Type: "compact"})
	rt.push(Command{Type: "cancel"})
	if c, ok := rt.popControl(); !ok || c.Type != "cancel" {
		t.Fatalf("got %+v %v", c, ok)
	}
	if c, ok := rt.popControl(); ok {
		t.Fatalf("the old runner got %+v", c)
	}
	if !rt.hasNewControl() {
		t.Fatal("the compaction is gone")
	}
	rt.setOldRunner(false) // renewed
	if c, ok := rt.popControl(); !ok || c.Type != "compact" {
		t.Fatalf("the new runner got %+v %v", c, ok)
	}
}

// A chat whose agent isn't running is started for /compact, and its runner gets it.
func TestCompactStartsAChatNotRunning(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	th := contextChat(t, e, "orchestrator", "")
	fake.update(func(s *fakeState) { // the base image the lean main chat runs on
		s.Images = append(s.Images, fakeImage{Ref: e.images.BaseTag(), Labels: map[string]string{"switchboard": "1"}})
	})
	if _, err := e.CompactContext(th.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for e.liveRuntime(th.ID) == nil || fake.box(containerName(th.ID)) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the chat wasn't started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	rt := e.liveRuntime(th.ID)
	if c, ok := rt.popControl(); !ok || c.Type != "compact" {
		t.Fatalf("its runner gets %+v %v", c, ok)
	}
}

// A skill named like an action can't be saved any more, but one saved before still lists,
// reads and deletes (the composer leaves it out; swbctl and the API still run it by name).
func TestSkillNamedLikeAnActionFromBefore(t *testing.T) {
	e := newTestEngine(t)
	p, _ := skillProject(t, e)
	if _, err := e.SaveSkill(p.ID, "", Skill{Name: "clear", Description: "d", Body: "b"}, ""); err == nil {
		t.Fatal("saved a skill named clear")
	}
	if _, err := e.SaveSkill(p.ID, "", Skill{Name: "release", Description: "d", Body: "b"}, ""); err != nil { // (the skills repository)
		t.Fatal(err)
	}
	old := Skill{Name: "clear", Description: "Clear the caches", Body: "rm -rf .cache"}
	if err := os.MkdirAll(e.skillsDir(p.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.skillsDir(p.ID), "clear.md"), []byte(old.file()), 0o644); err != nil {
		t.Fatal(err)
	}
	// (saved by a version without the actions)
	if out, err := git(e.skillsDir(p.ID), "add", "clear.md"); err != nil {
		t.Fatal(out, err)
	}
	if out, err := git(e.skillsDir(p.ID), "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "an older skill"); err != nil {
		t.Fatal(out, err)
	}
	list, _ := e.Skills(p.ID)
	if !slices.ContainsFunc(list, func(s Skill) bool { return s.Name == "clear" }) {
		t.Fatalf("the older skill isn't listed: %+v", list)
	}
	if s, err := e.Skill(p.ID, "clear", ""); err != nil || s.Description != "Clear the caches" {
		t.Fatalf("read: %+v %v", s, err)
	}
	if err := e.DeleteSkill(p.ID, "clear"); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

// runningBox puts the chat's container, running, in the fake Docker.
func runningBox(fake *fakeDockerCtl, e *Engine, threadID string) {
	fake.update(func(s *fakeState) {
		s.Boxes = append(s.Boxes, fakeBox{ID: "box-" + threadID, Name: containerName(threadID), State: "running", Image: e.images.BaseTag(),
			Labels: map[string]string{"switchboard": "1", "switchboard.host": e.hostLabel(), "switchboard.thread": threadID, "switchboard.runner": RunnerVersion}})
	})
}

// A runtime can outlive its container (until the next sweep, or a machine briefly offline):
// /clear still goes to its runner and is marked only when a runner starts afresh; /compact
// starts the chat again; a command its runner never took waits for the next runtime when
// this one is dropped.
func TestContextActionsWhenTheContainerIsGone(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	th := contextChat(t, e, "orchestrator", "")
	fake.update(func(s *fakeState) { // the base image the lean main chat runs on
		s.Images = append(s.Images, fakeImage{Ref: e.images.BaseTag(), Labels: map[string]string{"switchboard": "1"}})
	})
	rt, err := e.runtime(th.ID) // (its container exited: none in Docker)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.ClearContext(th.ID)
	if err != nil || res.AfterTurn {
		t.Fatalf("clear: %+v %v", res, err)
	}
	if n := countOf(eventTypes(t, e, th), contextCleared); n != 0 {
		t.Error("marked before any runner started afresh")
	}
	if !rt.hasNewControl() {
		t.Error("the clear wasn't queued for the runner")
	}
	// the sweep drops the runtime: the clear goes on to the next one, whose runner starts
	// with no session (hello), which marks it, once
	e.dropRuntime(th.ID)
	rt2, err := e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !rt2.hasNewControl() {
		t.Fatal("the clear was lost with the runtime")
	}
	if h := hello(t, rt2); h["session_id"] != "" || h["brief"] != "" {
		t.Errorf("a fresh start resumes something: %v", h)
	}
	if n := countOf(eventTypes(t, e, th), contextCleared); n != 1 {
		t.Errorf("%d context_cleared lines after the fresh start", n)
	}
	if rt2.hasNewControl() {
		t.Error("the clear is still queued after the fresh start (it would restart the runner again)")
	}

	// a command not taken yet goes on to the next runtime
	rt2.push(Command{Type: "compact"})
	e.dropRuntime(th.ID)
	rt3, err := e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := rt3.popControl(); !ok || c.Type != "compact" {
		t.Fatalf("the next runtime got %+v %v", c, ok)
	}

	// /compact starts it
	e.Emit(th.ProjectID, th.ID, "user_message", map[string]string{"text": "more"}, false)
	e.statsMu.Lock()
	delete(e.stats, th.ID) // (a step since the clear)
	e.statsMu.Unlock()
	_ = e.st.SetThreadField(th.ID, "session_id", "ses_2")
	if _, err := e.CompactContext(th.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for fake.box(containerName(th.ID)) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the chat wasn't started for /compact")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if c, ok := e.liveRuntime(th.ID).popControl(); !ok || c.Type != "compact" {
		t.Fatalf("its runner gets %+v %v", c, ok)
	}

	// an archived (or done) chat isn't brought back for it
	if err := e.SetArchived(th.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CompactContext(th.ID); !errors.Is(err, store.ErrConflict) {
		t.Errorf("compact an archived chat: %v", err)
	}
}
