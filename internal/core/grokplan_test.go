package core

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/grokstandin"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

const grokKey = "crsr_0123456789abcdef"

func grokEngine(t *testing.T, o grokstandin.Options) (*Engine, *grokstandin.Server) {
	t.Helper()
	s := grokstandin.New(o)
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	was := grokAPI
	t.Cleanup(func() { grokAPI = was })
	if err := UseGrokPlanStandIn(srv.URL); err != nil {
		t.Fatal(err)
	}
	return newTestEngine(t), s
}

func grokConnected(t *testing.T, e *Engine) *store.Provider {
	t.Helper()
	p, err := e.ConnectGrokPlan(context.Background(), grokKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RefreshModels(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	return p
}

func grokChat(t *testing.T, e *Engine, p *store.Provider, consent bool) *store.Thread {
	t.Helper()
	if consent {
		yes := true
		if _, err := e.SetPlanConsent(KindGrokPlan, &yes, nil); err != nil {
			t.Fatal(err)
		}
	}
	pr := &store.Project{Name: "p", DefaultModel: p.ID + "/grok-build-1", Network: "none"}
	if err := e.st.CreateProject(pr); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: pr.ID, Kind: "chat", ModelID: pr.DefaultModel, Effort: "high"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return th
}

func TestGrokConnect(t *testing.T) {
	e, s := grokEngine(t, grokstandin.Options{Key: grokKey})
	for _, bad := range []string{"", "two words", "crsr_another0000000"} {
		if _, err := e.ConnectGrokPlan(context.Background(), bad); err == nil {
			t.Errorf("key %q was taken", bad)
		}
	}
	s.Set(func(o *grokstandin.Options) { o.NoSDK = true })
	if _, err := e.ConnectGrokPlan(context.Background(), grokKey); err == nil || !strings.Contains(err.Error(), "Sign in to the Grok Build CLI and SDK") {
		t.Errorf("a key without the SDK's permission: %v", err)
	}
	if _, err := e.planProviderOf(KindGrokPlan); err == nil {
		t.Fatal("a refused key left a provider")
	}
	s.Set(func(o *grokstandin.Options) { o.NoSDK = false })

	p := grokConnected(t, e)
	if v := p.GrokPlan; v == nil || v.Account != "sam@example.com" || v.State != planOK || v.Consent || v.UsageURL != GrokUsageURL || p.ID != store.GrokPlanID {
		t.Fatalf("connected: %+v %+v", p, v)
	}
	ms := e.ProviderModels(p.ID)
	i := slices.IndexFunc(ms, func(m store.Model) bool { return m.Name == "grok-build-1" })
	if len(ms) != 2 || i < 0 {
		t.Fatalf("models: %+v", ms)
	}
	c := ms[i].Caps
	if c.Label != "Grok Build 1" || c.Context != 200000 || !slices.Equal(c.Efforts, []string{"low", "medium", "high"}) || c.DefaultEffort != "medium" {
		t.Errorf("caps: %+v", c)
	}
	if got := grokParams(c, "high"); !slices.Equal(got, []store.ModelParam{{ID: "effort", Value: "high"}, {ID: "context", Value: "200k"}}) {
		t.Errorf("params: %+v", got)
	}

	// the same account's next key keeps what the user agreed to, another account's doesn't
	yes := true
	if _, err := e.SetPlanConsent(KindGrokPlan, &yes, nil); err != nil {
		t.Fatal(err)
	}
	if p = grokConnected(t, e); !p.GrokPlan.Consent {
		t.Error("the same account's consent is gone")
	}
	s.Set(func(o *grokstandin.Options) { o.Account = "ana@example.com" })
	if p = grokConnected(t, e); p.GrokPlan.Consent || p.GrokPlan.Account != "ana@example.com" {
		t.Errorf("another account: %+v", p.GrokPlan)
	}
	// two keys of one name, without an email: nothing says they are the same account's
	s.Set(func(o *grokstandin.Options) { o.NoEmail = true })
	grokConnected(t, e)
	if _, err := e.SetPlanConsent(KindGrokPlan, &yes, &yes); err != nil {
		t.Fatal(err)
	}
	if p = grokConnected(t, e); p.GrokPlan.Consent || p.GrokPlan.Automations || p.GrokPlan.Account != "Switchboard" {
		t.Errorf("a key without an email: %+v", p.GrokPlan)
	}

	// never for Switchboard's own calls or Operator, nor by the general routes
	if ownCallsRefused(KindGrokPlan) == nil || operatorRefused(KindGrokPlan) == nil || e.planAutomationRefused(ms[i].ID) == nil {
		t.Error("taken for Switchboard's own calls, Operator or an automation")
	}
	if _, _, err := NormalizeProvider(KindGrokPlan, "", grokKey); err == nil {
		t.Error("added as a provider by hand")
	}
	key := "crsr_replacement000"
	if _, _, err := e.PatchProvider(context.Background(), p.ID, ProviderPatch{APIKey: &key}); err == nil {
		t.Error("the key was replaced unchecked")
	}

	warning, err := e.DeleteProvider(p.ID)
	if err != nil || !strings.Contains(warning, GrokKeysURL) || e.planStateOf(KindGrokPlan).Account != "" {
		t.Errorf("disconnected: %q, %v", warning, err)
	}
	if e.grok.token != "" {
		t.Error("the session is kept")
	}
}

func TestGrokModelCaps(t *testing.T) {
	for v, want := range map[string]int{"300k": 300000, "1m": 1000000, "1M": 1000000, "big": 0, "-1k": 0, "": 0} {
		if got := contextSize(v); got != want {
			t.Errorf("contextSize(%q) = %d, want %d", v, got, want)
		}
	}
	var m grokModel // (no parameters: nothing is sent, and no effort offered)
	if c := m.caps(); c.Params != nil || c.Efforts == nil || len(c.Efforts) != 0 || c.Context != 0 {
		t.Errorf("caps: %+v", c)
	}
}

// The SDK's own calls: a closed list, signed here, and only while the chat may use the plan.
func TestGrokRelay(t *testing.T) {
	e, s := grokEngine(t, grokstandin.Options{Key: grokKey})
	p := grokConnected(t, e)
	th := grokChat(t, e, p, false)
	g := newGateway(e, th.ID)
	send := func(route string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/grok/sdk"+route, strings.NewReader("\x00\x01opaque"))
		r.Header.Set("Authorization", "Bearer switchboard")
		r.Header.Set("Cookie", "a=b")
		g.ServeHTTP(rec, r)
		return rec
	}
	const privacy, run = "/aiserver.v1.DashboardService/GetUserPrivacyMode", "/agent.v1.AgentService/RunSSE"
	if rec := send(privacy); rec.Code != 403 || len(s.Seen(privacy)) != 0 {
		t.Fatalf("before the user agreed: %d", rec.Code)
	}
	yes := true
	if _, err := e.SetPlanConsent(KindGrokPlan, &yes, nil); err != nil {
		t.Fatal(err)
	}
	if rec := send("/auth/exchange_user_api_key"); rec.Code != 200 || strings.Contains(rec.Body.String(), "session-") || !strings.Contains(rec.Body.String(), `"accessToken":"switchboard"`) {
		t.Errorf("sign-in: %d %s", rec.Code, rec.Body)
	}
	if rec := send(privacy); rec.Code != 200 {
		t.Errorf("relayed: %d %s", rec.Code, rec.Body)
	}
	s.Expire()
	if rec := send(privacy); rec.Code != 200 {
		t.Errorf("after the session ended: %d", rec.Code)
	}
	seen := s.Seen(privacy)
	if len(seen) != 3 || seen[0].Auth != "session-1" || seen[2].Auth != "session-2" || string(seen[2].Body) != "\x00\x01opaque" {
		t.Errorf("xAI got %+v", seen)
	}
	for _, route := range []string{"/aiserver.v1.AnalyticsService/TrackEvents", "/v1/agents", "/v1/me", "/v1/models", "/../v1/agents", "/agent.v1.AgentService/Other"} {
		if rec := send(route); rec.Code != 404 {
			t.Errorf("%s: %d", route, rec.Code)
		}
	}
	if rec := send(run); rec.Code != 403 || len(s.Seen(run)) != 0 {
		t.Errorf("a run without a step: %d", rec.Code)
	}
	// a key xAI no longer takes: the plan says so, and nothing more is sent this turn
	s.Expire()
	s.Set(func(o *grokstandin.Options) { o.Key = "another" })
	if rec := send(privacy); rec.Code != 401 || e.planStateOf(KindGrokPlan).State != planReconnect {
		t.Errorf("a key that ended: %d, %+v", rec.Code, e.planStateOf(KindGrokPlan))
	}
	if stop := e.planStopOfChat(th.ID); stop == nil || stop.Plan != KindGrokPlan || stop.Kind != planStopReconnect {
		t.Errorf("stop: %+v", stop)
	}
}

// grokBridge runs the chat's bridge as its container does, on the SDK module given.
func grokBridge(t *testing.T, e *Engine, th *store.Thread, sdk string) (gateway string, logs *bytes.Buffer) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	srv := httptest.NewServer(newGateway(e, th.ID))
	cmd := exec.Command(node, "--experimental-strip-types", "--no-warnings", filepath.Join("..", "..", "runner", "grokbridge.ts"))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir(), "SB_GROK_GATEWAY=" + srv.URL, "SB_GROK_SDK=" + sdk}
	logs = &bytes.Buffer{}
	cmd.Stderr = logs
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close() // (as the runner ends it)
		_ = cmd.Wait()
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv.URL, logs
}

func grokAsk(t *testing.T, gateway, messages string) (int, string) {
	t.Helper()
	body := `{"model":"grok-build-1","stream":true,"stream_options":{"include_usage":true},"messages":[` + messages + `],` +
		`"tools":[{"type":"function","function":{"name":"shell","parameters":{"type":"object"}}}]}`
	resp, err := http.Post(gateway+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func standInSDK(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "grokstandin", "sdk", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A turn with a tool call, from OpenCode's request through the gateway, the bridge, the SDK and
// the relay to xAI (a stand-in), and back.
func TestGrokTurn(t *testing.T) {
	e, s := grokEngine(t, grokstandin.Options{Key: grokKey, Turns: []grokstandin.Turn{
		{Think: "Look first.", Text: "Listing.", Calls: []grokstandin.Call{{Tool: "shell", Args: map[string]any{"command": "ls"}}}, After: "Two files."},
	}})
	p := grokConnected(t, e)
	th := grokChat(t, e, p, true)
	gateway, logs := grokBridge(t, e, th, standInSDK(t))

	code, first := grokAsk(t, gateway, `{"role":"system","content":"Be brief."},{"role":"user","content":"What is here?"}`)
	if code != 200 || !strings.Contains(first, `"reasoning_content":"Look "`) || !strings.Contains(first, `"content":"Listing."`) ||
		!strings.Contains(first, `"finish_reason":"tool_calls"`) || !strings.Contains(first, `{\"command\":\"ls\"}`) {
		t.Fatalf("%d %s\n%s", code, first, logs)
	}
	if u, _ := e.Usage(1); len(u) != 0 {
		t.Errorf("tokens counted before the SDK said any: %+v", u)
	}
	_, id, _ := strings.Cut(first, `"id":"call_`)
	id, _, _ = strings.Cut(id, `"`)
	code, second := grokAsk(t, gateway, `{"role":"system","content":"Be brief."},{"role":"user","content":"What is here?"},`+
		`{"role":"assistant","content":"Listing.","tool_calls":[{"id":"call_`+id+`","type":"function","function":{"name":"shell","arguments":"{}"}}]},`+
		`{"role":"tool","tool_call_id":"call_`+id+`","content":"a b"}`)
	if code != 200 || !strings.Contains(second, `"content":"Two "`) || !strings.Contains(second, `"finish_reason":"stop"`) {
		t.Fatalf("%d %s\n%s", code, second, logs)
	}
	runs := s.Seen("/agent.v1.AgentService/RunSSE")
	if len(runs) != 1 || !strings.HasPrefix(runs[0].Auth, "session-") || !strings.Contains(string(runs[0].Body), `{"id":"effort","value":"high"}`) {
		t.Errorf("xAI got %+v", runs)
	}
	if got := s.Seen("/aiserver.v1.BidiService/BidiAppend"); len(got) != 1 || !strings.Contains(string(got[0].Body), `"a b"`) {
		t.Errorf("the tool's result: %+v", got)
	}
	u, err := e.Usage(1)
	if err != nil || len(u) != 1 || u[0].Cached != 1200 || u[0].Output == 0 {
		t.Errorf("usage: %+v, %v", u, err)
	}
	r, err := e.UsageReport(UsageQuery{Days: 1})
	if err != nil || r.GrokPlan == nil || r.GrokPlan.Requests != 1 || r.GrokPlan.Tokens == 0 || r.ChatGPTPlan != nil {
		t.Errorf("report: %+v, %v", r.GrokPlan, err)
	}
	if st, _ := e.Stats(th.ID); st.Context == 0 || st.Limit != 200000 {
		t.Errorf("the context shown: %+v", st)
	}
	for _, r := range append(runs, s.Seen("/aiserver.v1.BidiService/BidiAppend")...) {
		if strings.Contains(string(r.Body), grokKey) {
			t.Error("the key reached the container")
		}
	}
}

func TestGrokLimitStopsTheChat(t *testing.T) {
	e, s := grokEngine(t, grokstandin.Options{Key: grokKey, Fail: 429})
	p := grokConnected(t, e)
	th := grokChat(t, e, p, true)
	gateway, logs := grokBridge(t, e, th, standInSDK(t))
	ask := func() (int, string) { return grokAsk(t, gateway, `{"role":"user","content":"hi"}`) }
	code, body := ask()
	stop := e.planStopOfChat(th.ID)
	if code != 400 || !strings.Contains(body, "Usage limit reached: your Grok plan") || stop == nil || stop.Kind != planStopLimit || stop.Plan != KindGrokPlan {
		t.Fatalf("%d %s %+v\n%s", code, body, stop, logs)
	}
	if e.planStateOf(KindGrokPlan).State != planLimit || e.planState().State != planOK || e.canFallBack(th) {
		t.Error("the plan's state, the other plan's, or a fallback is wrong")
	}
	if ask(); len(s.Seen("/agent.v1.AgentService/RunSSE")) != 1 {
		t.Error("xAI was asked again in the same turn")
	}
	// the user's next message tries again
	e.takePlanStop(th.ID)
	s.Set(func(o *grokstandin.Options) { o.Fail = 0 })
	if code, body := ask(); code != 200 || e.planStateOf(KindGrokPlan).State != planOK {
		t.Errorf("after the limit: %d %s", code, body)
	}
}

// xAI refuses a tool's result, and the SDK (the stand-in's) says nothing of it: the step ends all
// the same, and the next message works.
func TestGrokRefusedToolResultEndsTheStep(t *testing.T) {
	for _, c := range []struct {
		refused, code int
		stop          string
	}{{429, 400, planStopLimit}, {403, 400, planStopRefused}, {401, 400, planStopReconnect}, {503, 503, ""}} {
		t.Run(http.StatusText(c.refused), func(t *testing.T) {
			e, s := grokEngine(t, grokstandin.Options{Key: grokKey, FailAppend: c.refused, Turns: []grokstandin.Turn{
				{Calls: []grokstandin.Call{{Tool: "shell", Args: map[string]any{"command": "ls"}}}, After: "Never said."},
			}})
			th := grokChat(t, e, grokConnected(t, e), true)
			gateway, logs := grokBridge(t, e, th, standInSDK(t))
			_, first := grokAsk(t, gateway, `{"role":"user","content":"What is here?"}`)
			_, id, _ := strings.Cut(first, `"id":"call_`)
			id, _, _ = strings.Cut(id, `"`)
			code, body := grokAsk(t, gateway, `{"role":"user","content":"What is here?"},`+
				`{"role":"assistant","content":"","tool_calls":[{"id":"call_`+id+`","type":"function","function":{"name":"shell","arguments":"{}"}}]},`+
				`{"role":"tool","tool_call_id":"call_`+id+`","content":"a b"}`)
			stop := e.planStopOfChat(th.ID)
			if code != c.code || (stop == nil) != (c.stop == "") || stop != nil && stop.Kind != c.stop {
				t.Fatalf("%d %s %+v\n%s", code, body, stop, logs)
			}
			e.takePlanStop(th.ID)
			s.Set(func(o *grokstandin.Options) { o.FailAppend = 0 })
			if code, body := grokAsk(t, gateway, `{"role":"user","content":"again"}`); code != 200 {
				t.Errorf("the next message: %d %s\n%s", code, body, logs)
			}
		})
	}
}

// A refusal ends the steps its call was made for, not the next message's; xAI out for ten calls in
// a row ends the turn instead of starting run after run.
func TestGrokRefusalsOfCalls(t *testing.T) {
	q := newGrokQueue()
	out := grokFailure{"unavailable", "xAI answered 503"}
	step := func(id string) []string {
		q.push(&grokStep{ID: id, answer: make(chan *http.Response, 1)})
		q.take()
		return q.underway()
	}
	late := step("a")
	q.drop("a")
	q.take() // (its cancel)
	now := step("b")
	q.fail(late, out)
	if s := q.take(); s != nil {
		t.Errorf("a late refusal: %+v", s)
	}
	outcome := ""
	for range grokOuts - 1 {
		q.fail(now, out)
		s := q.take()
		if s == nil || s.Fail == nil || s.ID != "b" {
			t.Fatalf("the bridge hears %+v", s)
		}
		outcome = s.Fail.Outcome
	}
	if outcome != "unavailable" { // (the late one ended nothing, so it doesn't count)
		t.Errorf("nine in a row: %q", outcome)
	}
	q.fail(now, out)
	if s := q.take(); s.Fail.Outcome != "stuck" {
		t.Errorf("ten in a row: %+v", s.Fail)
	}
	for range 3 {
		for range grokOuts - 1 {
			q.fail(now, out)
			if s := q.take(); s.Fail.Outcome != "unavailable" {
				t.Fatal("ended though xAI had taken a call")
			}
		}
		q.tookCall()
	}
	if !fromUser([]byte(`{"messages":[{"role":"tool"},{"role":"user","content":"again"}]}`)) || fromUser([]byte(`{"messages":[{"role":"user"},{"role":"tool"}]}`)) {
		t.Error("a new message and a tool's result aren't told apart")
	}
}

// A poll that is gone takes no step; one that breaks while it is handed a step gives it up whole.
func TestGrokPollThatBreaks(t *testing.T) {
	e, _ := grokEngine(t, grokstandin.Options{Key: grokKey})
	g := newGateway(e, grokChat(t, e, grokConnected(t, e), true).ID)
	s := &grokStep{ID: "a", answer: make(chan *http.Response, 1)}
	g.grok.push(s)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	g.grokNext(httptest.NewRecorder(), httptest.NewRequest("GET", "/grok/next", nil).WithContext(gone))
	if g.grok.busy() {
		t.Fatal("a poll that is gone took the step")
	}
	g.grokNext(brokenWriter{httptest.NewRecorder()}, httptest.NewRequest("GET", "/grok/next", nil))
	if resp := <-s.answer; resp.StatusCode != http.StatusServiceUnavailable || g.grok.busy() {
		t.Errorf("answered %d, still taken: %v", resp.StatusCode, g.grok.busy())
	}
}

type brokenWriter struct{ *httptest.ResponseRecorder }

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// No bridge in the container: the chat stops with the reason, and doesn't wait for xAI.
func TestGrokWithoutABridge(t *testing.T) {
	e, _ := grokEngine(t, grokstandin.Options{Key: grokKey})
	grokBridgeWait.setFor(t, 10*time.Millisecond)
	th := grokChat(t, e, grokConnected(t, e), true)
	srv := httptest.NewServer(newGateway(e, th.ID))
	defer srv.Close()
	code, body := grokAsk(t, srv.URL, `{"role":"user","content":"hi"}`)
	stop := e.planStopOfChat(th.ID)
	if code != 400 || !strings.Contains(body, "isn't running in this chat's container") || stop == nil || stop.Kind != planStopRefused {
		t.Errorf("%d %s %+v", code, body, stop)
	}
	if e.planStateOf(KindGrokPlan).State != planOK {
		t.Error("the plan's state changed")
	}
}

// Stop: OpenCode drops its request, and the SDK's run at xAI ends with it.
func TestGrokStopEndsTheRun(t *testing.T) {
	q := newGrokQueue()
	s := &grokStep{ID: "a", answer: make(chan *http.Response, 1)}
	q.push(s)
	if got := q.take(); got != s || !q.busy() {
		t.Fatalf("took %+v", got)
	}
	q.drop("a")
	if got := q.take(); got == nil || !got.Cancel || got.ID != "a" || q.busy() || q.answer("a", nil) {
		t.Errorf("the bridge hears %+v", got)
	}
	q.push(&grokStep{ID: "b"})
	q.drop("b") // (never sent: nothing to tell)
	if got := q.take(); got != nil {
		t.Errorf("left: %+v", got)
	}
	// a bridge that starts again: what the last one took is never answered
	c := &grokStep{ID: "c", answer: make(chan *http.Response, 1)}
	q.push(c)
	q.take()
	q.resume([]string{""})
	if resp := <-c.answer; resp.StatusCode != 503 || q.busy() {
		t.Errorf("%d", resp.StatusCode)
	}
	// a poll was lost: the step it carried is given up, the one the bridge works on goes on, and
	// one that ended meanwhile is cancelled
	d, f := &grokStep{ID: "d", answer: make(chan *http.Response, 1)}, &grokStep{ID: "f", answer: make(chan *http.Response, 1)}
	for _, s := range []*grokStep{d, f} {
		q.push(s)
		q.take()
	}
	q.resume([]string{"d", "gone"})
	if resp := <-f.answer; resp.StatusCode != 503 || !q.running("d") || q.running("f") || len(d.answer) != 0 {
		t.Errorf("after a lost poll: %d", resp.StatusCode)
	}
	if got := q.take(); got == nil || !got.Cancel || got.ID != "gone" {
		t.Errorf("the bridge hears %+v", got)
	}
}

// The real SDK (SB_GROK_SDK: its dist/esm/index.js, as in the base image) signs in and sends its
// prompt through the relay. The stand-in goes no further: the SDK's protocol is private.
func TestGrokRealSDKReachesTheRelay(t *testing.T) {
	sdk := os.Getenv("SB_GROK_SDK")
	if sdk == "" {
		t.Skip("SB_GROK_SDK isn't set")
	}
	e, s := grokEngine(t, grokstandin.Options{Key: grokKey})
	p := grokConnected(t, e)
	th := grokChat(t, e, p, true)
	gateway, logs := grokBridge(t, e, th, sdk)
	code, body := grokAsk(t, gateway, `{"role":"user","content":"hi"}`)
	runs := s.Seen("/agent.v1.AgentService/RunSSE")
	if len(runs) == 0 || !strings.HasPrefix(runs[0].Auth, "session-") || code != 400 {
		t.Errorf("%d %s, runs %+v\n%s", code, body, runs, logs)
	}
	// its own errors say which refusals stop the chat (one the relay saw first stays as it was)
	for status, want := range map[int]string{429: planStopLimit, 401: planStopReconnect, 403: planStopRefused} {
		e.takePlanStop(th.ID)
		s.Set(func(o *grokstandin.Options) { o.Fail = status })
		code, body := grokAsk(t, gateway, `{"role":"user","content":"hi"}`)
		if stop := e.planStopOfChat(th.ID); code != 400 || stop == nil || stop.Kind != want {
			t.Errorf("HTTP %d: %d %s, %+v\n%s", status, code, body, stop, logs)
		}
	}
}
