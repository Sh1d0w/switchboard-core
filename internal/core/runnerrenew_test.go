package core

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A chat container adopted after an upgrade runs the runner it was started with. When the
// chat is next given work while it's idle, the container is restarted with this build's
// runner before the message is handed over: the old runner never gets it.
func TestAdoptedOldRunnerRestartsForItsNextMessage(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	prov, err := e.st.CreateProvider("rtx", "openai-compatible", "http://localhost:8000/v1", "k")
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SyncModels(prov.ID, []string{"m1"}, nil)
	pr := &store.Project{Name: "demo", DefaultModel: prov.ID + "/m1"}
	if err := e.st.CreateProject(pr); err != nil {
		t.Fatal(err)
	}
	chat := &store.Thread{ProjectID: pr.ID, Kind: "orchestrator", Title: "Main", ModelID: prov.ID + "/m1", Status: "idle"}
	if err := e.st.CreateThread(chat); err != nil {
		t.Fatal(err)
	}
	fake.update(func(s *fakeState) { // the base image the lean main chat runs on
		s.Images = append(s.Images, fakeImage{Ref: e.images.BaseTag(), Labels: map[string]string{"switchboard": "1"}})
	})
	// its container, started by the build before this one
	if err := e.startContainer(context.Background(), chat.ID, true); err != nil {
		t.Fatal(err)
	}
	e.dropRuntime(chat.ID)
	fake.update(func(s *fakeState) {
		for i := range s.Boxes {
			s.Boxes[i].Labels["switchboard.runner"] = "000000000000"
		}
	})
	oldID := fake.box(containerName(chat.ID)).ID

	e.Restore() // this build starts and adopts it
	rt := e.liveRuntime(chat.ID)
	if rt == nil {
		t.Fatal("the container wasn't adopted")
	}
	next := func() (int, Command) {
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		rec := httptest.NewRecorder()
		rt.ctl.ServeHTTP(rec, httptest.NewRequest("GET", "/next?idle=1", nil).WithContext(ctx))
		var c Command
		_ = json.NewDecoder(strings.NewReader(rec.Body.String())).Decode(&c)
		return rec.Code, c
	}
	if code, c := next(); c.Type == "prompt" {
		t.Fatalf("with nothing to do, the old runner was handed %d %+v", code, c)
	}
	if b := fake.box(containerName(chat.ID)); b == nil || b.ID != oldID {
		t.Fatal("an idle old runner was restarted with no message for it")
	}
	_ = e.st.PutMail(&store.Mail{ThreadID: chat.ID, FromThread: "user", Kind: "user", Body: "hello"})
	if _, c := next(); c.Type == "prompt" {
		t.Fatal("the old runner was handed the message")
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		b := fake.box(containerName(chat.ID))
		if b != nil && b.ID != oldID && b.Labels["switchboard.runner"] == RunnerVersion {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the container wasn't restarted with this runner: %+v", fake.state().Boxes)
		}
		time.Sleep(20 * time.Millisecond)
	}
	deadline = time.Now().Add(5 * time.Second)
	for rt.renewDue() || e.liveRuntime(chat.ID) != rt {
		if time.Now().After(deadline) {
			t.Fatal("the restart didn't finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, c := next(); c.Type != "prompt" || !strings.Contains(c.Text, "hello") {
		t.Fatalf("the new runner didn't get the message: %+v", c)
	}
}
