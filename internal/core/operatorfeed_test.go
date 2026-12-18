package core

import (
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func operatorFeedSetup(t *testing.T) (*Engine, *store.Project, *store.Thread) {
	t.Helper()
	e := newTestEngine(t)
	p := &store.Project{Name: "Harbor Lights"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	chat := &store.Thread{ProjectID: p.ID, Kind: "sub", Title: "Pier watch"}
	if err := e.st.CreateThread(chat); err != nil {
		t.Fatal(err)
	}
	return e, p, chat
}

// Operator posts as "Operator", from "operator", with its key in its own namespace, its text
// masked and scrubbed; the item goes out to the Dashboards like any other.
func TestOperatorFeedPost(t *testing.T) {
	conv := store.NewID("op_") // (the hourly cap counts per conversation, in memory: new ids each run)
	e, p, _ := operatorFeedSetup(t)
	secret := "canary-pier-" + strings.Repeat("k", 8)
	if err := e.st.PutSecret(p.ID, "PIER_KEY", secret, "chat"); err != nil {
		t.Fatal(err)
	}
	sub := e.hub.Subscribe(p.ID)
	defer e.hub.Unsubscribe(sub)
	it, err := e.OperatorFeedPost(p.ID, conv, map[string]any{"kind": "reminder", "title": "Check pier's power supply",
		"body": "The key " + secret + " and gh" + "p_" + strings.Repeat("Zx9", 12) + " were in the log.", "key": "pier/power",
		"due": "2026-12-16 09:00", "tz": "Europe/Sofia", "labels": []any{"pier", secret}})
	if err != nil {
		t.Fatal(err)
	}
	if it.Source != "Operator" || it.From != store.FromOperator || it.ThreadID != "" || it.Key != "operator/pier/power" || it.Due == 0 {
		t.Errorf("item %+v", it)
	}
	if it.Body != "The key ••• and ghp_••• were in the log." || strings.Join(it.Labels, ",") != "pier,•••" {
		t.Errorf("body %q, labels %q", it.Body, it.Labels)
	}
	if ev := waitEvent(t, sub, "feed"); !strings.Contains(string(ev.Payload), `"from":"operator"`) || ev.ThreadID != "" {
		t.Errorf("feed event %s (thread %q)", ev.Payload, ev.ThreadID)
	}
	got, err := e.st.FeedItemByID(it.ID)
	if err != nil || got.From != store.FromOperator || got.Body != it.Body {
		t.Fatalf("stored %+v %v", got, err)
	}
	// the same key again replaces it (a key given with the namespace is the same key)
	again, err := e.OperatorFeedPost(p.ID, conv, map[string]any{"kind": "reminder", "title": "Check pier's power supply again", "key": "operator/pier/power"})
	if err != nil || again.ID != it.ID || again.Title != "Check pier's power supply again" {
		t.Errorf("replaced: %+v %v", again, err)
	}
	if _, err := e.OperatorFeedPost("pj_none", conv, map[string]any{"kind": "note", "title": "x"}); err != store.ErrNotFound {
		t.Errorf("an unknown project: %v", err)
	}
	if _, err := e.OperatorFeedPost(p.ID, "", map[string]any{"kind": "note", "title": "x"}); err == nil {
		t.Error("a post without its conversation was taken")
	}
}

// Operator's text may hold nothing a renderer could turn into a link; ordinary text with dots,
// times and versions is fine.
func TestOperatorFeedPostRefusesLinks(t *testing.T) {
	conv := store.NewID("op_") // (the hourly cap counts per conversation, in memory: new ids each run)
	e, p, _ := operatorFeedSetup(t)
	post := func(field, text string) error {
		args := map[string]any{"kind": "note", "title": "Pier"}
		if field == "labels" {
			args["labels"] = []any{text}
		} else {
			args[field] = text
		}
		_, err := e.OperatorFeedPost(p.ID, conv, args)
		return err
	}
	for _, c := range []struct{ field, text string }{
		{"body", "see https://example.com/x"},
		{"body", "ftp://files.example.org"},
		{"title", "open www.example"},
		{"body", "[the docs](/docs/x)"},
		{"body", "![chart](img)"},
		{"body", "[ref][1]"},
		{"body", "text\n\n[1]: /somewhere"},
		{"body", "> [a]: //localhost/x\n\nsee [a]"},
		{"body", "- [a]: /x"},
		{"body", "1. [a]: /x"},
		{"body", "<https://example.com>"},
		{"body", "<a href=x>here</a>"},
		{"body", "<img src=x>"},
		{"body", "Data:text/html,x"},
		{"body", "ask someone@pier.box"},
		{"title", "visit example.com"},
		{"body", "foo.io/bar"},
		{"body", "update README.md"},
		{"body", "пример.рф"},
		{"body", "pier at 10.0.0.4 is down"},
		{"body", "javascript:alert(1)"},
		{"body", "mailto:x"},
		{"labels", "example.com"},
		// what a renderer shows as a link though it isn't written as one
		{"body", `[a\]b](x)`},
		{"body", "[a [b] c](/admin)"},
		{"body", "[foo\\]]: /url\n\nsee [foo\\]]"},
		{"body", `evil\.com`},
		{"body", "evil&#46;com"},
		{"body", "evil&period;com"},
		{"body", "evil.**com**"},
		{"body", "evil.`com`"},
		{"body", "evil._com_"},
		{"body", "evil\u3002com"},
		{"body", "evil\uFF0Ecom"},
		{"body", "\uFF48\uFF54\uFF54\uFF50\uFF53\uFF1A\uFF0F\uFF0Fevil"},
		{"body", "xn--80ak6aa92e.com"},
		{"body", "hxxp://evil"},
		{"body", "http://[::1]:7777/x"},
		{"body", "data:text/html;base64,PHNjcmlwdD4="},
		{"body", "some&#64;one.org"},
		{"title", "see [the log] (evil)"},
	} {
		err := post(c.field, c.text)
		if err == nil || !strings.Contains(err.Error(), "could show as a link") {
			t.Errorf("%s %q: %v", c.field, c.text, err)
		}
	}
	// invisible characters hide a link from the check, or text from the reader
	for _, text := range []string{"evil.\u200bcom", "pier \u202egnp.exe", "soft\u00adhyphen", "bell\x07"} {
		for _, field := range []string{"title", "body", "labels"} {
			if err := post(field, text); err == nil || !strings.Contains(err.Error(), "invisible character") {
				t.Errorf("%s %q: %v", field, text, err)
			}
		}
	}
	for _, field := range []string{"url", "artifact"} {
		args := map[string]any{"kind": "note", "title": "Pier", field: "https://example.com"}
		if field == "artifact" {
			args[field] = "ar_1"
		}
		if _, err := e.OperatorFeedPost(p.ID, conv, args); err == nil || !strings.Contains(err.Error(), "no url or artifact") {
			t.Errorf("%s: %v", field, err)
		}
	}
	for i, ok := range []string{
		"Server 1.8.0 is up, API 3, at 09:00 tomorrow",
		"e.g. the pier, i.e. the dock; etc.",
		"v1.2 and 3.5x faster; 61% free",
		"the pier's agent (t0123) waits on you",
		"sha256 a1b2c3d4, model pv_a8d80dffd4/unsloth/Qwen4-35B-A3B-GGUF",
		"a < b > c, x/y, 2 * 3",
		"Mr. Smith. Then: done. Data: 3 rows, file: none",
		"[WARN] disk at 91%; - [x] done",
		"v1.8.0-rc.1 is out; Qwen3.8-FN takes 12.5 GB",
		"snake_case names, *bold* and `code`, R&D at 5 * 3 = 15",
		"at 09:00 (UTC+2), about 3 h; cost $0.25",
		"line one\n\n- a list\n- of two\n\n| a | b |\n|---|---|\n| 1 | 2 |",
	} {
		if _, err := e.OperatorFeedPost(p.ID, conv, map[string]any{"kind": "note", "title": "Fine " + string(rune('a'+i)), "body": ok}); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
}

// Operator's keys and agents' keys never meet: an agent can't post into operator/, Operator's
// keys always are, and neither dismisses the other's items.
func TestOperatorAndAgentKeysApart(t *testing.T) {
	conv := store.NewID("op_") // (the hourly cap counts per conversation, in memory: new ids each run)
	e, p, chat := operatorFeedSetup(t)
	if _, err := e.feedPost(chat, map[string]any{"kind": "note", "title": "x", "key": "operator/pier"}); err == nil || !strings.Contains(err.Error(), "are Operator's") {
		t.Errorf("an agent into operator/: %v", err)
	}
	if _, err := e.feedPost(chat, map[string]any{"kind": "note", "title": "Agent's", "key": "pier"}); err != nil {
		t.Fatal(err)
	}
	op, err := e.OperatorFeedPost(p.ID, conv, map[string]any{"kind": "note", "title": "Operator's", "key": "pier"})
	if err != nil {
		t.Fatal(err)
	}
	agents, err := e.st.FeedItemByKey(p.ID, "pier")
	if err != nil || agents.Title != "Agent's" || op.ID == agents.ID || op.Key != "operator/pier" {
		t.Fatalf("the agent's item %+v, Operator's %+v", agents, op)
	}
	if _, err := e.OperatorFeedDismiss(p.ID, agents.ID); err == nil || !strings.Contains(err.Error(), "only its own items") {
		t.Errorf("Operator dismissed an agent's item: %v", err)
	}
	if out, err := e.feedDismiss(chat, map[string]any{"id": op.ID}); err == nil {
		t.Errorf("an agent dismissed Operator's item: %s", out)
	}
	if out, err := e.feedDismiss(chat, map[string]any{"key": "operator/pier"}); err == nil {
		t.Errorf("an agent dismissed Operator's item by its key: %s", out)
	}
	// an item an agent posted under operator/ before the namespace was Operator's stays the agent's
	legacy := &store.FeedItem{ProjectID: p.ID, ThreadID: chat.ID, Source: "Pier watch", Kind: "note", Title: "old", Key: "operator/old"}
	if _, err := e.st.PostFeedItem(legacy, feedCap); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OperatorFeedPost(p.ID, conv, map[string]any{"kind": "note", "title": "new", "key": "old"}); err == nil || !strings.Contains(err.Error(), "someone else posted") {
		t.Errorf("Operator replaced an agent's item: %v", err)
	}
	// Operator dismisses its own, by key or id, and only in the project it's in
	if _, err := e.OperatorFeedDismiss("pj_other", op.ID); err == nil {
		t.Error("dismissed from another project")
	}
	got, err := e.OperatorFeedDismiss(p.ID, "pier")
	if err != nil || !got.Dismissed || got.ID != op.ID {
		t.Errorf("dismissed by key: %+v %v", got, err)
	}
	if _, err := e.OperatorFeedDismiss(p.ID, op.ID); err != nil {
		t.Errorf("dismissed by id: %v", err)
	}
	if _, err := e.OperatorFeedDismiss(p.ID, ""); err == nil {
		t.Error("dismissed nothing named")
	}
	// a key that looks like an id is still a key
	idLike, err := e.OperatorFeedPost(p.ID, conv, map[string]any{"kind": "note", "title": "id-like", "key": "fi_soon"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := e.OperatorFeedDismiss(p.ID, "fi_soon"); err != nil || got.ID != idLike.ID {
		t.Errorf("dismissed by a key like an id: %+v %v", got, err)
	}
}

// The hourly cap counts each conversation's posts apart, and apart from the chats'.
func TestOperatorFeedHourlyCapPerConversation(t *testing.T) {
	capped, other := store.NewID("op_"), store.NewID("op_") // (the hourly cap counts per conversation, in memory: new ids each run)
	e, p, _ := operatorFeedSetup(t)
	for i := 0; i < feedHourMax; i++ {
		if _, err := e.OperatorFeedPost(p.ID, capped, map[string]any{"kind": "note", "title": "n", "key": "k" + strings.Repeat("x", i)}); err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
	}
	if _, err := e.OperatorFeedPost(p.ID, capped, map[string]any{"kind": "note", "title": "one more"}); err == nil || !strings.Contains(err.Error(), "this conversation has posted") {
		t.Errorf("over the cap: %v", err)
	}
	if _, err := e.OperatorFeedPost(p.ID, other, map[string]any{"kind": "note", "title": "another conversation"}); err != nil {
		t.Errorf("another conversation: %v", err)
	}
}
