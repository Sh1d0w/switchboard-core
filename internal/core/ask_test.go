package core

import (
	"encoding/json"
	"testing"
)

func TestAsk(t *testing.T) {
	q, a, err := parseAsk(json.RawMessage(`{"question":"Which database?","options":[{"label":"PostgreSQL","description":"Durable, needs a server","recommended":true},{"label":"SQLite","description":"One file","recommended":true}],"allow_other":false}`))
	if err != nil || q != "Which database?" || a.Kind != "choice" || len(a.Options) != 2 || a.AllowOther {
		t.Fatalf("parse: %q %+v %v", q, a, err)
	}
	if !a.Options[0].Recommended || a.Options[1].Recommended {
		t.Error("at most one option is recommended")
	}
	if got, err := a.answer("SQLite"); err != nil || got != "SQLite" {
		t.Errorf("a listed option: %q %v", got, err)
	}
	if _, err := a.answer("MongoDB"); err == nil {
		t.Error("an unlisted answer was taken without allow_other")
	}
	_, m, _ := parseAsk(json.RawMessage(`{"question":"Which?","kind":"multi","options":[{"label":"A"},{"label":"B"},{"label":"C"}]}`))
	if got, err := m.answer("A\nC"); err != nil || got != "A; C" {
		t.Errorf("multi: %q %v", got, err)
	}
	if got, _ := m.answer("A\nsomething else"); got != "A; something else" {
		t.Errorf("multi with allow_other (default): %q", got)
	}
	_, c, _ := parseAsk(json.RawMessage(`{"question":"Ship it?","kind":"confirm"}`))
	if got, err := c.answer("Yes"); err != nil || got != "Yes" || c.Kind != "confirm" {
		t.Errorf("confirm: %q %v", got, err)
	}
	for _, bad := range []string{`{"question":""}`, `{"question":"x","kind":"choice","options":[{"label":"only"}]}`,
		`{"question":"x","options":[{"label":"a"},{"label":"A"}]}`, `{"question":"x","kind":"poll"}`} {
		if _, _, err := parseAsk(json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if _, a, _ := parseAsk(json.RawMessage(`{"question":"Name?"}`)); a.Kind != "text" {
		t.Errorf("a question without options is free text, got %q", a.Kind)
	}
}
