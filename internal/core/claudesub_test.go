package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/claudecode"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func init() { NoClaudeDownload = true } // (no test downloads Claude Code: WarmClaude)

// claudeSubChat is a chat on a Claude subscription whose vendor is base (in a project on the
// given network).
func claudeSubChat(t *testing.T, e *Engine, base, token, network string) (*store.Project, *store.Thread) {
	t.Helper()
	pv, err := e.st.CreateProvider("Claude", KindClaudeSub, base, token)
	if err != nil {
		t.Fatal(err)
	}
	names, caps := claudeSubModels()
	if err := e.st.SyncModels(pv.ID, names, caps); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "p", DefaultModel: pv.ID + "/claude-sonnet-5-5", Network: network}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: p.DefaultModel}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return p, th
}

// The gateway sends a subscription chat's Messages API requests with the provider's token in
// place of Claude Code's placeholder, keeps the OAuth beta on every network (without it the
// token is refused), drops any API key, and forwards nothing but inference.
func TestClaudeSubGateway(t *testing.T) {
	e := newTestEngine(t)
	var got *http.Request
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, gotBody = r, string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","content":[],"usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	t.Cleanup(srv.Close)
	_, th := claudeSubChat(t, e, srv.URL+"/v1", "sk-ant-oat01-real", "none")
	gw := newGateway(e, th.ID)
	send := func(method, path, body string, h map[string]string) *httptest.ResponseRecorder {
		got = nil
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		for k, v := range h {
			r.Header.Set(k, v)
		}
		gw.ServeHTTP(rec, r)
		return rec
	}
	// a subscription stored at another address (a restore, a hand edit) gets no request
	if rec := send("POST", "/v1/messages", `{"model":"claude-sonnet-5-5","messages":[]}`, nil); rec.Code != http.StatusBadGateway || got != nil {
		t.Fatalf("another address: %d, sent %v", rec.Code, got != nil)
	}
	claudeSubAddress = func(*store.Provider) error { return nil } // (the rest: at the mock, as if Anthropic's)
	t.Cleanup(func() { claudeSubAddress = AtVendor })
	tools := `"tools":[{"name":"mcp__opencode__read","input_schema":{"type":"object"}}]`
	claude := map[string]string{"Authorization": "Bearer " + claudePlaceholder, "X-Api-Key": "planted",
		"Anthropic-Beta": "claude-code-20250219,oauth-2025-04-20,effort-2025-11-24", "X-App": "cli",
		"User-Agent": "claude-cli/2.1.354 (external, opencode, agent-sdk/0.3.301)", "X-Claude-Code-Session-Id": "s1"}
	rec := send("POST", "/v1/messages?beta=true", `{"model":"claude-sonnet-5-5",`+tools+`,"messages":[]}`, claude)
	if rec.Code != 200 || got == nil {
		t.Fatalf("messages: %d %s", rec.Code, rec.Body)
	}
	if a := got.Header.Get("Authorization"); a != "Bearer sk-ant-oat01-real" {
		t.Errorf("Authorization %q: the placeholder wasn't swapped", a)
	}
	if got.Header.Get("X-Api-Key") != "" {
		t.Error("an API key reached the vendor")
	}
	if b := got.Header.Get("Anthropic-Beta"); !strings.Contains(b, claudeOAuthBeta) || !strings.Contains(b, "claude-code-20250219") || !strings.Contains(b, "effort-2025-11-24") {
		t.Errorf("betas %q: Claude Code's are kept on a project without network", b)
	}
	if got.Header.Get("X-App") != "cli" || got.Header.Get("X-Claude-Code-Session-Id") != "s1" || !strings.HasPrefix(got.Header.Get("User-Agent"), "claude-cli/") {
		t.Errorf("Claude Code's own headers weren't passed on: %v", got.Header)
	}
	if got.URL.Path != "/v1/messages" || got.URL.Query().Get("beta") != "true" {
		t.Errorf("sent to %s", got.URL)
	}
	if strings.Contains(gotBody, "effort") { // (no effort chosen: the model's default, as for an API key)
		t.Errorf("body: %s", gotBody)
	}
	// without Claude Code's betas (any client): the OAuth one is added
	if rec := send("POST", "/v1/messages", `{"model":"claude-sonnet-5-5","messages":[]}`, map[string]string{"Authorization": "Bearer " + claudePlaceholder}); rec.Code != 200 || got.Header.Get("Anthropic-Beta") != claudeOAuthBeta {
		t.Errorf("no betas: %d, sent %q", rec.Code, got.Header.Get("Anthropic-Beta"))
	}
	// the chat's model only, and inference only
	if rec := send("POST", "/v1/messages", `{"model":"claude-opus-5-5","messages":[]}`, claude); rec.Code != http.StatusBadRequest || got != nil {
		t.Errorf("another model: %d", rec.Code)
	}
	for _, path := range []string{"/v1/models", "/api/claude_cli/bootstrap", "/api/oauth/profile", "/v1/files"} {
		if rec := send("GET", path, "", claude); rec.Code != http.StatusNotFound || got != nil {
			t.Errorf("GET %s: %d", path, rec.Code)
		}
	}
	// the chat's effort, as for an API key (output_config.effort on its steps)
	_ = e.SetEffort(th.ID, "high")
	if rec := send("POST", "/v1/messages", `{"model":"claude-sonnet-5-5",`+tools+`,"output_config":{"effort":"medium"},"messages":[]}`, claude); rec.Code != 200 || !strings.Contains(gotBody, `"effort":"high"`) {
		t.Errorf("effort: %d %s", rec.Code, gotBody)
	}
	// vendor-side tools still need a project with internet
	if rec := send("POST", "/v1/messages", `{"model":"claude-sonnet-5-5","tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[]}`, claude); rec.Code != http.StatusBadRequest {
		t.Errorf("server tool on no network: %d", rec.Code)
	}
	// a subscription whose token is gone (a hand edit) sends nothing, never a bare bearer
	m, _ := e.st.Model(th.ModelID)
	if err := e.st.SetProviderKey(m.ProviderID, ""); err != nil {
		t.Fatal(err)
	}
	if rec := send("POST", "/v1/messages", `{"model":"claude-sonnet-5-5","messages":[]}`, claude); rec.Code != http.StatusBadGateway || got != nil {
		t.Errorf("no token: %d, sent %v", rec.Code, got != nil)
	}
}

// Claude Code's /v1/messages/ routes: evaluate_safeguards and count_tokens go with the token, on
// the chat's model only, and never count as the agent's step or its compaction (their usage
// isn't the conversation's); any other subpath (threads, batches) isn't forwarded.
func TestClaudeSubSidePaths(t *testing.T) {
	e := newTestEngine(t)
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/messages":
			_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"summary"}],"usage":{"input_tokens":10,"output_tokens":2}}`)
		case "/v1/messages/count_tokens":
			_, _ = io.WriteString(w, `{"input_tokens":42}`)
		default:
			_, _ = io.WriteString(w, `{"type":"evaluation","content":[{"type":"text","text":"summary"}],"usage":{"input_tokens":3,"output_tokens":1}}`)
		}
	}))
	t.Cleanup(srv.Close)
	claudeSubAddress = func(*store.Provider) error { return nil }
	t.Cleanup(func() { claudeSubAddress = AtVendor })
	_, th := claudeSubChat(t, e, srv.URL+"/v1", "sk-ant-oat01-real", "none")
	gw := newGateway(e, th.ID)
	claude := map[string]string{"Authorization": "Bearer " + claudePlaceholder, "Anthropic-Beta": "claude-code-20250219"}
	send := func(path, body string) int {
		got = nil
		rec := httptest.NewRecorder()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		for k, v := range claude {
			r.Header.Set(k, v)
		}
		gw.ServeHTTP(rec, r)
		return rec.Code
	}
	stats := func() ChatStats {
		e.statsMu.Lock()
		defer e.statsMu.Unlock()
		return e.stats[th.ID]
	}
	step := `{"model":"claude-sonnet-5-5","tools":[{"name":"mcp__opencode__read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`
	if code := send("/v1/messages?beta=true", step); code != 200 || stats().Context != 12 {
		t.Fatalf("the agent's step: %d, stats %+v", code, stats())
	}
	compact := `{"model":"claude-sonnet-5-5","messages":[{"role":"user","content":"` + compactionAsk + `"}]}`
	for _, sub := range []string{"/count_tokens", "/evaluate_safeguards"} {
		for _, body := range []string{step, compact} {
			if code := send("/v1/messages"+sub+"?beta=true", body); code != 200 || got == nil {
				t.Fatalf("%s: %d", sub, code)
			}
			if got.URL.Path != "/v1/messages"+sub || got.Header.Get("Authorization") != "Bearer sk-ant-oat01-real" || !slices.Contains(got.Header.Values("Anthropic-Beta"), claudeOAuthBeta) {
				t.Errorf("%s sent to %s with %v", sub, got.URL, got.Header)
			}
			if s := stats(); s.Context != 12 || s.Compact != 0 {
				t.Errorf("%s counted as the agent's step or compaction: %+v", sub, s)
			}
		}
		if code := send("/v1/messages"+sub, `{"model":"claude-opus-5-5","messages":[]}`); code != http.StatusBadRequest || got != nil {
			t.Errorf("%s on another model: %d", sub, code)
		}
	}
	for _, sub := range []string{"/threads/t1/messages", "/batches", "/foo", "/evaluate_safeguards/x", "/../models"} {
		if code := send("/v1/messages"+sub, step); code != http.StatusNotFound || got != nil {
			t.Errorf("%s: %d", sub, code)
		}
	}
	for _, c := range []struct {
		kind, suffix string
		side         bool
	}{{KindAnthropic, "/messages", false}, {KindAnthropic, "/messages/count_tokens", true}, {KindGoogle, "/models/g:streamGenerateContent", false},
		{KindGoogle, "/models/g:countTokens", true}, {KindOpenAI, "/responses", false}, {KindOpenRouter, "/chat/completions", false}} {
		if sideRoute(c.kind, c.suffix) != c.side {
			t.Errorf("sideRoute(%s, %s) = %v", c.kind, c.suffix, !c.side)
		}
	}
}

func TestClaudeSubModelsOfThePin(t *testing.T) {
	names, caps := claudeSubModels()
	want := map[string]int{"claude-opus-5-6": 400_000, "claude-sonnet-5-6": 400_000, "claude-opus-5-5": 200_000,
		"claude-sonnet-5-5": 200_000, "claude-haiku-5-5": 200_000, "claude-fable-5-2": 200_000}
	if len(names) != len(want) {
		t.Errorf("models %v", names)
	}
	for n, ctx := range want {
		if c, ok := caps[n]; !ok || !slices.Contains(names, n) || c.Context != ctx || len(c.Efforts) != 5 {
			t.Errorf("%s: listed %v, caps %+v", n, slices.Contains(names, n), c)
		}
	}
	for n, label := range map[string]string{"claude-opus-5-6": "Claude Opus 5.6", "claude-fable-5-2": "Claude Fable 5.2"} {
		if caps[n].Label != label {
			t.Errorf("%s: label %q, want %q", n, caps[n].Label, label)
		}
	}
}

// A subscription chat runs on OpenCode's Claude Agent provider through the gateway, with Claude
// Code signed in with the placeholder; the token itself is in neither its config nor its
// environment. Switchboard makes no calls of its own with it.
func TestClaudeSubChatConfig(t *testing.T) {
	e := newTestEngine(t)
	p, th := claudeSubChat(t, e, "https://api.anthropic.com/v1", "sk-ant-oat01-secret", "open")
	files, err := e.agentFiles(p, th)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Provider map[string]struct {
			Npm     string                    `json:"npm"`
			Options map[string]any            `json:"options"`
			Models  map[string]map[string]any `json:"models"`
		} `json:"provider"`
		Model string `json:"model"`
	}
	if err := json.Unmarshal([]byte(files["opencode.json"]), &cfg); err != nil {
		t.Fatal(err)
	}
	ca, ok := cfg.Provider["claude-agent"]
	if !ok || len(cfg.Provider) != 1 {
		t.Fatalf("providers: %v", cfg.Provider)
	}
	if ca.Options["baseURL"] != "http://127.0.0.1:4000" || ca.Npm != "" || ca.Options["apiKey"] != nil {
		t.Errorf("claude-agent: %+v", ca)
	}
	if cfg.Model != "claude-agent/claude-sonnet-5-5" || ca.Models["claude-sonnet-5-5"] == nil {
		t.Errorf("model %q, models %v", cfg.Model, ca.Models)
	}
	for n, m := range ca.Models { // (an output limit would cut Claude Code's replies: agentProvider)
		lim, _ := m["limit"].(map[string]any)
		if lim["context"] == nil || lim["output"] != nil {
			t.Errorf("%s: limit %v, want a context and no output", n, lim)
		}
	}
	spec, err := e.chatSpec(context.Background(), th, p)
	if err != nil {
		t.Fatal(err)
	}
	if !spec.Claude {
		t.Error("the spec doesn't ask for Claude Code")
	}
	for _, want := range claudeSubEnv() {
		if !slices.Contains(spec.Env, want) {
			t.Errorf("env lacks %s", want)
		}
	}
	all := strings.Join(spec.Env, "\n") + files["opencode.json"] + files["AGENTS.md"]
	if strings.Contains(all, "sk-ant-oat01-secret") {
		t.Error("the token reached the container")
	}
	pv, _ := e.st.Provider(strings.Split(th.ModelID, "/")[0])
	if _, _, err := complete(context.Background(), pv, "claude-sonnet-5-5", "s", "u"); err != errClaudeSubOwnCalls {
		t.Errorf("Switchboard's own call: %v", err)
	}
	if _, _, err := NormalizeProvider(KindClaudeSub, "", "sk-ant-api03-key"); err == nil {
		t.Error("an API key was taken for a subscription")
	}
	if _, base, err := NormalizeProvider(KindClaudeSub, "", "sk-ant-oat01-x"); err != nil || base != "https://api.anthropic.com/v1" {
		t.Errorf("setup-token: %q %v", base, err)
	}
	if _, _, err := NormalizeProvider(KindClaudeSub, "https://proxy.example/v1", "sk-ant-oat01-x"); err == nil {
		t.Error("a subscription's token would go to another address")
	}
	if err := CheckClaudeToken("sk-ant-oat01-" + strings.Repeat("Ab9_-", 19) + "AA"); err != nil {
		t.Errorf("a token of the setup-token's form: %v", err)
	}
	for _, bad := range []string{"", "sk-ant-oat01-", "sk-ant-oat01-a b", "sk-ant-oat01-x\n", claudePlaceholder,
		"sk-ant-oat01-x\x00", "sk-ant-oat01-x\u00e9", "sk-ant-oat01-a/b+c=", "sk-ant-oat01-x\"", "sk-ant-oat01-" + strings.Repeat("a", 1024)} {
		if CheckClaudeToken(bad) == nil {
			t.Errorf("token %q taken", bad)
		}
	}
	if err := CheckProviderKey(context.Background(), pv, "sk-ant-api03-key"); err == nil {
		t.Error("a replaced token: an API key taken")
	}
	if err := CheckProviderKey(context.Background(), pv, "sk-ant-oat01-new"); err != nil {
		t.Errorf("a replaced token: %v", err)
	}
	// a setup-token is never another kind's key (an app's form kept it on a switch of kind)
	if _, _, err := NormalizeProvider(KindOpenAI, "", "sk-ant-oat01-x"); err == nil {
		t.Error("a setup-token taken as OpenAI's key")
	}
	if err := CheckProviderKey(context.Background(), &store.Provider{Kind: KindAnthropic, BaseURL: "https://api.anthropic.com/v1"}, "sk-ant-oat01-x"); err == nil {
		t.Error("a setup-token taken as an Anthropic API key")
	}
}

// While any Claude subscription is set up, every chat gets Claude Code and its environment,
// whatever its own model (a switch to a subscription's model, or a consult agent on one, needs
// no restart); with none, no chat does. The image label carries Claude Code's version, so
// adding or removing the subscription renews idle containers.
func TestClaudeCodeForEveryChat(t *testing.T) {
	e := newTestEngine(t)
	other, _ := e.st.CreateProvider("local", KindCompatible, "http://127.0.0.1:1/v1", "")
	if err := e.st.SyncModels(other.ID, []string{"m"}, nil); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "p", DefaultModel: other.ID + "/m"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "chat", ModelID: p.DefaultModel}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	spec, err := e.chatSpec(context.Background(), th, p)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Claude || slices.ContainsFunc(spec.Env, func(l string) bool { return strings.HasPrefix(l, "CLAUDE_CODE_") }) || wanted(e) {
		t.Fatalf("Claude Code without a subscription: %v %v", spec.Claude, spec.Env)
	}
	sub, err := e.st.CreateProvider("Claude", KindClaudeSub, "https://api.anthropic.com/v1", "sk-ant-oat01-x")
	if err != nil {
		t.Fatal(err)
	}
	if spec, err = e.chatSpec(context.Background(), th, p); err != nil {
		t.Fatal(err)
	}
	if !spec.Claude || !slices.Contains(spec.Env, "OPENCODE_CLAUDE_PATH=/sb/claude/claude") || !slices.Contains(spec.Env, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1") {
		t.Fatalf("a chat on another model: %v %v", spec.Claude, spec.Env)
	}
	args := strings.Join(containerArgs(spec, ChatPaths{Claude: "/data/claude-code/9"}, "h", "img", 1, 1), " ")
	if !strings.Contains(args, "-v /data/claude-code/9:/sb/claude:ro") {
		t.Errorf("mount: %s", args)
	}
	if args := strings.Join(containerArgs(spec, ChatPaths{}, "h", "img", 1, 1), " "); strings.Contains(args, "/sb/claude") {
		t.Errorf("mounted without a folder: %s", args)
	}
	if got := withClaudeMark("sha256:abc", true); got != "sha256:abc/claude-"+claudecode.Version() {
		t.Errorf("mark %q", got)
	}
	if withClaudeMark("sha256:abc", false) != "sha256:abc" || withClaudeMark("", true) != "" {
		t.Error("the mark without Claude Code, or on an unknown image")
	}
	if err := e.st.DeleteProvider(sub.ID); err != nil {
		t.Fatal(err)
	}
	if wanted(e) {
		t.Error("still wanted after the subscription was removed")
	}
}

// Switchboard's own calls never use a subscription: no title call (the chat keeps its first
// words) and no model test. Its models can be the advisor (the server's or a project's): the
// advice runs as a guest agent through Claude Code (advisorguest.go), not Switchboard's call.
func TestClaudeSubNotForSwitchboardsOwnCalls(t *testing.T) {
	e := newTestEngine(t)
	_, th := claudeSubChat(t, e, "https://api.anthropic.com/v1", "sk-ant-oat01-x", "open")
	m, err := e.st.Model(th.ModelID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.testModel(context.Background(), m); err != errClaudeSubOwnCalls {
		t.Errorf("model test: %v", err)
	}
	if _, err := e.PatchProject(context.Background(), th.ProjectID, ProjectPatch{Stages: map[string]*StagePatch{"advisor": {Model: &th.ModelID}}}); err != nil {
		t.Errorf("a project's advisor: %v", err)
	}
	if m, _, ok := e.advisorFor(th); !ok || m.ID != th.ModelID {
		t.Error("advisorFor didn't give the subscription")
	}
}

// Claude Code that can't be had stops only the chats on the subscription's model: any other
// starts without it, its label without the mark (renewed, and the download tried again, later).
func TestMountClaudeWithoutTheDownload(t *testing.T) {
	in := claudecode.New(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // (the download fails at once, offline)
	spec := &ChatSpec{ThreadID: "th", Claude: true, ImageID: withClaudeMark("sha256:x", true)}
	var paths ChatPaths
	if err := MountClaude(ctx, in, spec, &paths); err != nil {
		t.Fatal(err)
	}
	if spec.Claude || spec.ImageID != "sha256:x" || paths.Claude != "" {
		t.Errorf("another model's chat: %+v %q", spec, paths.Claude)
	}
	spec = &ChatSpec{ThreadID: "th", Claude: true, ClaudeModel: true, ImageID: withClaudeMark("sha256:x", true)}
	if err := MountClaude(ctx, in, spec, &paths); err == nil {
		t.Error("the subscription's chat started without Claude Code")
	}
	off := &ChatSpec{ImageID: "sha256:x"}
	if err := MountClaude(ctx, in, off, &paths); err != nil || paths.Claude != "" {
		t.Errorf("not asked for: %v %q", err, paths.Claude)
	}
}

// A machine that couldn't have Claude Code keeps its chats' containers without it for a while
// (no restart at every message to try again); one that got it again forgets the failure.
func TestClaudeMissingAcceptedForAWhile(t *testing.T) {
	e := newTestEngine(t)
	if _, err := e.st.CreateProvider("Claude", KindClaudeSub, "https://api.anthropic.com/v1", "sk-ant-oat01-x"); err != nil {
		t.Fatal(err)
	}
	cur := withClaudeMark("sha256:x", true)
	if e.claudeMissingAccepted("m1", "sha256:x", cur) {
		t.Fatal("accepted without a failure")
	}
	e.noteClaudeStart("m1", "sha256:x", true) // (started without it)
	if !e.claudeMissingAccepted("m1", "sha256:x", cur) {
		t.Error("restarted right after the failure")
	}
	if e.claudeMissingAccepted("m2", "sha256:x", cur) || e.claudeMissingAccepted("m1", "sha256:old", cur) {
		t.Error("another machine, or another image, accepted")
	}
	e.claudeFails.Store("m1", time.Now().Add(-2*claudeRetry))
	if e.claudeMissingAccepted("m1", "sha256:x", cur) {
		t.Error("still accepted after claudeRetry")
	}
	e.noteClaudeStart("m1", "sha256:x", true)
	e.noteClaudeStart("m1", cur, true) // (got it)
	if e.claudeMissingAccepted("m1", "sha256:x", cur) {
		t.Error("the failure outlived a start that got it")
	}
	e.noteClaudeStart("", "sha256:x", true) // (this server)
	if !e.claudeMissingAccepted(store.LocalMachine, "sha256:x", cur) {
		t.Error("this server's failure")
	}
}

// Switchboard's own calls with a subscription's token are refused before any request: model
// lists, completions, embeddings.
func TestNoOwnRequestWithTheToken(t *testing.T) {
	pv := &store.Provider{Kind: KindClaudeSub, BaseURL: "https://api.anthropic.com/v1", APIKey: "sk-ant-oat01-x"}
	if _, err := providerRequest(context.Background(), pv, "GET", "/models", nil); err != errClaudeSubOwnCalls {
		t.Errorf("providerRequest: %v", err)
	}
	if _, err := embedTexts(context.Background(), pv, "claude-sonnet-5-5", []string{"x"}); err != errClaudeSubOwnCalls {
		t.Errorf("embeddings: %v", err)
	}
}

// A consult on a subscription's model in a container without Claude Code: refused when asked
// only after a failed download there (it won't be restarted for it); a container that merely
// predates the subscription is told apart when the consult starts; others pass.
func TestClaudeConsultContainer(t *testing.T) {
	e := newTestEngine(t)
	_, th := claudeSubChat(t, e, "https://api.anthropic.com/v1", "sk-ant-oat01-x", "open")
	sub := th.ModelID
	rt := &threadRT{machine: "m1"}
	set := func(img string) { rt.image, rt.imageKnown = img, true }

	set(withClaudeMark("sha256:x", true))
	if why := e.claudeMissingFor(sub, rt); why != "" {
		t.Errorf("with Claude Code: %q", why)
	}
	set("sha256:x")
	if why := e.claudeMissingFor(sub, rt); !strings.Contains(why, "started before the Claude subscription") {
		t.Errorf("predates it: %q", why)
	}
	if why := e.claudeMissingFor("no-such-model", rt); why != "" {
		t.Errorf("another model: %q", why)
	}
	e.noteClaudeStart("m1", "sha256:x", true)
	if why := e.claudeMissingFor(sub, rt); why != claudeNotDownloaded {
		t.Errorf("after a failed download: %q", why)
	}
	set("sha256:x/claude-0.0.1") // (the previous pin: it has Claude Code)
	if why := e.claudeMissingFor(sub, rt); why != "" {
		t.Errorf("the previous pin: %q", why)
	}
	set("")
	if e.lacksClaude(rt) {
		t.Error("an empty label read as without Claude Code")
	}
	rt.imageKnown = false
	if e.lacksClaude(rt) {
		t.Error("an unknown label read as without Claude Code")
	}
}

func wanted(e *Engine) bool {
	on, err := e.claudeWanted()
	if err != nil {
		panic(err)
	}
	return on
}

// Operator runs on Switchboard's own model client, never through Claude Code: a subscription's
// model can't be Operator's (set now, or set before). An Operator proposal can make it the
// project's advisor: the advice runs as a guest agent, not on Operator's client.
func TestClaudeSubNotOperator(t *testing.T) {
	e := newTestEngine(t)
	_, th := claudeSubChat(t, e, "https://api.anthropic.com/v1", "sk-ant-oat01-secret", "open")
	id := th.ModelID
	if _, err := e.SetOperatorSettings(OperatorSettingsPatch{ModelID: &id}); err != errClaudeSubOperator {
		t.Errorf("Operator's model: %v", err)
	}
	if err := e.st.SetSetting(opModelSetting, id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.opModel(); err != errClaudeSubOperator {
		t.Errorf("Operator's model set before: %v", err)
	}
	if err := opKinds["set_project_stage"].check(context.Background(), e, th.ProjectID, map[string]string{"advisor": opStage(store.StageAgent{Model: id})}); err != nil {
		t.Errorf("an Operator proposal can't make a subscription's model a project's advisor: %v", err)
	}
}
