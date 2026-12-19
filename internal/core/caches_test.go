package core

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A chat mounts its project's cache read-write and the package managers point into it, before
// the project's own variables (which win); a lean chat (a coordinator) has none of it.
func TestProjectCachesMountedAndPointedAt(t *testing.T) {
	e := newTestEngine(t)
	c := chatOn(t, e, KindCompatible, "http://127.0.0.1:1/v1", "")
	th := &store.Thread{ProjectID: c.ProjectID, Kind: "chat", ModelID: c.ModelID}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	p, err := e.st.Project(th.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	p.Env = map[string]string{"GOMODCACHE": "/custom/mod"}
	spec, err := e.chatSpec(context.Background(), th, p)
	if err != nil {
		t.Fatal(err)
	}
	at := func(prefix string) []int {
		var is []int
		for i, l := range spec.Env {
			if strings.HasPrefix(l, prefix) {
				is = append(is, i)
			}
		}
		return is
	}
	if mods := at("GOMODCACHE="); len(mods) != 2 || spec.Env[mods[0]] != "GOMODCACHE=/sb/cache/go/mod" || spec.Env[mods[1]] != "GOMODCACHE=/custom/mod" {
		t.Fatalf("the project's own variable doesn't come last: %v", spec.Env)
	}
	for _, v := range []string{"GOCACHE=/sb/cache/go/build", "npm_config_cache=/sb/cache/npm",
		"PIP_CACHE_DIR=/sb/cache/pip", "UV_CACHE_DIR=/sb/cache/uv", "COMPOSER_CACHE_DIR=/sb/cache/composer",
		"BUNDLE_USER_CACHE=/sb/cache/bundler"} {
		if !slices.Contains(spec.Env, v) {
			t.Errorf("missing %s", v)
		}
	}
	dir := t.TempDir()
	paths := ChatPaths{Work: dir + "/w", Home: dir + "/h", Cfg: dir + "/c", Sock: dir + "/s", Runner: dir + "/r", Memory: dir + "/m", Repos: dir + "/R",
		Upstream: dir + "/U", Secrets: dir + "/S", EnvFile: dir + "/e", Identity: dir + "/i", Cache: dir + "/p/cache"}
	args := strings.Join(containerArgs(spec, paths, "host", "img", 1, 1), " ")
	if !strings.Contains(args, "-v "+dir+"/p/cache:/sb/cache ") || strings.Contains(args, "gradle") {
		t.Fatalf("mounts: %s", args)
	}
	if err := writeChatFiles(spec, paths); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{paths.Cache} {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			t.Fatalf("%s not made: %v", d, err)
		}
	}
	for _, r := range spec.Repos { // (the mirrors the start would have made)
		_ = os.MkdirAll(filepath.Join(paths.Repos, r+".git"), 0o700)
	}
	if want, err := ChatMountWants(spec, paths); err != nil || !slices.ContainsFunc(want, func(w MountWant) bool { return w.Path == "/sb/cache" }) {
		t.Fatalf("mount check: %v %v", want, err)
	}
	// a coordinator: none of it
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: th.ModelID}
	_ = e.st.CreateThread(lead)
	lspec, err := e.chatSpec(context.Background(), lead, p)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(lspec.Env, "GOCACHE=/sb/cache/go/build") || strings.Contains(strings.Join(containerArgs(lspec, paths, "host", "img", 1, 1), " "), "/sb/cache") {
		t.Fatal("a lean chat got the caches")
	}
}

// Emptying a project's cache keeps its directory (running chats have it mounted) and removes
// what's in it, Go's read-only module files included; the hourly sweep empties a cache past the
// limit and leaves a smaller one alone.
func TestProjectCacheEmptiedAndCapped(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	_ = baseImage(t, e) // (Go's module cache is read-only: removing it takes the clean-up image)
	small := &store.Project{Name: "small"}
	big := &store.Project{Name: "big"}
	for _, p := range []*store.Project{small, big} {
		if err := e.st.CreateProject(p); err != nil {
			t.Fatal(err)
		}
	}
	fill := func(p *store.Project, n int) string {
		dir := filepath.Join(e.projectDir(p.ID), "cache")
		mod := filepath.Join(dir, "go", "mod", "example.com", "lib@v1.0.0")
		_ = os.MkdirAll(mod, 0o755)
		_ = os.WriteFile(filepath.Join(mod, "lib.go"), make([]byte, n), 0o444)
		_ = os.Chmod(mod, 0o555) // (as Go leaves it)
		_ = os.MkdirAll(filepath.Join(dir, "npm"), 0o700)
		return dir
	}
	smallDir, bigDir := fill(small, 1000), fill(big, 5000)
	old := cacheLimit
	cacheLimit = 3000
	defer func() { cacheLimit = old }()
	e.sweepCaches()
	if fi, err := os.Stat(bigDir); err != nil || !fi.IsDir() {
		t.Fatalf("the big cache's directory went: %v", err)
	}
	if ents, _ := os.ReadDir(bigDir); len(ents) != 0 {
		t.Fatalf("the big cache wasn't emptied: %v", ents)
	}
	if ents, _ := os.ReadDir(smallDir); len(ents) != 2 {
		t.Fatalf("the small cache was touched: %v", ents)
	}
	// an entry a chat made a link to elsewhere: the link goes, never what it points to
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "keep"), []byte("x"), 0o644)
	if err := os.Symlink(outside, filepath.Join(smallDir, "evil")); err != nil {
		t.Fatal(err)
	}
	if err := e.ClearProjectCache(small.ID); err != nil {
		t.Fatal(err)
	}
	if ents, err := os.ReadDir(smallDir); err != nil || len(ents) != 0 {
		t.Fatalf("cleared: %v %v", ents, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatalf("a link's target was emptied: %v", err)
	}
}
