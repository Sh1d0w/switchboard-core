package machine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// A machine syncs a project's repositories at the same time (at most syncers at once): every
// upstream copy arrives; a repository that fails is named and doesn't stop the others.
func TestSyncProjectSyncsRepositoriesTogether(t *testing.T) {
	const pid = "p0123456789"
	data := t.TempDir()
	src := t.TempDir()
	repos := []string{"r1", "r2", "r3", "r4", "r5", "r6"}
	bundles := map[string]string{}
	tips := map[string]string{}
	for _, r := range repos {
		dir := filepath.Join(src, r)
		gitT(t, "", "init", "-q", "-b", "main", dir)
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte(r), 0o644); err != nil {
			t.Fatal(err)
		}
		gitT(t, dir, "add", "-A")
		gitT(t, dir, "commit", "-q", "-m", r)
		tips[r] = gitT(t, dir, "rev-parse", "HEAD")
		bundles[r] = filepath.Join(src, r+".bundle")
		gitT(t, dir, "bundle", "create", "-q", bundles[r], "main")
		// the machine's mirror already has the control plane's tips: no import (and no Docker)
		gitT(t, "", "clone", "-q", "--bare", dir, filepath.Join(data, "projects", pid, "repos", r+".git"))
	}
	var inflight, most atomic.Int32
	var servedMu sync.Mutex
	served := map[string]int{} // repository -> upstream bundles sent
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inflight.Add(1)
		defer inflight.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(80 * time.Millisecond) // (long enough for the others to arrive)
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/machine/v1/p/"+pid+"/repos/"), "/")
		repo, kind := parts[0], parts[len(parts)-1]
		if repo == "broken" {
			http.Error(w, "no such repository", http.StatusNotFound)
			return
		}
		refs, _ := json.Marshal(map[string]string{"refs/heads/main": tips[repo]})
		w.Header().Set("X-Sb-Refs", string(refs))
		w.Header().Set("X-Sb-Default", "main")
		if kind == "upstream" {
			b, _ := os.ReadFile(bundles[repo])
			_, _ = w.Write(b)
			servedMu.Lock()
			served[repo]++
			servedMu.Unlock()
		}
	}))
	defer cp.Close()
	a := &Agent{Server: cp.URL, Token: "sbm_x", client: cp.Client(), DataDir: data, images: &core.ImageBuilder{}}
	if err := os.MkdirAll(a.spool(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := a.syncProject(t.Context(), pid, repos, nil); err != nil {
		t.Fatal(err)
	}
	if m := most.Load(); m < 2 || m > syncers {
		t.Errorf("requests at once: %d, want 2 to %d", m, syncers)
	}
	for _, r := range repos {
		up := filepath.Join(data, "projects", pid, "upstream", r+".git")
		if got := gitT(t, up, "rev-parse", "refs/heads/main"); got != tips[r] {
			t.Errorf("%s upstream: %s, want %s", r, got, tips[r])
		}
	}
	servedMu.Lock()
	clear(served)
	servedMu.Unlock()
	err := a.syncProject(t.Context(), pid, []string{"r1", "broken", "r2"}, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "broken: ") {
		t.Errorf("a failing repository: %v", err)
	}
	servedMu.Lock()
	if served["r1"] != 1 || served["r2"] != 1 {
		t.Errorf("the others beside a failing one: %v, want r1 and r2 synced", served)
	}
	servedMu.Unlock()
}

// The control plane not answering (a transport error, not a refusal) stops the other
// repositories at once instead of each waiting out its own timeout; the one that found it
// is named.
func TestSyncProjectStopsWhenTheControlPlaneIsGone(t *testing.T) {
	const pid = "p0123456789"
	data := t.TempDir()
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/repos/gone/") {
			conn, _, err := w.(http.Hijacker).Hijack() // (the connection drops: no answer at all)
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		select { // the others hang, as an unreachable server would
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
	}))
	defer cp.Close()
	a := &Agent{Server: cp.URL, Token: "sbm_x", client: cp.Client(), DataDir: data, images: &core.ImageBuilder{}}
	if err := os.MkdirAll(a.spool(), 0o700); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	err := a.syncProject(t.Context(), pid, []string{"r1", "r2", "gone", "r3", "r4", "r5"}, nil)
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("took %v: the others waited", took)
	}
	if err == nil || !strings.HasPrefix(err.Error(), "gone: ") {
		t.Errorf("error: %v, want the repository that found the control plane gone", err)
	}
}

// A start whose sync brings the repositories over shows it: the workspace step with the
// repositories done of all and the bytes received, then the step without them once the copy
// is over. A sync with nothing (or little) to fetch shows nothing.
func TestSyncProjectShowsTheCopy(t *testing.T) {
	const pid = "p0123456789"
	data := t.TempDir()
	src := t.TempDir()
	repos := []string{"r1", "r2", "r3"}
	bundles, tips := map[string]string{}, map[string]string{}
	for _, r := range repos {
		dir := filepath.Join(src, r)
		gitT(t, "", "init", "-q", "-b", "main", dir)
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte(strings.Repeat(r, 4096)), 0o644); err != nil {
			t.Fatal(err)
		}
		gitT(t, dir, "add", "-A")
		gitT(t, dir, "commit", "-q", "-m", r)
		tips[r] = gitT(t, dir, "rev-parse", "HEAD")
		bundles[r] = filepath.Join(src, r+".bundle")
		gitT(t, dir, "bundle", "create", "-q", bundles[r], "main")
		// the copy already has the control plane's tips: no import (and no Docker); the
		// upstream copies come over
		gitT(t, "", "clone", "-q", "--bare", dir, filepath.Join(data, "projects", pid, "repos", r+".git"))
	}
	var mu sync.Mutex
	var reports []progressReport
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/machine/v1/start-progress" {
			var rep progressReport
			_ = json.NewDecoder(r.Body).Decode(&rep)
			mu.Lock()
			reports = append(reports, rep)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/machine/v1/p/"+pid+"/repos/"), "/")
		repo, kind := parts[0], parts[len(parts)-1]
		refs, _ := json.Marshal(map[string]string{"refs/heads/main": tips[repo]})
		w.Header().Set("X-Sb-Refs", string(refs))
		w.Header().Set("X-Sb-Default", "main")
		if kind == "upstream" && len(r.URL.Query()["have"]) == 0 {
			b, _ := os.ReadFile(bundles[repo])
			_, _ = w.Write(b)
		}
	}))
	defer cp.Close()
	a := &Agent{Server: cp.URL, Token: "sbm_x", client: cp.Client(), DataDir: data, images: &core.ImageBuilder{}}
	if err := os.MkdirAll(a.spool(), 0o700); err != nil {
		t.Fatal(err)
	}
	last := func() (progressReport, int) {
		mu.Lock()
		defer mu.Unlock()
		if len(reports) == 0 {
			return progressReport{}, 0
		}
		return reports[len(reports)-1], len(reports)
	}

	// under the threshold (a few new commits): nothing is shown
	prog := &startProgress{a: a, threadID: "t1"}
	if err := a.syncProject(t.Context(), pid, repos, prog); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond) // (reports go at most one a second)
	if _, n := last(); n != 0 {
		t.Fatalf("a small sync reported %d times", n)
	}

	// a copy (the upstream copies come again, whole): shown, then the step's usual words
	_ = os.RemoveAll(filepath.Join(data, "projects", pid, "upstream"))
	was := copyShown
	copyShown = 1
	defer func() { copyShown = was }()
	prog = &startProgress{a: a, threadID: "t1"}
	if err := a.syncProject(t.Context(), pid, repos, prog); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if r, n := last(); n > 0 && r.Total == 0 {
			break
		}
		if time.Now().After(deadline) {
			r, n := last()
			t.Fatalf("no plain workspace step after the copy: %d reports, the last %+v", n, r)
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	copying := false
	for _, r := range reports {
		if r.ThreadID != "t1" || r.Phase != core.PhaseWorkspace {
			t.Fatalf("report %+v", r)
		}
		if r.Total > 0 {
			copying = true
			if r.Total != len(repos) || r.Done > r.Total || r.Bytes <= 0 {
				t.Fatalf("copying report %+v", r)
			}
		}
	}
	if !copying {
		t.Fatalf("the copy wasn't shown: %+v", reports)
	}
	if r := reports[len(reports)-1]; r.Done != 0 || r.Bytes != 0 {
		t.Fatalf("the last report %+v", r)
	}
}
