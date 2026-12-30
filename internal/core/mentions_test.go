package core

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// mentionSetup: two Anthropic accounts that both have Claude Opus 5.5, Sonnet on one, an
// embedding model, and a project with a coordinator and a plain chat (Docker is faked: a
// message wakes its chat).
func mentionSetup(t *testing.T) (e *Engine, work, personal *store.Provider, p *store.Project) {
	t.Helper()
	e = newTestEngine(t)
	installFakeDocker(t)
	yes := true
	var err error
	if work, err = e.st.CreateProvider("Work", KindAnthropic, "http://127.0.0.1:1/v1", "k"); err != nil {
		t.Fatal(err)
	}
	if personal, err = e.st.CreateProvider("Personal", KindAnthropic, "http://127.0.0.1:1/v1", "k"); err != nil {
		t.Fatal(err)
	}
	opus := store.Caps{Tools: &yes, Label: "Claude Opus 5.5"}
	_ = e.st.SyncModels(work.ID, []string{"claude-opus-5-5", "claude-sonnet-5-5", "text-embed-3"}, map[string]store.Caps{
		"claude-opus-5-5": opus, "claude-sonnet-5-5": {Tools: &yes, Label: "Claude Sonnet 5.5"}})
	_ = e.st.SyncModels(personal.ID, []string{"claude-opus-5-5"}, map[string]store.Caps{"claude-opus-5-5": opus})
	p = &store.Project{Name: "p", DefaultModel: work.ID + "/claude-sonnet-5-5"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	return
}

func lastUserMessage(t *testing.T, e *Engine, threadID string) (text string, mentions []MentionSnap) {
	t.Helper()
	evs, _ := e.st.Events("", threadID, 0, 1000)
	for _, ev := range evs {
		if ev.Type == "user_message" {
			var p struct {
				Text     string        `json:"text"`
				Mentions []MentionSnap `json:"mentions"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			text, mentions = p.Text, p.Mentions
		}
	}
	return
}

func userMail(t *testing.T, e *Engine, threadID string) string {
	t.Helper()
	ms, _ := e.st.TakeMail(threadID, 20, false)
	for _, m := range ms {
		if m.Kind == "user" {
			return m.Body
		}
	}
	t.Fatalf("no user mail in %s: %+v", threadID, ms)
	return ""
}

// In the coordinator a mention names the exact model and account for the work: the agent
// reads the id to pass spawn_agent, the transcript keeps the text as typed with a snapshot,
// and the coordinator's own model stays.
func TestMentionInTheCoordinator(t *testing.T) {
	e, work, personal, p := mentionSetup(t)
	orch := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: p.DefaultModel}
	_ = e.st.CreateThread(orch)
	text := "review it with @Claude Opus 5.5 · Personal, then fix with @Claude Sonnet 5.5"
	err := e.PostUserMessageWith(orch.ID, text, store.Grant{}, nil, []Mention{
		{ModelID: personal.ID + "/claude-opus-5-5", Text: "@Claude Opus 5.5 · Personal"},
		{ModelID: work.ID + "/claude-sonnet-5-5", Text: "@Claude Sonnet 5.5"},
		{ModelID: work.ID + "/claude-opus-5-5", Text: "@gone from the text"}, // edited away: dropped
	})
	if err != nil {
		t.Fatal(err)
	}
	body := userMail(t, e, orch.ID)
	want := `review it with [model "Claude Opus 5.5" on account "Personal", id "` + personal.ID + `/claude-opus-5-5"], then fix with [model "Claude Sonnet 5.5" on account "Work", id "` + work.ID + `/claude-sonnet-5-5"]` +
		"\n\n" + mentionHint
	if body != want {
		t.Errorf("mail body:\n%s\nwant:\n%s", body, want)
	}
	got, snaps := lastUserMessage(t, e, orch.ID)
	if got != text || len(snaps) != 2 || snaps[0] != (MentionSnap{ModelID: personal.ID + "/claude-opus-5-5", Text: "@Claude Opus 5.5 · Personal", Label: "Claude Opus 5.5", ProviderID: personal.ID, Provider: "Personal"}) {
		t.Errorf("event: %q %+v", got, snaps)
	}
	if th, _ := e.st.Thread(orch.ID); th.ModelID != p.DefaultModel {
		t.Errorf("the coordinator switched to %s", th.ModelID)
	}
}

// In any other chat a mention asks that model as a consult agent (consult.go): the chat keeps
// its model, and the message reaches it with the request to hand over; two different models
// are refused before anything, and the chat's own model is only named.
func TestMentionAsksAConsultInAPlainChat(t *testing.T) {
	e, work, personal, p := mentionSetup(t)
	sonnet := work.ID + "/claude-sonnet-5-5"
	chat := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: sonnet}
	_ = e.st.CreateThread(chat)
	opus := personal.ID + "/claude-opus-5-5"

	err := e.PostUserMessageWith(chat.ID, "@Claude Opus 5.5 and @Claude Sonnet 5.5", store.Grant{}, nil, []Mention{
		{ModelID: opus, Text: "@Claude Opus 5.5"}, {ModelID: sonnet, Text: "@Claude Sonnet 5.5"}})
	if err == nil || !strings.Contains(err.Error(), "mention one model") {
		t.Fatalf("two models: %v", err)
	}
	if got, _ := lastUserMessage(t, e, chat.ID); got != "" {
		t.Fatalf("a refused message reached the transcript: %q", got)
	}

	if err := e.PostUserMessageWith(chat.ID, "@Claude Opus 5.5 · Personal take a look", store.Grant{}, nil, []Mention{
		{ModelID: opus, Text: "@Claude Opus 5.5 · Personal"}, {ModelID: opus, Text: "@Claude Opus 5.5 · Personal"}}); err != nil {
		t.Fatal(err)
	}
	if th, _ := e.st.Thread(chat.ID); th.ModelID != sonnet {
		t.Fatalf("the chat switched: %s", th.ModelID)
	}
	kids, _ := e.st.Children(chat.ID)
	if len(kids) != 1 || !isConsult(&kids[0]) || kids[0].ModelID != opus {
		t.Fatalf("no consult: %+v", kids)
	}
	body := userMail(t, e, chat.ID)
	if !strings.HasPrefix(body, `[consult agent on model "Claude Opus 5.5", account "Personal"] take a look`) || !strings.Contains(body, kids[0].ID) {
		t.Errorf("mail: %s", body)
	}
	if got, snaps := lastUserMessage(t, e, chat.ID); got != "@Claude Opus 5.5 · Personal take a look" || len(snaps) != 1 {
		t.Errorf("transcript: %q %+v", got, snaps)
	}
	// the chat's own model: only named, nothing asked
	if err := e.PostUserMessageWith(chat.ID, "@Claude Sonnet 5.5 again", store.Grant{}, nil, []Mention{{ModelID: sonnet, Text: "@Claude Sonnet 5.5"}}); err != nil {
		t.Fatal(err)
	}
	if body := userMail(t, e, chat.ID); body != `[model "Claude Sonnet 5.5" on account "Work"] again` {
		t.Errorf("its own model: %s", body)
	}
	if kids, _ := e.st.Children(chat.ID); len(kids) != 1 {
		t.Errorf("its own model asked a consult")
	}
}

// What the user tells an agent with a mention reaches the coordinator as the consult it asked,
// never as a model to start work on.
func TestMentionRelayedAsTheConsult(t *testing.T) {
	e, work, personal, p := mentionSetup(t)
	orch := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: p.DefaultModel}
	_ = e.st.CreateThread(orch)
	helper := &store.Thread{ProjectID: p.ID, ParentID: orch.ID, Kind: "sub", ModelID: work.ID + "/claude-sonnet-5-5"}
	_ = e.st.CreateThread(helper)
	if err := e.PostUserMessageWith(helper.ID, "@Claude Opus 5.5 · Personal finish it", store.Grant{}, nil, []Mention{
		{ModelID: personal.ID + "/claude-opus-5-5", Text: "@Claude Opus 5.5 · Personal"}}); err != nil {
		t.Fatal(err)
	}
	ms, _ := e.st.TakeMail(orch.ID, 10, false)
	kids, _ := e.st.Children(helper.ID)
	if len(kids) != 1 {
		t.Fatalf("consults: %+v", kids)
	}
	want := `[consult agent on model "Claude Opus 5.5", account "Personal"] finish it` +
		"\n\n[Switchboard] Consult agent " + kids[0].ID + " was asked to do this in that chat. Don't start an agent for it."
	if len(ms) != 1 || ms[0].Kind != "relay" || ms[0].Body != want {
		t.Errorf("relay: %+v", ms)
	}
	if th, _ := e.st.Thread(helper.ID); th.ModelID != work.ID+"/claude-sonnet-5-5" {
		t.Errorf("the agent's chat switched: %s", th.ModelID)
	}
}

// What a message's mentions may be, checked before anything happens.
func TestMentionValidation(t *testing.T) {
	e, work, personal, p := mentionSetup(t)
	orch := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: p.DefaultModel}
	_ = e.st.CreateThread(orch)
	opus := work.ID + "/claude-opus-5-5"
	many := make([]Mention, 11)
	for i := range many {
		many[i] = Mention{ModelID: opus, Text: "@Claude Opus 5.5"}
	}
	for name, c := range map[string]struct {
		text string
		ms   []Mention
		want string
	}{
		"too many":    {"@Claude Opus 5.5", many, "at most 10 mentions"},
		"no @":        {"Claude Opus 5.5", []Mention{{ModelID: opus, Text: "Claude Opus 5.5"}}, "starts with @"},
		"too long":    {"@" + strings.Repeat("x", 120), []Mention{{ModelID: opus, Text: "@" + strings.Repeat("x", 120)}}, "at most 120"},
		"gone":        {"@Old", []Mention{{ModelID: work.ID + "/claude-opus-4", Text: "@Old"}}, "is no longer available"},
		"no account":  {"@x", []Mention{{ModelID: "pv_gone/claude-opus-5-5", Text: "@x"}}, "is no longer available"},
		"not an id":   {"@x", []Mention{{ModelID: "pv_a/x\n]injected", Text: "@x"}}, "isn't a model id"},
		"embedding":   {"@e", []Mention{{ModelID: work.ID + "/text-embed-3", Text: "@e"}}, "can't run an agent"},
		"two for one": {"@Opus", []Mention{{ModelID: opus, Text: "@Opus"}, {ModelID: personal.ID + "/claude-opus-5-5", Text: "@Opus"}}, "mentioned as two different models"},
	} {
		err := e.PostUserMessageWith(orch.ID, c.text, store.Grant{}, nil, c.ms)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	if got, _ := lastUserMessage(t, e, orch.ID); got != "" {
		t.Errorf("a refused message reached the transcript: %q", got)
	}
	// a token that runs on into a word isn't the mention any more: dropped
	if err := e.PostUserMessageWith(orch.ID, "@Claude Opus 5.5x", store.Grant{}, nil, []Mention{{ModelID: opus, Text: "@Claude Opus 5.5"}}); err != nil {
		t.Fatal(err)
	}
	if _, snaps := lastUserMessage(t, e, orch.ID); len(snaps) != 0 {
		t.Errorf("a broken token kept its mention: %+v", snaps)
	}
	// swbctl's mentions carry no token: the server writes it (with the account when the
	// label is on two) and appends it
	if err := e.PostUserMessageWith(orch.ID, "review it with", store.Grant{}, nil, []Mention{{ModelID: personal.ID + "/claude-opus-5-5"}, {ModelID: work.ID + "/claude-sonnet-5-5"}}); err != nil {
		t.Fatal(err)
	}
	if got, snaps := lastUserMessage(t, e, orch.ID); got != "review it with @Claude Opus 5.5 · Personal @Claude Sonnet 5.5" || len(snaps) != 2 {
		t.Errorf("appended tokens: %q %+v", got, snaps)
	}
}

// The agents' model list says whose account a model is on when two accounts have it, and a
// model id that's gone is refused as removed rather than matched by its words.
func TestMentionedModelsInTheAgentsList(t *testing.T) {
	e, work, personal, _ := mentionSetup(t)
	sec := e.helperModelsSection(&store.Thread{ModelID: work.ID + "/claude-sonnet-5-5"})
	for _, want := range []string{
		`- Claude Opus 5.5 on account "Work" · ` + "`" + work.ID + "/claude-opus-5-5`",
		`- Claude Opus 5.5 on account "Personal" · ` + "`" + personal.ID + "/claude-opus-5-5`",
		"- Claude Sonnet 5.5 · `claude-sonnet-5-5`"} {
		if !strings.Contains(sec, want) {
			t.Errorf("list lacks %q:\n%s", want, sec)
		}
	}
	if _, err := e.ResolveModel(work.ID+"/claude-opus-4", ""); err == nil || !strings.Contains(err.Error(), "was removed") {
		t.Errorf("removed id: %v", err)
	}
	if m, err := e.ResolveModel(personal.ID+"/claude-opus-5-5", work.ID); err != nil || m.ProviderID != personal.ID {
		t.Errorf("an exact id on the other account: %v %v", m, err)
	}
}

func TestRewriteMentionsLongestFirst(t *testing.T) {
	snaps := []MentionSnap{{ModelID: "a/5", Text: "@Opus 5", Label: "Opus 5", Provider: "A"}, {ModelID: "a/55", Text: "@Opus 5.5", Label: "Opus 5.5", Provider: "A"}}
	got := rewriteMentions("@Opus 5.5 then @Opus 5", snaps, mentionCoordinator)
	if got != `[model "Opus 5.5" on account "A", id "a/55"] then [model "Opus 5" on account "A", id "a/5"]` {
		t.Errorf("%s", got)
	}
}

// A token counts only where it ends as a word: "@Opus 5" isn't in "@Opus 5.5" or "@Opus 50".
func TestMentionTokensEndAsWords(t *testing.T) {
	snaps := []MentionSnap{{ModelID: "a/5", Text: "@Opus 5", Label: "Opus 5", Provider: "A"}}
	got := rewriteMentions("@Opus 5.5, @Opus 50, @Opus 5_x, @Opus 5-mini, (@Opus 5), @Opus 5. Done @Opus 5", snaps, mentionNamed)
	want := `@Opus 5.5, @Opus 50, @Opus 5_x, @Opus 5-mini, ([model "Opus 5" on account "A"]), [model "Opus 5" on account "A"]. Done [model "Opus 5" on account "A"]`
	if got != want {
		t.Errorf("\n got %s\nwant %s", got, want)
	}
	if hasToken("use @Opus 5.5", "@Opus 5") || !hasToken("use @Opus 5.5 or @Opus 5", "@Opus 5") {
		t.Error("hasToken")
	}
}

// A token the server writes stays within the token limit, however long the label.
func TestServerWrittenTokenFits(t *testing.T) {
	e, work, _, p := mentionSetup(t)
	yes := true
	long := strings.Repeat("Very Long Model Name ", 6) // 126 characters
	_ = e.st.SyncModels(work.ID, []string{"claude-opus-5-5", "claude-sonnet-5-5", "long"}, map[string]store.Caps{"long": {Tools: &yes, Label: long}})
	orch := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: p.DefaultModel}
	_ = e.st.CreateThread(orch)
	if err := e.PostUserMessageWith(orch.ID, "use", store.Grant{}, nil, []Mention{{ModelID: work.ID + "/long"}}); err != nil {
		t.Fatal(err)
	}
	got, snaps := lastUserMessage(t, e, orch.ID)
	if len(snaps) != 1 || len([]rune(snaps[0].Text)) > maxMentionText || !strings.HasPrefix(got, "use @Very Long") || snaps[0].Label != long {
		t.Errorf("%q %+v", got, snaps)
	}
}

// A message that asks a consult but can't be stored: the error says so, and the consult it made
// ends at once (failed), so nothing waits for a handover that can't come.
func TestMentionConsultThenStoreFails(t *testing.T) {
	e, work, personal, p := mentionSetup(t)
	chat := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: work.ID + "/claude-sonnet-5-5"}
	_ = e.st.CreateThread(chat)
	db, err := sql.Open("sqlite", filepath.Join(e.DataDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER no_user_mail BEFORE INSERT ON mailbox WHEN NEW.kind='user' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	err = e.PostUserMessageWith(chat.ID, "@Claude Opus 5.5 · Personal go", store.Grant{}, nil, []Mention{{ModelID: personal.ID + "/claude-opus-5-5", Text: "@Claude Opus 5.5 · Personal"}})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("error: %v", err)
	}
	kids, _ := e.st.Children(chat.ID)
	if len(kids) != 1 || kids[0].Consult != consultEnded {
		t.Errorf("the consult: %+v", kids)
	}
}

// A canvas comment that reaches a chat other than the one that made the canvas (that chat
// archived, the apps send it to the open chat of its project): the agent reads it as typed (a
// bare "@Name" in it is plain text: no model is looked up without a mentions entry, no consult
// agent asked), and it can read and revise the canvas another chat of its project made.
func TestCanvasCommentToAnotherChat(t *testing.T) {
	e, work, _, p := mentionSetup(t)
	sonnet := work.ID + "/claude-sonnet-5-5"
	maker := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: sonnet, Title: "Design the flow"}
	other := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: sonnet, Title: "Claude Opus 5.5"} // (titled as a model: still no mention)
	for _, th := range []*store.Thread{maker, other} {
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
	}
	src := `<!doctype html><html><head><meta name="switchboard-canvas" content="1"><title>Flow</title><style id="design">.c{color:red}</style></head><body>
<section class="artboard" data-artboard="A" data-title="A · One"><p class="c" data-region="A1" data-label="Hi">Hi</p></section></body></html>`
	out, err := tool(t, e, maker, "artifact_create", map[string]any{"title": "Flow", "kind": "html", "content": src})
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSuffix(strings.TrimPrefix(out, "Created artifact "), " (version 1).")

	text := "Feedback on [Flow](artifact:" + id + ") v1, A1 \"Hi\":\n\n@Claude Opus 5.5 say hello instead"
	if err := e.PostUserMessageWith(other.ID, text, store.Grant{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got, snaps := lastUserMessage(t, e, other.ID); got != text || len(snaps) != 0 {
		t.Errorf("the transcript: %q %+v", got, snaps)
	}
	// (the # refs note naming the linked canvas follows the text as typed)
	note := "\n\n[Switchboard] The user's message refers to these artifacts of this project. Read them with artifact_read (by id) before you act on it:\n- \"Flow\": id " + id + ", kind \"html\", version 1"
	if body := userMail(t, e, other.ID); body != text+note {
		t.Errorf("what the agent reads:\n%s\nwant:\n%s", body, text+note)
	}
	if kids, _ := e.st.Children(other.ID); len(kids) != 0 {
		t.Errorf("a bare @Name asked %d agent(s)", len(kids))
	}
	if got, _ := lastUserMessage(t, e, maker.ID); got != "" {
		t.Errorf("the canvas's own chat got it too: %q", got)
	}

	// the agent it went to revises the other chat's canvas from what artifact_read gives
	read, err := tool(t, e, other, "artifact_read", map[string]any{"id": id})
	at := strings.Index(read, "<!doctype")
	if err != nil || at < 0 || !strings.Contains(read, `data-region="A1"`) {
		t.Fatalf("artifact_read of another chat's canvas: %v\n%s", err, read)
	}
	source := read[at:]
	if _, err := tool(t, e, other, "artifact_update", map[string]any{"id": id, "base_version": 1, "content": strings.Replace(source, ">Hi</p>", ">Hello</p>", 1)}); err != nil {
		t.Fatalf("artifact_update of another chat's canvas: %v", err)
	}
	ar, err := e.st.Artifact(id, 0)
	if err != nil {
		t.Fatal(err)
	}
	if ar.Version != 2 || ar.Canvas != 2 || ar.Author != other.ID || ar.ThreadID != maker.ID || !strings.Contains(ar.Content, ">Hello</p>") {
		t.Errorf("after the other agent's revision: v%d canvas %d by %s of %s", ar.Version, ar.Canvas, ar.Author, ar.ThreadID)
	}
}

// A model the user named themselves is mentioned by that name whole, as the apps write the
// token (the user's display name, a ": " in it kept: not a vendor's prefix to cut), and the
// server writes the same token when it writes one.
func TestMentionOfAUserNamedModel(t *testing.T) {
	e, work, _, p := mentionSetup(t)
	sonnet := work.ID + "/claude-sonnet-5-5"
	if err := e.st.SetModelLabel(sonnet, "Team: Sonnet"); err != nil {
		t.Fatal(err)
	}
	orch := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: p.DefaultModel}
	_ = e.st.CreateThread(orch)
	plan, err := e.planMentions(orch, "ask @Team: Sonnet: is it fast?", []Mention{{ModelID: sonnet, Text: "@Team: Sonnet"}})
	if err != nil || len(plan.snaps) != 1 || plan.snaps[0].ModelID != sonnet || plan.snaps[0].Text != "@Team: Sonnet" || plan.snaps[0].Label != "Team: Sonnet" {
		t.Fatalf("the apps' token: %v %+v", err, plan)
	}
	if got := rewriteMentions(plan.text, plan.snaps, mentionCoordinator); !strings.HasPrefix(got, `ask [model "Team: Sonnet" on account "Work", id "`+sonnet+`"]: is it fast?`) {
		t.Errorf("as the agent reads it: %q", got)
	}
	// the half the old rule left ("@Sonnet") is no token of this message
	if plan, err := e.planMentions(orch, "ask @Team: Sonnet", []Mention{{ModelID: sonnet, Text: "@Sonnet"}}); err != nil || len(plan.snaps) != 0 {
		t.Errorf("a cut token: %v %+v", err, plan)
	}
	plan, err = e.planMentions(orch, "ask it", []Mention{{ModelID: sonnet}})
	if err != nil || len(plan.snaps) != 1 || plan.snaps[0].Text != "@Team: Sonnet" || plan.text != "ask it @Team: Sonnet" {
		t.Errorf("the server's own token: %v %+v", err, plan)
	}
}
