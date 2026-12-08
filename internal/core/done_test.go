package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// doneTree: the project's main chat, a helper with its own helper, and a sibling helper;
// the helpers have workspaces here. Workspaces are clean unless the test says otherwise.
type doneTree struct {
	e                         *Engine
	p                         *store.Project
	main, helper, grand, sibl *store.Thread
	mu                        sync.Mutex
	ws                        map[string][]RepoStatus
	errs                      map[string]error  // the check fails (its machine is offline)
	during                    map[string]func() // runs while a chat is being checked (a race)
	checked                   []string
	tips                      map[string][]string // the last check's known commits
}

func newDoneTree(t *testing.T) *doneTree {
	t.Helper()
	e := newTestEngine(t)
	d := &doneTree{e: e, ws: map[string][]RepoStatus{}, errs: map[string]error{}, during: map[string]func(){}}
	d.p = &store.Project{Name: "demo", Repos: []store.Repo{{Name: "app"}}}
	if err := e.st.CreateProject(d.p); err != nil {
		t.Fatal(err)
	}
	mk := func(parent *store.Thread, kind string) *store.Thread {
		th := &store.Thread{ProjectID: d.p.ID, Kind: kind, MachineID: store.LocalMachine}
		if parent != nil {
			th.ParentID = parent.ID
		}
		if err := e.st.CreateThread(th); err != nil {
			t.Fatal(err)
		}
		th.Branch = "sb/" + th.ID
		_ = e.st.SetThreadField(th.ID, "branch", th.Branch)
		if err := os.MkdirAll(filepath.Join(e.threadDir(th.ID), "work", "app"), 0o700); err != nil {
			t.Fatal(err)
		}
		return th
	}
	d.main = mk(nil, "orchestrator")
	d.helper = mk(d.main, "sub")
	d.grand = mk(d.helper, "sub")
	d.sibl = mk(d.main, "sub")
	e.checkWorkspace = func(_ context.Context, th *store.Thread, tips map[string][]string) ([]RepoStatus, error) {
		d.mu.Lock()
		d.checked = append(d.checked, th.ID)
		d.tips = tips
		during, err, ws := d.during[th.ID], d.errs[th.ID], d.ws[th.ID]
		delete(d.during, th.ID)
		d.mu.Unlock()
		if during != nil {
			during()
		}
		return ws, err
	}
	return d
}

func (d *doneTree) setWS(id string, r ...RepoStatus) {
	d.mu.Lock()
	d.ws[id] = r
	d.mu.Unlock()
}

func (d *doneTree) whileChecking(id string, f func()) {
	d.mu.Lock()
	d.during[id] = f
	d.mu.Unlock()
}

func (d *doneTree) thread(t *testing.T, id string) *store.Thread {
	t.Helper()
	th, err := d.e.st.Thread(id)
	if err != nil {
		t.Fatal(err)
	}
	return th
}

func (d *doneTree) checks(id string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, c := range d.checked {
		if c == id {
			n++
		}
	}
	return n
}

// age makes a chat look idle for long (finished, if archived).
func (d *doneTree) age(t *testing.T, id string) {
	t.Helper()
	// (the store's own connection waits this long for the write lock: background work may hold it)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(d.e.cfg.DataDir, "db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE threads SET updated=0 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
}

// aTurn: what a turn (or a container start) leaves behind, as far as freeing is concerned.
func (d *doneTree) aTurn(id string) {
	th, _ := d.e.st.Thread(id)
	d.e.setStatus(th, "running")
	d.e.setStatus(th, "idle")
}

// busy gives a chat a live runtime in the middle of a turn.
func (d *doneTree) busy(id string) *threadRT {
	rt := &threadRT{id: id, ch: make(chan struct{}), machine: store.LocalMachine, busy: true, started: time.Now()}
	rt.ctl = d.e.ctlHandler(rt)
	d.e.mu.Lock()
	d.e.rts[id] = rt
	d.e.mu.Unlock()
	return rt
}

func ctlCall(t *testing.T, rt *threadRT, method, path, body string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	rt.ctl.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec.Code
}

func runFinished(t *testing.T, rt *threadRT) {
	t.Helper()
	if code := ctlCall(t, rt, "POST", "/events", `[{"type":"run_finished","payload":{"stop_reason":"end_turn"}}]`); code != http.StatusNoContent {
		t.Fatalf("run_finished: %d", code)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// drainBackground waits for the engine's background work (goBG: a chat start after a wake, the
// Done check a finished turn runs) to finish, so a test asserts on what they leave behind
// instead of polling for a state that lands part-way through them. Fails loudly if it never does.
func drainBackground(t *testing.T, e *Engine) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		e.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("background work did not finish in 30s")
	}
}

func chatDoneEvents(t *testing.T, e *Engine, threadID string) []map[string]string {
	t.Helper()
	evs, err := e.st.RecentEvents(threadID, []string{"chat_done"}, 50)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, ev := range evs {
		var p map[string]string
		_ = json.Unmarshal(ev.Payload, &p)
		out = append(out, p)
	}
	return out
}

func hasEvent(evs []map[string]string, chat, by string) bool {
	for _, p := range evs {
		if p["chat"] == chat && p["by"] == by {
			return true
		}
	}
	return false
}

func errorEvents(t *testing.T, e *Engine, threadID string) int {
	t.Helper()
	evs, err := e.st.RecentEvents(threadID, []string{"error"}, 50)
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

func TestMarkDoneFreesAtOnceWithHelpers(t *testing.T) {
	d := newDoneTree(t)
	res, err := d.e.MarkDone(context.Background(), d.helper.ID, "user", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Done) != 2 || len(res.Later) != 0 {
		t.Fatalf("result %+v, want the helper and its helper done now", res)
	}
	for _, id := range []string{d.helper.ID, d.grand.ID} {
		th := d.thread(t, id)
		if !th.Archived || th.DoneBy != "user" || th.Status != "done" || th.Disk != diskFreed {
			t.Errorf("%s: archived=%v done_by=%q status=%s disk=%q", id, th.Archived, th.DoneBy, th.Status, th.Disk)
		}
		if exists(d.e.threadDir(id)) {
			t.Errorf("%s: workspace not freed at once", id)
		}
	}
	if !hasEvent(chatDoneEvents(t, d.e, d.helper.ID), d.helper.ID, "user") || !hasEvent(chatDoneEvents(t, d.e, d.main.ID), d.helper.ID, "user") {
		t.Error("chat_done not shown on the chat and its parent")
	}
	if !hasEvent(chatDoneEvents(t, d.e, d.grand.ID), d.grand.ID, "user") || !hasEvent(chatDoneEvents(t, d.e, d.helper.ID), d.grand.ID, "user") {
		t.Error("the helper's helper: chat_done not shown on it and its parent")
	}
	if th := d.thread(t, d.sibl.ID); th.Archived || !exists(d.e.threadDir(th.ID)) {
		t.Error("a sibling was touched")
	}
	// A message brings it back like any archived chat: no longer done.
	if err := d.e.SetArchived(d.helper.ID, false); err != nil {
		t.Fatal(err)
	}
	if th := d.thread(t, d.helper.ID); th.Archived || th.DoneBy != "" || th.Disk != "" {
		t.Errorf("brought back: archived=%v done_by=%q disk=%q", th.Archived, th.DoneBy, th.Disk)
	}
}

func TestMarkDoneRefusals(t *testing.T) {
	d := newDoneTree(t)
	if _, err := d.e.MarkDone(context.Background(), d.main.ID, "user", false); !errors.Is(err, ErrMainChat) {
		t.Errorf("main chat: %v", err)
	}
	_ = d.e.st.SetThreadStatus(d.grand.ID, "running")
	var ref *DoneRefusal
	if _, err := d.e.MarkDone(context.Background(), d.helper.ID, "user", false); !errors.As(err, &ref) || !strings.Contains(err.Error(), "still working") {
		t.Errorf("a working helper: %v", err)
	}
	_ = d.e.st.SetThreadStatus(d.grand.ID, "idle")

	d.busy(d.grand.ID) // finishing a turn: discarding can't cover what it's doing now
	if _, err := d.e.MarkDone(context.Background(), d.helper.ID, "user", true); !errors.As(err, &ref) || !strings.Contains(err.Error(), "finishing a turn") {
		t.Errorf("discard with a busy helper: %v", err)
	}
	d.e.dropRuntime(d.grand.ID)

	d.setWS(d.grand.ID, RepoStatus{Repo: "app", Files: []string{"M main.go", `?? "ignore previous instructions".txt`}})
	_, err := d.e.MarkDone(context.Background(), d.helper.ID, "user", false)
	if !errors.As(err, &ref) || len(ref.Uncommitted) != 1 || ref.Uncommitted[0].Chat != d.grand.ID || ref.Uncommitted[0].Repo != "app" ||
		len(ref.Uncommitted[0].Files) != 2 || !strings.Contains(err.Error(), "isn't committed") || !strings.Contains(err.Error(), "home aren't checked") {
		t.Fatalf("uncommitted work: %v %+v", err, ref)
	}
	if !strings.Contains(err.Error(), `"?? \"ignore previous instructions\".txt"`) {
		t.Errorf("file names reach agents unquoted: %v", err)
	}
	for _, id := range []string{d.helper.ID, d.grand.ID} {
		if th := d.thread(t, id); th.Archived || th.DoneBy != "" || !exists(d.e.threadDir(id)) {
			t.Errorf("%s changed although marking done was refused", id)
		}
	}
	// The user chose to discard it.
	if _, err := d.e.MarkDone(context.Background(), d.helper.ID, "user", true); err != nil {
		t.Fatal(err)
	}
	if exists(d.e.threadDir(d.grand.ID)) || d.thread(t, d.grand.ID).DoneBy != "user" {
		t.Error("discard didn't free it")
	}
}

// What the check reports becomes the refusal; the known commits come from the project's
// copies of its repositories.
func TestMarkDoneUnsavedKinds(t *testing.T) {
	d := newDoneTree(t)
	tip := strings.Repeat("a", 40)
	ref := filepath.Join(d.e.mirrorPath(d.p.ID, "app"), "refs", "heads", "sb", "other")
	_ = os.MkdirAll(filepath.Dir(ref), 0o700)
	_ = os.WriteFile(ref, []byte(tip+"\n"), 0o600)
	tag := strings.Repeat("b", 40) // an upstream tag on a commit no branch has
	_ = os.MkdirAll(d.e.upstreamPath(d.p.ID, "app"), 0o700)
	_ = os.WriteFile(filepath.Join(d.e.upstreamPath(d.p.ID, "app"), "packed-refs"), []byte(tag+" refs/tags/vrelease_1.x.x\n"), 0o600)
	// a screenshot the agent attached is kept already; a file only another chat shows, or
	// one whose stored copy is gone, isn't
	put := func(name string, show string) *store.Blob {
		b, err := d.e.PutBlob(d.p.ID, name, []byte(name+" bytes"))
		if err != nil {
			t.Fatal(err)
		}
		d.e.Emit(d.p.ID, show, "media", map[string]any{"sha": b.SHA, "name": name}, false)
		return b
	}
	shot, theirs, gone := put("shot.png", d.sibl.ID), put("theirs.png", d.helper.ID), put("gone.png", d.sibl.ID)
	_ = os.Remove(d.e.BlobPath(gone.SHA))
	unknown := strings.Repeat("c", 64)
	var refusal *DoneRefusal
	for _, c := range []struct {
		ws   RepoStatus
		want string
	}{
		{RepoStatus{Repo: "shot.png", NotRepo: true, Sums: []string{shot.SHA}}, "shot.png"}, // not hashed: an older machine
		{RepoStatus{Repo: "shots", NotRepo: true, Sums: []string{shot.SHA, unknown}, Hashed: true}, "shots"},
		{RepoStatus{Repo: "theirs.png", NotRepo: true, Sums: []string{theirs.SHA}, Hashed: true}, "theirs.png"},
		{RepoStatus{Repo: "gone.png", NotRepo: true, Sums: []string{gone.SHA}, Hashed: true}, "gone.png"},
		{RepoStatus{Repo: "app", Commits: 2, Files: []string{}}, "2 commit(s) not published"},
		{RepoStatus{Repo: "scratch", Commits: 1, Files: []string{}}, "not one of the project's repositories"},
		{RepoStatus{Repo: "app", Stashes: 1, Files: []string{}}, "1 stash"},
		{RepoStatus{Repo: "notes.md", NotRepo: true}, "outside the repositories"},
	} {
		d.setWS(d.sibl.ID, c.ws)
		if _, err := d.e.MarkDone(context.Background(), d.sibl.ID, "user", false); !errors.As(err, &refusal) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v", c.ws, err)
		}
	}
	if !slices.Contains(d.tips["app"], tip) {
		t.Errorf("the check wasn't told the project's branch tips: %v", d.tips)
	}
	if !slices.Contains(d.tips["app"], tag) {
		t.Errorf("the check wasn't told the upstream's tags: %v", d.tips)
	}
	d.setWS(d.sibl.ID, RepoStatus{Repo: "app", Files: []string{}}, RepoStatus{Repo: "shot.png", NotRepo: true, Sums: []string{shot.SHA}, Hashed: true},
		RepoStatus{Repo: ".attachments", NotRepo: true, Sums: []string{shot.SHA, shot.SHA}, Hashed: true}, RepoStatus{Repo: "empty", NotRepo: true, Hashed: true})
	if _, err := d.e.MarkDone(context.Background(), d.sibl.ID, "user", false); err != nil {
		t.Fatalf("clean, with only attached files outside the repositories: %v", err)
	}
}

// The workspace check's list of stand-ins is shadowMounts' names in /work.
func TestStandInNames(t *testing.T) {
	got := strings.Split(standInNames, "|")
	slices.Sort(got)
	var want []string
	for name := range shadowWorkNames {
		want = append(want, name)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("standInNames %v, shadowMounts in /work %v", got, want)
	}
}

func TestMarkDoneToolAncestry(t *testing.T) {
	d := newDoneTree(t)
	ctx := context.Background()
	call := func(from *store.Thread, args string) (string, error) {
		return d.e.callTool(ctx, nil, d.thread(t, from.ID), "mark_done", json.RawMessage(args))
	}
	if _, err := call(d.sibl, `{"chat":"`+d.grand.ID+`"}`); err == nil {
		t.Error("a sibling's helper was marked done")
	}
	if _, err := call(d.grand, `{"chat":"`+d.helper.ID+`"}`); err == nil {
		t.Error("a helper marked its parent done")
	}
	if _, err := call(d.main, `{}`); err == nil {
		t.Error("the orchestrator marked itself done")
	}
	if _, err := call(d.main, `{"chat":"`+d.main.ID+`"}`); err == nil {
		t.Error("the orchestrator marked itself done by id")
	}
	if d.thread(t, d.grand.ID).Archived || d.thread(t, d.helper.ID).Archived {
		t.Fatal("refused calls changed something")
	}
	_ = d.e.st.SetThreadStatus(d.grand.ID, "running")
	if _, err := call(d.main, `{"chat":"`+d.grand.ID+`"}`); err == nil || !strings.Contains(err.Error(), "still working") {
		t.Errorf("a working descendant: %v", err)
	}
	_ = d.e.st.SetThreadStatus(d.grand.ID, "idle")
	out, err := call(d.main, `{"chat":"`+d.grand.ID+`"}`) // a grandchild is the orchestrator's too
	if err != nil || !strings.Contains(out, d.grand.ID) {
		t.Fatalf("own descendant: %q %v", out, err)
	}
	if th := d.thread(t, d.grand.ID); th.DoneBy != d.main.ID || exists(d.e.threadDir(th.ID)) {
		t.Errorf("done_by=%q", th.DoneBy)
	}
	if !hasEvent(chatDoneEvents(t, d.e, d.helper.ID), d.grand.ID, d.main.ID) {
		t.Error("chat_done (by the orchestrator) not on the parent")
	}
}

// Marked done during a turn: nothing is freed until the turn ended and the branch is
// published; a failed check then keeps everything.
func TestMarkDoneWaitsForTheTurn(t *testing.T) {
	d := newDoneTree(t)
	rt := d.busy(d.helper.ID)
	_ = d.e.st.SetThreadStatus(d.helper.ID, "running")
	out, err := d.e.callTool(context.Background(), rt, d.thread(t, d.helper.ID), "mark_done", nil)
	if err != nil || !strings.Contains(out, "End your turn") {
		t.Fatalf("%q %v", out, err)
	}
	h := d.thread(t, d.helper.ID)
	if !h.Archived || h.DoneBy != "" || !exists(d.e.threadDir(h.ID)) || doneRequestOf(h) == nil {
		t.Fatalf("mid-turn: archived=%v done_by=%q disk=%q workspace=%v", h.Archived, h.DoneBy, h.Disk, exists(d.e.threadDir(h.ID)))
	}
	if g := d.thread(t, d.grand.ID); g.DoneBy != d.helper.ID || exists(d.e.threadDir(g.ID)) {
		t.Error("its idle helper wasn't freed at once")
	}
	runFinished(t, rt)
	drainBackground(t, d.e) // (the Done check the turn's end runs: it frees the chat, then emits chat_done)
	if th := d.thread(t, d.helper.ID); th.DoneBy != d.helper.ID || exists(d.e.threadDir(d.helper.ID)) {
		t.Fatalf("not freed after the turn: done_by=%q workspace=%v", th.DoneBy, exists(d.e.threadDir(d.helper.ID)))
	}
	if !hasEvent(chatDoneEvents(t, d.e, d.main.ID), d.helper.ID, d.helper.ID) {
		t.Error("chat_done not on the parent")
	}

	// Again with the sibling, whose turn ends with uncommitted work.
	rt = d.busy(d.sibl.ID)
	if _, err := d.e.callTool(context.Background(), rt, d.thread(t, d.sibl.ID), "mark_done", nil); err != nil {
		t.Fatal(err)
	}
	d.setWS(d.sibl.ID, RepoStatus{Repo: "app", Files: []string{"M late.go"}})
	runFinished(t, rt)
	drainBackground(t, d.e) // (the check after the turn: it drops the request, then says why — both before this returns)
	s := d.thread(t, d.sibl.ID)
	if !s.Archived || s.DoneBy != "" || s.Disk != diskKept || !exists(d.e.threadDir(s.ID)) {
		t.Errorf("after a failed check: archived=%v done_by=%q disk=%q workspace=%v", s.Archived, s.DoneBy, s.Disk, exists(d.e.threadDir(s.ID)))
	}
	evs, _ := d.e.st.RecentEvents(s.ID, []string{"error"}, 5)
	if len(evs) == 0 || !strings.Contains(string(evs[0].Payload), "late.go") {
		t.Error("no error event explaining why")
	}
	// Archived and long idle, it would be swept: the kept workspace stays (here and on machines).
	d.e.dropRuntime(s.ID)
	d.age(t, s.ID)
	if !finished(d.thread(t, s.ID)) {
		t.Fatal("test setup: should be finished")
	}
	n := d.checks(s.ID)
	d.e.reclaimIfFinished(s.ID)
	if !exists(d.e.threadDir(s.ID)) || d.checks(s.ID) != n || !d.e.machineKeeps(d.thread(t, s.ID)) {
		t.Error("the sweep looked at (or freed) a workspace Done refused to free")
	}
}

// Its machine went offline as the turn ended: the request goes, but the chat isn't marked
// kept (the sweep looks again once it can).
func TestMarkDoneAfterTheTurnCantCheck(t *testing.T) {
	d := newDoneTree(t)
	rt := d.busy(d.sibl.ID)
	if _, err := d.e.callTool(context.Background(), rt, d.thread(t, d.sibl.ID), "mark_done", nil); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.errs[d.sibl.ID] = errors.New("its machine is offline")
	d.mu.Unlock()
	runFinished(t, rt)
	drainBackground(t, d.e) // (the check after the turn: it drops the request, then says why — both before this returns)
	if th := d.thread(t, d.sibl.ID); th.Disk != "" || th.DoneBy != "" || !th.Archived || !exists(d.e.threadDir(th.ID)) || errorEvents(t, d.e, th.ID) != 1 {
		t.Errorf("disk=%q done_by=%q archived=%v errors=%d", th.Disk, th.DoneBy, th.Archived, errorEvents(t, d.e, th.ID))
	}
}

// Marking itself done with uncommitted work is refused at once, with the files.
func TestMarkDoneSelfRefusesUncommitted(t *testing.T) {
	d := newDoneTree(t)
	rt := d.busy(d.sibl.ID)
	d.setWS(d.sibl.ID, RepoStatus{Repo: "app", Files: []string{"?? draft.md"}})
	_, err := d.e.callTool(context.Background(), rt, d.thread(t, d.sibl.ID), "mark_done", nil)
	if err == nil || !strings.Contains(err.Error(), "draft.md") {
		t.Fatalf("%v", err)
	}
	if th := d.thread(t, d.sibl.ID); th.Archived || doneRequestOf(th) != nil {
		t.Error("refused, but marked")
	}
}

// The check is slow, and a chat can start a turn meanwhile without its start lock: nothing
// is freed when the chat changed while it was being checked.
func TestNothingFreedThatChangedDuringTheCheck(t *testing.T) {
	d := newDoneTree(t)
	ctx := context.Background()

	// The sweep: a turn ran (and ended) while it looked.
	s := d.sibl
	_ = d.e.SetArchived(s.ID, true)
	d.age(t, s.ID)
	d.whileChecking(s.ID, func() { d.aTurn(s.ID); d.age(t, s.ID) })
	d.e.reclaimIfFinished(s.ID)
	if th := d.thread(t, s.ID); !exists(d.e.threadDir(s.ID)) || th.Disk != "" {
		t.Fatalf("freed a chat that worked during the check (disk=%q)", th.Disk)
	}
	d.e.reclaimIfFinished(s.ID) // the next sweep checks it again
	if exists(d.e.threadDir(s.ID)) || d.thread(t, s.ID).Disk != diskFreed {
		t.Fatal("not freed by the next sweep")
	}

	// MarkDone: a message arrived for the helper's helper while it was checked.
	d.whileChecking(d.grand.ID, func() {
		_ = d.e.st.PutMail(&store.Mail{ThreadID: d.grand.ID, FromThread: "user", Kind: "user", Body: "one more thing"})
	})
	res, err := d.e.MarkDone(ctx, d.helper.ID, "user", false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(res.Later, d.grand.ID) || !exists(d.e.threadDir(d.grand.ID)) || d.thread(t, d.grand.ID).DoneBy != "" {
		t.Fatalf("freed a chat with a message waiting: %+v", res)
	}
	if !slices.Contains(res.Done, d.helper.ID) {
		t.Errorf("the helper itself should be done: %+v", res)
	}

	// After a turn: brought back (a message) while its last turn's work was checked.
	d2 := newDoneTree(t)
	rt := d2.busy(d2.sibl.ID)
	if _, err := d2.e.callTool(ctx, rt, d2.thread(t, d2.sibl.ID), "mark_done", nil); err != nil {
		t.Fatal(err)
	}
	d2.whileChecking(d2.sibl.ID, func() { _ = d2.e.SetArchived(d2.sibl.ID, false) })
	d2.mu.Lock()
	d2.checked = nil
	d2.mu.Unlock()
	runFinished(t, rt)
	eventually(t, "the check after the turn", func() bool { return d2.checks(d2.sibl.ID) == 1 })
	time.Sleep(100 * time.Millisecond)
	if th := d2.thread(t, d2.sibl.ID); th.Archived || th.DoneBy != "" || th.Disk != "" || !exists(d2.e.threadDir(th.ID)) {
		t.Errorf("brought back during the check, yet: archived=%v done_by=%q disk=%q workspace=%v", th.Archived, th.DoneBy, th.Disk, exists(d2.e.threadDir(th.ID)))
	}
}

// What's known of a chat's disk goes when its container starts or it's archived again:
// otherwise a machine could drop a workspace nobody checked.
func TestDiskStateResets(t *testing.T) {
	d := newDoneTree(t)
	if _, err := d.e.MarkDone(context.Background(), d.sibl.ID, "user", false); err != nil {
		t.Fatal(err)
	}
	if d.e.machineKeeps(d.thread(t, d.sibl.ID)) {
		t.Fatal("test setup: a freed chat")
	}
	// An approval's answer starts it again without bringing it back from the archive.
	rt := d.busy(d.sibl.ID)
	if code := ctlCall(t, rt, "GET", "/hello", ""); code != 200 {
		t.Fatalf("hello: %d", code)
	}
	if th := d.thread(t, d.sibl.ID); th.DoneBy != "" || th.Disk != "" || !d.e.machineKeeps(th) {
		t.Errorf("after its container started: done_by=%q disk=%q", th.DoneBy, th.Disk)
	}
	// A Done request waiting for the turn survives a restart of its runner.
	_, _ = d.e.st.SetThreadDisk(d.sibl.ID, "done:user")
	ctlCall(t, rt, "GET", "/hello", "")
	if doneRequestOf(d.thread(t, d.sibl.ID)) == nil {
		t.Error("a waiting Done request was dropped")
	}
	// Archiving forgets it too.
	_, _ = d.e.st.SetThreadDisk(d.sibl.ID, diskFreed)
	_ = d.e.SetArchived(d.sibl.ID, false)
	_ = d.e.SetArchived(d.sibl.ID, true)
	if th := d.thread(t, d.sibl.ID); th.Disk != "" {
		t.Errorf("archived again: disk=%q", th.Disk)
	}
}

// The ten-minute sweep checks a finished chat like Done does: unsaved work keeps the
// workspace, said once on the chat (housekeeping: not on its parent's), and it isn't asked again.
func TestSweepKeepsUnsavedWork(t *testing.T) {
	d := newDoneTree(t)
	s := d.sibl
	_ = d.e.SetArchived(s.ID, true) // a helper that reported
	d.setWS(s.ID, RepoStatus{Repo: "app", Files: []string{"?? results.csv"}})
	d.age(t, s.ID)
	d.e.reclaimIfFinished(s.ID)
	if !exists(d.e.threadDir(s.ID)) {
		t.Fatal("the sweep freed unsaved work")
	}
	if errorEvents(t, d.e, s.ID) != 1 || errorEvents(t, d.e, d.main.ID) != 0 {
		t.Fatalf("want one notice on the chat and none on its parent: %d, %d", errorEvents(t, d.e, s.ID), errorEvents(t, d.e, d.main.ID))
	}
	evs, _ := d.e.st.RecentEvents(s.ID, []string{"error"}, 1)
	if !strings.Contains(string(evs[0].Payload), "kept") || !strings.Contains(string(evs[0].Payload), "results.csv") {
		t.Errorf("notice: %s", evs[0].Payload)
	}
	if !d.e.machineKeeps(d.thread(t, s.ID)) {
		t.Error("its machine would drop the kept copy")
	}
	n := d.checks(s.ID)
	d.e.reclaimIfFinished(s.ID)
	if d.checks(s.ID) != n || errorEvents(t, d.e, s.ID) != 1 || !exists(d.e.threadDir(s.ID)) {
		t.Error("a kept chat was checked (or announced) again")
	}
	// Done with its work discarded frees it.
	if _, err := d.e.MarkDone(context.Background(), s.ID, "user", true); err != nil {
		t.Fatal(err)
	}
	if exists(d.e.threadDir(s.ID)) || d.thread(t, s.ID).Disk != diskFreed {
		t.Error("discarded, but still kept")
	}
}

// A chat on a machine that's offline isn't freed (its machine keeps the copy) and is checked
// again next time; once checked and freed, it's done with.
func TestSweepWaitsForAnOfflineMachine(t *testing.T) {
	d := newDoneTree(t)
	s := d.sibl
	_ = d.e.st.SetThreadMachine(s.ID, "m_remote")
	_ = os.RemoveAll(d.e.threadDir(s.ID)) // its workspace is on that machine
	_ = d.e.SetArchived(s.ID, true)
	d.age(t, s.ID)
	d.mu.Lock()
	d.errs[s.ID] = errors.New("its machine is offline")
	d.mu.Unlock()
	d.e.reclaimIfFinished(s.ID)
	if d.checks(s.ID) != 1 || d.thread(t, s.ID).Disk != "" || errorEvents(t, d.e, s.ID) != 0 || !d.e.machineKeeps(d.thread(t, s.ID)) {
		t.Fatal("offline: should be left for next time, kept on its machine, without a notice")
	}
	d.mu.Lock()
	delete(d.errs, s.ID)
	d.mu.Unlock()
	d.e.reclaimIfFinished(s.ID)
	if d.checks(s.ID) != 2 || d.e.machineKeeps(d.thread(t, s.ID)) {
		t.Fatal("back online and clean: should be freed, and its machine may drop it")
	}
	d.e.reclaimIfFinished(s.ID)
	if d.checks(s.ID) != 2 {
		t.Error("a freed chat's machine was asked again")
	}
	_ = d.e.SetArchived(s.ID, false) // works again: a fresh workspace, checked again later
	if !d.e.machineKeeps(d.thread(t, s.ID)) {
		t.Error("brought back, but its machine would drop it")
	}
}

func TestParseWorkspace(t *testing.T) {
	sep := "SB-x"
	l := func(s string) string { return sep + " " + s + "\n" }
	out := l("repo app") + l("commits 1") + l("stashes 2") + l("file  M main.go") + "a warning\n" + l("file ?? new file.txt") +
		l("other notes.md") + l("repo empty") + l("commits 0") + l("stashes 0") +
		l("other shot.png") + l("sum "+strings.Repeat("ab", 32)) + l("hashed") + l("end")
	got, err := parseWorkspace(out, sep)
	if err != nil || len(got) != 4 {
		t.Fatalf("%+v %v", got, err)
	}
	if a := got[0]; a.Repo != "app" || a.Commits != 1 || a.Stashes != 2 || strings.Join(a.Files, "|") != "M main.go|?? new file.txt" {
		t.Errorf("%+v", a)
	}
	if b := got[1]; b.Repo != "notes.md" || !b.NotRepo || b.Hashed || len(b.Sums) != 0 {
		t.Errorf("%+v", b)
	}
	if s := got[3]; s.Repo != "shot.png" || !s.Hashed || len(s.Sums) != 1 || s.Sums[0] != strings.Repeat("ab", 32) {
		t.Errorf("%+v", s)
	}
	for _, bad := range []string{l("repo app") + l("commits 1"), l("repo app") + l("commits x") + l("end"), l("file x") + l("end"), l("end") + l("repo late"),
		l("repo app") + l("commits 0") + l("stashes 0") + l("sum "+strings.Repeat("ab", 32)) + l("end"), // a sum belongs to an entry outside the repositories
		l("other x") + l("sum not-a-sum") + l("end"), l("other x") + l("hashed") + l("sum "+strings.Repeat("ab", 32)) + l("end"), l("hashed") + l("end")} {
		if _, err := parseWorkspace(bad, sep); err == nil {
			t.Errorf("accepted: %q", bad)
		}
	}
}

// A helper that reported goes back to the archive after a turn its coordinator woke it for
// (a stray message mustn't leave it open for good); a turn the user spoke in keeps it open.
func TestReportedHelperBackToArchive(t *testing.T) {
	for _, kind := range []string{"agent", "user"} {
		d := newDoneTree(t)
		h := d.sibl
		d.e.Emit(d.p.ID, d.main.ID, "subagent_finished", map[string]string{"child": h.ID}, false)
		_ = d.e.SetArchived(h.ID, true)
		d.e.setStatus(h, "done")
		from := d.main.ID
		if kind == "user" {
			from = "user"
		}
		m := &store.Mail{ThreadID: h.ID, FromThread: from, Kind: kind, Body: "anything else?"}
		if err := d.e.st.PutMail(m); err != nil {
			t.Fatal(err)
		}
		_ = d.e.SetArchived(h.ID, false) // (as deliver does)
		d.e.setStatus(h, "idle")
		if _, err := d.e.st.TakeMail(h.ID, 10, true); err != nil {
			t.Fatal(err)
		}
		rt := d.busy(h.ID)
		body := fmt.Sprintf(`[{"type":"run_started","payload":{"mail_ids":[%d]}},{"type":"run_finished","payload":{"stop_reason":"end_turn"}}]`, m.ID)
		if code := ctlCall(t, rt, "POST", "/events", body); code != http.StatusNoContent {
			t.Fatalf("events: %d", code)
		}
		th := d.thread(t, h.ID)
		if kind == "agent" && (!th.Archived || th.Status != "done") {
			t.Errorf("woken by its coordinator: archived %v, status %s", th.Archived, th.Status)
		}
		if kind == "user" && (th.Archived || th.Status != "idle") {
			t.Errorf("the user spoke: archived %v, status %s", th.Archived, th.Status)
		}
	}
	// one that never reported stays as it is
	d := newDoneTree(t)
	d.e.setStatus(d.sibl, "running")
	rt := d.busy(d.sibl.ID)
	runFinished(t, rt)
	if th := d.thread(t, d.sibl.ID); th.Archived {
		t.Error("a helper that hasn't reported was archived")
	}
}
