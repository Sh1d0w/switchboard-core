package machine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// scriptDocker stands in for docker: a git container's script runs on this host, its mounts
// and its /tmp the directories they stand for; "ps" lists one box when $BOX_MOUNT is set.
const scriptDocker = `#!/bin/bash
case "$1" in
ps) [ -z "$BOX_MOUNT" ] || echo "aaaaaaaaaaaa|running"; exit 0 ;;
container) echo "[{\"Source\":\"$BOX_MOUNT\",\"Destination\":\"/x\"}]"; exit 0 ;;
run) ;;
*) echo sha256:0; exit 0 ;;
esac
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
at=(-e "s#(^|[^A-Za-z0-9_.}/$-])/tmp\b#\1$T#g")
while [ $# -gt 0 ]; do
  if [ "$1" = -v ]; then IFS=: read -r host in _ <<< "$2"; case "$in" in /sb/repos/*) in=/sb/repos host=$(dirname "$host") ;; esac; at+=(-e "s#(^|[^A-Za-z0-9_.}/$-])$in\b#\1$host#g"); shift 2; continue; fi
  if [ "$1" = sh ] && [ "$2" = -c ]; then script=$3; shift 4; break; fi
  shift
done
[ -z "$BEYOND_REPAIR" ] || case "$script" in *sb-damaged*) echo "BAD still broken"; exit 0 ;; esac
cd "$T"; sh -c "$(sed -E "${at[@]}" <<< "$script")" sh "$@"
`

type copyRig struct {
	t                   *testing.T
	a                   *Agent
	pid, src, copy, tip string
	mine                string // sb/t1's commit, on the control plane too
	noUpstream          bool   // the control plane doesn't serve its copy of the remote
}

func newCopyRig(t *testing.T) *copyRig {
	t.Helper()
	bin := t.TempDir()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed")
	}
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(scriptDocker), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	r := &copyRig{t: t, pid: "p0123456789", src: filepath.Join(t.TempDir(), "s")}
	gitT(t, "", "init", "-q", "-b", "main", r.src)
	r.tip = r.commit("one")
	gitT(t, r.src, "checkout", "-q", "-b", "sb/t1")
	r.mine = r.commit("mine")
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if r.noUpstream && strings.HasSuffix(q.URL.Path, "/upstream") {
			http.Error(w, "out of reach", http.StatusBadGateway)
			return
		}
		refs := map[string]string{"refs/heads/main": r.tip}
		if !strings.HasSuffix(q.URL.Path, "/upstream") {
			refs["refs/heads/sb/t1"] = r.mine
		}
		b, _ := json.Marshal(refs)
		w.Header().Set("X-Sb-Refs", string(b))
		w.Header().Set("X-Sb-Default", "main")
		args := []string{"bundle", "create", "-q", "-", "main"}
		if len(refs) == 2 {
			args = append(args, "sb/t1")
		}
		for _, h := range q.URL.Query()["have"] {
			args = append(args, "^"+h)
		}
		c := exec.Command("git", args...)
		c.Dir = r.src
		out, _ := c.Output() // (an empty bundle is an error: nothing to send)
		_, _ = w.Write(out)
	}))
	t.Cleanup(cp.Close)
	r.a = &Agent{Server: cp.URL, Token: "sbm_x", client: cp.Client(), DataDir: t.TempDir(), RunDir: t.TempDir(), images: &core.ImageBuilder{}}
	r.copy = filepath.Join(r.a.paths("", r.pid).Repos, "app.git")
	if err := os.MkdirAll(r.a.spool(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.start(); err != nil {
		t.Fatal(err)
	}
	r.sound()
	return r
}

func (r *copyRig) commit(name string) string {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.src, name), []byte(name), 0o644); err != nil {
		r.t.Fatal(err)
	}
	gitT(r.t, r.src, "add", "-A")
	gitT(r.t, r.src, "commit", "-q", "-m", name)
	return gitT(r.t, r.src, "rev-parse", "HEAD")
}

// start is what a chat's start does with the copies.
func (r *copyRig) start() error {
	if err := r.a.healCopies(r.t.Context(), r.pid, []string{"app"}, false); err != nil {
		return err
	}
	return r.a.syncProject(r.t.Context(), r.pid, []string{"app"}, nil)
}

func (r *copyRig) sound() {
	r.t.Helper()
	gitT(r.t, r.copy, "fsck", "--full", "--no-dangling")
	if got := gitT(r.t, r.copy, "rev-parse", "HEAD", "sb/t1"); got != r.tip+"\n"+r.mine {
		r.t.Errorf("HEAD and sb/t1: %s", got)
	}
}

func (r *copyRig) breakObjects(dir string) {
	r.t.Helper()
	_ = filepath.WalkDir(filepath.Join(dir, "objects"), func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && !strings.HasSuffix(p, ".idx") {
			_ = os.Chmod(p, 0o644)
			if err := os.Truncate(p, 10); err != nil {
				r.t.Fatal(err)
			}
		}
		return nil
	})
}

// A machine's damaged copy is repaired where it is before a chat clones it; what only the copy
// lost, a chat's branch included, comes back from the control plane.
func TestMachineRepairsItsCopies(t *testing.T) {
	r := newCopyRig(t)
	was, _ := os.Stat(r.copy)
	up := filepath.Join(r.a.paths("", r.pid).Upstream, "app.git")
	for name, harm := range map[string]func(){
		"HEAD gone":            func() { _ = os.Remove(filepath.Join(r.copy, "HEAD")) },
		"objects cut short":    func() { r.breakObjects(r.copy) },
		"upstream damaged too": func() { r.breakObjects(r.copy); r.breakObjects(up) },
		"objects a link": func() {
			_ = os.RemoveAll(filepath.Join(r.copy, "objects"))
			_ = os.Symlink("/nonexistent", filepath.Join(r.copy, "objects"))
		},
		"objects gone": func() { _ = os.RemoveAll(filepath.Join(r.copy, "objects")) },
	} {
		harm()
		if err := r.start(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		r.sound()
		if now, _ := os.Stat(r.copy); !os.SameFile(was, now) {
			t.Errorf("%s: the copy was replaced", name)
		}
	}
	// a copy that's gone is made by the sync
	_ = os.RemoveAll(r.copy)
	if err := r.start(); err != nil {
		t.Fatal(err)
	}
	r.sound()
}

// Beyond repair, it's replaced, but not from under a running chat.
func TestMachineReplacesACopyBeyondRepair(t *testing.T) {
	r := newCopyRig(t)
	_ = os.Remove(filepath.Join(r.copy, "HEAD"))
	t.Setenv("BEYOND_REPAIR", "1")
	t.Setenv("BOX_MOUNT", r.copy)
	if err := r.start(); err == nil || !strings.Contains(err.Error(), "running chats") {
		t.Fatalf("mounted: %v", err)
	}
	t.Setenv("BOX_MOUNT", "")
	if err := r.start(); err != nil {
		t.Fatal(err)
	}
	r.sound()
	if old, _ := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(r.copy)), "removed", "app.git.*")); len(old) != 1 {
		t.Errorf("kept: %v", old)
	}
}

func TestMachineResync(t *testing.T) {
	r := newCopyRig(t)
	up := filepath.Join(r.a.paths("", r.pid).Upstream, "app.git")
	r.breakObjects(up) // (only the copy of the remote is damaged)
	if err := r.a.resync(t.Context(), json.RawMessage(`{"project_id":"`+r.pid+`","repo":"app"}`)); err != nil {
		t.Fatal(err)
	}
	gitT(t, up, "fsck", "--full", "--no-dangling")
	if err := r.a.resync(t.Context(), json.RawMessage(`{"project_id":"../x","repo":"app"}`)); err == nil {
		t.Error("a path as a project")
	}
	if err := r.a.resync(t.Context(), json.RawMessage(`{"project_id":"`+r.pid+`","repo":"other"}`)); err != nil {
		t.Errorf("one with no copy here: %v", err)
	}
	// the remote's copy can't be had: said, and the shared one is repaired all the same
	_ = os.Remove(filepath.Join(r.copy, "HEAD"))
	r.noUpstream = true
	if err := r.a.resync(t.Context(), json.RawMessage(`{"project_id":"`+r.pid+`","repo":"app"}`)); err == nil || !strings.Contains(err.Error(), "app's remote") {
		t.Errorf("%v", err)
	}
	r.sound()
	r.noUpstream = false
	r.breakObjects(r.copy)
	if err := r.a.resync(t.Context(), json.RawMessage(`{"project_id":"`+r.pid+`","repo":"app"}`)); err != nil {
		t.Fatal(err)
	}
	r.sound()
}
