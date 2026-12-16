package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A chat container whose image's tmp isn't writable gets a scratch it can write:
// ensureScratch (scratch.ts) falls back to <work>/.scratch/tmp and points TMPDIR there.

func runEnsureScratch(t *testing.T, work, tmpdir string) string {
	t.Helper()
	env := append(os.Environ(), "TMPDIR="+tmpdir)
	script := `
import { ensureScratch } from "` + filepath.Join(cwd(), "scratch.ts") + `";
const env = { TMPDIR: process.env.TMPDIR };
ensureScratch(process.argv[1], env);
console.log(env.TMPDIR ?? "");
`
	cmd := exec.Command("node", "--input-type=module", "-e", script, work)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func cwd() string {
	d, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return d
}

func TestEnsureScratchWritableTmp(t *testing.T) {
	work := t.TempDir()
	tmp := t.TempDir()
	if got := runEnsureScratch(t, work, tmp); got != tmp {
		t.Errorf("a writable TMPDIR was replaced with %q", got)
	}
	if fi, err := os.Stat(filepath.Join(work, ".scratch")); err != nil || !fi.IsDir() {
		t.Errorf(".scratch wasn't made: %v", err)
	}
}

// An empty TMPDIR is as good as unset: the children get a tmp that works, never "".
func TestEnsureScratchEmptyTmpdir(t *testing.T) {
	work := t.TempDir()
	got := runEnsureScratch(t, work, "")
	if got == "" {
		t.Fatal("an empty TMPDIR was left for the children")
	}
	if err := os.WriteFile(filepath.Join(got, "probe"), []byte("x"), 0o644); err != nil {
		t.Fatalf("the chosen tmp (%q) isn't writable: %v", got, err)
	}
}

// The image ships /tmp/opencode root-owned: a tmp that is writable itself is still no good
// when OpenCode's folder inside it isn't (the 2026-12-16 incident), so the probe looks there.
func TestEnsureScratchReadOnlyOpencode(t *testing.T) {
	work := t.TempDir()
	tmp := t.TempDir()
	// (a regular file where opencode/ would be: not writable for any user, root included —
	// the way the existing unwritable-tmp test blocks a directory)
	if err := os.WriteFile(filepath.Join(tmp, "opencode"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runEnsureScratch(t, work, tmp)
	want := filepath.Join(work, ".scratch", "tmp")
	if got != want {
		t.Fatalf("TMPDIR = %q, want %q", got, want)
	}
	// and the fallback's opencode folder is there and writable for the agent
	oc := filepath.Join(got, "opencode")
	if err := os.WriteFile(filepath.Join(oc, "probe"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureScratchUnwritableTmp(t *testing.T) {
	work := t.TempDir()
	// a path under a regular file: not a directory to write in, for any user
	blocker := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runEnsureScratch(t, work, filepath.Join(blocker, "sub"))
	want := filepath.Join(work, ".scratch", "tmp")
	if got != want {
		t.Fatalf("TMPDIR = %q, want %q", got, want)
	}
	// and it really is writable by the test process
	if err := os.WriteFile(filepath.Join(got, "probe"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}
