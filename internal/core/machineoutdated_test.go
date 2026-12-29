package core

import (
	"encoding/json"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A machine whose hello is refused (another build or runner) is served as outdated: one on
// this CPU updates itself (self_update); one on another CPU can't here, since a development
// build has no release for it ("update it by hand"; a release's: internal/api's
// TestOtherCPU…). A hello that fits clears it.
func TestMachineOutdated(t *testing.T) {
	e := newTestEngine(t)
	m, tok, err := e.st.CreateMachine("box", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	hello := func(version, build, arch string) int {
		body, _ := json.Marshal(map[string]any{"info": map[string]any{"version": version, "build": build, "arch": arch, "hostname": "box"}, "boot": "b"})
		req := httptest.NewRequest("POST", "/machine/v1/hello", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		e.MachineAPI().ServeHTTP(w, req)
		return w.Code
	}
	outdated := func() *MachineOutdated {
		t.Helper()
		ms, err := e.Machines()
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range ms {
			if v.ID == m.ID {
				return v.Outdated
			}
		}
		t.Fatal("the machine is not in the pool")
		return nil
	}
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	if c := hello("an-older-runner", "0.1.9", other); c != 409 {
		t.Fatalf("another runner on another CPU: %d", c)
	}
	o := outdated()
	if o == nil || o.SelfUpdate || o.Arch != other || o.Build != "0.1.9" || o.Since == 0 {
		t.Fatalf("another CPU: %+v", o)
	}
	since := o.Since
	_ = hello("an-older-runner", "0.1.9", other) // asking again keeps when it started
	if o := outdated(); o == nil || o.Since != since {
		t.Errorf("asked again: %+v", o)
	}
	b, _ := json.Marshal(MachineView{Outdated: o})
	if !strings.Contains(string(b), `"outdated":{"build":"0.1.9","arch":"`+other+`","self_update":false,"reason":"the server runs a development build (`+Build+`)`) {
		t.Errorf("json: %s", b)
	}
	if c := hello("an-older-runner", "0.1.9", runtime.GOARCH); c != 409 {
		t.Fatalf("this CPU: %d", c)
	}
	if o := outdated(); o == nil || !o.SelfUpdate {
		t.Errorf("this CPU: %+v", o)
	}
	if c := hello(Version, Build, runtime.GOARCH); c != 200 {
		t.Fatalf("a fitting hello: %d", c)
	}
	if o := outdated(); o != nil {
		t.Errorf("still outdated after a fitting hello: %+v", o)
	}
	if b, _ := json.Marshal(MachineView{}); strings.Contains(string(b), "outdated") {
		t.Errorf("outdated shown while it fits: %s", b)
	}
}

// An outdated machine that stops saying hello (gone, or switched off) is shown offline again
// outdatedFor after its last refused hello; one still asking keeps its record and its since.
func TestMachineOutdatedExpires(t *testing.T) {
	c := &machineConn{}
	o := func() *MachineOutdated { return &MachineOutdated{Build: "0.1.0", Arch: "arm64", Since: 100} }
	if !c.setOutdated(o()) {
		t.Fatal("not recorded")
	}
	c.refused = time.Now().Add(-outdatedFor + time.Minute)
	if c.setOutdated(&MachineOutdated{Build: "0.1.0", Arch: "arm64", Since: 999}) || c.outdatedState().Since != 100 {
		t.Error("asking again changed the record")
	}
	if time.Since(c.refused) > time.Second {
		t.Error("asking again didn't renew it")
	}
	if c.expireOutdated(time.Now()) {
		t.Error("expired while it still asks")
	}
	c.refused = time.Now().Add(-outdatedFor - time.Second)
	if c.outdatedState() != nil {
		t.Error("shown outdated after outdatedFor of silence")
	}
	if !c.expireOutdated(time.Now()) || c.outdated != nil {
		t.Error("not dropped")
	}
	if c.expireOutdated(time.Now()) {
		t.Error("dropped twice")
	}
	// back after it expired: a change the apps hear, with a new since
	if !c.setOutdated(o()) {
		t.Error("a machine back outdated after expiry wasn't announced")
	}
}

// A machine's update waits for the commands on their way there and, up to releaseBusyMax, for
// its chats to end their turns; its hello after the refused poll is refused too, once.
func TestMachineUpdateWaitsUntilIdle(t *testing.T) {
	c := &machineConn{notify: make(chan struct{}, 1), inflight: map[string]MachineCommand{}, waiters: map[string]chan commandResult{}}
	_, before := c.hello("b")
	_, greeted := c.hello("b")
	select {
	case <-before:
	default:
		t.Fatal("a hello didn't end what the last one began")
	}
	c.askHello(before)
	if c.mustHello(false) {
		t.Fatal("asked for a hello it has said since")
	}
	c.askHello(greeted)
	c.inflight["c"] = MachineCommand{ID: "c"}
	if c.mustHello(false) {
		t.Fatal("refused with a command on its way")
	}
	delete(c.inflight, "c")
	if c.mustHello(true) || c.toUpdate() {
		t.Fatal("refused with a chat mid-turn")
	}
	c.update = time.Now().Add(-releaseBusyMax)
	if !c.mustHello(true) || !c.toUpdate() {
		t.Fatal("still waiting after releaseBusyMax")
	}
	if c.hello("b2"); c.toUpdate() || c.mustHello(false) {
		t.Fatal("still updating after an accepted hello")
	}
}
