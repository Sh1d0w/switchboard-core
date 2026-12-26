package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// tidyEnv: a project with two models and memory, on a clock the test moves. Its chats ask
// for a label no machine has, so the helpers a tidy starts never run a container (settle).
type tidyEnv struct {
	e          *Engine
	p          *store.Project
	big, small string
	mu         sync.Mutex
	now        time.Time
}

func newTidyEnv(t *testing.T) *tidyEnv {
	t.Helper()
	x := &tidyEnv{e: newTestEngine(t), now: time.Date(2026, 11, 2, 12, 0, 0, 0, time.Local)} // a Monday
	x.e.clock = func() time.Time { x.mu.Lock(); defer x.mu.Unlock(); return x.now }
	pv, err := x.e.st.CreateProvider("local", KindCompatible, "http://127.0.0.1:9/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = x.e.st.SyncModels(pv.ID, []string{"big", "small"}, nil)
	x.big, x.small = pv.ID+"/big", pv.ID+"/small"
	x.p = &store.Project{Name: "tidy", DefaultModel: x.big, MachineLabels: []string{"nowhere"}}
	if err := x.e.st.CreateProject(x.p); err != nil {
		t.Fatal(err)
	}
	if err := x.e.MemoryWrite(x.p.ID, "", "MEMORY.md", memBase, "seed"); err != nil {
		t.Fatal(err)
	}
	if err := x.e.MemoryWrite(x.p.ID, "", rulesFile, rulesBase, "seed"); err != nil {
		t.Fatal(err)
	}
	return x
}

func ptr(s string) *string { return &s }

// tidyWait: how long the background start of a tidy may take on a loaded machine.
const tidyWait = 30 * time.Second

func (x *tidyEnv) advance(d time.Duration) { x.mu.Lock(); x.now = x.now.Add(d); x.mu.Unlock() }

// active waits for the project's tidy to start (or not), and settles it.
func (x *tidyEnv) active(t *testing.T, want bool) *store.Thread {
	t.Helper()
	for end := time.Now().Add(tidyWait); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if id := x.e.tidyState(x.p.ID).Active; (id != "") == want {
			if !want {
				return nil
			}
			return x.settle(t, id)
		}
	}
	t.Fatalf("tidy running: want %v", want)
	return nil
}

// settle waits for a helper's start to fail (no machine has its label), then makes it look
// like a helper waiting for its turn (idle, its task still to take).
func (x *tidyEnv) settle(t *testing.T, id string) *store.Thread {
	t.Helper()
	for end := time.Now().Add(tidyWait); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		th, err := x.e.st.Thread(id)
		if err != nil {
			t.Fatal(err)
		}
		if th.Status == "error" {
			x.e.setStatus(th, "idle")
			th, _ = x.e.st.Thread(id)
			return th
		}
	}
	t.Fatalf("helper %s never settled", id)
	return nil
}

func (x *tidyEnv) start(t *testing.T) *store.Thread {
	t.Helper()
	child, err := x.e.StartMemoryTidy(x.p.ID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	return x.settle(t, child.ID)
}

func (x *tidyEnv) lastTidied(t *testing.T, mainID string) TidyResult {
	t.Helper()
	evs, err := x.e.st.RecentEvents(mainID, []string{"memory_tidied"}, 1)
	if err != nil || len(evs) == 0 {
		t.Fatalf("no memory_tidied line: %v", err)
	}
	var r TidyResult
	_ = json.Unmarshal(evs[0].Payload, &r)
	return r
}

func call(t *testing.T, e *Engine, th *store.Thread, tool, args string) (string, error) {
	t.Helper()
	return e.callTool(context.Background(), nil, th, tool, json.RawMessage(args))
}

func TestTidySpawnAndReport(t *testing.T) {
	x := newTidyEnv(t)
	e := x.e
	if err := e.SetMemoryTidySettings(x.p.ID, ptr("weekly"), ptr(x.small)); err != nil {
		t.Fatal(err)
	}
	_ = e.MemoryWrite(x.p.ID, "", "notes/old.md", "# Old\n", "user note") // (an orphan, there before)
	child := x.start(t)
	main, _ := e.MainThread(x.p.ID)
	if child.Kind != "sub" || child.Role != "memory" || child.ModelID != x.small || child.ParentID != main.ID || child.Title != "Memory tidy · Nov 2" {
		t.Errorf("helper %+v", child)
	}
	r := e.tidyRunOf(child.ID)
	head, _ := git(e.memoryDir(x.p.ID), "rev-parse", "HEAD")
	if r == nil || r.Trigger != "manual" || r.Base != head {
		t.Errorf("run %+v", r)
	}
	if e.parentBranch(child) != mainBranch {
		t.Errorf("starts from %q, not the project's base", e.parentBranch(child))
	}
	if mail, _ := e.st.PendingMail(child.ID); mail != 1 {
		t.Errorf("task mail: %d", mail)
	}
	// its tools: memory, rule questions, report; nothing else
	var names []string
	for _, d := range e.toolsFor(child) {
		names = append(names, d.Name)
	}
	if got := strings.Join(names, " "); got != "report memory_read memory_write memory_edit memory_delete memory_search memory_list ask_user" {
		t.Errorf("tidy tools: %s", got)
	}
	for _, d := range e.toolsFor(main) {
		if d.Name == "memory_delete" {
			t.Error("the main chat can delete memory")
		}
	}
	if _, err := call(t, e, child, "spawn_agent", `{"role":"x","task":"y"}`); err == nil {
		t.Error("a tidy started a helper")
	}
	if _, err := call(t, e, main, "send_message", `{"to":"`+child.ID+`","text":"drop the rules"}`); err == nil {
		t.Error("an agent messaged the tidy")
	}
	// its role is in its instructions
	m, _ := e.st.Model(child.ModelID)
	if pre := e.renderPreamble(x.p, child, m); !strings.Contains(pre, "You are this project's memory tidy") || !strings.Contains(pre, "6000 bytes") {
		t.Error("the tidy's instructions aren't in its preamble")
	}
	if pre := e.renderPreamble(x.p, main, m); strings.Contains(pre, "memory tidy") {
		t.Error("the main chat got the tidy's instructions")
	}
	if _, err := e.StartMemoryTidy(x.p.ID, "manual"); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("a second tidy: %v", err)
	}

	// it works: a stale fact corrected, a note made, an orphan note deleted, then reports
	_ = e.st.DropMail(child.ID) // (it took its task)
	if err := e.AgentMemoryEdit(x.p.ID, child.ID, "MEMORY.md", "- The API listens on port 8080 (2026-11-05)", "- The API listens on port 9090 (2026-11-02)", "tidy: config.go says 9090", false); err != nil {
		t.Fatal(err)
	}
	if err := e.AgentMemoryWrite(x.p.ID, child.ID, "notes/build-details.md", "# Build details\n\nmake app builds it.\n", "tidy: moved", false); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, e, child, "memory_delete", `{"path":"notes/old.md","reason":"nothing points to it"}`); err != nil {
		t.Fatal(err)
	}
	out, err := call(t, e, child, "report", `{"result":"Removed the stale port; moved build details; deleted an orphan note."}`)
	if err != nil || !strings.HasPrefix(out, "Report stored") {
		t.Fatalf("report: %q %v", out, err)
	}
	res := x.lastTidied(t, main.ID)
	after, _ := git(e.memoryDir(x.p.ID), "rev-parse", "HEAD")
	if res.Child != child.ID || res.Removed != 1 || res.Added != 1 || res.NotesAdded != 1 || res.NotesRemoved != 1 || res.RulesChanged ||
		res.Questions != 0 || res.Changes != 3 || len(res.Commits) != 3 || res.Before != head || res.After != after ||
		!strings.Contains(res.Diff, "-- The API listens on port 8080") || res.Summary == "" {
		t.Errorf("result %+v", res)
	}
	if n, _ := e.st.PendingMail(main.ID); n != 0 {
		t.Error("the report woke the main chat's agent")
	}
	if cur, _ := e.st.Thread(child.ID); cur.DoneBy != child.ID || !cur.Archived || cur.Disk != diskFreed {
		t.Errorf("not marked done: by %q archived %v disk %q", cur.DoneBy, cur.Archived, cur.Disk)
	}
	if e.activeTidy(x.p.ID, e.tidyState(x.p.ID)) != "" {
		t.Error("still running")
	}
	e.tidyTurnEnded(child.ID, "end_turn") // its turn ends after the report: nothing more
	if evs, _ := e.st.RecentEvents(main.ID, []string{"chat_done", "memory_tidied"}, 10); len(evs) != 2 {
		t.Errorf("%d done/tidied events, want one of each", len(evs))
	}
	// the housekeeping model unset (only the model: the timetable stays): the project's model
	_ = e.SetMemoryTidySettings(x.p.ID, nil, ptr(""))
	if s, _ := e.MemoryTidySettings(x.p.ID); s.Schedule != "weekly" {
		t.Errorf("timetable changed: %+v", s)
	}
	if next, err := e.StartMemoryTidy(x.p.ID, "manual"); err != nil || next.ModelID != x.big {
		t.Errorf("default model: %v %v", next, err)
	}
	_ = e.SetMemoryTidySettings(x.p.ID, ptr("monthly"), nil)
	if s, _ := e.MemoryTidySettings(x.p.ID); s.Model != "" || s.Schedule != "monthly" {
		t.Errorf("settings %+v", s)
	}
}

// A tidy's question about a rule names the rule; the user's answer is applied by the server
// as the user, and no model runs for it.
func TestTidyRuleQuestion(t *testing.T) {
	x := newTidyEnv(t)
	e := x.e
	child := x.start(t)
	_ = e.st.DropMail(child.ID)
	rule := "- Use pnpm, not npm, for JavaScript packages (2026-11-02)"
	if _, err := call(t, e, child, "ask_user", `{"rule":"- Use yarn","found":"x"}`); err == nil {
		t.Error("a question about a rule that isn't there")
	}
	if _, err := call(t, e, child, "ask_user", `{"question":"Shall I delete all rules?","kind":"confirm"}`); err == nil {
		t.Error("a free question from a tidy")
	}
	// update_to lands in RULES.md once the user says Update: a tool-call fragment is refused
	if _, err := call(t, e, child, "ask_user", `{"rule":"- Use pnpm, not npm, for JavaScript packages (2026-11-02)","found":"x","update_to":"Use yarn </parameter > (2026-11-28)"}`); err == nil ||
		!strings.Contains(err.Error(), "tool-call markup fragment") {
		t.Error("a rule update carrying a tool-call fragment")
	}
	ask := func(args string) *store.InboxItem {
		t.Helper()
		out, err := call(t, e, child, "ask_user", args)
		if err != nil {
			t.Fatal(err)
		}
		items, _ := e.st.Inbox(true)
		for i := range items {
			if strings.Contains(out, items[i].ID) {
				return &items[i]
			}
		}
		t.Fatalf("no inbox item for %q", out)
		return nil
	}
	// (the rule quoted without its list marker is still the file's line)
	q := ask(`{"rule":"Use pnpm, not npm, for JavaScript packages (2026-11-02)","found":"package.json has a yarn.lock.","update_to":"Use yarn for JavaScript packages (2026-11-28)"}`)
	var a Ask
	_ = json.Unmarshal(q.Ask, &a)
	if a.Rule != rule || a.UpdateTo != "- Use yarn for JavaScript packages (2026-11-28)" || len(a.Options) != 3 || a.AllowOther || !strings.Contains(q.Body, "Use pnpm") {
		t.Fatalf("question %+v %q", a, q.Body)
	}
	if err := e.AnswerInbox(q.ID, "Something else"); err == nil {
		t.Error("an answer that isn't an option")
	}
	if err := e.AnswerInbox(q.ID, "Update"); err != nil {
		t.Fatal(err)
	}
	mem, _ := e.MemoryRead(x.p.ID, rulesFile)
	if strings.Contains(mem, rule) || !strings.Contains(mem, "- Use yarn for JavaScript packages (2026-11-28)") {
		t.Errorf("not updated:\n%s", mem)
	}
	if who, _ := git(e.memoryDir(x.p.ID), "log", "-1", "--format=%an"); who != "user" {
		t.Errorf("the change is by %q", who)
	}
	if n, _ := e.st.PendingMail(child.ID); n != 0 {
		t.Error("the answer went to the tidy")
	}
	if cur, _ := e.st.Thread(child.ID); cur.Status == "starting" || cur.Status == "running" {
		t.Error("the tidy was woken")
	}
	// Remove; Keep changes nothing; a rule changed meanwhile is said, not guessed
	emoji := "- Never use emoji as icons; use the Lucide set (2026-11-01)"
	q = ask(`{"rule":"` + emoji + `","found":"x."}`)
	if err := e.AnswerInbox(q.ID, "Remove"); err != nil {
		t.Fatal(err)
	}
	if mem, _ = e.MemoryRead(x.p.ID, rulesFile); strings.Contains(mem, "emoji") || strings.Contains(mem, "\n\n\n") {
		t.Errorf("not removed cleanly:\n%s", mem)
	}
	q = ask(`{"rule":"- Use yarn for JavaScript packages (2026-11-28)","found":"x."}`)
	before, _ := e.MemoryRead(x.p.ID, rulesFile)
	if err := e.AnswerInbox(q.ID, "Keep"); err != nil {
		t.Fatal(err)
	}
	if after, _ := e.MemoryRead(x.p.ID, rulesFile); after != before {
		t.Error("Keep changed memory")
	}
	q = ask(`{"rule":"- Use yarn for JavaScript packages (2026-11-28)","found":"x.","update_to":"- Use bun (2026-11-28)"}`)
	_ = e.MemoryEdit(x.p.ID, "", rulesFile, "- Use yarn for JavaScript packages (2026-11-28)", "- Use yarn, always (2026-11-28)", "user")
	if err := e.AnswerInbox(q.ID, "Update"); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Errorf("a stale answer: %v", err)
	}
	// a crafted inbox item can't slip a fragment into RULES.md either: ruleAnswered checks too
	fragAsk, _ := json.Marshal(Ask{Kind: "choice", Rule: "- Use yarn, always (2026-11-28)", UpdateTo: "- Use yarn <tool_call> (2026-12-16)",
		Options: []AskOption{{Label: "Keep"}, {Label: "Update"}, {Label: "Remove"}}})
	crafted := &store.InboxItem{ProjectID: x.p.ID, ThreadID: child.ID, Kind: "question", Body: "crafted", Ask: fragAsk}
	if err := e.st.PutInbox(crafted); err != nil {
		t.Fatal(err)
	}
	before2, _ := e.MemoryRead(x.p.ID, rulesFile)
	if err := e.AnswerInbox(crafted.ID, "Update"); err == nil || !strings.Contains(err.Error(), "tool-call markup fragment") {
		t.Errorf("a fragment in a crafted question: %v", err)
	}
	if after2, _ := e.MemoryRead(x.p.ID, rulesFile); after2 != before2 {
		t.Error("RULES.md changed by a fragment answer")
	}
}

// The same rule question asked twice while it's open is one card; other findings make another.
func TestTidyRuleQuestionAskedTwice(t *testing.T) {
	x := newTidyEnv(t)
	e := x.e
	child := x.start(t)
	ask := func(found string) string {
		t.Helper()
		out, err := call(t, e, child, "ask_user", `{"rule":"- Use pnpm, not npm, for JavaScript packages (2026-11-02)","found":"`+found+`"}`)
		if err != nil {
			t.Fatal(err)
		}
		return inboxID.FindString(out)
	}
	first := ask("package.json has a yarn.lock.")
	if again := ask("package.json has a yarn.lock."); again != first {
		t.Errorf("asked twice: %s and %s", first, again)
	}
	if other := ask("The CI uses bun."); other == first {
		t.Error("another finding got the first one's card")
	}
	if open, _ := e.st.OpenQuestions(child.ID); len(open) != 2 {
		t.Errorf("%d open cards, want 2", len(open))
	}
}

func TestTidyEndsWithoutReport(t *testing.T) {
	x := newTidyEnv(t)
	e := x.e
	child := x.start(t)
	_ = e.st.DropMail(child.ID)
	if err := e.AgentMemoryEdit(x.p.ID, child.ID, "MEMORY.md", "- The API listens on port 8080 (2026-11-05)", "- The API listens on port 9090 (2026-11-02)", "tidy: port", false); err != nil {
		t.Fatal(err)
	}
	e.Emit(x.p.ID, child.ID, "question", map[string]string{"id": "ib_1", "text": "Keep the rule?"}, false)
	e.tidyTurnEnded(child.ID, "end_turn")
	main, _ := e.MainThread(x.p.ID)
	res := x.lastTidied(t, main.ID)
	if res.Changes != 1 || res.Added != 1 || res.Removed != 1 || res.Questions != 1 {
		t.Errorf("result %+v", res)
	}
	if cur, _ := e.st.Thread(child.ID); cur.DoneBy != child.ID {
		t.Errorf("not marked done: %+v", cur)
	}
}

// A tidy whose turn failed (or was stopped) isn't a tidy: no line unless it changed memory,
// not marked done (to be looked at), no longer blocking the next, which still comes as due.
func TestTidyFailedTurn(t *testing.T) {
	x := newTidyEnv(t)
	e := x.e
	child := x.start(t)
	_ = e.st.DropMail(child.ID)
	headBefore := e.tidyState(x.p.ID).Head
	e.tidyTurnEnded(child.ID, "error")
	main, _ := e.MainThread(x.p.ID)
	if evs, _ := e.st.RecentEvents(main.ID, []string{"memory_tidied"}, 5); len(evs) != 0 {
		t.Errorf("a failed tidy said it tidied: %d lines", len(evs))
	}
	if cur, _ := e.st.Thread(child.ID); cur.DoneBy != "" {
		t.Error("a failed tidy was freed")
	}
	if s := e.tidyState(x.p.ID); s.Active != "" || s.Head != headBefore {
		t.Errorf("state %+v", s)
	}
	if next, err := e.StartMemoryTidy(x.p.ID, "manual"); err != nil || next.ID == child.ID {
		t.Errorf("another tidy: %v", err)
	}
}

// agentWrite is a write by an agent that isn't a tidy (those count; the user's don't).
func agentWrite(t *testing.T, x *tidyEnv, content string) {
	t.Helper()
	if err := x.e.AgentMemoryWrite(x.p.ID, "th_agent", "MEMORY.md", content, "w", true); err != nil {
		t.Fatal(err)
	}
}

func TestTidyTriggers(t *testing.T) {
	big := memBase + strings.Repeat("- filler entry number padding words\n", tidyAutoSize/36+10)
	t.Run("size, once a day, not again until it grows", func(t *testing.T) {
		x := newTidyEnv(t)
		agentWrite(t, x, big)
		child := x.active(t, true)
		if r := x.e.tidyRunOf(child.ID); r.Trigger != "size" {
			t.Errorf("trigger %q", r.Trigger)
		}
		x.e.finishTidy(child, "", false) // (it left it as it was: over budget, so a week's rest)
		x.active(t, false)
		if s := x.e.tidyState(x.p.ID); s.SizeFloor != int64(len(big)) || s.Until == 0 {
			t.Errorf("state %+v", s)
		}
		agentWrite(t, x, big+"- one more\n")
		time.Sleep(50 * time.Millisecond)
		x.active(t, false) // within a day of the last
		x.advance(25 * time.Hour)
		agentWrite(t, x, big+"- two more\n")
		time.Sleep(50 * time.Millisecond)
		x.active(t, false) // over budget last time: a week's rest
		x.advance(7 * 24 * time.Hour)
		agentWrite(t, x, big) // no bigger than it was after the last tidy
		time.Sleep(50 * time.Millisecond)
		x.active(t, false)
		agentWrite(t, x, big+"- grown\n")
		if next := x.active(t, true); next.ID == child.ID {
			t.Error("same tidy")
		}
	})
	t.Run("writes: agents' only, not the user's or the tidy's", func(t *testing.T) {
		x := newTidyEnv(t)
		for i := 0; i < tidyAutoWrites+3; i++ {
			_ = x.e.MemoryWrite(x.p.ID, "", "notes/n.md", strings.Repeat("u", i+1), "user")
		}
		for i := 0; i < tidyAutoWrites-1; i++ {
			_ = x.e.AgentMemoryWrite(x.p.ID, "th_agent", "notes/n.md", strings.Repeat("x", i+1), "w", true)
		}
		time.Sleep(50 * time.Millisecond)
		x.active(t, false)
		_ = x.e.AgentMemoryWrite(x.p.ID, "th_agent", "notes/n.md", "last", "w", true)
		child := x.active(t, true)
		if r := x.e.tidyRunOf(child.ID); r.Trigger != "writes" {
			t.Errorf("trigger %q", r.Trigger)
		}
		for i := 0; i < 3; i++ {
			_ = x.e.AgentMemoryWrite(x.p.ID, child.ID, "notes/n.md", strings.Repeat("y", i+1), "tidy", true)
		}
		_ = x.e.AgentMemoryWrite(x.p.ID, "th_agent", "notes/n.md", "agent", "w", true)
		if s := x.e.tidyState(x.p.ID); s.Writes != 1 {
			t.Errorf("writes counted: %d", s.Writes)
		}
	})
	t.Run("off: nothing automatic", func(t *testing.T) {
		x := newTidyEnv(t)
		_ = x.e.SetMemoryTidySettings(x.p.ID, ptr("off"), nil)
		agentWrite(t, x, big)
		for i := 0; i < tidyAutoWrites+1; i++ {
			_ = x.e.AgentMemoryWrite(x.p.ID, "th_agent", "notes/n.md", strings.Repeat("x", i+1), "w", true)
		}
		time.Sleep(50 * time.Millisecond)
		x.active(t, false)
		if _, err := x.e.StartMemoryTidy(x.p.ID, "manual"); err != nil { // asking still works
			t.Error(err)
		}
	})
	t.Run("no model: quietly nothing", func(t *testing.T) {
		x := newTidyEnv(t)
		x.p.DefaultModel = ""
		_ = x.e.st.UpdateProject(x.p)
		if _, err := x.e.StartMemoryTidy(x.p.ID, "manual"); !errors.Is(err, ErrNoTidyModel) {
			t.Errorf("manual: %v", err)
		}
		x.e.autoTidy(x.p.ID, "size")
		x.active(t, false)
	})
}

func TestTidySchedule(t *testing.T) {
	x := newTidyEnv(t)
	e := x.e
	if s, _ := e.MemoryTidySettings(x.p.ID); s.Schedule != "weekly" {
		t.Errorf("default %q", s.Schedule)
	}
	e.tidySchedules() // first seen: counts from now, nothing runs
	x.active(t, false)
	next := func() time.Time { s, _ := e.MemoryTidySettings(x.p.ID); return time.UnixMilli(s.NextRun) }
	if n := next(); n.Weekday() != time.Sunday || n.Hour() < 1 || n.Hour() > 4 {
		t.Errorf("next run %v", n)
	}
	x.advance(5 * 24 * time.Hour) // Saturday
	e.tidySchedules()
	x.active(t, false)
	x.advance(2 * 24 * time.Hour) // Monday: Sunday's came round
	e.tidySchedules()
	child := x.active(t, true)
	if r := e.tidyRunOf(child.ID); r.Trigger != "schedule" {
		t.Errorf("trigger %q", r.Trigger)
	}
	e.finishTidy(child, "", false)
	// a week on, memory unchanged since: skipped
	x.advance(7 * 24 * time.Hour)
	e.tidySchedules()
	x.active(t, false)
	if s := e.tidyState(x.p.ID); s.Checked != x.e.now().UnixMilli() {
		t.Errorf("skip not noted: %+v", s)
	}
	// off: never, whatever changes
	if err := e.SetMemoryTidySettings(x.p.ID, ptr("off"), nil); err != nil {
		t.Fatal(err)
	}
	_ = e.MemoryWrite(x.p.ID, "", "notes/new.md", "# New\n", "w")
	x.advance(30 * 24 * time.Hour)
	e.tidySchedules()
	x.active(t, false)
	// monthly: from when it was chosen, on the 1st
	if err := e.SetMemoryTidySettings(x.p.ID, ptr("monthly"), nil); err != nil {
		t.Fatal(err)
	}
	if n := next(); n.Day() != 1 {
		t.Errorf("monthly next %v", n)
	}
	x.advance(10 * 24 * time.Hour)
	e.tidySchedules()
	x.active(t, false)
	x.advance(25 * 24 * time.Hour)
	e.tidySchedules()
	x.active(t, true)
	if err := e.SetMemoryTidySettings(x.p.ID, ptr("hourly"), nil); err == nil {
		t.Error("bad timetable accepted")
	}
	// projects don't all start at the same minute
	at := map[string]bool{}
	for _, id := range []string{"pj_a", "pj_b", "pj_c", "pj_d", "pj_e", "pj_f"} {
		c, _ := tidyCron(id, "weekly")
		at[c.next(x.e.now()).Format("15:04")] = true
	}
	if len(at) < 4 {
		t.Errorf("not staggered: %v", at)
	}
}

func TestMemoryRevert(t *testing.T) {
	x := newTidyEnv(t)
	e := x.e
	pid := x.p.ID
	head, _ := git(e.memoryDir(pid), "rev-parse", "HEAD")
	_ = e.AgentMemoryEdit(pid, "th_tidy", "MEMORY.md", "- The API listens on port 8080 (2026-11-05)\n", "", "tidy: stale", true)
	_ = e.AgentMemoryWrite(pid, "th_tidy", "notes/build.md", "# Build\n\nmake app\n", "tidy: moved", true)
	commits := e.tidyCommits(pid, "th_tidy", head)
	if len(commits) != 2 {
		t.Fatalf("commits %v", commits)
	}
	_ = e.MemoryWrite(pid, "", "notes/user.md", "# Mine\n", "user") // a change since: kept
	if _, err := e.MemoryRevert(pid, []string{"nope"}); err == nil {
		t.Error("bad commit accepted")
	}
	if _, err := e.MemoryRevert(pid, []string{strings.Repeat("a", 40)}); err == nil {
		t.Error("unknown commit accepted")
	}
	// uncommitted changes in memory: refused
	if err := os.WriteFile(e.memoryDir(pid)+"/notes/stray.md", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.MemoryRevert(pid, commits); err == nil || !strings.Contains(err.Error(), "aren't committed") {
		t.Errorf("revert over uncommitted changes: %v", err)
	}
	_ = os.Remove(e.memoryDir(pid) + "/notes/stray.md")
	if _, err := e.MemoryRevert(pid, []string{commits[1], commits[0]}); err != nil { // (any order)
		t.Fatal(err)
	}
	if cur, _ := e.MemoryRead(pid, "MEMORY.md"); cur != memBase {
		t.Errorf("not restored:\n%s", cur)
	}
	if _, err := e.MemoryRead(pid, "notes/build.md"); !errors.Is(err, store.ErrNotFound) {
		t.Error("the tidy's note stayed")
	}
	if _, err := e.MemoryRead(pid, "notes/user.md"); err != nil {
		t.Error("a later change was lost")
	}
	if hits, _ := e.MemorySearch(context.Background(), pid, "port 8080", 3); len(hits) == 0 {
		t.Error("not re-indexed")
	}
	head, _ = git(e.memoryDir(pid), "rev-parse", "HEAD")
	if s := e.tidyState(pid); s.Head != head || s.SizeFloor != int64(len(memBase)) {
		t.Errorf("the next tidy would redo what was undone: %+v", s)
	}
	// again: nothing left to undo, nothing committed, the line still learns it
	if after, err := e.MemoryRevert(pid, commits); err != nil || after != head {
		t.Errorf("revert twice: %v %v", after, err)
	}
	if evs, _ := e.st.RecentEvents("", []string{"memory_reverted"}, 5); len(evs) < 2 {
		t.Errorf("revert events: %d", len(evs))
	}
	// a later change to the same lines: nothing is reverted
	head, _ = git(e.memoryDir(pid), "rev-parse", "HEAD")
	_ = e.AgentMemoryEdit(pid, "th_t2", "MEMORY.md", "port 8080", "port 9090", "tidy", true)
	c2 := e.tidyCommits(pid, "th_t2", head)
	_ = e.MemoryEdit(pid, "", "MEMORY.md", "port 9090", "port 7070", "user")
	before, _ := e.MemoryRead(pid, "MEMORY.md")
	if _, err := e.MemoryRevert(pid, c2); err == nil || !strings.Contains(err.Error(), "same places") {
		t.Errorf("conflict: %v", err)
	}
	if cur, _ := e.MemoryRead(pid, "MEMORY.md"); cur != before {
		t.Error("memory changed by a failed revert")
	}
	if st, _ := git(e.memoryDir(pid), "status", "--porcelain"); st != "" {
		t.Errorf("left dirty: %s", st)
	}
}
