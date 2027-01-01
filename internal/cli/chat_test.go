package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// `swbctl chats`: a title longer than the column widens it for every row, so the statuses
// still line up; an agent goes by its role, indented under its chat.
func TestChatsTreeColumns(t *testing.T) {
	var out bytes.Buffer
	old := cmdOut
	cmdOut = &out
	t.Cleanup(func() { cmdOut = old })
	printTree([]map[string]any{
		{"id": "t1", "parent_id": "", "title": "Harbor Lights", "status": "idle", "model_id": "m", "created": "1"},
		{"id": "t2", "parent_id": "", "title": "Checkout speed on mobile", "status": "running", "model_id": "m", "created": "2"},
		{"id": "t3", "parent_id": "t2", "kind": "sub", "role": "tester", "title": "x", "status": "done", "model_id": "m", "created": "3"},
	}, "", 0)
	want := "t1  Harbor Lights            idle       m\n" +
		"t2  Checkout speed on mobile running    m\n" +
		"  t3  tester                   done       m\n"
	if got := out.String(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// `chat new --coordinator` makes a coordinator; --orchestrator, its older name, still does.
// `swbctl inbox approve X` is refused, not taken for a plain `swbctl inbox` (approve, answer and
// deny are commands of their own).
func TestChatNewCoordinatorAndInboxWords(t *testing.T) {
	var kinds []string
	fakeServer(t, "", `{"version":"1.0.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/threads"):
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			kinds = append(kinds, fmt.Sprint(b["kind"]))
			fmt.Fprint(w, `{"id":"th_1"}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	})
	var out bytes.Buffer
	old := cmdOut
	cmdOut = &out
	t.Cleanup(func() { cmdOut = old })
	for _, args := range [][]string{{"new", "p1", "--coordinator"}, {"new", "p1", "--orchestrator"}, {"new", "p1"}} {
		if err := chatCmd(args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if !slices.Equal(kinds, []string{"orchestrator", "orchestrator", "chat"}) {
		t.Errorf("kinds %v", kinds)
	}
	// flags a command would take and then drop are refused instead
	for _, run := range []func() error{
		func() error { return inboxCmd([]string{"approve", "in_1"}) },
		func() error { return approveCmd("deny", []string{"in_1", "--always"}) },
		func() error { return automationCmd([]string{"set", "sc_1", "--paused"}) },
		func() error {
			return automationCmd([]string{"add", "p1", "--name", "n", "--cron", "0 3 * * *", "--task", "t", "instructions"})
		},
	} {
		var ue *usageError
		if err := run(); !errors.As(err, &ue) {
			t.Errorf("accepted: %v", err)
		}
	}
}

// `machine list` and `project list`: a name longer than its column widens it for every row, so
// the columns after it still line up (colWidth, as for `swbctl chats`).
func TestListColumnsFitTheLongestName(t *testing.T) {
	fakeServer(t, "", `{"version":"1.0.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/machines":
			fmt.Fprint(w, `[{"id":"mc_1","name":"gpu","online":true,"state":"active","running":1,"orchestrators":2,"capacity":4,"labels":["gpu"]},
				{"id":"mc_2","name":"the-big-build-box-in-the-attic","online":false,"state":"draining","running":0,"orchestrators":1,"capacity":2,"labels":[]},
				{"id":"mc_3","name":"old","online":true,"state":"active","running":3,"capacity":4,"labels":[]}]`)
		case "/api/v1/projects":
			fmt.Fprint(w, `[{"id":"pj_1","name":"Harbor","default_model":"m","network":"open","build_status":"ready"},
				{"id":"pj_2","name":"Checkout speed on mobile, take two","default_model":"m","network":"none","build_status":"none"}]`)
		default:
			fmt.Fprint(w, `[]`)
		}
	})
	var out bytes.Buffer
	old := cmdOut
	cmdOut = &out
	t.Cleanup(func() { cmdOut = old })
	if err := machineCmd([]string{"list"}); err != nil {
		t.Fatal(err)
	}
	want := "mc_1             gpu                            online   active    1/4 chats + 2 orchestrators  gpu\n" +
		"mc_2             the-big-build-box-in-the-attic offline  draining  0/2 chats + 1 orchestrator  \n" +
		"mc_3             old                            online   active    3/4 chats  \n"
	if got := out.String(); got != want {
		t.Errorf("machine list: got\n%s\nwant\n%s", got, want)
	}
	out.Reset()
	if err := projectCmd([]string{"list"}); err != nil {
		t.Fatal(err)
	}
	want = "pj_1  Harbor                              model=m  network=open  image=ready\n" +
		"pj_2  Checkout speed on mobile, take two  model=m  network=none  image=none\n"
	if got := out.String(); got != want {
		t.Errorf("project list: got\n%s\nwant\n%s", got, want)
	}
}

// A chat from server 1.14 has proposals to save a workflow: nothing to approve any more.
func TestLogOldWorkflowProposal(t *testing.T) {
	var out strings.Builder
	old := cmdOut
	cmdOut = &out
	t.Cleanup(func() { cmdOut = old })
	render(event{ThreadID: "t1", Type: "approval", Payload: []byte(`{"id":"ib_1","action":"workflow_save","op":"create","name":"Ship it"}`)}, false)
	if s := out.String(); !strings.Contains(s, "proposed a workflow (removed feature)") || strings.Contains(s, "approve") {
		t.Errorf("an old proposal: %q", s)
	}
}
