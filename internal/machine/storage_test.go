package machine

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// testAgent is an agent on a temporary data directory, with a stand-in docker on PATH that
// answers every command with nothing (its calls are logged; a test may set an answering
// script: fakeDocker): no test reaches a real Docker.
func testAgent(t *testing.T) (*Agent, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	_ = os.MkdirAll(bin, 0o755)
	log := filepath.Join(dir, "docker.log")
	handler := filepath.Join(dir, "answer")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\nif [ -x " + handler + " ]; then exec " + handler + " \"$@\"; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	images, _ := filepath.Abs("../../images")
	a := &Agent{DataDir: filepath.Join(dir, "data"), RunDir: filepath.Join(dir, "run"), id: "mc_1", instance: "0123456789abcdef",
		chats: map[string]*chat{}, queues: map[string][]core.MachineCommand{}, starting: map[string]int{}, seen: map[string]time.Time{},
		touched: map[string]time.Time{}, gcAt: map[string]time.Time{},
		images: &core.ImageBuilder{ImagesDir: images}, reg: &regProxy{host: "127.0.0.1:1", pulled: map[string]string{}}}
	return a, log
}

// fakeDocker makes the stand-in docker answer with a shell script's body (its arguments in
// "$@"; $STATE is a directory for what it remembers).
func fakeDocker(t *testing.T, log, body string) {
	t.Helper()
	dir := filepath.Dir(log)
	state := filepath.Join(dir, "state")
	_ = os.MkdirAll(state, 0o755)
	script := "#!/bin/sh\nSTATE=" + state + "\n" + body + "\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "answer"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func put(t *testing.T, path string, size int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil { // (sparse: the cache limit counts file sizes)
		t.Fatal(err)
	}
}

// putData writes real bytes (sizes are counted in blocks, as du does).
func putData(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

func gone(path string) bool { _, err := os.Lstat(path); return errors.Is(err, os.ErrNotExist) }

// gc removes the chats and projects not kept, a project's image build files with it, and
// empties a kept project's package cache past the limit (keeping the directory: running
// chats have it mounted).
func TestGCRemovesBuildFilesAndCapsCaches(t *testing.T) {
	a, _ := testAgent(t)
	d := a.DataDir
	put(t, filepath.Join(d, "threads", "t_keep", "work", "a"), 10)
	put(t, filepath.Join(d, "threads", "t_gone", "work", "a"), 10)
	put(t, filepath.Join(d, "projects", "pj_keep", "repos", "r.git", "HEAD"), 10)
	put(t, filepath.Join(d, "projects", "pj_keep", "cache", "go", "mod", "huge"), 21<<30)
	put(t, filepath.Join(d, "projects", "pj_small", "cache", "npm", "x"), 1<<20)
	put(t, filepath.Join(d, "projects", "pj_gone", "repos", "r.git", "HEAD"), 10)
	put(t, filepath.Join(d, "build", "pj_gone", "bootstrap.sh"), 10)
	put(t, filepath.Join(d, "build", "pj_keep", "bootstrap.sh"), 10)
	put(t, filepath.Join(d, "build", "pj_orphan", "Dockerfile"), 10) // (built, never copied here)
	removed, freed := a.gc([]string{"t_keep"}, []string{"pj_keep", "pj_small"}, time.Now())
	if freed < 21<<30 {
		t.Errorf("freed %d: the cache's size counts", freed)
	}
	for _, p := range []string{"threads/t_gone", "projects/pj_gone", "build/pj_gone", "build/pj_orphan", "projects/pj_keep/cache/go"} {
		if !gone(filepath.Join(d, p)) {
			t.Errorf("%s should be gone", p)
		}
	}
	for _, p := range []string{"threads/t_keep/work/a", "projects/pj_keep/repos/r.git/HEAD", "projects/pj_keep/cache", "build/pj_keep/bootstrap.sh", "projects/pj_small/cache/npm/x"} {
		if gone(filepath.Join(d, p)) {
			t.Errorf("%s should stay", p)
		}
	}
	all := strings.Join(removed, "\n")
	for _, want := range []string{"chat t_gone", "project pj_gone", "build files of project pj_gone", "build files of project pj_orphan", "pj_keep's package cache"} {
		if !strings.Contains(all, want) {
			t.Errorf("gc's report lacks %q:\n%s", want, all)
		}
	}

	// a project with a start under way keeps everything, though the list doesn't name it
	put(t, filepath.Join(d, "build", "pj_starting", "bootstrap.sh"), 10)
	a.starting["pj_starting"] = 1
	a.gc([]string{}, []string{}, time.Now())
	if gone(filepath.Join(d, "build", "pj_starting")) {
		t.Error("a starting project's build files must stay")
	}
}

func cleanCmd(t *testing.T, a *Agent, kind, id string, extra map[string]any) (*core.CleanResult, error) {
	t.Helper()
	p := map[string]any{"kind": kind, "id": id}
	for k, v := range extra {
		p[k] = v
	}
	b, _ := json.Marshal(p)
	return a.clean(t.Context(), b, time.Now())
}

// The machine checks every clean-up again: never a running or starting chat's or project's
// files, never a tidy without the control plane's lists, never an image it can't find as its
// own; and a refusal is marked as one.
func TestCleanGuardsOnTheMachine(t *testing.T) {
	a, log := testAgent(t)
	d := a.DataDir
	putData(t, filepath.Join(d, "threads", "t_run", "work", ".scratch", "motion", ".cache", "m.wav"), 1<<20)
	putData(t, filepath.Join(d, "threads", "t_idle", "work", ".scratch", "motion", "v", ".cache", "clip-1", "1.jpg"), 1<<20)
	putData(t, filepath.Join(d, "threads", "t_idle", "work", ".scratch", "motion", "v", "video.js"), 100)
	putData(t, filepath.Join(d, "projects", "pj_busy", "repos", "r.git", "HEAD"), 10)
	putData(t, filepath.Join(d, "projects", "pj_free", "repos", "r.git", "HEAD"), 1<<20)
	putData(t, filepath.Join(d, "build", "pj_free", "bootstrap.sh"), 10)
	putData(t, filepath.Join(d, "projects", "pj_free", "cache", "npm", "x"), 1<<20)
	a.chats["t_run"] = &chat{saved: savedChat{ThreadID: "t_run", ProjectID: "pj_busy"}}

	refused := func(err error) bool { return err != nil && strings.HasPrefix(err.Error(), core.CleanRefusedPrefix) }
	if _, err := cleanCmd(t, a, "chat_cache", "t_run", nil); !refused(err) {
		t.Errorf("a running chat's caches: %v", err)
	}
	if _, err := cleanCmd(t, a, "project", "pj_busy", nil); !refused(err) {
		t.Errorf("a project with a running chat: %v", err)
	}
	a.starting["pj_free"] = 1
	if _, err := cleanCmd(t, a, "project", "pj_free", nil); !refused(err) {
		t.Errorf("a project with a start under way: %v", err)
	}
	delete(a.starting, "pj_free")
	if _, err := cleanCmd(t, a, "tidy", "", nil); err == nil || refused(err) {
		t.Errorf("a tidy without keep lists must fail: %v", err)
	}
	if _, err := cleanCmd(t, a, "image", "sha256:"+strings.Repeat("a", 64), nil); !refused(err) {
		t.Errorf("an image not found as its own: %v", err)
	}
	if _, err := cleanCmd(t, a, "image", "../x", nil); err == nil {
		t.Error("a bad image id must fail")
	}
	if _, err := cleanCmd(t, a, "chat_cache", "../../etc", nil); err == nil || refused(err) {
		t.Errorf("a bad chat id: %v", err)
	}
	if _, err := cleanCmd(t, a, "everything", "", nil); err == nil {
		t.Error("an unknown kind must fail")
	}
	for _, p := range []string{"threads/t_run/work/.scratch/motion/.cache/m.wav", "projects/pj_busy/repos/r.git/HEAD", "projects/pj_free/repos/r.git/HEAD"} {
		if gone(filepath.Join(d, p)) {
			t.Errorf("a refused clean-up removed %s", p)
		}
	}

	res, err := cleanCmd(t, a, "chat_cache", "t_idle", nil)
	if err != nil || res.Freed < 1<<20 {
		t.Fatalf("idle chat's caches: %+v %v", res, err)
	}
	if !gone(filepath.Join(d, "threads", "t_idle", "work", ".scratch", "motion", "v", ".cache")) || gone(filepath.Join(d, "threads", "t_idle", "work", ".scratch", "motion", "v", "video.js")) {
		t.Error("only the cache goes, the composition stays")
	}
	if res, err = cleanCmd(t, a, "project_cache", "pj_free", nil); err != nil || res.Freed < 1<<20 || gone(filepath.Join(d, "projects", "pj_free", "cache")) {
		t.Errorf("project cache: %+v %v", res, err)
	}
	a.reg.pulled["sb/p-pj_free"] = "sha256:" + strings.Repeat("c", 64)
	if res, err = cleanCmd(t, a, "project", "pj_free", nil); err != nil || res.Freed < 1<<20 {
		t.Fatalf("project: %+v %v", res, err)
	}
	if !gone(filepath.Join(d, "projects", "pj_free")) || !gone(filepath.Join(d, "build", "pj_free")) {
		t.Error("the project's copy and build files go")
	}
	if a.reg.pulled["sb/p-pj_free"] != "" {
		t.Error("its pull is forgotten")
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "images --filter reference=switchboard/p-pj_free:*") {
		t.Errorf("its images built here are pruned too:\n%s", b)
	}
	if strings.Contains(string(b), "rmi -f") || strings.Contains(string(b), "rm -f") && strings.Contains(string(b), "pj_free") {
		t.Errorf("nothing is ever forced:\n%s", b)
	}

	// a tidy with the lists runs gc and says what it removed
	res, err = cleanCmd(t, a, "tidy", "", map[string]any{"threads": []string{"t_run"}, "projects": []string{"pj_busy"}})
	if err != nil || !strings.Contains(res.Done, "chat t_idle") {
		t.Errorf("tidy: %+v %v", res, err)
	}
}

// The storage command has its own queue, the newest kept; clean-ups queue with gc.
func TestStorageQueues(t *testing.T) {
	a := &Agent{queues: map[string][]core.MachineCommand{"storage": {{ID: "s0", Type: "storage"}}, "gc": {{ID: "g0", Type: "gc"}}}, seen: map[string]time.Time{}}
	for _, id := range []string{"s1", "s2"} {
		a.enqueue(t.Context(), core.MachineCommand{ID: id, Type: "storage", Payload: []byte("{}")})
	}
	a.enqueue(t.Context(), core.MachineCommand{ID: "c1", Type: "clean", Payload: []byte(`{"kind":"tidy"}`)})
	if q := a.queues["storage"]; len(q) != 1 || q[0].ID != "s2" {
		t.Errorf("storage queue: %+v", q)
	}
	if q := a.queues["gc"]; len(q) != 2 || q[1].ID != "c1" {
		t.Errorf("gc queue: %+v", q)
	}
}

// A gc's keep list is as old as the gc: one that waited behind a long clean-up must not take
// a chat (and its project) that arrived, ran and stopped meanwhile. Only the newest waiting gc
// runs; a waiting clean-up stays.
func TestGCLeavesWhatCameAfterIt(t *testing.T) {
	a, _ := testAgent(t)
	d := a.DataDir
	a.queues["gc"] = []core.MachineCommand{} // (a clean-up running: what comes waits)
	a.enqueue(t.Context(), core.MachineCommand{ID: "g_old", Type: "gc", Payload: []byte(`{"threads":[],"projects":[]}`)})
	a.enqueue(t.Context(), core.MachineCommand{ID: "c_1", Type: "clean", Payload: []byte(`{"kind":"build_cache"}`)})
	arrived := a.arrived("g_old")
	for !time.Now().After(arrived) { // (what comes next arrives strictly after it)
		time.Sleep(time.Millisecond)
	}

	// meanwhile a chat of a new project is placed here, runs, writes, and stops
	a.queues["chat:t_new"] = []core.MachineCommand{} // (its worker busy: the command only queues)
	a.enqueue(t.Context(), core.MachineCommand{ID: "s_1", Type: "start", Payload: []byte(`{"thread_id":"t_new","project_id":"pj_new"}`)})
	delete(a.queues, "chat:t_new")
	put(t, filepath.Join(d, "threads", "t_new", "work", "unsaved.go"), 10)
	put(t, filepath.Join(d, "projects", "pj_new", "repos", "r.git", "HEAD"), 10)
	put(t, filepath.Join(d, "threads", "t_stale", "work", "a"), 10) // (known before: the list may drop it)
	a.mu.Lock()
	a.touched["t_stale"] = arrived.Add(-time.Hour)
	a.mu.Unlock()

	// the old gc runs at last, with its list from before the chat
	a.gc([]string{}, []string{}, arrived)
	if gone(filepath.Join(d, "threads", "t_new", "work", "unsaved.go")) || gone(filepath.Join(d, "projects", "pj_new")) {
		t.Fatal("a gc removed a chat that came after its keep list")
	}
	if !gone(filepath.Join(d, "threads", "t_stale")) {
		t.Error("what the list dropped, untouched since, goes")
	}
	// a gc that arrived after it, without it on the list, does take it
	a.gc([]string{}, []string{}, time.Now().Add(2*time.Minute))
	if !gone(filepath.Join(d, "threads", "t_new")) {
		t.Error("a newer gc's list decides")
	}

	// only the newest waiting gc stays, behind the clean-up that came before it
	a.enqueue(t.Context(), core.MachineCommand{ID: "g_new", Type: "gc", Payload: []byte(`{"threads":[],"projects":[]}`)})
	var ids []string
	for _, c := range a.queues["gc"] {
		ids = append(ids, c.ID)
	}
	if strings.Join(ids, ",") != "c_1,g_new" {
		t.Errorf("gc queue: %v", ids)
	}
	if _, ok := a.gcAt["g_old"]; ok {
		t.Error("the dropped gc's arrival is forgotten")
	}
}

// Removing one image: found by inspect (no full scan), removed by its names, never forced,
// its pull forgotten; the result names the image removed (the control plane counts its size).
func TestCleanImageRemovesOne(t *testing.T) {
	a, log := testAgent(t)
	id := "sha256:" + strings.Repeat("b", 64)
	dg := "sha256:" + strings.Repeat("d", 64)
	fakeDocker(t, log, `last=$(eval echo \${$#})
case "$1 $2" in
"image inspect")
	[ -f "$STATE/removed" ] && { echo "Error: No such image: $last" >&2; exit 1; }
	if [ "$4" = "{{.Id}}" ]; then echo "$last"; exit 0; fi
	printf '%s\t%s\t%s\t%s\t%s\t%s\n' "`+id+`" '["127.0.0.1:1/sb/p-pj_x:0123456789ab"]' '["127.0.0.1:1/sb/p-pj_x@`+dg+`"]' \
		'{"switchboard":"1","switchboard.host":"local@cp","switchboard.project":"pj_x"}' 2026-12-08T10:00:00Z 5000000000;;
"ps -a") ;;
"rmi "*) touch "$STATE/removed";;
"system df") echo "a full scan isn't needed" >&2; exit 1;;
esac`)
	a.reg.pulled["sb/p-pj_x"] = dg
	res, err := cleanCmd(t, a, "image", id, nil)
	if err != nil {
		t.Fatalf("clean: %v", err)
	}
	if len(res.RemovedImages) != 1 || res.RemovedImages[0] != id || !strings.Contains(res.Done, "removed the image") {
		t.Errorf("result: %+v", res)
	}
	b, _ := os.ReadFile(log)
	calls := string(b)
	if !strings.Contains(calls, "rmi 127.0.0.1:1/sb/p-pj_x:0123456789ab") || strings.Contains(calls, "rmi -f") || strings.Contains(calls, "system df") {
		t.Errorf("docker calls:\n%s", calls)
	}
	if !strings.Contains(calls, "ps -a -q --filter ancestor="+id) {
		t.Errorf("its containers are looked for:\n%s", calls)
	}
	if a.reg.pulled["sb/p-pj_x"] != "" {
		t.Error("its pull is forgotten")
	}

	// a container (stopped too) using it: refused, nothing removed
	_ = os.Remove(filepath.Join(filepath.Dir(log), "state", "removed"))
	fakeDocker(t, log, `case "$1 $2" in
"image inspect") printf '%s\t%s\t%s\t%s\t%s\t%s\n' "`+id+`" '["127.0.0.1:1/sb/p-pj_x:0123456789ab"]' '[]' '{"switchboard":"1","switchboard.project":"pj_x"}' 2026-12-08T10:00:00Z 5;;
"ps -a") echo 0123abcd;;
"rmi "*) echo removed >&2; exit 1;;
esac`)
	if _, err := cleanCmd(t, a, "image", id, nil); err == nil || !strings.Contains(err.Error(), "container uses it") {
		t.Errorf("in use: %v", err)
	}
}

// Removing a project: its images first (built here, and pulled through this agent's proxy:
// by digest and tag, never another proxy's or another project's), then its files; the
// result names the images that went.
func TestCleanProjectRemovesItsImages(t *testing.T) {
	a, log := testAgent(t)
	d := a.DataDir
	put(t, filepath.Join(d, "projects", "pj_free", "repos", "r.git", "HEAD"), 10)
	own, other, foreign := "sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("f", 64), "sha256:"+strings.Repeat("e", 64)
	fakeDocker(t, log, `last=$(eval echo \${$#})
case "$*" in
"images -a --no-trunc --format {{.ID}}|{{.Repository}}")
	echo "`+own+`|127.0.0.1:1/sb/p-pj_free"
	echo "`+foreign+`|127.0.0.1:9/sb/p-pj_free"
	echo "`+other+`|127.0.0.1:1/sb/p-pj_other";;
"images -a --digests --format "*)
	echo "127.0.0.1:1/sb/p-pj_free|0123456789ab|`+own+`"
	echo "127.0.0.1:9/sb/p-pj_free|0123456789ab|`+foreign+`"
	echo "127.0.0.1:1/sb/p-pj_other|0123456789ab|`+other+`";;
"rmi 127.0.0.1:1/sb/p-pj_free"*) touch "$STATE/own";;
"image inspect "*)
	[ "$last" = "`+own+`" ] && [ -f "$STATE/own" ] && { echo "No such image" >&2; exit 1; }
	echo "$last";;
esac`)
	a.reg.pulled["sb/p-pj_free"] = own
	res, err := cleanCmd(t, a, "project", "pj_free", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.RemovedImages) != 1 || res.RemovedImages[0] != own {
		t.Errorf("removed images: %+v", res)
	}
	if !gone(filepath.Join(d, "projects", "pj_free")) {
		t.Error("its files go")
	}
	b, _ := os.ReadFile(log)
	calls := string(b)
	for _, want := range []string{"rmi 127.0.0.1:1/sb/p-pj_free@" + own, "rmi 127.0.0.1:1/sb/p-pj_free:0123456789ab"} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing %q:\n%s", want, calls)
		}
	}
	for _, not := range []string{"rmi 127.0.0.1:9", "pj_other", "rmi -f"} {
		if strings.Contains(calls, not) {
			t.Errorf("must not: %q:\n%s", not, calls)
		}
	}
	if i, j := strings.Index(calls, "rmi 127.0.0.1:1/sb/p-pj_free"), strings.Index(calls, "images -a --no-trunc"); i < 0 || j > i {
		t.Errorf("images are listed, then removed:\n%s", calls)
	}
}

// Earlier base images go only when they're this agent's (built here with its label, pulled
// through its proxy, or from before bases were labelled): never another Switchboard's on the
// same Docker, which may still start chats from it, and never the current one.
func TestPruneOldBasesKeepsOthers(t *testing.T) {
	a, log := testAgent(t)
	cur := a.images.BaseTag()
	id := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	host := a.hostLabel()
	fakeDocker(t, log, `last=$(eval echo \${$#})
case "$1 $2" in
"images --no-trunc") echo `+id("1")+`; echo `+id("2")+`; echo `+id("3")+`; echo `+id("4")+`; echo `+id("5")+`;;
"image inspect")
	case "$last" in
	`+id("1")+`) printf '%s\t%s\t[]\t%s\t2026-12-01T00:00:00Z\t5\n' "$last" '["switchboard/base:111111111111"]' '{"switchboard":"1","switchboard.host":"`+host+`"}';;
	`+id("2")+`) printf '%s\t%s\t[]\t%s\t2026-12-01T00:00:00Z\t5\n' "$last" '["switchboard/base:222222222222"]' '{"switchboard":"1","switchboard.host":"local@other"}';;
	`+id("3")+`) printf '%s\t%s\t[]\t%s\t2026-12-01T00:00:00Z\t5\n' "$last" '["switchboard/base:333333333333"]' '{"switchboard":"1"}';;
	`+id("4")+`) printf '%s\t%s\t[]\t%s\t2026-12-01T00:00:00Z\t5\n' "$last" '["`+cur+`"]' '{"switchboard":"1","switchboard.host":"`+host+`"}';;
	`+id("5")+`) printf '%s\t%s\t[]\t%s\t2026-12-01T00:00:00Z\t5\n' "$last" '["127.0.0.1:1/sb/base:555555555555","switchboard/base:555555555555"]' '{"switchboard":"1","switchboard.host":"local@cp"}';;
	*) exit 1;;
	esac;;
"ps -a") ;;
esac`)
	core.PruneOldBases(a.storageOpts())
	b, _ := os.ReadFile(log)
	calls := string(b)
	for _, want := range []string{"rmi switchboard/base:111111111111", "rmi switchboard/base:333333333333", "rmi switchboard/base:555555555555", "rmi 127.0.0.1:1/sb/base:555555555555"} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing %q:\n%s", want, calls)
		}
	}
	for _, not := range []string{"rmi switchboard/base:222222222222", "rmi " + cur} {
		if strings.Contains(calls, not) {
			t.Errorf("must not %q:\n%s", not, calls)
		}
	}
}
