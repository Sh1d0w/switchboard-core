package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestAnthropicEfforts(t *testing.T) {
	var c anthropic.EffortCapability
	if err := json.Unmarshal([]byte(`{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true},"xhigh":{"supported":false},"max":{"supported":true}}`), &c); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(anthropicEfforts(c), ","); got != "low,medium,high,max" {
		t.Errorf("levels: %s", got)
	}
	var none anthropic.EffortCapability
	_ = json.Unmarshal([]byte(`{"supported":false,"low":{"supported":true}}`), &none)
	if got := anthropicEfforts(none); got == nil || len(got) != 0 {
		t.Errorf("unsupported: %#v", got)
	}
}

// effortSetup: Opus (low…max), Haiku (low, high) and a model without efforts, one project.
func effortSetup(t *testing.T) (*Engine, *store.Provider, *store.Project) {
	t.Helper()
	e := newTestEngine(t)
	installFakeDocker(t)
	yes := true
	pv, _ := e.st.CreateProvider("Work", KindAnthropic, "http://127.0.0.1:1/v1", "k")
	_ = e.st.SyncModels(pv.ID, []string{"opus", "haiku", "plain"}, map[string]store.Caps{
		"opus":  {Tools: &yes, Label: "Opus", Efforts: []string{"low", "medium", "high", "xhigh", "max"}},
		"haiku": {Tools: &yes, Label: "Haiku", Efforts: []string{"low", "high"}},
		"plain": {Tools: &yes, Label: "Plain", Efforts: []string{}},
	})
	p := &store.Project{Name: "p", DefaultModel: pv.ID + "/opus"}
	_ = e.st.CreateProject(p)
	return e, pv, p
}

// Refreshing a model list copies the efforts the vendor reports, even none, and keeps what
// it knew when the vendor says nothing about them.
func TestSyncModelsCopiesEfforts(t *testing.T) {
	e, pv, _ := effortSetup(t)
	_ = e.st.SyncModels(pv.ID, []string{"opus", "haiku", "plain"}, map[string]store.Caps{
		"opus":  {Efforts: []string{"low", "high"}, DefaultEffort: "high"},
		"haiku": {Efforts: []string{}},
		"plain": {}, // (said nothing)
	})
	for id, want := range map[string]string{"opus": "low,high/high", "haiku": "/", "plain": "/"} {
		m, _ := e.st.Model(pv.ID + "/" + id)
		if got := strings.Join(m.Caps.Efforts, ",") + "/" + m.Caps.DefaultEffort; got != want {
			t.Errorf("%s: %s, want %s", id, got, want)
		}
	}
}

// A chat's effort: a level its model takes; the change is in the chat (effort, thread);
// the project's default applies only to models that take it; a model switch keeps the
// effort when the new model takes it and clears it otherwise.
func TestChatEffort(t *testing.T) {
	e, pv, p := effortSetup(t)
	opus, haiku, plain := pv.ID+"/opus", pv.ID+"/haiku", pv.ID+"/plain"
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: opus}
	_ = e.st.CreateThread(th)

	if err := e.SetEffort(th.ID, "minimal"); err == nil || err.Error() != `Opus takes effort low, medium, high, xhigh, max, not "minimal"` {
		t.Errorf("a level Opus lacks: %v", err)
	}
	if err := e.SetEffort(th.ID, "high"); err != nil {
		t.Fatal(err)
	}
	evs, _ := e.st.Events("", th.ID, 0, 100)
	var types []string
	var eff map[string]string
	for _, ev := range evs {
		types = append(types, ev.Type)
		if ev.Type == "effort" {
			_ = json.Unmarshal(ev.Payload, &eff)
		}
	}
	if strings.Join(types, ",") != "effort,thread" || eff["from"] != "" || eff["to"] != "high" || eff["model_id"] != opus {
		t.Errorf("events %v, effort %v", types, eff)
	}

	m, _ := e.st.Model(haiku)
	p.DefaultEffort = "medium"
	if got := effortFor(&store.Thread{}, m, p); got != "" {
		t.Errorf("project default Haiku can't take: %q", got)
	}
	p.DefaultEffort = "low"
	if got := effortFor(&store.Thread{}, m, p); got != "low" {
		t.Errorf("project default: %q", got)
	}
	if got := effortFor(&store.Thread{Effort: "high"}, m, p); got != "high" {
		t.Errorf("the chat's own over the project's: %q", got)
	}

	if err := e.SetModel(th.ID, haiku); err != nil { // Haiku takes high: kept
		t.Fatal(err)
	}
	if cur, _ := e.st.Thread(th.ID); cur.Effort != "high" {
		t.Errorf("kept: %q", cur.Effort)
	}
	if err := e.SetModel(th.ID, plain); err != nil { // no efforts: cleared, and the chat hears it
		t.Fatal(err)
	}
	if cur, _ := e.st.Thread(th.ID); cur.Effort != "" {
		t.Errorf("not cleared: %q", cur.Effort)
	}
	evs, _ = e.st.Events("", th.ID, 0, 100)
	if last := evs[len(evs)-1]; last.Type != "thread" || !strings.Contains(string(last.Payload), `"effort":""`) {
		t.Errorf("last event %s %s", last.Type, last.Payload)
	}
	if err := e.SetEffort(th.ID, "low"); err == nil || !strings.Contains(err.Error(), "has no effort levels") {
		t.Errorf("a model without levels: %v", err)
	}
	if err := e.SetEffort(th.ID, ""); err != nil {
		t.Errorf("clearing: %v", err)
	}
}

// spawn_agent's effort is checked against the agent's model; left out, an agent on its
// parent's model takes the parent's, one on another model none.
func TestSpawnEffort(t *testing.T) {
	e, pv, p := effortSetup(t)
	lead := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: pv.ID + "/opus", Effort: "xhigh"}
	_ = e.st.CreateThread(lead)
	call := func(args string) (string, error) {
		return e.callTool(context.Background(), nil, lead, "spawn_agent", json.RawMessage(args))
	}
	if _, err := call(`{"role":"a","task":"task a 1","model":"Haiku","effort":"max"}`); err == nil || !strings.Contains(err.Error(), "Haiku takes effort low, high") {
		t.Errorf("a level Haiku lacks: %v", err)
	}
	if _, err := call(`{"role":"a","task":"task a 2","model":"Haiku","effort":"low"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(`{"role":"b","task":"task b 3"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(`{"role":"c","task":"task c 4","model":"Haiku"}`); err != nil {
		t.Fatal(err)
	}
	kids, _ := e.st.Children(lead.ID)
	got := map[string]string{}
	for _, k := range kids {
		got[k.Role] = k.Effort
	}
	if got["a"] != "low" || got["b"] != "xhigh" || got["c"] != "" {
		t.Errorf("efforts: %v", got)
	}
	evs, _ := e.st.Events("", lead.ID, 0, 100)
	n := 0
	for _, ev := range evs {
		if ev.Type == "subagent_started" && strings.Contains(string(ev.Payload), `"effort":"low"`) {
			n++
		}
	}
	if n != 1 {
		t.Error("subagent_started lacks the effort")
	}
	// the agents' list shows each model's range
	if sec := e.helperModelsSection(lead); !strings.Contains(sec, "- Haiku · effort low–high") || !strings.Contains(sec, "effort low–max") {
		t.Errorf("list:\n%s", sec)
	}
}

// The gateway sends the chat's effort and the provider's service tier to OpenRouter; an
// agent can't name a tier itself, and a refused tier says so in the chat.
func TestGatewayEffortAndTier(t *testing.T) {
	e := newTestEngine(t)
	f := &fakeOR{}
	srv := f.serve(t)
	pv, _ := e.st.CreateProvider("OpenRouter", KindOpenRouter, srv.URL+"/api/v1", "sk-or-real")
	if _, err := e.SetEnabledModels(context.Background(), pv.ID, []string{"anthropic/claude-opus-5.5"}); err != nil {
		t.Fatal(err)
	}
	_ = e.st.SetProviderTier(pv.ID, "flex")
	p := &store.Project{Name: "p", DefaultModel: pv.ID + "/anthropic/claude-opus-5.5"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: p.DefaultModel, Effort: "xhigh"}
	_ = e.st.CreateThread(th)
	gw := newGateway(e, th.ID)
	send := func(body string) int {
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
		return rec.Code
	}
	tools := `"tools":[{"type":"function","function":{"name":"bash","parameters":{}}}]`
	last := func() string {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.body[len(f.body)-1]
	}
	if code := send(`{"model":"anthropic/claude-opus-5.5","messages":[],` + tools + `,"reasoning":{"max_tokens":4000}}`); code != 200 {
		t.Fatalf("%d", code)
	}
	if up := last(); up != `{"model":"anthropic/claude-opus-5.5","messages":[],`+tools+`,"reasoning":{"effort":"xhigh"},"service_tier":"flex"}` {
		t.Errorf("upstream body: %s", up)
	}
	// a side request (no tools: a title, a summary) keeps its reasoning; the tier still goes
	if code := send(`{"model":"anthropic/claude-opus-5.5","messages":[],"reasoning":{"enabled":false}}`); code != 200 {
		t.Fatalf("%d", code)
	}
	if up := last(); up != `{"model":"anthropic/claude-opus-5.5","messages":[],"reasoning":{"enabled":false},"service_tier":"flex"}` {
		t.Errorf("side request: %s", up)
	}
	if code := send(`{"model":"anthropic/claude-opus-5.5","messages":[],"service_tier":"priority"}`); code != http.StatusBadRequest {
		t.Errorf("the agent's own tier: %d", code)
	}

	// a tier the workspace doesn't allow: 403, told in the chat
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		http.Error(w, `{"error":{"message":"service tier not allowed"}}`, http.StatusForbidden)
	}))
	t.Cleanup(refuse.Close)
	pv2, _ := e.st.CreateProvider("OpenRouter Team", KindOpenRouter, refuse.URL+"/api/v1", "k")
	_ = e.st.SyncModels(pv2.ID, []string{"anthropic/claude-opus-5.5"}, nil)
	_ = e.st.SetProviderTier(pv2.ID, "priority")
	th2 := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: pv2.ID + "/anthropic/claude-opus-5.5"}
	_ = e.st.CreateThread(th2)
	rec := httptest.NewRecorder()
	newGateway(e, th2.ID).ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"anthropic/claude-opus-5.5","messages":[]}`)))
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "service tier not allowed") {
		t.Fatalf("%d %s (the error passes on whole)", rec.Code, rec.Body)
	}
	evs, _ := e.st.Events("", th2.ID, 0, 10)
	if len(evs) != 1 || evs[0].Type != "warning" || !strings.Contains(string(evs[0].Payload), `\"priority\" service tier`) {
		t.Errorf("events: %+v", evs)
	}
}

// Anthropic: the chat's effort reaches /messages as output_config.effort (other keys kept);
// count_tokens goes through byte for byte.
func TestGatewayAnthropicEffort(t *testing.T) {
	e := newTestEngine(t)
	var bodies = map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies[r.URL.Path] = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	pv, _ := e.st.CreateProvider("Work", KindAnthropic, srv.URL+"/v1", "sk-real")
	_ = e.st.SyncModels(pv.ID, []string{"claude-opus-5-5"}, map[string]store.Caps{"claude-opus-5-5": {Efforts: []string{"low", "medium", "high", "xhigh", "max"}}})
	p := &store.Project{Name: "p", DefaultModel: pv.ID + "/claude-opus-5-5", DefaultEffort: "low"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: p.DefaultModel}
	_ = e.st.CreateThread(th)
	gw := newGateway(e, th.ID)
	send := func(path, body string) {
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader(body)))
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	tools := `"tools":[{"name":"bash","input_schema":{"type":"object"}}]`
	body := `{"model":"claude-opus-5-5","thinking":{"type":"adaptive"},"output_config":{"format":{"type":"json_schema"}},` + tools + `,"messages":[]}`
	send("/v1/messages", body) // the project's default
	if got := bodies["/v1/messages"]; got != `{"model":"claude-opus-5-5","thinking":{"type":"adaptive"},"output_config":{"effort":"low","format":{"type":"json_schema"}},`+tools+`,"messages":[]}` {
		t.Errorf("messages: %s", got)
	}
	_ = e.SetEffort(th.ID, "max") // the chat's own wins
	send("/v1/messages", `{"model":"claude-opus-5-5",`+tools+`,"messages":[]}`)
	if got := bodies["/v1/messages"]; got != `{"model":"claude-opus-5-5",`+tools+`,"messages":[],"output_config":{"effort":"max"}}` {
		t.Errorf("messages: %s", got)
	}
	// none chosen: the agent's own effort is taken out, so "Default" is the model's
	_ = e.SetEffort(th.ID, "")
	p.DefaultEffort = ""
	_ = e.st.UpdateProject(p)
	send("/v1/messages", `{"model":"claude-opus-5-5",`+tools+`,"output_config":{"effort":"xhigh"},"messages":[]}`)
	if got := bodies["/v1/messages"]; got != `{"model":"claude-opus-5-5",`+tools+`,"messages":[]}` {
		t.Errorf("default: %s", got)
	}
	// a request without tools (a title) is left as it is
	title := `{"model":"claude-opus-5-5","output_config":{"effort":"low"},"messages":[]}`
	send("/v1/messages", title)
	if got := bodies["/v1/messages"]; got != title {
		t.Errorf("title: %s", got)
	}
	send("/v1/messages/count_tokens", body)
	if got := bodies["/v1/messages/count_tokens"]; got != body {
		t.Errorf("count_tokens changed: %s", got)
	}
	// what costs more per request isn't the agent's to set
	for _, b := range []string{`{"model":"claude-opus-5-5","service_tier":"priority","messages":[]}`, `{"model":"claude-opus-5-5","Speed":"fast","messages":[]}`} {
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(b)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", b, rec.Code)
		}
	}
}

// A deleted chat's notice times go with it.
func TestNoticesForgottenOnDelete(t *testing.T) {
	e := newTestEngine(t)
	installFakeDocker(t)
	p := &store.Project{Name: "p"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	_ = e.st.CreateThread(th)
	pv := &store.Provider{Name: "OR"}
	e.creditsRefused(th, pv)
	e.tierRefused(th, pv, "flex", nil)
	if err := e.DeleteChat(th.ID); err != nil {
		t.Fatal(err)
	}
	_, c := creditNotices.Load(th.ID)
	_, tr := tierNotices.Load(th.ID)
	if c || tr {
		t.Errorf("kept: credits %v, tier %v", c, tr)
	}
}

// Models stored before effort levels were read get them at the next start, once.
func TestRefreshEffortsOnce(t *testing.T) {
	e := newTestEngine(t)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"claude-opus-5-5","type":"model","display_name":"Claude Opus 5.5","created_at":"2026-09-01T00:00:00Z","lifecycle":"active","max_input_tokens":1000000,"max_tokens":128000,`+
			`"capabilities":{"effort":{"supported":true,"low":{"supported":true},"medium":{"supported":true},"high":{"supported":true},"xhigh":{"supported":false},"max":{"supported":true}}}}],"has_more":false}`)
	}))
	t.Cleanup(srv.Close)
	pv, _ := e.st.CreateProvider("Work", KindAnthropic, srv.URL+"/v1", "k")
	_ = e.st.SyncModels(pv.ID, []string{"claude-opus-5-5"}, nil)                     // (as stored before)
	_, _ = e.st.CreateProvider("local", KindCompatible, "http://127.0.0.1:1/v1", "") // (not listed: unreachable, it would fail)
	e.RefreshEffortsOnce(context.Background())
	m, _ := e.st.Model(pv.ID + "/claude-opus-5-5")
	if strings.Join(m.Caps.Efforts, ",") != "low,medium,high,max" || calls != 1 {
		t.Errorf("efforts %v, %d calls", m.Caps.Efforts, calls)
	}
	e.RefreshEffortsOnce(context.Background())
	if calls != 1 {
		t.Errorf("listed again: %d calls", calls)
	}
}

// A self-hosted model that reasons takes low, medium and high: models stored before get them
// at the next start (from what is stored: the endpoint isn't asked; "tested" stays), and
// a second start changes nothing; one that doesn't reason, or another kind's, is left alone.
// The chat's and the project's effort then apply to it.
func TestSelfHostedEfforts(t *testing.T) {
	e := newTestEngine(t)
	yes, no := true, false
	local, _ := e.st.CreateProvider("local", KindCompatible, "http://127.0.0.1:1/v1", "") // (unreachable: never asked)
	_ = e.st.SyncModels(local.ID, []string{"thinker", "plain", "untested"}, map[string]store.Caps{
		"thinker": {Tools: &yes, Reason: &yes, Context: 1 << 20},
		"plain":   {Tools: &yes, Reason: &no},
	})
	work, _ := e.st.CreateProvider("Work", KindAnthropic, "http://127.0.0.1:1/v1", "k")
	_ = e.st.SyncModels(work.ID, []string{"opus"}, map[string]store.Caps{"opus": {Reason: &yes}}) // (its levels are its listing's to say)
	_ = e.st.SetSetting("efforts_listed", "1")                                                    // (Anthropic was listed before)
	before, _ := e.st.Model(local.ID + "/thinker")

	e.RefreshEffortsOnce(context.Background())
	for id, want := range map[string]string{local.ID + "/thinker": "low,medium,high", local.ID + "/plain": "", local.ID + "/untested": "", work.ID + "/opus": ""} {
		m, _ := e.st.Model(id)
		if got := strings.Join(m.Caps.Efforts, ","); got != want {
			t.Errorf("%s: efforts %q, want %q", id, got, want)
		}
	}
	m, _ := e.st.Model(local.ID + "/thinker")
	if m.Tested != before.Tested || m.Caps.Context != 1<<20 || m.Caps.DefaultEffort != "" {
		t.Errorf("other caps changed: %+v", m)
	}
	e.RefreshEffortsOnce(context.Background()) // (again: nothing changes)
	if m2, _ := e.st.Model(m.ID); strings.Join(m2.Caps.Efforts, ",") != "low,medium,high" {
		t.Errorf("second run: %v", m2.Caps.Efforts)
	}

	p := &store.Project{Name: "p", DefaultModel: m.ID, DefaultEffort: "high"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: m.ID}
	if got := effortFor(th, m, p); got != "high" {
		t.Errorf("project default: %q", got)
	}
	th.Effort = "low"
	if got := effortFor(th, m, p); got != "low" {
		t.Errorf("chat's own: %q", got)
	}
	if err := effortOK(m, "max"); err == nil {
		t.Error("max taken by a self-hosted model")
	}
	plain, _ := e.st.Model(local.ID + "/plain")
	if got := effortFor(&store.Thread{}, plain, p); got != "" {
		t.Errorf("a model that doesn't reason: %q", got)
	}
}

// The capability test gives a self-hosted model that reasons effort levels.
func TestModelTestSelfHostedEfforts(t *testing.T) {
	e := newTestEngine(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(b), "image_url") {
			http.Error(w, "no images", http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":null,"reasoning_content":"look first",`+
			`"tool_calls":[{"id":"c","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"src/main.go\"}"}}]}}]}`)
	}))
	t.Cleanup(srv.Close)
	pv, _ := e.st.CreateProvider("local", KindCompatible, srv.URL+"/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"thinker"}, nil)
	m, err := e.TestModel(context.Background(), pv.ID+"/thinker")
	if err != nil {
		t.Fatal(err)
	}
	if m.Caps.Reason == nil || !*m.Caps.Reason || strings.Join(m.Caps.Efforts, ",") != "low,medium,high" || m.Caps.DefaultEffort != "" {
		t.Errorf("caps %+v", m.Caps)
	}
}
