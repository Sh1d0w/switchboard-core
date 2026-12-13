package core

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// A machine sends its Docker with every poll: Settings → Machines shows the newest (a notice
// Set up again fixed goes away within a poll, not at the next usage sample, which a lone or
// draining machine rarely gets), and the apps hear of it only when it changed.
func TestMachinePollCarriesItsDocker(t *testing.T) {
	e := newTestEngine(t)
	m, tok := fakeMachine(t, e, "box", nil)
	b := byeMachine{t, e, m, tok}
	b.hello("b1")
	poll := func(d *DockerHost) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"running": []string{}, "boot": "b1", "docker": d})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest("POST", "/machine/v1/poll", strings.NewReader(string(raw))).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+tok)
		e.MachineAPI().ServeHTTP(httptest.NewRecorder(), req)
	}
	shown := func() *DockerHost {
		t.Helper()
		ms, err := e.Machines()
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range ms {
			if v.ID == m.ID {
				return v.Docker
			}
		}
		t.Fatal("not in the pool")
		return nil
	}
	const fix = "sudo /usr/local/bin/swbctl docker-config update"
	off := &DockerHost{Version: "29.10.2", Source: "ce", Package: "docker-ce", LiveRestore: false,
		Notices: []DockerNotice{{Text: "Docker's live-restore is off: chats stop whenever Docker restarts or updates. Set up again turns it on", Command: fix}}}
	on := &DockerHost{Version: "29.10.2", Source: "ce", Package: "docker-ce", LiveRestore: true}

	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)
	machinesEvents(sub)
	poll(off)
	if d := shown(); d == nil || d.LiveRestore || len(d.Notices) != 1 {
		t.Fatalf("live-restore off isn't shown: %+v", d)
	}
	machinesEvents(sub)
	poll(off)
	if n := machinesEvents(sub); n != 0 {
		t.Fatalf("a poll that changed nothing told the apps %d times", n)
	}
	poll(on) // (Set up again turned it on)
	if d := shown(); d == nil || !d.LiveRestore || len(d.Notices) != 0 {
		t.Fatalf("live-restore on isn't shown at the next poll: %+v", d)
	}
	if n := machinesEvents(sub); n == 0 {
		t.Fatal("the apps weren't told that the machine's Docker changed")
	}
	poll(nil) // (an older agent, or no reading yet: what was said stays)
	if d := shown(); d == nil || !d.LiveRestore {
		t.Fatalf("a poll without Docker dropped the reading: %+v", d)
	}
}
