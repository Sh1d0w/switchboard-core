package cli

import (
	"bytes"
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
