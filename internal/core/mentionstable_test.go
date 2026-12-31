package core

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

type tableModel struct {
	ID         string `json:"id"`
	ProviderID string `json:"provider_id"`
	Name       string `json:"name"`
	Label      string `json:"label"`
	LabelUser  string `json:"label_user"`
	Token      string `json:"token"`
}

type tableOutcome struct {
	Reads   string   `json:"reads"`
	Names   []string `json:"names"`
	Consult string   `json:"consult"`
	Model   string   `json:"model"`
	Error   string   `json:"error"`
}

type mentionsTable struct {
	Limit int `json:"limit"`
	Whole []struct {
		Before, Token, After string
		Whole                bool
	}
	Tokens []struct {
		Name     string
		Accounts []struct{ ID, Name string }
		Models   []tableModel
	}
	Sends struct {
		Accounts []struct{ ID, Name string }
		Models   []tableModel
		Own      string
		Messages []struct {
			Name, Text               string
			Drafted, Mentions        []Mention
			Coordinator, Chat, First tableOutcome
		}
	}
	Swbctl []struct {
		Name, Text, Sent string
		Models           []string
		Mentions         []Mention
	}
}

// The @model table both apps test with too (docs/site/reference/fixtures/mentions.json): where a
// token is whole, what each model's token is, and what a message with mentions comes to.
func TestMentionsTable(t *testing.T) {
	raw, err := os.ReadFile("../../docs/site/reference/fixtures/mentions.json")
	if err != nil {
		t.Fatal(err)
	}
	var tab mentionsTable
	if err := json.Unmarshal(raw, &tab); err != nil {
		t.Fatal(err)
	}
	if tab.Limit != maxMentionText || len(tab.Whole) < 40 || len(tab.Tokens) < 10 || len(tab.Sends.Messages) < 11 || len(tab.Swbctl) < 5 {
		t.Fatalf("limit %d; %d, %d, %d, %d cases", tab.Limit, len(tab.Whole), len(tab.Tokens), len(tab.Sends.Messages), len(tab.Swbctl))
	}
	for _, c := range tab.Whole {
		text := c.Before + c.Token + c.After
		if got := tokenWhole(text, len(c.Before), len(c.Before)+len(c.Token)); got != c.Whole {
			t.Errorf("%q in %q: whole %v", c.Token, text, got)
		}
		said := rewriteMentions(text, []MentionSnap{{Text: c.Token, Label: "L", Provider: "P"}}, mentionNamed)
		if (said != text) != c.Whole || hasToken(text, c.Token) != c.Whole {
			t.Errorf("%q reads %q", text, said)
		}
	}
	for _, set := range tab.Tokens {
		accounts := map[string]string{}
		for _, a := range set.Accounts {
			accounts[a.ID] = a.Name
		}
		var all []modelChoice
		for _, m := range set.Models {
			all = append(all, modelChoice{Model: store.Model{ID: m.ID, ProviderID: m.ProviderID, Name: m.Name, Caps: store.Caps{Label: m.Label, LabelUser: m.LabelUser}}, provider: accounts[m.ProviderID]})
		}
		seen := map[string]bool{}
		for i, c := range all {
			tok := mentionToken(c, all)
			if tok != set.Models[i].Token || seen[tok] || utf8.RuneCountInString(tok) > tab.Limit {
				t.Errorf("%s: %s is %q, want %q", set.Name, c.ID, tok, set.Models[i].Token)
			}
			seen[tok] = true
		}
	}

	e := newTestEngine(t)
	installFakeDocker(t)
	db, err := sql.Open("sqlite", filepath.Join(e.DataDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	yes := true
	for _, a := range tab.Sends.Accounts {
		p, err := e.st.CreateProvider(a.Name, KindAnthropic, "http://127.0.0.1:1/v1", "k")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE providers SET id=? WHERE id=?`, a.ID, p.ID); err != nil { // (the table's ids: tokens hash them)
			t.Fatal(err)
		}
		var names []string
		caps := map[string]store.Caps{}
		for _, m := range tab.Sends.Models {
			if m.ProviderID == a.ID {
				names = append(names, m.Name)
				caps[m.Name] = store.Caps{Tools: &yes, Label: m.Label}
			}
		}
		if err := e.st.SyncModels(a.ID, names, caps); err != nil {
			t.Fatal(err)
		}
	}
	p := &store.Project{Name: "p", DefaultModel: tab.Sends.Own}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	thread := func(kind string) *store.Thread {
		th := &store.Thread{ProjectID: p.ID, Kind: kind, ModelID: tab.Sends.Own}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		return th
	}
	// (reads: the start of what the chat's agent reads; what the server adds comes after it)
	check := func(t *testing.T, where string, th *store.Thread, err error, text string, want tableOutcome, mentions []Mention) {
		t.Helper()
		if want.Error != "" {
			if err == nil || !strings.Contains(err.Error(), want.Error) {
				t.Errorf("%s: %v, want %q", where, err, want.Error)
			}
			return
		}
		if err != nil {
			t.Errorf("%s: %v", where, err)
			return
		}
		mail, _ := e.st.TakeMail(th.ID, 20, true)
		i := slices.IndexFunc(mail, func(m store.Mail) bool { return m.Kind == "user" })
		if i < 0 || !strings.HasPrefix(mail[i].Body, want.Reads) {
			t.Errorf("%s: reads %+v\nwant %q", where, mail, want.Reads)
			return
		}
		if _, err := e.st.ConfirmMail(th.ID, []int64{mail[i].ID}); err != nil { // (its turn takes the mentions)
			t.Fatal(err)
		}
		if open, _ := e.st.OpenMentions(th.ID); where == "coordinator" && !slices.Equal(open, want.Names) {
			t.Errorf("%s: open mentions %v, want %v", where, open, want.Names)
		}
		got, snaps := lastUserMessage(t, e, th.ID)
		if got != text || len(snaps) != len(mentions) {
			t.Errorf("%s: transcript %q %+v", where, got, snaps)
			return
		}
		for i, s := range snaps {
			if s.ModelID != mentions[i].ModelID || s.Text != mentions[i].Text {
				t.Errorf("%s: snapshot %+v, want %+v", where, s, mentions[i])
			}
		}
	}
	for _, c := range tab.Sends.Messages {
		t.Run(c.Name, func(t *testing.T) {
			orch, chat := thread("orchestrator"), thread("chat")
			check(t, "coordinator", orch, e.PostUserMessageWith(orch.ID, c.Text, store.Grant{}, nil, c.Mentions), c.Text, c.Coordinator, c.Mentions)
			check(t, "chat", chat, e.PostUserMessageWith(chat.ID, c.Text, store.Grant{}, nil, c.Mentions), c.Text, c.Chat, c.Mentions)
			kids, _ := e.st.Children(chat.ID)
			asked := ""
			if len(kids) == 1 {
				asked = kids[0].ModelID
			}
			if th, _ := e.st.Thread(chat.ID); th.ModelID != tab.Sends.Own || asked != c.Chat.Consult || len(kids) > 1 {
				t.Errorf("chat: on %s, asked %+v, want %q", th.ModelID, kids, c.Chat.Consult)
			}
			first, err := e.CreateChat(p.ID, NewChat{Text: c.Text, Mentions: c.Mentions})
			check(t, "first", first, err, c.Text, c.First, c.Mentions)
			if first != nil {
				if kids, _ := e.st.Children(first.ID); first.ModelID != c.First.Model || len(kids) != 0 {
					t.Errorf("first: on %s, want %s; asked %d", first.ModelID, c.First.Model, len(kids))
				}
			}
			// (what a client drafted but doesn't send, the server drops too)
			again := thread("orchestrator")
			check(t, "as drafted", again, e.PostUserMessageWith(again.ID, c.Text, store.Grant{}, nil, c.Drafted), c.Text, c.Coordinator, c.Mentions)
		})
	}
	for _, c := range tab.Swbctl {
		t.Run("swbctl: "+c.Name, func(t *testing.T) {
			orch := thread("orchestrator")
			var ms []Mention
			for _, id := range c.Models {
				ms = append(ms, Mention{ModelID: id})
			}
			if err := e.PostUserMessageWith(orch.ID, c.Text, store.Grant{}, nil, ms); err != nil {
				t.Fatal(err)
			}
			got, snaps := lastUserMessage(t, e, orch.ID)
			if got != c.Sent || len(snaps) != len(c.Mentions) || snaps[0].Text != c.Mentions[0].Text || snaps[0].ModelID != c.Mentions[0].ModelID {
				t.Errorf("%q %+v, want %q", got, snaps, c.Sent)
			}
		})
	}
}
