package core

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// selfHosted is an OpenAI-compatible endpoint whose models call tools, and see images
// (vision) or answer the image check with status visionStatus instead.
type selfHosted struct {
	srv          *httptest.Server
	models       atomic.Value // []string, its GET /models
	calls        atomic.Int32 // chat completions
	visionStatus atomic.Int32 // 0: answers it
	toolsStatus  atomic.Int32 // 0: calls the tool
	onImage      func()       // (called as the image check arrives)
	gate         chan struct{}
}

func newSelfHosted(t *testing.T, models ...string) *selfHosted {
	s := &selfHosted{}
	s.models.Store(models)
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/models") {
			var b strings.Builder
			for i, m := range s.models.Load().([]string) {
				if i > 0 {
					b.WriteString(",")
				}
				b.WriteString(`{"id":"` + m + `"}`)
			}
			_, _ = io.WriteString(w, `{"data":[`+b.String()+`]}`)
			return
		}
		s.calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "image_url") {
			if s.gate != nil {
				<-s.gate
			}
			if s.onImage != nil {
				s.onImage()
			}
			if st := s.visionStatus.Load(); st != 0 {
				http.Error(w, "nope", int(st))
				return
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Red"}}]}`)
			return
		}
		if st := s.toolsStatus.Load(); st != 0 && strings.Contains(string(b), `"tools"`) {
			http.Error(w, "tools need --jinja", int(st))
			return
		}
		if !strings.Contains(string(b), `"tools"`) { // a plain request
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":null,`+
			`"tool_calls":[{"id":"c","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"src/main.go\"}"}}]}}]}`)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// A self-hosted model is untested until its test has run; a vendor's isn't (its listing says).
func TestUntestedOnlySelfHosted(t *testing.T) {
	e := newTestEngine(t)
	sh := newSelfHosted(t)
	local, _ := e.st.CreateProvider("local", KindCompatible, sh.srv.URL+"/v1", "")
	vendor, _ := e.st.CreateProvider("vendor", KindAnthropic, "https://api.anthropic.com/v1", "k")
	_ = e.st.SyncModels(local.ID, []string{"qwen"}, nil)
	_ = e.st.SyncModels(vendor.ID, []string{"opus"}, nil)
	ms, _ := e.Models()
	got := map[string]bool{}
	for _, m := range ms {
		got[m.ID] = m.Untested
	}
	if !got[local.ID+"/qwen"] || got[vendor.ID+"/opus"] {
		t.Fatalf("untested: %v", got)
	}
	m, err := e.TestModel(context.Background(), local.ID+"/qwen")
	if err != nil {
		t.Fatal(err)
	}
	if m.Untested || m.Caps.Vision == nil || !*m.Caps.Vision || m.Caps.Tools == nil || !*m.Caps.Tools {
		t.Errorf("after the test: %+v", m)
	}
}

// A timeout or a busy server in the image check says nothing about images: nothing is saved
// and the model stays untested. A refusal of the image itself (4xx) is a test result.
func TestModelTestVisionErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		saved  bool
	}{{503, false}, {429, false}, {400, true}, {500, true}} { // (500: a plain call works, so the image broke it)
		e := newTestEngine(t)
		sh := newSelfHosted(t)
		sh.visionStatus.Store(int32(c.status))
		pv, _ := e.st.CreateProvider("local", KindCompatible, sh.srv.URL+"/v1", "")
		_ = e.st.SyncModels(pv.ID, []string{"qwen"}, nil)
		_, err := e.TestModel(context.Background(), pv.ID+"/qwen")
		m, _ := e.st.Model(pv.ID + "/qwen")
		if c.saved {
			if err != nil || m.Untested || m.Caps.Vision == nil || *m.Caps.Vision {
				t.Errorf("%d: err %v, model %+v", c.status, err, m)
			}
		} else if err == nil || !m.Untested || m.Caps.Vision != nil || m.Caps.Tools != nil {
			t.Errorf("%d: err %v, model %+v", c.status, err, m)
		}
	}
}

// What the user sets while a test runs (context size, prices) stays.
func TestModelTestKeepsEditsMadeMeanwhile(t *testing.T) {
	e := newTestEngine(t)
	sh := newSelfHosted(t)
	pv, _ := e.st.CreateProvider("local", KindCompatible, sh.srv.URL+"/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"qwen"}, nil)
	id := pv.ID + "/qwen"
	sh.onImage = func() {
		_ = e.st.SetModelContext(id, 65536)
		_ = e.st.SetModelPrices(id, 1, 2, 0)
	}
	m, err := e.TestModel(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if m.Caps.ContextUser != 65536 || m.Caps.PriceOut != 2 || m.Caps.Vision == nil || !*m.Caps.Vision {
		t.Errorf("caps %+v", m.Caps)
	}
}

// A second test of the model while one runs joins it: the endpoint is asked once.
func TestModelTestJoinsRunning(t *testing.T) {
	e := newTestEngine(t)
	sh := newSelfHosted(t)
	sh.gate = make(chan struct{})
	pv, _ := e.st.CreateProvider("local", KindCompatible, sh.srv.URL+"/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"qwen"}, nil)
	id := pv.ID + "/qwen"
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(1)
	go func() { defer wg.Done(); _, errs[0] = e.TestModel(context.Background(), id) }()
	waitFor(t, func() bool { ms, _ := e.Models(); return len(ms) == 1 && ms[0].Testing })
	wg.Add(1)
	go func() { defer wg.Done(); _, errs[1] = e.TestModel(context.Background(), id) }()
	time.Sleep(50 * time.Millisecond)
	close(sh.gate)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || sh.calls.Load() != 4 { // 3 tool calls + 1 image
		t.Errorf("errs %v, calls %d", errs, sh.calls.Load())
	}
	if ms, _ := e.Models(); ms[0].Testing || ms[0].Untested {
		t.Errorf("after: %+v", ms[0])
	}
}

// A refresh tests the models it finds in the background; the apps hear of it; running chats
// on the provider get their config again, now with images; and the chat's instructions say
// why images aren't shown while the model is untested.
func TestRefreshTestsNewModels(t *testing.T) {
	e := newTestEngine(t)
	sh := newSelfHosted(t)
	th := chatOn(t, e, KindCompatible, sh.srv.URL+"/v1", "")
	pvID := strings.Split(th.ModelID, "/")[0]
	p, _ := e.st.Project(th.ProjectID)
	files, err := e.agentFiles(p, th)
	if err != nil || !strings.Contains(files["AGENTS.md"], "Images aren't shown to you yet") || strings.Contains(files["opencode.json"], `"image"`) {
		t.Fatalf("untested config: %v\n%s", err, files["AGENTS.md"])
	}
	rt := &threadRT{id: th.ID, ch: make(chan struct{}), machine: store.LocalMachine}
	e.mu.Lock()
	e.rts[th.ID] = rt
	e.mu.Unlock()
	sub := e.hub.Subscribe("")
	defer e.hub.Unsubscribe(sub)

	sh.models.Store([]string{"m1", "m2"})
	ms, err := e.RefreshModels(context.Background(), pvID)
	if err != nil || len(ms) != 2 {
		t.Fatalf("refresh: %v %d", err, len(ms))
	}
	waitFor(t, func() bool {
		ms, _ := e.Models()
		return !ms[0].Untested && !ms[1].Untested && !ms[0].Testing && !ms[1].Testing
	})
	m, _ := e.st.Model(th.ModelID)
	if m.Caps.Vision == nil || !*m.Caps.Vision {
		t.Errorf("caps %+v", m.Caps)
	}
	waitFor(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return slices.ContainsFunc(rt.control, func(c Command) bool { return c.Type == "reload" })
	})
	files, _ = e.agentFiles(p, th)
	if !strings.Contains(files["AGENTS.md"], "You can see images") || !strings.Contains(files["opencode.json"], `"image"`) {
		t.Errorf("tested config:\n%s", files["opencode.json"])
	}
	heard := false
	for len(sub.C) > 0 {
		if ev := <-sub.C; ev.Type == "models" && strings.Contains(string(ev.Payload), pvID) {
			heard = true
		}
	}
	if !heard {
		t.Error("no models event")
	}
}

// A background test that fails leaves the model untested with the reason, and isn't tried
// again at once; a refresh tries it again.
func TestBackgroundTestFailureWaits(t *testing.T) {
	e := newTestEngine(t)
	sh := newSelfHosted(t, "qwen")
	sh.visionStatus.Store(503)
	pv, _ := e.st.CreateProvider("local", KindCompatible, sh.srv.URL+"/v1", "")
	if _, err := e.RefreshModels(context.Background(), pv.ID); err != nil {
		t.Fatal(err)
	}
	id := pv.ID + "/qwen"
	waitFor(t, func() bool { m, _ := e.st.Model(id); return strings.HasPrefix(m.Caps.Note, "not tested yet") })
	waitFor(t, func() bool { e.mt.mu.Lock(); defer e.mt.mu.Unlock(); return !e.mt.workers[pv.ID] })
	calls := sh.calls.Load()
	e.TestUntestedModels() // (as at a start: within the wait, nothing)
	time.Sleep(100 * time.Millisecond)
	if sh.calls.Load() != calls {
		t.Errorf("tried again at once: %d calls, then %d", calls, sh.calls.Load())
	}
	sh.visionStatus.Store(0)
	if _, err := e.RefreshModels(context.Background(), pv.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { m, _ := e.st.Model(id); return !m.Untested })
	if m, _ := e.st.Model(id); m.Caps.Note != "tool calls 3/3; vision ok" {
		t.Errorf("note %q", m.Caps.Note)
	}
}

// An endpoint that refuses tools (llama.cpp without --jinja: a 500) but chats is a result:
// tools false, and the image check still runs.
func TestModelTestToolsRefused(t *testing.T) {
	e := newTestEngine(t)
	sh := newSelfHosted(t)
	sh.toolsStatus.Store(500)
	pv, _ := e.st.CreateProvider("local", KindCompatible, sh.srv.URL+"/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"qwen"}, nil)
	m, err := e.TestModel(context.Background(), pv.ID+"/qwen")
	if err != nil || m.Untested || m.Caps.Tools == nil || *m.Caps.Tools || m.Caps.Vision == nil || !*m.Caps.Vision ||
		m.Caps.Note != "tools: endpoint refused them; vision ok" {
		t.Errorf("err %v, model %+v", err, m)
	}
}

// A test runs on when the caller goes away (an app closed mid-test).
func TestModelTestOutlivesCaller(t *testing.T) {
	e := newTestEngine(t)
	sh := newSelfHosted(t)
	sh.gate = make(chan struct{})
	pv, _ := e.st.CreateProvider("local", KindCompatible, sh.srv.URL+"/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"qwen"}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := e.TestModel(ctx, pv.ID+"/qwen"); done <- err }()
	waitFor(t, func() bool { ms, _ := e.Models(); return ms[0].Testing })
	cancel()
	if err := <-done; err == nil {
		t.Fatal("the caller wasn't let go")
	}
	close(sh.gate)
	waitFor(t, func() bool { m, _ := e.st.Model(pv.ID + "/qwen"); return !m.Untested })
}

// A failed background test is tried again on its own once the wait is over.
func TestBackgroundTestRetries(t *testing.T) {
	old := modelTestRetry
	modelTestRetry = 300 * time.Millisecond
	t.Cleanup(func() { modelTestRetry = old })
	e := newTestEngine(t)
	sh := newSelfHosted(t, "qwen")
	sh.visionStatus.Store(503)
	pv, _ := e.st.CreateProvider("local", KindCompatible, sh.srv.URL+"/v1", "")
	if _, err := e.RefreshModels(context.Background(), pv.ID); err != nil {
		t.Fatal(err)
	}
	id := pv.ID + "/qwen"
	waitFor(t, func() bool { m, _ := e.st.Model(id); return strings.HasPrefix(m.Caps.Note, "not tested yet") })
	sh.visionStatus.Store(0)
	waitFor(t, func() bool { m, _ := e.st.Model(id); return !m.Untested })
}

// A starting chat's model is tested before the provider's other untested models.
func TestChatModelTestedFirst(t *testing.T) {
	e := newTestEngine(t)
	pv, _ := e.st.CreateProvider("local", KindCompatible, "http://127.0.0.1:1/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"a", "b", "c"}, nil)
	if got := e.nextUntested(pv.ID); got != pv.ID+"/a" {
		t.Fatalf("next %q", got)
	}
	e.mt.first = map[string]string{pv.ID: pv.ID + "/c"}
	if got := e.nextUntested(pv.ID); got != pv.ID+"/c" {
		t.Errorf("next %q, want the chat's", got)
	}
}
