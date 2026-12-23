package core

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// An agent can write the shared mirrors. One that deletes HEAD and plants hooks gets nothing
// to run them, also for a repository with no remote, whose mirror is all there is.
func TestDamagedMirrorWithoutRemoteIsRepaired(t *testing.T) {
	installFakeDocker(t)
	t.Setenv("FAKE_DOCKER_SCRIPTS", "1")
	e := newTestEngine(t)
	p := &store.Project{Name: "demo"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureMirrors(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	repo := ProjectRepos(p)[0].Name
	m := e.mirrorPath(p.ID, repo)
	proof := filepath.Join(t.TempDir(), "hook-ran")
	hook := "#!/bin/sh\ntouch " + proof + "\n"
	for _, h := range []string{"pre-receive", "post-receive", "update", "post-update", "reference-transaction"} {
		if err := os.WriteFile(filepath.Join(m, "hooks", h), []byte(hook), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(m, "HEAD")); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureMirrors(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(proof); err == nil {
		t.Fatal("a planted hook ran")
	}
	if _, err := os.Stat(filepath.Join(m, "HEAD")); err != nil {
		t.Fatal("the mirror wasn't repaired")
	}
	if _, err := os.Stat(filepath.Join(m, "hooks", "pre-receive")); err == nil {
		t.Fatal("the repaired mirror kept the planted hooks")
	}
}

// A new project's mirrors are made by its first helpers, which start together (the lean
// orchestrator makes none): every start gets the same, whole mirror.
func TestMirrorsMadeOnceWhenHelpersStartTogether(t *testing.T) {
	e := newTestEngine(t)
	remote := filepath.Join(t.TempDir(), "remote.git")
	if err := seedRepo(t.TempDir(), remote, "app"); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app", URL: remote}}}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 4)
	for range 4 {
		go func() { errs <- e.ensureMirrors(t.Context(), p) }()
	}
	for range 4 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if out, err := git(e.mirrorPath(p.ID, "app"), "log", "-1", "--format=%s", "main"); err != nil || out != "Initial commit" {
		t.Fatalf("mirror: %q %v", out, err)
	}
	if old, _ := filepath.Glob(e.mirrorPath(p.ID, "app") + ".damaged-*"); len(old) > 0 {
		t.Fatalf("a concurrent start found a half-made mirror: %v", old)
	}
}
