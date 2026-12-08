package core

import (
	"net/http/httptest"
	"testing"
)

// A removed machine's agent is told to uninstall itself; a token the control plane never knew
// only gets the bare 401 (a wrong or restored server mustn't wipe a machine).
func TestRemovedMachineIsToldToUninstall(t *testing.T) {
	e := newTestEngine(t)
	a, _ := twoChats(t, e) // (not an empty server, which answers unknown tokens "try again")
	m, tok, err := e.st.CreateMachine("box", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	api := e.MachineAPI()
	get := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/machine/v1/t/"+a.ID+"/attachments/x", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		return rec
	}
	if rec := get(tok); rec.Code == 401 || rec.Header().Get(MachineRemovedHeader) != "" {
		t.Fatalf("a machine in the pool: %d %q", rec.Code, rec.Header().Get(MachineRemovedHeader))
	}
	removed, err := e.RemoveMachine(m.ID, false)
	if err != nil || !removed {
		t.Fatalf("remove: %v %v", removed, err)
	}
	if rec := get(tok); rec.Code != 401 || rec.Header().Get(MachineRemovedHeader) != "1" {
		t.Errorf("removed machine: %d %q", rec.Code, rec.Header().Get(MachineRemovedHeader))
	}
	if rec := get("sbm_neverknown"); rec.Code != 401 || rec.Header().Get(MachineRemovedHeader) != "" {
		t.Errorf("unknown token: %d %q", rec.Code, rec.Header().Get(MachineRemovedHeader))
	}
	if id, name, err := e.st.RemovedMachine(tok); err != nil || id != m.ID || name != "box" {
		t.Errorf("tombstone: %q %q %v", id, name, err)
	}
}
