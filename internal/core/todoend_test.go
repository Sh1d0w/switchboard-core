package core

import (
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A plain chat that ends its turn with its list open is asked once to update it; not again
// until the user writes; never when it's waiting for the user, when the turn didn't end
// normally, when nothing is open, or for a coordinator or an agent.
func TestTodosLeftOpenAtTurnEnd(t *testing.T) {
	defer func(d time.Duration) { todoEndSettle = d }(todoEndSettle)
	todoEndSettle = 400 * time.Millisecond // (the raced mail below lands well inside it)
	e := newTestEngine(t)
	c := chatOn(t, e, KindCompatible, "http://127.0.0.1:1/v1", "")
	c.Kind = "chat"
	mails := func(th *store.Thread) []store.Mail {
		ms, _ := e.st.TakeMail(th.ID, 50, false)
		return ms
	}
	say := func(th *store.Thread, text string) {
		e.Emit(th.ProjectID, th.ID, "assistant_text", map[string]string{"text": text}, false)
	}
	c.Status = "idle"
	turn := func(th *store.Thread) { e.Emit(th.ProjectID, th.ID, "run_started", map[string]any{}, false) }
	_ = e.st.SetTodos(c.ID, []byte(`[{"content":"Read the files","status":"completed"},{"content":"Write and run test scripts","status":"in_progress"},{"content":"Write risk summary","status":"pending"}]`))
	e.Emit(c.ProjectID, c.ID, "user_message", map[string]string{"text": "review json"}, false)
	turn(c)
	say(c, "Done. Summary written.")

	e.todosLeftOpen(c, "end_turn")
	ms := mails(c)
	if len(ms) != 1 || ms[0].Kind != "system" || ms[0].FromThread != "system" || !strings.Contains(ms[0].Body, `"Write and run test scripts" (in progress); "Write risk summary"`) ||
		!strings.Contains(ms[0].Body, "Don't redo any work") {
		t.Fatalf("mail: %+v", ms)
	}
	turn(c)
	e.todosLeftOpen(c, "end_turn") // (its short turn ended and left it open: not again)
	if ms := mails(c); len(ms) != 0 {
		t.Fatalf("asked twice: %+v", ms)
	}
	// the user wrote as the turn ended: their message's turn comes first, even when its mail
	// is queued a moment after the event (SendMessage emits, then puts the mail)
	e.Emit(c.ProjectID, c.ID, "user_message", map[string]string{"text": "and the encoder?"}, false)
	go func() {
		time.Sleep(5 * time.Millisecond)
		_ = e.st.PutMail(&store.Mail{ThreadID: c.ID, FromThread: "user", Kind: "user", Body: "and the encoder?"})
	}()
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(c); len(ms) != 1 || ms[0].Kind != "user" {
		t.Fatalf("raced the user's message: %+v", ms)
	}
	turn(c)
	say(c, "Encoder checked.")
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(c); len(ms) != 1 {
		t.Fatalf("after the user wrote again: %+v", ms)
	}
	// stopped, archived, an automation's chat: nothing
	e.Emit(c.ProjectID, c.ID, "user_message", map[string]string{"text": "more"}, false)
	turn(c)
	for _, mod := range []func(x *store.Thread){
		func(x *store.Thread) { x.Status = "stopped" }, func(x *store.Thread) { x.Archived = true }, func(x *store.Thread) { x.Automation = "au_1" },
	} {
		x := *c
		mod(&x)
		e.todosLeftOpen(&x, "end_turn")
	}
	if ms := mails(c); len(ms) != 0 {
		t.Fatalf("stopped, archived or automation: %+v", ms)
	}
	// a question in an earlier turn doesn't hold a later one back
	say(c, "Which file next?")
	e.Emit(c.ProjectID, c.ID, "user_message", map[string]string{"text": "tool.py"}, false)
	turn(c)
	e.todosLeftOpen(c, "end_turn") // (a tool-only turn: no words this turn)
	if ms := mails(c); len(ms) != 1 {
		t.Fatalf("an earlier turn's question: %+v", ms)
	}

	// waiting for the user, a turn that didn't end normally: nothing
	e.Emit(c.ProjectID, c.ID, "user_message", map[string]string{"text": "go on"}, false)
	turn(c)
	say(c, "Should I also check the C accelerator?")
	e.todosLeftOpen(c, "end_turn")
	say(c, "Stopped.")
	e.todosLeftOpen(c, "cancelled")
	if ms := mails(c); len(ms) != 0 {
		t.Fatalf("waiting or stopped: %+v", ms)
	}
	// nothing open
	_ = e.st.SetTodos(c.ID, []byte(`[{"content":"Read","status":"completed"},{"content":"Old idea","status":"cancelled"}]`))
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(c); len(ms) != 0 {
		t.Fatalf("nothing open: %+v", ms)
	}
	// coordinators and agents aren't asked here (their lists follow agents; reports are gated)
	for _, kind := range []string{"orchestrator", "sub"} {
		th := &store.Thread{ProjectID: c.ProjectID, Kind: kind, ParentID: map[bool]string{true: c.ID}[kind == "sub"]}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		_ = e.st.SetTodos(th.ID, []byte(`[{"content":"Fix it","status":"in_progress"}]`))
		th.Status = "idle"
		turn(th)
		say(th, "Done.")
		e.todosLeftOpen(th, "end_turn")
		if ms := mails(th); len(ms) != 0 {
			t.Fatalf("%s: %+v", kind, ms)
		}
	}
}

// A message the user sent during the turn, which the agent was handed then (/interject),
// doesn't hold the check back: no turn of its own follows it.
func TestTodosLeftOpenAfterInterjectedMessage(t *testing.T) {
	defer func(d time.Duration) { todoEndSettle = d }(todoEndSettle)
	todoEndSettle = 20 * time.Millisecond
	e := newTestEngine(t)
	c := chatOn(t, e, KindCompatible, "http://127.0.0.1:1/v1", "")
	c.Kind, c.Status = "chat", "idle"
	_ = e.st.SetTodos(c.ID, []byte(`[{"content":"Write risk summary","status":"pending"}]`))
	e.Emit(c.ProjectID, c.ID, "user_message", map[string]string{"text": "review json"}, false)
	e.Emit(c.ProjectID, c.ID, "run_started", map[string]any{}, false)
	e.Emit(c.ProjectID, c.ID, "user_message", map[string]string{"text": "the encoder too"}, false)
	_ = e.st.PutMail(&store.Mail{ThreadID: c.ID, FromThread: "user", Kind: "user", Body: "the encoder too"})
	if ms, err := e.st.InterjectMail(c.ID, 20); err != nil || len(ms) != 1 {
		t.Fatalf("interject: %v %+v", err, ms)
	}
	e.Emit(c.ProjectID, c.ID, "assistant_text", map[string]string{"text": "Done."}, false)
	e.todosLeftOpen(c, "end_turn")
	ms, _ := e.st.TakeMail(c.ID, 50, false)
	if len(ms) != 1 || ms[0].Kind != "system" || !strings.Contains(ms[0].Body, "Write risk summary") {
		t.Fatalf("not asked after an interjected message: %+v", ms)
	}
}

// A plain chat that changed code this turn and didn't verify it (nothing run after, a failing
// check, a build only, a UI change not shown) is asked to at the turn's end, once per message
// of the user's, in one note with the todo list's; not when it verified, changed no code, or
// the user said not to run it.
func TestUnverifiedAtTurnEnd(t *testing.T) {
	defer func(d time.Duration) { todoEndSettle = d }(todoEndSettle)
	todoEndSettle = 10 * time.Millisecond
	e := newTestEngine(t)
	fakeWebs(t, e, false) // (web pages are asked for only where the chat's browser runs: here, whatever this machine is)
	o := chatOn(t, e, KindCompatible, "http://127.0.0.1:1/v1", "")
	c := &store.Thread{ProjectID: o.ProjectID, Kind: "chat", ModelID: o.ModelID, Status: "idle"} // (a working chat: its own container, a browser)
	if err := e.st.CreateThread(c); err != nil {
		t.Fatal(err)
	}
	mails := func() []store.Mail {
		ms, _ := e.st.TakeMail(c.ID, 50, false)
		return ms
	}
	ask := func(text string) {
		e.Emit(c.ProjectID, c.ID, "user_message", map[string]string{"text": text}, false)
		e.Emit(c.ProjectID, c.ID, "run_started", map[string]any{}, false)
	}
	tool := func(kind, title string, extra map[string]any) {
		pl := map[string]any{"title": title, "kind": kind, "status": "completed", "input": "{}"}
		for k, v := range extra {
			pl[k] = v
		}
		e.Emit(c.ProjectID, c.ID, "tool_call", pl, false)
	}
	edit := func(file string) {
		tool("edit", file, map[string]any{"input": `{"filePath":"/work/app/` + file + `","oldString":"a","newString":"b"}`})
	}
	say := func(text string) { e.Emit(c.ProjectID, c.ID, "assistant_text", map[string]string{"text": text}, false) }

	// nothing run after the change: asked, once per message
	ask("the filter returns done todos: fix it")
	tool("execute", "npm test", map[string]any{"exit": 0}) // (before the change: checks nothing of it)
	edit("store.js")
	say("Fixed.")
	e.todosLeftOpen(c, "end_turn")
	ms := mails()
	if len(ms) != 1 || ms[0].Kind != "system" || !strings.Contains(ms[0].Body, "ran nothing after your last change") ||
		!strings.Contains(ms[0].Body, "exercise the change itself") || strings.Contains(ms[0].Body, "todo list") {
		t.Fatalf("nothing run: %+v", ms)
	}
	e.Emit(c.ProjectID, c.ID, "run_started", map[string]any{}, false)
	say("Checked.")
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(); len(ms) != 0 {
		t.Fatalf("asked twice for one message: %+v", ms)
	}

	// a build only, with the todo list open: one note with both
	ask("now add PATCH /todos/:id")
	edit("server.js")
	tool("execute", "node --check server.js", map[string]any{"exit": 0})
	_ = e.st.SetTodos(c.ID, []byte(`[{"content":"Add PATCH","status":"completed"},{"content":"Test it","status":"in_progress"}]`))
	say("Added.")
	e.todosLeftOpen(c, "end_turn")
	ms = mails()
	if len(ms) != 1 || !strings.Contains(ms[0].Body, "only builds or lints it (`node --check server.js`)") || !strings.Contains(ms[0].Body, `"Test it" (in progress)`) ||
		!strings.Contains(ms[0].Body, "Update it after the checks") || strings.Count(ms[0].Body, "[Switchboard]") != 1 {
		t.Fatalf("a build only, with the list: %+v", ms)
	}
	_ = e.st.SetTodos(c.ID, []byte(`[]`))

	// a failing test last
	ask("rename the field")
	edit("store.js")
	tool("execute", "npm test", map[string]any{"exit": 1})
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(); len(ms) != 1 || !strings.Contains(ms[0].Body, "`npm test` (exit 1) after your last change failed") {
		t.Fatalf("failing: %+v", ms)
	}

	// verified (a test, then the server hit), no code changed, or told not to run: nothing
	ask("sort by date")
	edit("store.js")
	tool("execute", "npm test", map[string]any{"exit": 0})
	tool("execute", "curl -s localhost:3000/todos", map[string]any{"exit": 0})
	e.todosLeftOpen(c, "end_turn")
	ask("what does list() do?")
	tool("read", "store.js", nil)
	e.todosLeftOpen(c, "end_turn")
	ask("write the migration, don't run anything")
	edit("migrate.js")
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(); len(ms) != 0 {
		t.Fatalf("verified, no change, or told not to run: %+v", ms)
	}

	// a UI change tested but not shown: asked to show it; shown: nothing
	ask("make the header blue")
	edit("web/style.css")
	tool("execute", "npm test", map[string]any{"exit": 0})
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(); len(ms) != 1 || !strings.Contains(ms[0].Body, "touches the user interface (app/web/style.css)") || !strings.Contains(ms[0].Body, "screenshot") {
		t.Fatalf("UI not shown: %+v", ms)
	}
	ask("and the footer")
	edit("web/style.css")
	tool("execute", "npm test", map[string]any{"exit": 0})
	e.Emit(c.ProjectID, c.ID, "media", map[string]any{"mime": "image/png", "name": "footer.png"}, false)
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(); len(ms) != 0 {
		t.Fatalf("UI shown: %+v", ms)
	}

	// waiting for the user's answer, or stopped: nothing then; the change is still checked at the
	// next turn's end (a courtesy question doesn't lose it)
	ask("fix the sort")
	edit("store.js")
	say("Fixed. Want me to also add a test?")
	e.todosLeftOpen(c, "end_turn")
	e.todosLeftOpen(c, "cancelled")
	if ms := mails(); len(ms) != 0 {
		t.Fatalf("a question, or stopped: %+v", ms)
	}
	ask("no thanks")
	say("OK.")
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(); len(ms) != 1 || !strings.Contains(ms[0].Body, "ran nothing after your last change") {
		t.Fatalf("the change before the question: %+v", ms)
	}

	// a message the user interjects mid-turn doesn't hide the turn's change
	ask("make list() stable")
	edit("store.js")
	e.Emit(c.ProjectID, c.ID, "user_message", map[string]string{"text": "also keep ids"}, false) // (handed in the turn: no mail)
	say("Done.")
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(); len(ms) != 1 || !strings.Contains(ms[0].Body, "ran nothing") {
		t.Fatalf("an interjected message: %+v", ms)
	}

	// the user's undo (git puts the file back): nothing to verify
	ask("undo that last change")
	tool("execute", "git checkout -- store.js", map[string]any{"exit": 0})
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(); len(ms) != 0 {
		t.Fatalf("an undo: %+v", ms)
	}

	// a test written to fail, as asked: the note doesn't tell it to fix it outright
	ask("add a failing test that reproduces the crash, I'll fix it myself")
	edit("store_test.go")
	tool("execute", "go test ./...", map[string]any{"exit": 1})
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(); len(ms) != 1 || !strings.Contains(ms[0].Body, "If that failure is expected") || strings.Contains(ms[0].Body, "Fix what fails") {
		t.Fatalf("an expected failure: %+v", ms)
	}

	// a UI change shown, then a change whose files aren't known (no fingerprint): not asked to
	// show it again
	ask("restyle the header")
	edit("web/style.css")
	e.Emit(c.ProjectID, c.ID, "media", map[string]any{"mime": "image/png", "name": "header.png"}, false)
	tool("execute", "sed -i s/a/b/ gen/colors.py", map[string]any{"exit": 0})
	tool("execute", "npm test", map[string]any{"exit": 0})
	e.todosLeftOpen(c, "end_turn")
	if ms := mails(); len(ms) != 0 {
		t.Fatalf("shown, then a change of unknown files: %+v", ms)
	}
}

// The note about the user's open questions (askclose.go) starts a short turn told to say
// nothing. At its end the chat's last words are those of the turn before it, the one that
// answered the user: a question there still holds the list's reminder back.
func TestTodosLeftOpenAfterQuestionNoteTurn(t *testing.T) {
	e := newTestEngine(t)
	c := chatOn(t, e, KindCompatible, "http://127.0.0.1:1/v1", "")
	c.Kind, c.Status = "chat", "idle"
	_ = e.st.SetTodos(c.ID, []byte(`[{"content":"Write risk summary","status":"pending"}]`))
	userTurn := func(text, reply string, noteMail int64) {
		t.Helper()
		ev := e.Emit(c.ProjectID, c.ID, "user_message", map[string]string{"text": text}, false)
		if ev == nil {
			t.Fatal("no user_message event")
		}
		e.Emit(c.ProjectID, c.ID, "run_started", map[string]any{}, false)
		e.Emit(c.ProjectID, c.ID, "assistant_text", map[string]string{"text": reply}, false)
		// its end sent the note about an open question; the note's turn closed it, with a word
		e.questionEndAsked.Store(c.ID, questionAsk{msg: ev.ID, mail: noteMail})
		e.Emit(c.ProjectID, c.ID, "run_started", map[string]any{"mail_ids": []int64{noteMail}}, false)
		e.Emit(c.ProjectID, c.ID, "assistant_text", map[string]string{"text": "Closed."}, false)
	}
	userTurn("go with Postgres", "Postgres it is. Shall I also migrate the data?", 7)
	e.todosLeftOpen(c, "end_turn")
	if ms, _ := e.st.TakeMail(c.ID, 50, false); len(ms) != 0 {
		t.Fatalf("reminded while it waits for the user's answer: %+v", ms)
	}
	userTurn("yes, migrate it", "Migrated.", 8)
	e.todosLeftOpen(c, "end_turn")
	if ms, _ := e.st.TakeMail(c.ID, 50, false); len(ms) != 1 || !strings.Contains(ms[0].Body, `"Write risk summary"`) {
		t.Fatalf("not reminded after the note's turn: %+v", ms)
	}
}
