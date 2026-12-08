package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestDeleteChatTakesItsTreeAndFiles(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	parent := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	other := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	for _, th := range []*store.Thread{parent, other} {
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
	}
	helper := &store.Thread{ProjectID: p.ID, ParentID: parent.ID, Kind: "sub"}
	if err := e.st.CreateThread(helper); err != nil {
		t.Fatal(err)
	}
	shared, own := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, sha := range []string{shared, own} {
		if err := e.st.PutBlob(&store.Blob{SHA: sha, Mime: "text/plain", Name: "x", ProjectID: p.ID}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(e.BlobPath(sha), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	attach := func(th *store.Thread, sha string) {
		b, _ := json.Marshal(map[string]string{"sha": sha})
		if err := e.st.AppendEvent(&store.Event{ProjectID: p.ID, ThreadID: th.ID, Type: "attachment", Payload: b}); err != nil {
			t.Fatal(err)
		}
	}
	attach(helper, own)
	attach(helper, shared)
	attach(other, shared) // still used by a chat that stays
	for _, th := range []*store.Thread{parent, helper} {
		if err := os.MkdirAll(filepath.Join(e.threadDir(th.ID), "work", "app"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.DeleteChat(parent.ID); err != nil {
		t.Fatal(err)
	}
	for _, th := range []*store.Thread{parent, helper} {
		if _, err := e.st.Thread(th.ID); err == nil {
			t.Errorf("chat %s is still there", th.ID)
		}
		if exists(e.threadDir(th.ID)) {
			t.Errorf("chat %s's files are still there", th.ID)
		}
	}
	if _, err := e.st.Thread(other.ID); err != nil {
		t.Error("an unrelated chat went too")
	}
	if exists(e.BlobPath(own)) {
		t.Error("an attachment only the deleted chat used is still on disk")
	}
	if !exists(e.BlobPath(shared)) {
		t.Error("an attachment another chat uses was removed")
	}
}

func TestDeleteProjectTakesItsFiles(t *testing.T) {
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{filepath.Join(e.threadDir(th.ID), "work"), e.memoryDir(p.ID), filepath.Join(e.cfg.DataDir, "build", p.ID)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.st.PutSecret(p.ID, "TOKEN", "x", "chat"); err != nil {
		t.Fatal(err)
	}
	if err := e.DeleteProject(p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Project(p.ID); err == nil {
		t.Error("the project is still there")
	}
	for _, d := range []string{e.threadDir(th.ID), e.projectDir(p.ID), filepath.Join(e.cfg.DataDir, "build", p.ID)} {
		if exists(d) {
			t.Errorf("%s is still there", d)
		}
	}
	if secs, _ := e.st.Secrets(p.ID); len(secs) != 0 {
		t.Error("the project's secrets are still there")
	}
}
