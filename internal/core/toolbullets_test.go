package core

import (
	"encoding/json"
	"strings"
	"testing"
)

// toolsSection is common.md's "Switchboard tools" section in a text: from its heading to the
// next one.
func toolsSection(t *testing.T, s string) string {
	t.Helper()
	i := strings.Index(s, "\n## Switchboard tools")
	if i < 0 {
		t.Fatal("no Switchboard tools section")
	}
	j := strings.Index(s[i+1:], "\n## ")
	if j < 0 {
		t.Fatal("the Switchboard tools section has no end")
	}
	return s[i : i+1+j]
}

// ask_user's mechanics are in its schema, the policy (when to ask) in the "Ask the user"
// bullet: neither repeats the other.
func TestAskUserSaidOnce(t *testing.T) {
	var bullet string
	for _, block := range strings.Split(toolsSection(t, prompt("common")), "\n- ") {
		if strings.HasPrefix(block, "**Ask the user**") {
			bullet = block
		}
	}
	if bullet == "" {
		t.Fatal("no Ask the user bullet")
	}
	for _, mechanics := range []string{"`options`", "kind", "confirm", "multi", "close_question", "pull_request:", "recommendation"} {
		if strings.Contains(bullet, mechanics) {
			t.Errorf("the Ask the user bullet speaks of %q, which is ask_user's schema's", mechanics)
		}
	}
	for _, policy := range []string{"genuinely theirs", "sensible default", "don't assume what they want", "ready to act on it"} {
		if !strings.Contains(bullet, policy) {
			t.Errorf("the Ask the user bullet lost %q", policy)
		}
	}
	var desc string
	for _, d := range allTools {
		if d.Name == "ask_user" {
			b, _ := json.Marshal(d)
			desc = string(b)
		}
	}
	for _, want := range []string{"arrives later as a message", "close_question", "2 to 6 options", "mark your recommendation",
		"confirm: yes or no", "multi: pick any number", "in the turn their answer starts", "no other request, no push"} {
		if !strings.Contains(desc, want) {
			t.Errorf("ask_user's description and schema lost %q", want)
		}
	}
	for _, policy := range []string{"genuinely theirs", "only they can answer"} {
		if strings.Contains(desc, policy) {
			t.Errorf("ask_user's description repeats the bullet's policy %q", policy)
		}
	}
}
