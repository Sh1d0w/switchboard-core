package core

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A chat's container made again (a newer runner or image) keeps its Docker: the VM goes on
// running, and the new container's calls reach it.
func TestRenewKeepsDocker(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	f := fakeVMs(t, e)
	prov, err := e.st.CreateProvider("rtx", "openai-compatible", "http://localhost:8000/v1", "k")
	if err != nil {
		t.Fatal(err)
	}
	_ = e.st.SyncModels(prov.ID, []string{"m1"}, nil)
	pr := &store.Project{Name: "demo", DefaultModel: prov.ID + "/m1"}
	if err := e.st.CreateProject(pr); err != nil {
		t.Fatal(err)
	}
	chat := &store.Thread{ProjectID: pr.ID, Kind: "chat", Title: "with docker", ModelID: prov.ID + "/m1", Status: "idle"}
	if err := e.st.CreateThread(chat); err != nil {
		t.Fatal(err)
	}
	fake.update(func(s *fakeState) {
		s.Images = append(s.Images, fakeImage{Ref: e.images.BaseTag(), Labels: map[string]string{"switchboard": "1"}})
	})
	if err := e.startContainer(context.Background(), chat.ID, true); err != nil {
		t.Fatal(err)
	}
	call := func() int {
		c := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(e.sockDir(chat.ID), "docker.sock"))
		}}}
		resp, err := c.Get("http://docker/_ping")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := call(); code != 200 {
		t.Fatalf("first call: %d", code)
	}
	oldID := fake.box(containerName(chat.ID)).ID
	rt := e.liveRuntime(chat.ID)
	e.startRenewal(rt, "the test", "an older runner")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if b := fake.box(containerName(chat.ID)); b != nil && b.ID != oldID && !rt.renewDue() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the container wasn't made again")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if s, ok := e.vms.Get(chat.ID); !ok || s.State != chatvm.Running {
		t.Fatalf("the VM after the restart: %+v", s)
	}
	if len(f.Stopped) != 0 {
		t.Fatalf("units stopped: %v", f.Stopped)
	}
	if code := call(); code != 200 || len(f.Started) != 1 {
		t.Fatalf("after the restart: %d, starts %v", code, f.Started)
	}
}
