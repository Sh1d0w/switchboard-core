package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// No chat mounts the project's mirrors' parent read-write, in any mode: one that could
// would put a link in place of a mirror, which Docker follows on the host when it mounts that
// mirror for the next chat. Each mirror is mounted on its own — and so is each upstream copy
// (read-only): a repository leaving the project has its copy deleted, and a chat that mounted
// the parent would keep seeing it (repocleanup.go).
func TestChatsNeverMountTheMirrorsParent(t *testing.T) {
	dir := t.TempDir()
	paths := ChatPaths{Work: filepath.Join(dir, "work"), Home: filepath.Join(dir, "home"), Cfg: filepath.Join(dir, "cfg"),
		Repos: filepath.Join(dir, "repos"), Upstream: filepath.Join(dir, "upstream")}
	_ = os.MkdirAll(filepath.Join(paths.Upstream, "api.git"), 0o700) // api has an upstream copy; app hasn't
	for _, spec := range []*ChatSpec{{Repos: []string{"app", "api"}}, {Repos: []string{"api"}, Only: true}} {
		args := containerArgs(spec, paths, "h", "img", 1, 1)
		for i, a := range args {
			if strings.HasPrefix(a, paths.Repos+":") {
				t.Errorf("only %v: the mirrors' parent is mounted: %q", spec.Only, args[i])
			}
			if strings.HasPrefix(a, paths.Upstream+":") {
				t.Errorf("only %v: the upstream copies' parent is mounted: %q", spec.Only, args[i])
			}
		}
		for _, r := range spec.Repos {
			if !slices.Contains(args, filepath.Join(paths.Repos, r+".git")+":/sb/repos/"+r+".git") {
				t.Errorf("only %v: %s's mirror isn't mounted: %q", spec.Only, r, args)
			}
			up := filepath.Join(paths.Upstream, r+".git") + ":/sb/upstream/" + r + ".git:ro"
			if r == "api" && !slices.Contains(args, up) { // the copy is there: mounted on its own
				t.Errorf("only %v: %s's upstream copy isn't mounted: %q", spec.Only, r, args)
			}
			if r == "app" && slices.Contains(args, up) { // the copy isn't there: mounting it would make Docker create an empty directory
				t.Errorf("only %v: %s's missing upstream copy is mounted: %q", spec.Only, r, args)
			}
		}
	}
	if args := strings.Join(containerArgs(&ChatSpec{Lean: true, Repos: []string{"app"}}, paths, "h", "img", 1, 1), " "); strings.Contains(args, "/sb/repos") {
		t.Errorf("a lean chat sees repositories: %s", args)
	}
}

// The same check with Docker itself: what the container sees at its bind mounts is the host
// directory's device and inode, and a link in a source is followed.
func TestChatMountsCheckWithDocker(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	image := baseImage(t, e)
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	for i, swap := range []bool{false, true} {
		// (fresh paths each: a Docker VM's shared files may show a path it just looked up as it was)
		dir := t.TempDir()
		paths := ChatPaths{Home: filepath.Join(dir, "home"), Repos: filepath.Join(dir, "repos")}
		for _, d := range append(homeParents, "../repos/app.git") {
			_ = os.MkdirAll(filepath.Join(paths.Home, d), 0o700)
		}
		want, err := ChatMountWants(&ChatSpec{Repos: []string{"app"}}, paths)
		if err != nil {
			t.Fatal(err)
		}
		if swap {
			elsewhere := filepath.Join(dir, "host-dir")
			_ = os.MkdirAll(elsewhere, 0o700)
			_ = os.RemoveAll(filepath.Join(paths.Repos, "app.git"))
			_ = os.Symlink(elsewhere, filepath.Join(paths.Repos, "app.git"))
		}
		name := fmt.Sprintf("sb-mountcheck-%x-%d", b, i)
		args := []string{"run", "-d", "--name", name, "--pull=never", "--network", "none", "--user", procOwner().RunAs()}
		for _, d := range homeParents {
			args = append(args, "-v", filepath.Join(paths.Home, d)+":/home/sb/"+d)
		}
		args = append(args, "-v", filepath.Join(paths.Repos, "app.git")+":/sb/repos/app.git", image, "sleep", "120")
		if out, err := testDocker(t, args...); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		t.Cleanup(func() { _, _ = testDocker(t, "rm", "-f", name) })
		err = VerifyChatMounts(context.Background(), name, want)
		if swap && (err == nil || !strings.Contains(err.Error(), "/sb/repos/app.git")) {
			t.Errorf("a followed link passed: %v", err)
		}
		if !swap && err != nil {
			t.Errorf("as prepared: %v", err)
		}
	}
}

// A mount source an agent swapped for a link between the host's preparation and docker run
// (Docker follows it on the host) is caught right after the start: the container goes.
func TestChatMountsAreCheckedAfterTheStart(t *testing.T) {
	fake := installFakeDocker(t)
	dir := t.TempDir()
	paths := ChatPaths{Home: filepath.Join(dir, "home"), Repos: filepath.Join(dir, "repos"), Container: "sb-tmount"}
	for _, d := range append(homeParents, "../repos/app.git") {
		if err := os.MkdirAll(filepath.Join(paths.Home, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	spec := &ChatSpec{ThreadID: "tmount", Repos: []string{"app"}}
	want, err := ChatMountWants(spec, paths)
	if err != nil || len(want) != len(homeParents)+1 {
		t.Fatalf("%+v %v", want, err)
	}
	ctx := context.Background()
	run := func() {
		args := []string{"run", "-d", "--name", paths.Container}
		for _, d := range homeParents {
			args = append(args, "-v", filepath.Join(paths.Home, d)+":/home/sb/"+d)
		}
		if _, err := docker(ctx, append(args, "-v", filepath.Join(paths.Repos, "app.git")+":/sb/repos/app.git", "img")...); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if err := VerifyChatMounts(ctx, paths.Container, want); err != nil || fake.box(paths.Container) == nil {
		t.Fatalf("as prepared: %v", err)
	}
	_, _ = docker(ctx, "rm", "-f", paths.Container)
	// the home's ~/.agents is a link to a directory of the host now
	elsewhere := filepath.Join(dir, "host-dir")
	_ = os.MkdirAll(elsewhere, 0o700)
	_ = os.RemoveAll(filepath.Join(paths.Home, ".agents"))
	if err := os.Symlink(elsewhere, filepath.Join(paths.Home, ".agents")); err != nil {
		t.Fatal(err)
	}
	run()
	if err := VerifyChatMounts(ctx, paths.Container, want); err == nil || !strings.Contains(err.Error(), "/home/sb/.agents") {
		t.Errorf("a followed link passed: %v", err)
	}
	if fake.box(paths.Container) != nil {
		t.Error("the container with the wrong mount still runs")
	}
	// and the host won't prepare from a link
	if _, err := ChatMountWants(spec, paths); err == nil {
		t.Error("a link was taken for the chat's ~/.agents")
	}
}

// A chat starts with core dumps off (soft limit 0) but may turn them on (hard limit open):
// a kernel that writes core.<pid> into /work would otherwise leave a file there that keeps
// the workspace from being freed.
func TestChatContainerNoCoreDumps(t *testing.T) {
	args := containerArgs(&ChatSpec{ThreadID: "t", ProjectID: "p"}, ChatPaths{}, "h", "img", 1, 1)
	i := slices.Index(args, "--ulimit")
	if i < 0 || i+1 >= len(args) || args[i+1] != "core=0:-1" {
		t.Fatalf("chat containers should start with --ulimit core=0:-1: %v", args)
	}
}
