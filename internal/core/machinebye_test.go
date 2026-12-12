package core

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

// An agent that says it's stopping (POST /machine/v1/bye) takes its machine offline at once:
// the apps show it, and placement skips it (a new chat goes elsewhere, or waits when nothing
// else fits). Its chats still count as running (a restart's new process reports them), only
// the process that said hello last can say it, and the next hello brings the machine back.
func TestMachineByeTakesItOfflineAtOnce(t *testing.T) {
	f, ids := newPool(t, map[string]*HostUsage{"busy": hostUsage(0.95, 8, 2, 300)}, nil)
	e := f.e
	m, tok, err := e.st.CreateMachine("calm", nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	f.usage[m.ID] = hostUsage(0.05, 8, 28, 400)
	call := func(path string, body any) int {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", path, strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		e.MachineAPI().ServeHTTP(w, req)
		return w.Code
	}
	hello := func(boot string) {
		t.Helper()
		if c := call("/machine/v1/hello", map[string]any{"info": map[string]any{"version": Version, "build": Build, "arch": runtime.GOARCH}, "boot": boot}); c != 200 {
			t.Fatalf("hello: %d", c)
		}
		e.machinePolled(m.ID, []string{"t_running"})
	}
	shown := func() bool {
		t.Helper()
		ms, err := e.Machines()
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range ms {
			if v.ID == m.ID {
				return v.Online
			}
		}
		t.Fatal("not in the pool")
		return false
	}
	hello("b1")
	e.sampleMachines(context.Background())
	p := f.project(t)
	if got := f.place(t, f.chat(t, p), p); got != m.ID || !shown() {
		t.Fatalf("before: placed on %s (calm %s), shown online %v", got, m.ID, shown())
	}

	if c := call("/machine/v1/bye", map[string]string{"boot": "an-older-process"}); c != 204 || !shown() {
		t.Fatalf("another process's goodbye: %d, online %v", c, shown())
	}
	if c := call("/machine/v1/bye", map[string]string{"boot": "b1"}); c != 204 {
		t.Fatalf("bye: %d", c)
	}
	if shown() || e.machineOnline(m.ID) {
		t.Fatal("still online after its goodbye")
	}
	if got := f.place(t, f.chat(t, p), p); got != ids["busy"] {
		t.Fatalf("placed on %s, not the other machine", got)
	}
	if c := e.conn(m.ID); !c.online() || !c.isRunning("t_running") {
		t.Fatal("its chats read stopped: a restart's chats would be taken for dead")
	}

	// the other machine drained: a new chat waits for this one, as for any offline machine
	b, _ := e.st.Machine(ids["busy"])
	b.State = "draining"
	if err := e.st.UpdateMachine(b); err != nil {
		t.Fatal(err)
	}
	if _, waiting, err := e.pickMachine(context.Background(), f.chat(t, p), p); err == nil || !waiting {
		t.Fatalf("with only the stopping machine: waiting %v, %v", waiting, err)
	}

	hello("b2") // (back: a restart's new process)
	if !shown() || f.place(t, f.chat(t, p), p) != m.ID {
		t.Fatal("not back after its hello")
	}
	if c := call("/machine/v1/bye", map[string]string{"boot": "b1"}); c != 204 || !shown() {
		t.Fatalf("the old process's late goodbye took the new one offline: %d", c)
	}
	if c := call("/machine/v1/bye", map[string]string{}); c != 204 || !shown() {
		t.Fatalf("a goodbye without its process: %d", c)
	}
	if c := call("/machine/v1/bye", "not an object"); c != 400 {
		t.Fatalf("bad body: %d", c)
	}
}
