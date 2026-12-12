package core

import (
	"context"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// hostScript runs one of the container scripts on this host with its git, the container's
// paths (/sb/repos, " /up ", /in/, /out/, /tmp/) moved to the given directories: a check of what
// the script does where Docker isn't there. That git in a hostile copy runs nothing is the
// Docker tests' (mirrorscripts_docker_test.go).
func hostScript(t *testing.T, script string, paths map[string]string, args ...string) string {
	t.Helper()
	tmp := t.TempDir()
	script = strings.ReplaceAll(script, "/tmp/", tmp+"/")               // (first: the others are under it)
	for _, k := range []string{"/sb/repos", " /up ", "/in/", "/out/"} { // (" /up ": not refs/up/)
		if v, ok := paths[k]; ok {
			script = strings.ReplaceAll(script, k, v)
		}
	}
	cmd := exec.Command("sh", append([]string{"-c", script, "sh"}, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+tmp, "GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	return string(out)
}

// commitFile commits a file of n random bytes (random: it doesn't compress) on the checkout's
// current branch.
func commitFile(t *testing.T, dir, name string, n int) {
	t.Helper()
	b := make([]byte, n)
	_, _ = rand.Read(b)
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", name)
	mustGit(t, dir, "-c", "user.name=a", "-c", "user.email=a@x", "commit", "-q", "-m", name)
}

// A machine's copy of a repository takes the history it shares with the upstream copy from
// that copy, on the machine: the control plane's bundle then carries only what upstream
// lacks (a large repository's history crossed the network twice before, once per copy).
// Taken again after upstream moved, it brings only what's new; the copy ends with the control
// plane's branches, whole, and no ref of the seed's.
func TestMachineSeedTakesUpstreamHistory(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	mustGit(t, "", "init", "-q", "-b", "main", work)
	commitFile(t, work, "a.bin", 400<<10)
	commitFile(t, work, "b.bin", 400<<10)
	up := filepath.Join(root, "up", "app.git") // the machine's upstream copy (as synced)
	cp := filepath.Join(root, "cp", "app.git") // the control plane's copy
	mustGit(t, "", "clone", "-q", "--bare", work, up)
	mustGit(t, "", "clone", "-q", "--bare", work, cp)
	mustGit(t, work, "checkout", "-q", "-b", "sb/t1")
	commitFile(t, work, "chat.txt", 64)
	mustGit(t, work, "push", "-q", cp, "sb/t1")

	repos, in, out := filepath.Join(root, "m"), filepath.Join(root, "in"), filepath.Join(root, "out")
	for _, d := range []string{repos, in, out} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	paths := map[string]string{"/sb/repos": repos, " /up ": " " + up + " ", "/in/": in + "/", "/out/": out + "/"}
	round := func() (tips []string, bundle int64) {
		t.Helper()
		got := strings.Fields(hostScript(t, MachineSeedScript, paths, "app"))
		for _, sha := range got {
			if !ValidSHA(sha) {
				t.Fatalf("the seed printed %q", got)
			}
		}
		// the control plane: its branches minus what the machine has (its copy's tips and the seed's)
		var not []string
		for _, sha := range ReadRefs(filepath.Join(repos, "app.git")) {
			not = append(not, "^"+sha)
		}
		for _, sha := range got {
			not = append(not, "^"+sha)
		}
		_ = os.Remove(filepath.Join(out, "x.bundle"))
		_ = os.WriteFile(filepath.Join(out, "not"), []byte(strings.Join(not, "\n")+"\n"), 0o644)
		hostScript(t, exportBranchesScript, map[string]string{"/sb/repos": filepath.Dir(cp), "/out/": out + "/"}, "app")
		_ = os.Remove(filepath.Join(in, "x.bundle"))
		if fi, err := os.Stat(filepath.Join(out, "x.bundle")); err == nil {
			bundle = fi.Size()
			if err := os.Rename(filepath.Join(out, "x.bundle"), filepath.Join(in, "x.bundle")); err != nil {
				t.Fatal(err)
			}
		}
		var lines []string
		for ref, sha := range ReadRefs(cp) {
			lines = append(lines, sha+" "+ref)
		}
		_ = os.WriteFile(filepath.Join(in, "refs"), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(in, "skip"), nil, 0o644)
		_ = os.WriteFile(filepath.Join(in, "head"), []byte("refs/heads/main"), 0o644)
		hostScript(t, MachineImportScript, paths, "app")
		return got, bundle
	}
	check := func() {
		t.Helper()
		copyDir := filepath.Join(repos, "app.git")
		got, want := ReadRefs(copyDir), ReadRefs(cp)
		if len(got) != len(want) {
			t.Fatalf("the copy has %v, the control plane %v", got, want)
		}
		for ref, sha := range want {
			if got[ref] != sha {
				t.Fatalf("the copy's %s is %q, the control plane's %s", ref, got[ref], sha)
			}
		}
		mustGit(t, copyDir, "fsck", "-q", "--connectivity-only")
		if refs := mustGit(t, copyDir, "for-each-ref", "refs/up", "refs/have"); refs != "" {
			t.Fatalf("the seed left refs: %s", refs)
		}
	}

	tips, bundle := round()
	if len(tips) != 1 || tips[0] != ReadRefs(up)["refs/heads/main"] {
		t.Fatalf("the seed printed %v", tips)
	}
	if bundle == 0 || bundle > 8<<10 { // (the chat's one commit; the history is 800 KB)
		t.Fatalf("the bundle took %d bytes", bundle)
	}
	check()

	// upstream moves (as its copy's sync brings it): the next seed takes the new commit
	mustGit(t, work, "checkout", "-q", "main")
	commitFile(t, work, "c.bin", 400<<10)
	mustGit(t, work, "push", "-q", up, "main")
	mustGit(t, work, "push", "-q", cp, "main")
	if tips, bundle = round(); len(tips) != 1 || bundle != 0 { // (nothing upstream lacks: no bundle)
		t.Fatalf("after upstream moved: tips %v, bundle %d bytes", tips, bundle)
	}
	check()
}

// The seed in its container, as a machine runs it: a new copy takes the upstream copy's
// history (mounted read-only) and the script names the tip it now has.
func TestMachineSeedInAContainer(t *testing.T) {
	e, p, _, _, _, _ := baseProject(t)
	ctx := context.Background()
	image, _, err := e.EnsureBaseImage(ctx, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	up := e.upstreamPath(p.ID, "app")
	want := ReadRefs(up)["refs/heads/main"]
	if want == "" {
		t.Fatalf("the upstream copy has %v", ReadRefs(up))
	}
	repos := t.TempDir()
	out, err := GitContainerMounts(ctx, image, e.cfg.UID, e.cfg.GID, repos, true, []string{up + ":/up:ro"}, MachineSeedScript, "app")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(out); len(got) != 1 || got[0] != want {
		t.Fatalf("the seed printed %q, want %s", out, want)
	}
	mustGit(t, filepath.Join(repos, "app.git"), "cat-file", "-e", want+"^{commit}")
	mustGit(t, filepath.Join(repos, "app.git"), "fsck", "-q", "--connectivity-only")
}
