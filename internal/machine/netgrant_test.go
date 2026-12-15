package machine

import (
	"slices"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// A project's policy push changes the allowlist without touching what the user let individual
// chats through; a chat's own push replaces its policy whole (core/netask.go).
func TestChatPolicyKeepsGrants(t *testing.T) {
	a, _ := testAgent(t)
	a.chats["t1"] = &chat{saved: savedChat{ThreadID: "t1", ProjectID: "p1",
		Policy: core.NetPolicy{Network: "restricted", Allow: []string{"a.example"},
			Grants: []core.NetGrantEntry{{Host: "g.example", Expires: time.Now().Add(time.Hour).UnixMilli()}}}}}
	a.chats["t2"] = &chat{saved: savedChat{ThreadID: "t2", ProjectID: "p1",
		Policy: core.NetPolicy{Network: "restricted", Allow: []string{"a.example"}}}}

	a.setPolicy("p1", core.NetPolicy{Network: "restricted", Allow: []string{"b.example"}})
	ch1, ch2 := a.chats["t1"], a.chats["t2"]
	ch1.mu.Lock()
	got1 := ch1.saved.Policy
	ch1.mu.Unlock()
	if !slices.Contains(got1.Allow, "b.example") || slices.Contains(got1.Allow, "a.example") {
		t.Errorf("the project's push didn't change the allowlist: %v", got1.Allow)
	}
	if len(got1.Grants) != 1 || got1.Grants[0].Host != "g.example" {
		t.Errorf("the project's push dropped the chat's grant: %v", got1.Grants)
	}
	ch2.mu.Lock()
	got2 := ch2.saved.Policy
	ch2.mu.Unlock()
	if len(got2.Grants) != 0 {
		t.Errorf("a chat without a grant grew one: %v", got2.Grants)
	}

	a.setChatPolicy("t2", core.NetPolicy{Network: "restricted", Allow: []string{"b.example"},
		Grants: []core.NetGrantEntry{{Host: "h.example", Expires: time.Now().Add(time.Hour).UnixMilli()}}})
	ch2.mu.Lock()
	got2 = ch2.saved.Policy
	ch2.mu.Unlock()
	if len(got2.Grants) != 1 || got2.Grants[0].Host != "h.example" {
		t.Errorf("the chat's push didn't apply its policy: %v", got2.Grants)
	}
	ch1.mu.Lock()
	got1 = ch1.saved.Policy
	ch1.mu.Unlock()
	if len(got1.Grants) != 1 || got1.Grants[0].Host != "g.example" {
		t.Errorf("one chat's push touched another's: %v", got1.Grants)
	}

	a.setChatPolicy("t_gone", core.NetPolicy{Network: "restricted"}) // not running here: nothing to apply
	if _, ok := a.chats["t_gone"]; ok {
		t.Error("a chat not running here appeared")
	}
}
