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
	var ue *usageError
	if err := inboxCmd([]string{"approve", "in_1"}); !errors.As(err, &ue) {
		t.Errorf("inbox approve: %v", err)
	}
}
