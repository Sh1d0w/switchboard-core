package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// project set --stage sends the stages named, and nothing else; an id that ends in ":high" is a
// model of its own when the server has it.
func TestProjectSetStage(t *testing.T) {
	var sent string
	fakeServer(t, "1-4", `{"api":4,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v1") {
		case "GET /models":
			_, _ = io.WriteString(w, `[{"id":"pv/a"},{"id":"pv/a:free"}]`)
		case "PATCH /projects/pj":
			b, _ := io.ReadAll(r.Body)
			sent = string(b)
			_, _ = io.WriteString(w, `{"id":"pj"}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	})
	for _, c := range []struct {
		args []string
		want string // "" refused
	}{
		{[]string{"--stage", "tester=pv/a:high", "--stage", "planner=pv/a"}, `{"stages":{"planner":{"effort":"","model":"pv/a"},"tester":{"effort":"high","model":"pv/a"}}}`},
		{[]string{"--stage", "reviewer=pv/a:free"}, `{"stages":{"reviewer":{"effort":"","model":"pv/a:free"}}}`},
		{[]string{"--stage", "reviewer=pv/a:free:low"}, `{"stages":{"reviewer":{"effort":"low","model":"pv/a:free"}}}`},
		{[]string{"--stage", "tester=none"}, `{"stages":{"tester":{"effort":"","model":""}}}`},
		{[]string{"--advisor", "off"}, `{"advisor":"off"}`},
		{[]string{"--agent-model", "pv/a", "--agent-effort", "high"}, `{"default_agent_model":"pv/a","default_agent_effort":"high"}`},
		{[]string{"--agent-effort", ""}, `{"default_agent_effort":""}`},
		{[]string{"--stage", "cook=pv/a"}, ""},
		{[]string{"--stage", "tester"}, ""},
		{[]string{"--stage", "tester="}, ""}, // (an unset shell variable isn't "none")
	} {
		sent = ""
		err := projectCmd(append([]string{"set", "pj"}, c.args...))
		if (err == nil) != (c.want != "") {
			t.Errorf("%v: %v", c.args, err)
		}
		var got, want any
		_ = json.Unmarshal([]byte(sent), &got)
		_ = json.Unmarshal([]byte(c.want), &want)
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		if string(g) != string(w) {
			t.Errorf("%v sent %s, want %s", c.args, g, w)
		}
	}
}

// A server below level 3 would ignore the field and answer as if it were saved: refused first.
func TestProjectSetStageOnAnOlderServer(t *testing.T) {
	patched, sent := false, ""
	fakeServer(t, "1-2", `{"api":2,"api_min":1,"version":"1.18.0"}`, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PATCH" {
			b, _ := io.ReadAll(r.Body)
			patched, sent = true, string(b)
		}
		_, _ = io.WriteString(w, `{}`)
	})
	if err := projectCmd([]string{"set", "pj", "--stage", "tester=pv/a"}); err == nil || patched {
		t.Errorf("--stage on level 2: %v, patched %v", err, patched)
	}
	if err := projectCmd([]string{"set", "pj", "--agent-effort", "high"}); err == nil || patched {
		t.Errorf("--agent-effort on level 2: %v, patched %v", err, patched)
	}
	if err := projectCmd([]string{"set", "pj", "--advisor", "off"}); err != nil || !patched {
		t.Errorf("--advisor on level 2: %v, patched %v", err, patched)
	}
	if err := projectCmd([]string{"set", "pj", "--advisor", "default"}); err != nil || strings.TrimSpace(sent) != `{"advisor":""}` {
		t.Errorf("--advisor default on level 2: %v, sent %s", err, sent)
	}
}

// Nor is --stage sent to a server that doesn't say its level.
func TestProjectSetStageOnAnUnknownLevel(t *testing.T) {
	patched := false
	fakeServer(t, "", "", func(w http.ResponseWriter, r *http.Request) {
		patched = patched || r.Method == "PATCH"
		_, _ = io.WriteString(w, `{}`)
	})
	if err := projectCmd([]string{"set", "pj", "--stage", "tester=pv/a"}); err == nil || patched {
		t.Errorf("--stage on an unknown level: %v, patched %v", err, patched)
	}
}
