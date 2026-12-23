package core

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func postSetupFailed(t *testing.T, e *Engine, rt *threadRT, body string) {
	t.Helper()
	if ps, _ := e.st.Projects(); len(ps) == 1 && len(ps[0].Repos) == 0 {
		ps[0].Repos = []store.Repo{{Name: "shop", URL: "https://host/x"}}
		if err := e.st.UpdateProject(&ps[0]); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", "/setup-failed", strings.NewReader(body)))
	if rec.Code != 204 {
		t.Fatalf("setup-failed: %d %s", rec.Code, rec.Body)
	}
	e.bgWG.Wait()
}

const oneRepoFailed = `{"ok":16,"total":17,"failed":[{"name":"shop","source":"/sb/repos/shop.git","code":128,
"message":"git clone: exit code 128: fatal: https://u:hunter2@host/x is gone","stderr":"fatal: https://u:hunter2@host/x is gone"}]}`

// A chat whose runner couldn't check a repository out ends its start in an error that names
// the repository, its mirror and git's words; its container goes, its messages wait, and
// nothing starts it again by itself.
func TestSetupFailedEndsTheStart(t *testing.T) {
	fake := installFakeDocker(t)
	e := newTestEngine(t)
	th := contextChat(t, e, "chat", "")
	rt, err := e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	runningBox(fake, e, th.ID)
	if err := e.st.PutMail(&store.Mail{ThreadID: th.ID, Kind: "user", Body: "go"}); err != nil {
		t.Fatal(err)
	}
	e.cloneRetried.Store(th.ID, true) // (its second start: the first repairs and starts again)
	postSetupFailed(t, e, rt, oneRepoFailed)

	cur, _ := e.st.Thread(th.ID)
	if cur.Status != "error" {
		t.Errorf("status %s", cur.Status)
	}
	if e.liveRuntime(th.ID) != nil || fake.box(containerName(th.ID)) != nil {
		t.Error("its container is still there")
	}
	evs, _ := e.st.RecentEvents(th.ID, []string{"error"}, 5)
	if len(evs) != 1 {
		t.Fatalf("%d errors", len(evs))
	}
	var p struct {
		Message      string        `json:"message"`
		Repositories []repoFailure `json:"repositories"`
	}
	if err := json.Unmarshal(evs[0].Payload, &p); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1 of 17", "shop", "/sb/repos/shop.git", "exit code 128", "is gone"} {
		if !strings.Contains(p.Message, want) {
			t.Errorf("no %q in %s", want, p.Message)
		}
	}
	if len(p.Repositories) != 1 || p.Repositories[0].Code == nil || *p.Repositories[0].Code != 128 || p.Repositories[0].Stderr == "" {
		t.Errorf("%+v", p.Repositories)
	}
	if strings.Contains(string(evs[0].Payload), "hunter2") {
		t.Error("a password in an address was kept")
	}
	if n, _ := e.st.PendingMail(th.ID); n != 1 {
		t.Errorf("%d messages waiting, want 1", n)
	}
	for range 3 {
		e.sweepStranded()
	}
	e.bgWG.Wait()
	if cur, _ := e.st.Thread(th.ID); cur.Status != "error" || e.liveRuntime(th.ID) != nil {
		t.Errorf("started again by itself: %s", cur.Status)
	}
}

// A start ahead of any message fails quietly, unless a message came meanwhile.
func TestSetupFailedOnAWarmStart(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		fake := installFakeDocker(t)
		e := newTestEngine(t)
		th := contextChat(t, e, "chat", "")
		rt, err := e.runtime(th.ID)
		if err != nil {
			t.Fatal(err)
		}
		runningBox(fake, e, th.ID)
		startSpans.Store(th.ID, startSpan{server: time.Second, warm: true})
		if waiting {
			_ = e.st.PutMail(&store.Mail{ThreadID: th.ID, Kind: "user", Body: "go"})
		}
		e.cloneRetried.Store(th.ID, true)
		postSetupFailed(t, e, rt, oneRepoFailed)
		evs, _ := e.st.RecentEvents(th.ID, []string{"error"}, 5)
		if (len(evs) == 1) != waiting {
			t.Errorf("a message waiting: %v, %d errors", waiting, len(evs))
		}
		if e.liveRuntime(th.ID) != nil {
			t.Error("its container is still there")
		}
	}
}

func TestCleanGitOutput(t *testing.T) {
	if got := cleanGitOutput(" a\x1b[31m\tb\n" + strings.Repeat("x", 3000) + "END "); len(got) > maxSetupStderr+3 || !strings.HasSuffix(got, "END") || strings.ContainsRune(got, '\x1b') {
		t.Errorf("%q", got)
	}
}

func ctlPost(rt *threadRT, path, body string) int {
	rec := httptest.NewRecorder()
	rt.ctl.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)))
	return rec.Code
}
