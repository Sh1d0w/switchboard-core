package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// project set --stage sends the stages named, and nothing else; an id that ends in ":high" is a
// model of its own when the server has it.
func TestProjectSetStage(t *testing.T) {
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	}))
	defer srv.Close()
	oldBase := base
	base = srv.URL
	t.Cleanup(func() { base = oldBase })
	for _, c := range []struct {
		args []string
		want string // "" refused
	}{
		{[]string{"--stage", "tester=pv/a:high", "--stage", "planner=pv/a"}, `{"stages":{"planner":{"effort":"","model":"pv/a"},"tester":{"effort":"high","model":"pv/a"}}}`},
		{[]string{"--stage", "reviewer=pv/a:free"}, `{"stages":{"reviewer":{"effort":"","model":"pv/a:free"}}}`},
		{[]string{"--stage", "reviewer=pv/a:free:low"}, `{"stages":{"reviewer":{"effort":"low","model":"pv/a:free"}}}`},
		{[]string{"--stage", "tester=none"}, `{"stages":{"tester":{"effort":"","model":""}}}`},
		{[]string{"--advisor", "off"}, `{"advisor":"off"}`},
		{[]string{"--stage", "cook=pv/a"}, ""},
		{[]string{"--stage", "tester"}, ""},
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
