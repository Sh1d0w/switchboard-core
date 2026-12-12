package core

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// OpenCode reads its configuration, commands, skills and instructions from places the
// agent can write; every one is covered read-only by Switchboard's.
func TestChatShadowsAgentWritableConfig(t *testing.T) {
	dir := t.TempDir()
	paths := ChatPaths{Work: filepath.Join(dir, "work"), Home: filepath.Join(dir, "home"), Cfg: filepath.Join(dir, "cfg")}
	for _, d := range []string{paths.Work, paths.Home, paths.Cfg} {
		_ = os.MkdirAll(d, 0o700)
	}
	// what an agent may have left: a link, a file where a directory goes, a directory where a file goes
	_ = os.Symlink("/etc", filepath.Join(paths.Work, ".opencode"))
	_ = os.MkdirAll(filepath.Join(paths.Work, "opencode.json"), 0o700)
	_ = os.WriteFile(filepath.Join(paths.Home, ".claude"), []byte("x"), 0o600)
	_ = os.MkdirAll(filepath.Join(paths.Home, ".agents"), 0o700)
	_ = os.Symlink("/etc", filepath.Join(paths.Home, ".agents", "skills"))
	if err := prepareShadows(paths); err != nil {
		t.Fatal(err)
	}
	for _, m := range shadowMounts {
		base, rel := paths.Work, strings.TrimPrefix(m.path, "/work/")
		if after, ok := strings.CutPrefix(m.path, "/home/sb/"); ok {
			base, rel = paths.Home, after
		}
		fi, err := os.Lstat(filepath.Join(base, rel))
		if err != nil || fi.IsDir() != m.dir || fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("mount point %s: %v %v", m.path, fi, err)
		}
		if _, err := os.Stat(filepath.Join(paths.Cfg, m.src)); err != nil {
			t.Errorf("stand-in for %s: %v", m.path, err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(paths.Cfg, shadowEmpty, ".gitignore")); string(b) != opencodeIgnore {
		t.Error("the stand-in directory lacks OpenCode's ignore file (OpenCode would fail to write it)")
	}
	args := containerArgs(&ChatSpec{ThreadID: "t", ProjectID: "p"}, paths, "h", "img", 1, 1)
	joined := strings.Join(args, " ")
	for _, want := range []string{paths.Cfg + ":/home/sb/.config/opencode:ro", "OPENCODE_DISABLE_CLAUDE_CODE_SKILLS=1", "OPENCODE_DISABLE_EXTERNAL_SKILLS=1",
		filepath.Join(paths.Cfg, shadowObj) + ":/work/opencode.json:ro", filepath.Join(paths.Cfg, shadowEmpty) + ":/work/.opencode:ro",
		filepath.Join(paths.Cfg, shadowBlank) + ":/work/AGENTS.md:ro", filepath.Join(paths.Cfg, shadowEmpty) + ":/home/sb/.opencode:ro",
		filepath.Join(paths.Cfg, shadowEmpty) + ":/home/sb/.claude/skills:ro", filepath.Join(paths.Cfg, shadowBlank) + ":/home/sb/.claude/CLAUDE.md:ro"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q", want)
		}
	}
	// the shadows come after the workspace and home mounts (Docker mounts in order)
	if slices.Index(args, paths.Work+":/work") > slices.Index(args, filepath.Join(paths.Cfg, shadowObj)+":/work/opencode.json:ro") {
		t.Error("a shadow is mounted before the workspace")
	}
	for _, name := range []string{".opencode", ".claude", ".agents", ".x"} {
		if err := ValidateRepos([]store.Repo{{Name: name}}); err == nil {
			t.Errorf("repo name %q accepted", name)
		}
	}
	if err := ValidateRepos([]store.Repo{{Name: "api.v2"}}); err != nil {
		t.Error(err)
	}
}

// The mount points are the chat's, as whoever it runs as: the chats' user, or this process's
// user for a project whose older chats still run as that (its container has no capabilities:
// a home directory of another user's would be closed to it).
func TestShadowMountPointsOwner(t *testing.T) {
	g := otherGroup(t)
	for _, tc := range []struct {
		owner Owner
		gid   int
	}{{Owner{os.Getuid(), g}, g}, {procOwner(), os.Getgid()}} {
		dir := t.TempDir()
		paths := ChatPaths{Work: filepath.Join(dir, "work"), Home: filepath.Join(dir, "home"), Cfg: filepath.Join(dir, "cfg"), Owner: tc.owner}
		for _, d := range []string{paths.Work, paths.Home, paths.Cfg} {
			_ = os.MkdirAll(d, 0o700)
		}
		if err := prepareShadows(paths); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{filepath.Join(paths.Home, ".claude"), filepath.Join(paths.Home, ".claude", "skills"), filepath.Join(paths.Work, "AGENTS.md")} {
			if got := gidOf(t, p); got != tc.gid {
				t.Errorf("owner %v: %s has group %d, want %d", tc.owner, p, got, tc.gid)
			}
		}
	}
}
