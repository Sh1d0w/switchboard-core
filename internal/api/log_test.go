package api

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// GET /log pages through the server's own log, every line masked (any project's secrets, the
// server's credentials) and scrubbed as it was logged; /whoami says it's there.
func TestServerLog(t *testing.T) {
	e, st, h := newStreamTestAPI(t)
	p := &store.Project{Name: "p"}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	secret, key := "canary-project-"+strings.Repeat("q", 8), "canary-provider-"+strings.Repeat("q", 8)
	if err := st.PutSecret(p.ID, "T", secret, "chat"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProvider("pv", "openai-compatible", "http://127.0.0.1:1/v1", key); err != nil {
		t.Fatal(err)
	}
	unregistered := "gh" + "p_" + strings.Repeat("aB3", 12)
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(e.Log(), "line %d\n", i)
	}
	fmt.Fprintf(e.Log(), "container output: %s %s %s\n", secret, key, unregistered)

	type page struct {
		Lines []struct {
			Seq  uint64 `json:"seq"`
			TS   int64  `json:"ts"`
			Text string `json:"text"`
		} `json:"lines"`
		More bool `json:"more"`
	}
	get := func(q string) page {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/log"+q, nil))
		var pg page
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &pg) != nil {
			t.Fatalf("GET /log%s: %d %s", q, rec.Code, rec.Body.String())
		}
		return pg
	}
	all := get("")
	if len(all.Lines) != 6 || all.More || all.Lines[0].Text != "line 1" || all.Lines[0].TS == 0 {
		t.Fatalf("the log: %+v", all)
	}
	if last := all.Lines[5].Text; last != "container output: ••• ••• ghp_•••" {
		t.Errorf("not masked and scrubbed: %q", last)
	}
	two := get("?lines=2&before=" + fmt.Sprint(all.Lines[4].Seq))
	if len(two.Lines) != 2 || two.Lines[0].Text != "line 3" || two.Lines[1].Text != "line 4" || !two.More {
		t.Errorf("a page: %+v", two)
	}
	if g := get("?grep=LINE%205"); len(g.Lines) != 1 || g.Lines[0].Text != "line 5" || g.More {
		t.Errorf("grep: %+v", g)
	}
	if g := get("?grep=nothing"); g.Lines == nil || len(g.Lines) != 0 {
		t.Errorf("no match: %+v", g)
	}
	for _, q := range []string{"?lines=0", "?lines=x", "?before=-1"} {
		if code, _ := do(t, h, "GET", "/api/v1/log"+q, "", ""); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
	if _, r := do(t, h, "GET", "/api/v1/whoami", "", ""); r["log"] != true {
		t.Errorf("whoami: %v", r)
	}
}
