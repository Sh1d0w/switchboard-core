package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core/llm"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// swapKind replaces a kind's check and apply for one test (tests of this package don't run in
// parallel).
func swapKind(t *testing.T, kind string, check, apply func(ctx context.Context, e *Engine, id string, after map[string]string) error) {
	t.Helper()
	k := opKinds[kind]
	was := *k
	t.Cleanup(func() { *k = was })
	if check != nil {
		k.check = check
	}
	if apply != nil {
		k.apply = apply
	}
}

// A conversation deleted while its approved change is being made waits for the change: the
// card ends applied (in the audit too), never cancelled, and the answer isn't a 404.
func TestOperatorDeleteWaitsForApply(t *testing.T) {
	for name, all := range map[string]bool{"one": false, "all": true} {
		t.Run(name, func(t *testing.T) {
			s := newOpSetup(t, KindCompatible)
			c := s.conv(t, s.p.ID)
			p, err := s.e.opProposal(context.Background(), c, "set_project_effort", s.p.ID, "high", "why")
			if err != nil {
				t.Fatal(err)
			}
			applying, release := make(chan struct{}), make(chan struct{})
			real := opKinds["set_project_effort"].apply
			swapKind(t, "set_project_effort", nil, func(ctx context.Context, e *Engine, id string, after map[string]string) error {
				close(applying)
				<-release
				return real(ctx, e, id, after)
			})
			type answer struct {
				p   *store.OpProposal
				err error
			}
			answered, deleted := make(chan answer, 1), make(chan error, 1)
			go func() {
				got, err := s.e.AnswerOperatorProposal(context.Background(), p.ID, "approve")
				answered <- answer{got, err}
			}()
			<-applying
			go func() {
				if all {
					deleted <- s.e.DeleteOperatorConversations()
				} else {
					deleted <- s.e.DeleteOperatorConversation(c.ID)
				}
			}()
			select {
			case err := <-deleted:
				t.Fatalf("all %v: the delete didn't wait for the change being made (%v)", all, err)
			case <-time.After(300 * time.Millisecond):
			}
			if _, err := s.e.st.OpConversation(c.ID); err != nil {
				t.Fatalf("all %v: the conversation went while its change was being made: %v", all, err)
			}
			close(release)
			if a := <-answered; a.err != nil || a.p.State != store.OpApplied {
				t.Fatalf("all %v: the approval: %v %+v", all, a.err, a.p)
			}
			if err := <-deleted; err != nil {
				t.Fatalf("all %v: delete: %v", all, err)
			}
			if _, err := s.e.st.OpConversation(c.ID); err == nil {
				t.Errorf("all %v: the conversation is still there", all)
			}
			audit, err := s.e.st.OpAuditOf(p.ID)
			if err != nil || len(audit) != 1 || audit[0].Outcome != store.OpApplied || audit[0].Answer != "approve" {
				t.Errorf("all %v: audit: %v %+v", all, err, audit)
			}
			if cur, _ := s.e.st.Project(s.p.ID); cur.DefaultEffort != "high" {
				t.Errorf("all %v: not applied: %q", all, cur.DefaultEffort)
			}
		})
	}
}

// An approval is applied whole when the app that sent it goes away: its check and its change
// get a context that doesn't end with the request.
func TestOperatorApplyOutlivesRequest(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	p, err := s.e.opProposal(context.Background(), s.conv(t, s.p.ID), "set_project_effort", s.p.ID, "high", "why")
	if err != nil {
		t.Fatal(err)
	}
	type key struct{}
	var seen []error
	var value any
	real := *opKinds["set_project_effort"]
	swapKind(t, "set_project_effort", func(ctx context.Context, e *Engine, id string, after map[string]string) error {
		seen = append(seen, ctx.Err())
		return real.check(ctx, e, id, after)
	}, func(ctx context.Context, e *Engine, id string, after map[string]string) error {
		seen, value = append(seen, ctx.Err()), ctx.Value(key{})
		return real.apply(ctx, e, id, after)
	})
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "kept"))
	cancel() // (the client is gone)
	got, err := s.e.AnswerOperatorProposal(ctx, p.ID, "approve")
	if err != nil || got.State != store.OpApplied {
		t.Fatalf("approved by a client that left: %v %+v", err, got)
	}
	if len(seen) != 2 || seen[0] != nil || seen[1] != nil || value != "kept" {
		t.Errorf("the contexts the change got: %v, value %v", seen, value)
	}
	if cur, _ := s.e.st.Project(s.p.ID); cur.DefaultEffort != "high" {
		t.Errorf("not applied: %q", cur.DefaultEffort)
	}
}

// A retry isn't proposed for an archived chat (it would take it out of the archive, which the
// card doesn't say), and a chat archived by the time a retry or restart is approved makes the
// card stale, whatever it was proposed against.
func TestOperatorRetryArchived(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	ctx := context.Background()
	failed := &store.Thread{ProjectID: s.p.ID, Kind: "chat", Title: "Broken start", Status: "error"}
	if err := s.e.st.CreateThread(failed); err != nil {
		t.Fatal(err)
	}
	l := s.e.lock("start:" + failed.ID) // (no container starts here)
	l.Lock()
	t.Cleanup(l.Unlock)
	c := s.conv(t, s.p.ID)
	p, err := s.e.opProposal(ctx, c, "retry_start", failed.ID, "", "why")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.e.SetArchived(failed.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.e.opProposal(ctx, c, "retry_start", failed.ID, "", "why"); err == nil || !strings.Contains(err.Error(), "archived") {
		t.Errorf("a retry proposed for an archived chat: %v", err)
	}
	// (a card written against an archived chat, as one stored before this rule could be)
	var plan opPlan
	_ = json.Unmarshal(p.Plan, &plan)
	plan.Before["archived"] = "yes"
	raw, _ := json.Marshal(plan)
	p.Plan = raw
	if state, _ := s.e.opApply(ctx, p); state != store.OpStale {
		t.Errorf("a retry applied to an archived chat: %s", state)
	}
	got, err := s.e.AnswerOperatorProposal(ctx, p.ID, "approve")
	if err != nil || got.State != store.OpStale {
		t.Fatalf("approved after it was archived: %v %+v", err, got)
	}
	if th, _ := s.e.st.Thread(failed.ID); !th.Archived || th.Status != "error" {
		t.Errorf("the stale retry touched the chat: %+v", th)
	}
}

// Deep links are the contract's forms and no other: what only looks like one is plain text, and
// the scope check gets the chat's id exactly as the link names it.
func TestOperatorDeepLinkForms(t *testing.T) {
	const mine, theirs = "t1b35c7a398", "t9f8e7d6c5b"
	var asked []string
	ok := func(chat string) bool {
		asked = append(asked, chat)
		return chat == mine
	}
	for _, target := range []string{
		"switchboard:settings/models", "switchboard:settings/web-search",
		"switchboard:project/pj_7a2a88628a/machines", "switchboard:machine/mc_0a1b2c3d4e", "switchboard:machine/local",
		"switchboard:automation/sc_0a1b2c3d4e", "switchboard:chat/" + mine,
		"switchboard:draft/" + mine + "?text=hello", "switchboard:draft/" + mine + "?text=run%20the+tests%3F",
	} {
		in := "[x](" + target + ")"
		if got := opPlainLinks(in, ok); got != in {
			t.Errorf("%s isn't kept: %q", target, got)
		}
	}
	for _, target := range []string{
		// another project's chat, by every way of writing a chat's link
		"switchboard:chat/" + theirs, "switchboard:draft/" + theirs + "?text=x",
		// the forms that skipped the scope check
		"switchboard://draft/" + theirs + "?text=x", "switchboard:/draft/" + theirs + "?text=x", "switchboard:///chat/" + theirs,
		"switchboard:draft/" + mine + "/../" + theirs + "?text=x", "switchboard:chat/" + mine + "/../" + theirs,
		"switchboard:draft%2F" + theirs + "?text=x", "switchboard:%64raft/" + theirs + "?text=x", "switchboard:dr%61ft/" + theirs,
		"switchboard:Draft/" + theirs + "?text=x", "SWITCHBOARD:draft/" + theirs + "?text=x", "Switchboard:chat/" + theirs,
		"switchboard:draft/" + mine + "?text=x&to=" + theirs, "switchboard:draft/" + mine + "?to=" + theirs + "&text=x",
		"switchboard:draft/" + mine + "?text=x#" + theirs, "switchboard:chat/" + mine + "?x=1", "switchboard:chat/" + mine + "#x",
		"switchboard:draft/" + mine, "switchboard:draft/" + mine + "?text=", "switchboard:draft/" + mine + "?text=%zz",
		// forms the contract doesn't have
		"switchboard:settings/nope", "switchboard:settings/models/x", "switchboard:project/pj_1/nope", "switchboard:project/pj_1",
		"switchboard:machine/a/b", "switchboard:machine/..", "switchboard:thread/" + mine, "switchboard:", "switchboard:chat/",
		"switchboard:chat/T1B35C7A398", "switchboard:settings/models?x=1", "switchboard:settings/models%0A",
	} {
		in := "[x](" + target + ")"
		got := opPlainLinks(in, ok)
		if strings.Contains(got, "](") || !strings.Contains(got, "x (") {
			t.Errorf("%s is still a link: %q", target, got)
		}
		if got := opPlainLinks("<"+target+">", ok); strings.HasPrefix(got, "<") {
			t.Errorf("<%s> is still a link: %q", target, got)
		}
	}
	for _, id := range asked {
		if id != mine && id != theirs {
			t.Errorf("the scope check was asked about %q", id)
		}
	}
	// with no scope check (nil) the forms are checked all the same
	if got := opPlainLinks("[x](switchboard://chat/"+mine+")", nil); strings.Contains(got, "](") {
		t.Errorf("no scope check, no form check: %q", got)
	}
}

// A project conversation's answer can't link into another project by a path that only starts
// with a chat of its own.
func TestOperatorDeepLinkBypasses(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	other := &store.Project{Name: "Other"}
	if err := s.e.st.CreateProject(other); err != nil {
		t.Fatal(err)
	}
	theirs := &store.Thread{ProjectID: other.ID, Kind: "chat", Title: "Theirs", Status: "idle"}
	if err := s.e.st.CreateThread(theirs); err != nil {
		t.Fatal(err)
	}
	text := "[a](switchboard://draft/" + theirs.ID + "?text=x) [b](switchboard:/draft/" + theirs.ID + "?text=x) " +
		"[c](switchboard:draft/" + s.chat.ID + "/../" + theirs.ID + "?text=x) [d](switchboard:%64raft/" + theirs.ID + "?text=x) " +
		"<switchboard://chat/" + theirs.ID + "> [mine](switchboard:draft/" + s.chat.ID + "?text=ok)"
	s.fake.script(opStep{text: text})
	c := s.conv(t, s.p.ID)
	s.ask(t, c.ID, "draft it")
	got := opOf(s.events(t, c.ID), "assistant_text")[0].p["text"].(string)
	if n := strings.Count(got, "]("); n != 1 || !strings.Contains(got, "[mine](switchboard:draft/"+s.chat.ID+"?text=ok)") || strings.Contains(got, "<switchboard:") {
		t.Errorf("links into another project: %q", got)
	}
}

// What is kept of an answer is masked whole: an Anthropic turn goes back as the vendor's record
// of it (its text and its calls' inputs too), so that record is cleaned, and reasoning whose
// signed thinking holds a secret is dropped rather than sent or rewritten.
func TestOperatorCleanMessage(t *testing.T) {
	clean := func(s string) string { return strings.ReplaceAll(s, "hunter2", "•••") }
	details := func(thinking string) json.RawMessage {
		b, _ := json.Marshal([]map[string]any{
			{"type": "thinking", "thinking": thinking, "signature": "c2lnbmVkLWJ5LWh1bnRlcjI="},
			{"type": "redacted_thinking", "data": "hunter2-opaque"},
			{"type": "text", "text": "The token is hunter2."},
			{"type": "tool_use", "id": "toolu_1", "name": "server_log", "input": map[string]any{"grep": "hunter2", "lines": 5}},
		})
		return b
	}
	msg := llm.Message{Role: llm.RoleAssistant, Text: "The token is hunter2.",
		Calls:     []llm.ToolCall{{ID: "toolu_1", Name: "server_log", Args: `{"grep":"hunter2","lines":5}`}, {ID: "toolu_2", Name: "x", Args: `{"q": hunter2`, Malformed: "not JSON"}},
		Reasoning: []llm.Reasoning{{Kind: KindAnthropic, Text: "I should look.", Details: details("I should look.")}}}
	got := opCleanMessage(msg, clean)
	b, _ := json.Marshal(got)
	if len(got.Reasoning) != 1 || strings.Contains(strings.ReplaceAll(string(b), "hunter2-opaque", ""), "hunter2") {
		t.Fatalf("kept: %s", b)
	}
	for _, want := range []string{`"signature":"c2lnbmVkLWJ5LWh1bnRlcjI="`, `"data":"hunter2-opaque"`, `"thinking":"I should look."`, `"lines":5`, `The token is •••.`, `"id":"toolu_1"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %s in %s", want, b)
		}
	}
	if msg.Calls[0].Args != `{"grep":"hunter2","lines":5}` {
		t.Error("the message it was given changed")
	}
	// a secret in the signed thinking: the reasoning can't go back
	msg.Reasoning = []llm.Reasoning{{Kind: KindAnthropic, Text: "It is hunter2.", Details: details("It is hunter2.")}}
	got = opCleanMessage(msg, clean)
	if b, _ := json.Marshal(got); len(got.Reasoning) != 0 || strings.Contains(string(b), "hunter2") {
		t.Errorf("signed thinking with a secret: %s", b)
	}
	// OpenRouter's record, and plain reasoning text (no signature: masked in place)
	msg.Reasoning = []llm.Reasoning{
		{Kind: KindOpenRouter, Text: "hunter2?", Details: json.RawMessage(`[{"type":"reasoning.summary","summary":"hunter2?","format":"x","index":0}]`)},
		{Kind: KindCompatible, Text: "hunter2!"},
		{Kind: KindOpenRouter, Text: "", Details: json.RawMessage(`[{"type":"reasoning.encrypted","data":"hunter2","id":"rs_1"}]`)},
		{Kind: KindOpenRouter, Text: "ok", Details: json.RawMessage(`not json`)},
	}
	got = opCleanMessage(msg, clean)
	if len(got.Reasoning) != 3 || got.Reasoning[0].Text != "•••?" || !strings.Contains(string(got.Reasoning[0].Details), `"summary":"•••?"`) ||
		got.Reasoning[1].Text != "•••!" || string(got.Reasoning[2].Details) != `[{"type":"reasoning.encrypted","data":"hunter2","id":"rs_1"}]` {
		t.Errorf("other kinds: %+v", got.Reasoning)
	}
}

// Reasoning and signatures go back to the model that wrote them only: another model of the same
// kind gets the text and the calls. And what a turn stores of an answer names its model.
func TestOperatorReasoningIsOneModels(t *testing.T) {
	row := func(model string) store.OpMessage {
		b, _ := json.Marshal(opStored{Model: model, Message: llm.Message{Role: llm.RoleAssistant, Text: "Earlier.",
			Calls:     []llm.ToolCall{{ID: "c1", Name: "list_models", Args: "{}", Signature: "google-sig"}},
			Reasoning: []llm.Reasoning{{Kind: KindAnthropic, Text: "A thought.", Details: json.RawMessage(`[{"type":"thinking","thinking":"A thought.","signature":"sig-of-a"}]`)}}}})
		return store.OpMessage{ID: 1, Body: b}
	}
	for model, kept := range map[string]bool{"pv_a/opus": true, "pv_a/haiku": false, "": false} {
		msgs, _ := opDecode([]store.OpMessage{row(model)}, "pv_a/opus")
		if len(msgs) != 1 || msgs[0].Text != "Earlier." || len(msgs[0].Calls) != 1 || msgs[0].Calls[0].Args != "{}" {
			t.Fatalf("%q: %+v", model, msgs)
		}
		if got := len(msgs[0].Reasoning) == 1 && msgs[0].Calls[0].Signature == "google-sig"; got != kept {
			t.Errorf("written by %q, read for pv_a/opus: reasoning and signature kept %v, want %v (%+v)", model, got, kept, msgs[0])
		}
		if !kept && (len(msgs[0].Reasoning) != 0 || msgs[0].Calls[0].Signature != "") {
			t.Errorf("written by %q: %+v", model, msgs[0])
		}
	}

	// in a conversation: a signed thought of this model goes back, another model's of the same
	// kind doesn't
	s := newOpSetup(t, KindAnthropic)
	c := s.conv(t, "")
	thought := func(model, text string) *store.OpMessage {
		b, _ := json.Marshal(opStored{Model: model, Message: llm.Message{Role: llm.RoleAssistant, Text: "Said by " + text + ".",
			Reasoning: []llm.Reasoning{{Kind: KindAnthropic, Text: text, Details: json.RawMessage(`[{"type":"thinking","thinking":"` + text + `","signature":"sig-` + text + `"},{"type":"text","text":"Said by ` + text + `."}]`)}}}})
		return &store.OpMessage{Body: b}
	}
	if err := s.e.st.AppendOpMessages(c.ID, []*store.OpMessage{{Body: json.RawMessage(`{"role":"user","text":"first"}`)}, thought(s.model, "THIS-MODEL"),
		{Body: json.RawMessage(`{"role":"user","text":"second"}`)}, thought("pv_other/m2", "OTHER-MODEL")}); err != nil {
		t.Fatal(err)
	}
	s.ask(t, c.ID, "again")
	req := s.fake.requests()[0]
	if !strings.Contains(req, "sig-THIS-MODEL") || strings.Contains(req, "sig-OTHER-MODEL") || strings.Contains(req, `"thinking":"OTHER-MODEL"`) || !strings.Contains(req, "Said by OTHER-MODEL.") {
		t.Errorf("the request: %.1500s", req)
	}
	rows, _ := s.e.st.OpMessages(c.ID, 0)
	var last opStored
	_ = json.Unmarshal(rows[len(rows)-1].Body, &last)
	if last.Role != llm.RoleAssistant || last.Model != s.model || last.Text != "Done." {
		t.Errorf("the stored answer: %s", rows[len(rows)-1].Body)
	}
}

// A secret saved after a tool's result (or anything else of the conversation) was stored is
// masked when the conversation is next read for the model.
func TestOperatorMasksStoredMessagesAsRead(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	c := s.conv(t, s.p.ID)
	const secret = "late-secret-value-4411"
	call, _ := json.Marshal(llm.Message{Role: llm.RoleAssistant, Calls: []llm.ToolCall{{ID: "c1", Name: "project_settings", Args: `{"note":"` + secret + `"}`}}})
	result, _ := json.Marshal(llm.Message{Role: llm.RoleTool, CallID: "c1", Text: "Result: TOKEN is " + secret})
	if err := s.e.st.AppendOpMessages(c.ID, []*store.OpMessage{{Body: json.RawMessage(`{"role":"user","text":"is it ` + secret + `?"}`)}, {Body: call}, {Body: result}}); err != nil {
		t.Fatal(err)
	}
	if err := s.e.st.SetOpSummary(c.ID, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.e.st.PutSecret(s.p.ID, "TOKEN", secret, "chat"); err != nil {
		t.Fatal(err)
	}
	s.ask(t, c.ID, "and now?")
	req := s.fake.requests()[0]
	if strings.Contains(req, secret) || !strings.Contains(req, "TOKEN is ") || !strings.Contains(req, "and now?") {
		t.Errorf("a secret saved since went to the model: %.1500s", req)
	}
}

// The stream's events of no conversation (settings changes, deletions) go by age; a
// conversation's stay, and so does the newest event, whatever it is.
func TestOperatorEventsOfNoConversationArePruned(t *testing.T) {
	s := newOpSetup(t, KindCompatible) // (its settings change is the first event)
	c := s.conv(t, "")
	old := s.e.now().Add(-opEventKeep - time.Hour).UnixMilli()
	evs := []*store.Event{
		{Type: "op_settings", Payload: json.RawMessage(`{}`), TS: old},
		{Type: "op_conversation_deleted", Payload: json.RawMessage(`{"id":"op_gone"}`), TS: old},
		{ThreadID: c.ID, Type: "user_message", Payload: json.RawMessage(`{"text":"old"}`), TS: old},
		{Type: "op_conversation_deleted", Payload: json.RawMessage(`{"id":"op_new"}`)},
	}
	if err := s.e.st.AppendOpEvents(evs, nil); err != nil {
		t.Fatal(err)
	}
	before, _ := s.e.st.OpStreamEvents(0, 1000)
	s.e.opPruneEvents()
	after, _ := s.e.st.OpStreamEvents(0, 1000)
	var left []int64
	for _, ev := range after {
		left = append(left, ev.ID)
	}
	if len(after) != len(before)-2 {
		t.Errorf("pruned: %d of %d left (%v)", len(after), len(before), left)
	}
	for _, ev := range after {
		if ev.ID == evs[0].ID || ev.ID == evs[1].ID {
			t.Errorf("an old event of no conversation is left: %+v", ev)
		}
	}
	if evs, _ := s.e.st.OpEvents(c.ID, store.EventsQuery{}); len(evs) < 2 {
		t.Errorf("the conversation's old events went: %+v", evs)
	}
	if last := s.e.LastOperatorEvent(); last != evs[3].ID {
		t.Errorf("the stream's newest id: %d, want %d", last, evs[3].ID)
	}
	// the newest event stays even when it is old and of no conversation
	lone := &store.Event{Type: "op_settings", Payload: json.RawMessage(`{}`), TS: old}
	if err := s.e.st.AppendOpEvents([]*store.Event{lone}, nil); err != nil {
		t.Fatal(err)
	}
	s.e.opPruneEvents()
	if last := s.e.LastOperatorEvent(); last != lone.ID {
		t.Errorf("the newest event was pruned: %d, want %d", last, lone.ID)
	}
}

// A machines card says where chats can start after the change: labels are all-of, so two
// machines' own labels together fit no machine.
func TestOperatorMachinesCard(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	ctx := context.Background()
	for name, labels := range map[string][]string{"pier": {"pier", "linux"}, "atlas": {"atlas", "linux"}} {
		if _, _, err := s.e.st.CreateMachine(name, labels, 4); err != nil {
			t.Fatal(err)
		}
	}
	c := s.conv(t, s.p.ID)
	effect := func(value string) string {
		t.Helper()
		p, err := s.e.opProposal(ctx, c, "set_project_machines", s.p.ID, value, "why")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.e.AnswerOperatorProposal(ctx, p.ID, "deny"); err != nil {
			t.Fatal(err)
		}
		return p.Effects[0]
	}
	if got := effect(`["pier", "atlas"]`); got != "No machine has all of these labels now: chats can't start until one does" {
		t.Errorf("both machines' own labels: %q", got)
	}
	if got := effect(`["linux"]`); got != "Chats can start only on a machine with all of these labels: atlas (offline), pier (offline). None of them is online now: chats wait until one is" {
		t.Errorf("a label both carry: %q", got)
	}
	if got := effect(`["atlas", "linux"]`); !strings.HasPrefix(got, "Chats can start only on a machine with all of these labels: atlas (offline).") {
		t.Errorf("one machine's labels: %q", got)
	}
	if help := opKinds["set_project_machines"].help; !strings.Contains(help, "ALL") || !strings.Contains(help, "either of two machines") {
		t.Errorf("the kind's help: %q", help)
	}
	for _, name := range []string{"project_settings", "list_machines"} {
		if tool, ok := opToolByName(name, ""); !ok || !strings.Contains(tool.desc, "ALL") {
			t.Errorf("%s doesn't say labels are all-of: %q", name, tool.desc)
		}
	}
}

// A model shows the same way on both sides of a card: its name, then its id, whether or not
// its vendor gave it a display name.
func TestOperatorModelCardSides(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	ctx := context.Background()
	pv, err := s.e.st.CreateProvider("router", KindOpenRouter, "https://openrouter.example/api/v1", "or-key-"+strings.Repeat("y", 16))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.e.st.SyncModels(pv.ID, []string{"deepseek/flash"}, nil); err != nil {
		t.Fatal(err)
	}
	named := pv.ID + "/deepseek/flash"
	yes := true
	if err := s.e.st.UpdateModelTest(named, func(c *store.Caps) { c.Tools, c.Label = &yes, "DeepSeek: Flash" }); err != nil {
		t.Fatal(err)
	}
	c := s.conv(t, s.p.ID)
	p, err := s.e.opProposal(ctx, c, "set_project_models", s.p.ID, `{"default_model": "`+named+`", "fallback_model": "`+s.model+`"}`, "why")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		"default_model":  {"m (" + s.model + ")", "DeepSeek: Flash (" + named + ")"},
		"fallback_model": {"none: wait", "m (" + s.model + ")"},
	}
	if len(p.Changes) != 2 {
		t.Fatalf("changes: %+v", p.Changes)
	}
	for _, ch := range p.Changes {
		if w := want[ch.Field]; ch.Before != w[0] || ch.After != w[1] {
			t.Errorf("%s: %q → %q, want %q → %q", ch.Field, ch.Before, ch.After, w[0], w[1])
		}
	}
	// the advisor's card, and the server's: the same
	a, err := s.e.opProposal(ctx, c, "set_project_stage", s.p.ID, `{"stage": "advisor", "model": "`+s.model+`"}`, "why")
	if err != nil || len(a.Changes) != 1 || a.Changes[0].Before != "the server's default" || a.Changes[0].After != "m ("+s.model+")" {
		t.Errorf("advisor: %v %+v", err, a)
	}
}

// The health check's agents area says when a chat has messages it can't take because no
// machine can run it: its own is offline, or none online carries its project's labels.
func TestOperatorHealthWaitingForMachine(t *testing.T) {
	s := newOpSetup(t, KindCompatible)
	if a := s.e.opHealthAgents(""); a.Level != "ok" || a.Text != "0 running" {
		t.Fatalf("nothing waiting: %+v", a)
	}
	m, _, err := s.e.st.CreateMachine("pier", []string{"pier"}, 4)
	if err != nil {
		t.Fatal(err)
	}
	// a chat with a message waiting, on a machine that is offline
	if err := s.e.st.SetThreadMachine(s.chat.ID, m.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.e.st.PutMail(&store.Mail{ThreadID: s.chat.ID, Kind: "user", Body: "run the tests"}); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"", s.p.ID} {
		if a := s.e.opHealthAgents(scope); a.Level != "warn" || a.Text != "0 running; 1 chat waits for a machine, with messages not delivered" {
			t.Errorf("scope %q: %+v", scope, a)
		}
	}
	// one not placed yet, whose project needs a label no online machine carries
	s.p.MachineLabels = []string{"pier"}
	if err := s.e.st.UpdateProject(s.p); err != nil {
		t.Fatal(err)
	}
	fresh := &store.Thread{ProjectID: s.p.ID, Kind: "chat", Title: "Second", Status: "idle"}
	if err := s.e.st.CreateThread(fresh); err != nil {
		t.Fatal(err)
	}
	quiet := &store.Thread{ProjectID: s.p.ID, Kind: "chat", Title: "Nothing waits here", Status: "idle"}
	if err := s.e.st.CreateThread(quiet); err != nil {
		t.Fatal(err)
	}
	if err := s.e.st.PutMail(&store.Mail{ThreadID: fresh.ID, Kind: "user", Body: "hello"}); err != nil {
		t.Fatal(err)
	}
	a := s.e.opHealthAgents(s.p.ID)
	if a.Level != "warn" || !strings.Contains(a.Text, "2 chats wait for a machine") || strings.Contains(a.Text, "Second") || strings.Contains(a.Text, "Nothing waits here") {
		t.Errorf("two waiting: %+v", a)
	}
	// a chat of a project that needs no label isn't waiting for one (this computer runs it)
	other := &store.Project{Name: "Other"}
	if err := s.e.st.CreateProject(other); err != nil {
		t.Fatal(err)
	}
	free := &store.Thread{ProjectID: other.ID, Kind: "chat", Title: "Free", Status: "idle"}
	if err := s.e.st.CreateThread(free); err != nil {
		t.Fatal(err)
	}
	if err := s.e.st.PutMail(&store.Mail{ThreadID: free.ID, Kind: "user", Body: "hello"}); err != nil {
		t.Fatal(err)
	}
	if a := s.e.opHealthAgents(other.ID); a.Level != "ok" {
		t.Errorf("a chat any machine can run: %+v", a)
	}
}
