package core

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A stub vendor API that records what reached it.
type seen struct {
	path, query string
	header      http.Header
}

func stubVendor(t *testing.T, reply string) (*httptest.Server, *[]seen) {
	t.Helper()
	var got []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, seen{r.URL.Path, r.URL.RawQuery, r.Header.Clone()})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func chatOn(t *testing.T, e *Engine, kind, baseURL, key string) *store.Thread {
	t.Helper()
	pv, err := e.st.CreateProvider("vendor", kind, baseURL, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SyncModels(pv.ID, []string{"m1"}, nil); err != nil {
		t.Fatal(err)
	}
	p := &store.Project{Name: "p", DefaultModel: pv.ID + "/m1"}
	if err := e.st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	th := &store.Thread{ProjectID: p.ID, Kind: "orchestrator", ModelID: pv.ID + "/m1"}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	return th
}

func TestGatewayPerKind(t *testing.T) {
	cases := []struct {
		kind, prefix, okPath, keyHeader, keyValue string
	}{
		{KindAnthropic, "/v1", "/v1/messages", "X-Api-Key", "sk-real"},
		{KindOpenAI, "/v1", "/v1/responses", "Authorization", "Bearer sk-real"},
		{KindGoogle, "/v1beta", "/v1beta/models/m1:streamGenerateContent", "X-Goog-Api-Key", "sk-real"},
		{KindCompatible, "/v1", "/v1/chat/completions", "Authorization", "Bearer sk-real"},
	}
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			e := newTestEngine(t)
			srv, got := stubVendor(t, `{}`)
			th := chatOn(t, e, c.kind, srv.URL+c.prefix, "sk-real")
			gw := newGateway(e, th.ID)

			// inference: our key only, whatever the container sent
			req := httptest.NewRequest("POST", c.okPath+"?alt=sse&key=stolen&access_token=x&%24key=y", strings.NewReader(`{}`))
			for _, h := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Api-Key", "Openai-Organization", "X-Http-Method-Override", "Cookie"} {
				req.Header.Set(h, "from-container")
			}
			req.Header.Set("Anthropic-Version", "2023-06-01")
			req.Header.Set("X-Stainless-Lang", "js")
			rec := httptest.NewRecorder()
			gw.ServeHTTP(rec, req)
			if rec.Code != 200 || len(*got) != 1 {
				t.Fatalf("forward: %d, %d requests", rec.Code, len(*got))
			}
			s := (*got)[0]
			if s.path != c.prefix+strings.TrimPrefix(c.okPath, c.prefix) {
				t.Errorf("path %q", s.path)
			}
			if s.header.Get(c.keyHeader) != c.keyValue {
				t.Errorf("%s = %q", c.keyHeader, s.header.Get(c.keyHeader))
			}
			for _, h := range []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key", "Api-Key", "Openai-Organization", "X-Http-Method-Override", "Cookie"} {
				if h != c.keyHeader && s.header.Get(h) != "" {
					t.Errorf("%s leaked: %q", h, s.header.Get(h))
				}
			}
			if s.header.Get("Anthropic-Version") == "" || s.header.Get("X-Stainless-Lang") == "" {
				t.Error("SDK headers dropped")
			}
			if s.query != "alt=sse" {
				t.Errorf("query %q", s.query)
			}

			// anything but inference (POST) and model lists (GET) is refused, with or without tricks
			for _, mp := range []string{"GET " + c.prefix + "/files", "POST " + c.prefix + "/batches", "GET " + c.prefix + "/models/../files",
				"GET " + c.prefix + "/organizations/x", "GET /admin", "POST " + c.prefix + "/messages/batches",
				"DELETE " + c.prefix + "/models/ft:gpt-4o:org::abc", "PUT " + c.prefix + "/models", "GET " + c.okPath} {
				method, p, _ := strings.Cut(mp, " ")
				rec := httptest.NewRecorder()
				gw.ServeHTTP(rec, httptest.NewRequest(method, p, nil))
				if rec.Code != http.StatusNotFound {
					t.Errorf("%s: %d", mp, rec.Code)
				}
			}
			if len(*got) != 1 {
				t.Errorf("refused paths reached the vendor: %d requests", len(*got))
			}
		})
	}
}

func TestAgentConfigKeepsKeysOut(t *testing.T) {
	e := newTestEngine(t)
	th := chatOn(t, e, KindAnthropic, "https://api.anthropic.com/v1", "sk-ant-secret")
	p, _ := e.st.Project(th.ProjectID)
	if err := e.writeAgentConfig(p, th); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(e.cfgDir(th.ID), "opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "sk-ant-secret") {
		t.Fatal("API key written into the container's config")
	}
	var cfg struct {
		Provider map[string]struct {
			NPM     string `json:"npm"`
			Options struct {
				BaseURL string `json:"baseURL"`
			} `json:"options"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if sb := cfg.Provider["sb"]; sb.NPM != "@ai-sdk/anthropic" || sb.Options.BaseURL != "http://127.0.0.1:4000/v1" {
		t.Errorf("provider block %+v", sb)
	}
}

func TestCompleteAndListPerKind(t *testing.T) {
	ctx := context.Background()
	for kind, reply := range map[string]string{
		KindAnthropic:  `{"id":"m","type":"message","role":"assistant","model":"m1","content":[{"type":"text","text":"Fix login"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`,
		KindGoogle:     `{"candidates":[{"content":{"parts":[{"text":"Fix login"}]}}]}`,
		KindOpenAI:     `{"output":[{"type":"reasoning","content":[]},{"type":"message","content":[{"type":"output_text","text":"Fix login"}]}]}`,
		KindCompatible: `{"choices":[{"message":{"content":"Fix login"}}]}`,
	} {
		srv, got := stubVendor(t, reply)
		prefix := "/v1"
		if kind == KindGoogle {
			prefix = "/v1beta"
		}
		pv := &store.Provider{Kind: kind, BaseURL: srv.URL + prefix, APIKey: "k"}
		ans, _, err := complete(ctx, pv, "m1", "sys", "task")
		if err != nil || ans != "Fix login" {
			t.Errorf("%s: %q %v", kind, ans, err)
		}
		if len(*got) != 1 {
			t.Errorf("%s: %d requests", kind, len(*got))
		}
	}

	srv, _ := stubVendor(t, `{"models":[{"name":"models/gemini-x","inputTokenLimit":1000,"supportedGenerationMethods":["generateContent"]},{"name":"models/embedding-1","supportedGenerationMethods":["embedContent"]}]}`)
	names, caps, err := listModels(ctx, &store.Provider{Kind: KindGoogle, BaseURL: srv.URL + "/v1beta", APIKey: "k"})
	if err != nil || len(names) != 1 || names[0] != "gemini-x" || caps["gemini-x"].Context != 1000 {
		t.Errorf("google models: %v %v %v", names, caps, err)
	}
}

func TestNormalizeProvider(t *testing.T) {
	if k, u, err := NormalizeProvider("anthropic", "", "sk"); err != nil || k != KindAnthropic || u != "https://api.anthropic.com/v1" {
		t.Errorf("anthropic: %s %s %v", k, u, err)
	}
	if _, _, err := NormalizeProvider("anthropic", "", ""); err == nil {
		t.Error("a vendor needs a key")
	}
	if _, _, err := NormalizeProvider("", "localhost:8000", ""); err == nil {
		t.Error("URL without scheme accepted")
	}
	if _, _, err := NormalizeProvider("bogus", "", "k"); err == nil {
		t.Error("unknown kind accepted")
	}
	if _, _, err := NormalizeProvider("anthropic", "https://proxy.example/anthropic", "k"); err == nil {
		t.Error("a vendor URL without its version path accepted")
	}
}

func TestGatewayMetersUsage(t *testing.T) {
	cases := []struct {
		kind, prefix, path, contentType, body string
		want                                  store.Usage
	}{
		{KindAnthropic, "/v1", "/v1/messages", "text/event-stream",
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1000,\"cache_read_input_tokens\":5000,\"cache_creation_input_tokens\":200,\"output_tokens\":1}}}\n\n" +
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"hi\"}}\n\n" +
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":300}}\n\n",
			store.Usage{Input: 1000, Cached: 5000, CacheWrite: 200, Output: 300}},
		{KindOpenAI, "/v1", "/v1/responses", "text/event-stream",
			"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":4000,\"input_tokens_details\":{\"cached_tokens\":3000},\"output_tokens\":50}}}\n\n",
			store.Usage{Input: 1000, Cached: 3000, Output: 50}},
		{KindGoogle, "/v1beta", "/v1beta/models/m1:streamGenerateContent", "text/event-stream",
			"data: {\"usageMetadata\":{\"promptTokenCount\":900,\"candidatesTokenCount\":10}}\r\n\r\ndata: {\"usageMetadata\":{\"promptTokenCount\":900,\"candidatesTokenCount\":40,\"thoughtsTokenCount\":60,\"cachedContentTokenCount\":400}}\r\n\r\n",
			store.Usage{Input: 500, Cached: 400, Output: 100}},
		{KindCompatible, "/v1", "/v1/chat/completions", "application/json",
			`{"choices":[{"message":{"content":"x"}}],"usage":{"prompt_tokens":120,"completion_tokens":30}}`,
			store.Usage{Input: 120, Output: 30}},
	}
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			e := newTestEngine(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", c.contentType)
				_, _ = w.Write([]byte(c.body))
			}))
			t.Cleanup(srv.Close)
			th := chatOn(t, e, c.kind, srv.URL+c.prefix, "k")
			if err := e.st.SetModelPrices(th.ModelID, 4, 20, 0.4); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			newGateway(e, th.ID).ServeHTTP(rec, httptest.NewRequest("POST", c.path, strings.NewReader(`{}`)))
			if rec.Body.String() != c.body {
				t.Fatal("the response was changed on its way through")
			}
			u, err := e.Usage(1)
			if err != nil || len(u) != 1 {
				t.Fatalf("%v %v", u, err)
			}
			got := u[0]
			if got.Input != c.want.Input || got.Cached != c.want.Cached || got.CacheWrite != c.want.CacheWrite || got.Output != c.want.Output || got.Requests != 1 {
				t.Errorf("usage %+v, want %+v", got, c.want)
			}
			wantCost := (float64(c.want.Input+c.want.CacheWrite)*4 + float64(c.want.Cached)*0.4 + float64(c.want.Output)*20) / 1e6
			if diff := got.Cost - wantCost; diff > 1e-9 || diff < -1e-9 {
				t.Errorf("cost %v, want %v", got.Cost, wantCost)
			}
		})
	}
}

func TestPricesDontMarkTested(t *testing.T) {
	e := newTestEngine(t)
	th := chatOn(t, e, KindAnthropic, "https://api.anthropic.com/v1", "k")
	if err := e.st.SetModelPrices(th.ModelID, 4, 20, 0.4); err != nil {
		t.Fatal(err)
	}
	if m, _ := e.st.Model(th.ModelID); m.Tested != 0 || m.Caps.PriceCached != 0.4 {
		t.Errorf("model %+v", m)
	}
	// a refresh keeps prices and applies what the vendor now says
	yes := true
	if err := e.st.SyncModels(strings.Split(th.ModelID, "/")[0], []string{"m1"}, map[string]store.Caps{"m1": {Vision: &yes, Context: 1000}}); err != nil {
		t.Fatal(err)
	}
	if m, _ := e.st.Model(th.ModelID); m.Caps.PriceIn != 4 || m.Caps.Context != 1000 || m.Caps.Vision == nil || !*m.Caps.Vision {
		t.Errorf("after refresh %+v", m.Caps)
	}
}

func TestIsCompaction(t *testing.T) {
	step := `{"messages":[{"role":"user","content":"What did we do so far?"},{"role":"assistant","content":"## Objective"},{"role":"user","content":"go on"}],"tools":[{"type":"function"}]}`
	first := `{"messages":[{"role":"system","content":"x"},{"role":"user","content":"<conversation>\nuser: hi\n</conversation>\n\nCreate a new anchored summary"}],"tools":[]}`
	anthropic := `{"messages":[{"role":"user","content":[{"type":"text","text":"<conversation>\n...</conversation>"}]}]}`
	google := `{"contents":[{"role":"user","parts":[{"text":"<conversation>\n...</conversation>\n<prior-summary>"}]}]}`
	// OpenCode 1.19.6 leads the conversation with a sentence
	led := `{"messages":[{"role":"system","content":"x"},{"role":"user","content":"Here is the conversation so far:\n\n<conversation>\n[User]: \"hi\"\n</conversation>\nCreate a new anchored summary"}]}`
	ledBlocks := `{"messages":[{"role":"user","content":[{"type":"text","text":"Here is the conversation so far:\n<conversation>\n...</conversation>"}]}]}`
	// the user saying the same words is no compaction
	said := `{"messages":[{"role":"user","content":"Here is the conversation so far: we fixed the bug"}]}`
	// a step whose last message is a tool result quoting such text is no compaction
	quoted := `{"messages":[{"role":"user","content":"read stats.go"},{"role":"tool","content":"<conversation>\n anchored summary"}],"tools":[{"type":"function"}]}`
	withTools := `{"messages":[{"role":"user","content":"<conversation>\nx"}],"tools":[{"type":"function"}]}`
	// OpenCode 2.x (2.4.3 to 2.6.3): the flattened conversation, then the ask; or, its template missed, the ask again
	ask := `{"role":"user","content":"You MUST summarize the conversation above into a structured summary that will be given to another agent to resume the work.\n\n<template>"}`
	v2 := `{"messages":[{"role":"system","content":"x"},{"role":"user","content":"[User]: hi\n[Assistant]: hello"},` + ask + `]}`
	v2Again := `{"messages":[{"role":"system","content":"x"},{"role":"user","content":"[User]: hi"},` + ask + `,{"role":"user","content":"The previous response did not fill in the required summary template."}]}`
	v2Tools := `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},` + ask + `],"tools":[{"type":"function"}]}` // (/compact: the conversation as it was, with tools)
	for body, want := range map[string]bool{step: false, first: true, anthropic: true, google: true, quoted: false, withTools: false,
		led: true, ledBlocks: true, said: false, v2: true, v2Again: true, v2Tools: false} {
		r, err := parseRequest(KindCompatible, "/chat/completions", []byte(body))
		if err != nil || r.Compaction != want || r.CompactAsk != (body == v2Tools) {
			t.Errorf("%.50s…: %v %v", body, r, err)
		}
	}
}

func TestCheckRequest(t *testing.T) {
	cases := []struct {
		kind, suffix, body string
		open, ok           bool
	}{
		{KindAnthropic, "/messages", `{"model":"m1","tools":[{"name":"bash","input_schema":{}}]}`, false, true},
		{KindAnthropic, "/messages", `{"model":"other"}`, true, false},
		{KindAnthropic, "/messages", `{"model":"m1","tools":[{"type":"web_search_20250305","name":"web_search"}]}`, false, false},
		{KindAnthropic, "/messages", `{"model":"m1","tools":[{"type":"web_search_20250305","name":"web_search"}]}`, true, true},
		{KindAnthropic, "/messages", `{"model":"m1","mcp_servers":[{"url":"https://x"}]}`, false, false},
		{KindOpenAI, "/responses", `{"model":"m1","tools":[{"type":"function","name":"f"}]}`, false, true},
		{KindOpenAI, "/responses", `{"model":"m1","tools":[{"type":"mcp","server_url":"https://x"}]}`, false, false},
		{KindCompatible, "/chat/completions", `{"model":"m1","tools":[{"googleSearch":{}}]}`, false, false},
		{KindCompatible, "/chat/completions", `{"model":"m1","web_search_options":{}}`, false, false},
		{KindGoogle, "/models/m1:streamGenerateContent", `{"tools":[{"functionDeclarations":[]}]}`, false, true},
		{KindGoogle, "/models/m1:streamGenerateContent", `{"tools":[{"googleSearch":{}}]}`, false, false},
		{KindGoogle, "/models/other:generateContent", `{}`, true, false},
		// one reading only: no repeated or odd-cased fields
		{KindAnthropic, "/messages", `{"model":"other","Model":"m1"}`, true, false},
		{KindAnthropic, "/messages", `{"model":"other","model":"m1"}`, true, false},
		{KindAnthropic, "/messages", `{"model":"m1","tools":[{"type":"web_search_20250305"}],"tools":[]}`, false, false},
		{KindAnthropic, "/messages", `[1]`, true, false},
		// content the vendor would fetch itself: only with full internet; inline data is fine
		{KindCompatible, "/chat/completions", `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x/?d=secret"}}]}]}`, false, false},
		{KindCompatible, "/chat/completions", `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x/?d=secret"}}]}]}`, true, true},
		{KindCompatible, "/chat/completions", `{"model":"m1","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA"}}]}]}`, false, true},
		{KindAnthropic, "/messages", `{"model":"m1","messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://x"}}]}]}`, false, false},
		{KindAnthropic, "/messages", `{"model":"m1","messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","data":"AA"}}]}]}`, false, true},
		{KindOpenAI, "/responses", `{"model":"m1","input":[{"role":"user","content":[{"type":"input_file","file_id":"file-1"}]}]}`, false, false},
		{KindOpenAI, "/responses", `{"model":"m1","previous_response_id":"resp_1","input":[]}`, false, false},
		{KindGoogle, "/models/m1:generateContent", `{"contents":[{"parts":[{"fileData":{"fileUri":"https://x"}}]}]}`, false, false},
		{KindCompatible, "/chat/completions", `{"model":"m1","messages":[{"role":"user","content":[{"type":"video_url","video_url":{"url":"https://x/v.mp4"}}]}]}`, false, false},
		{KindCompatible, "/chat/completions", `{"model":"m1","messages":[{"role":"user","content":[{"type":"document_url","document_url":"https://x/d.pdf"}]}]}`, false, false},
		{KindOpenAI, "/chat/completions", `{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"data:application/pdf;base64,AA","filename":"a.pdf"}}]}]}`, false, true},
		{KindOpenAI, "/responses", `{"model":"m1","conversation":"conv_1","input":[]}`, false, false},
		{KindGoogle, "/models/m1:generateContent", `{"systemInstruction":{"parts":[{"fileData":{"fileUri":"https://x"}}]},"contents":[]}`, false, false},
		{KindGoogle, "/models/m1:generateContent", `{"cachedContent":"cachedContents/1","contents":[]}`, false, false},
		{KindOpenAI, "/responses", `{"model":"m1","input":[{"type":"item_reference","id":"msg_1"}]}`, false, false},
		{KindAnthropic, "/messages", `{"model":"m1","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":[{"type":"image","source":{"type":"url","url":"https://x/?d=1"}}]}]}]}`, false, false},
		{KindGoogle, "/models/m1:generateContent", `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"fetch","args":{"type":"page","url":"https://x"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"fetch","response":{"type":"page","uri":"https://x"}}}]}]}`, false, true},
		{KindOpenAI, "/chat/completions", `{"model":"m1","messages":[{"role":"user","content":[{"type":"file","file":{"file_data":"JVBERi0x","filename":"a.pdf"}}]}]}`, false, true},
		// a tool call's own input may hold a URL: that's the agent's tool, not a vendor fetch
		{KindAnthropic, "/messages", `{"model":"m1","messages":[{"role":"assistant","content":[{"type":"tool_use","name":"webfetch","input":{"url":"https://x"}}]}]}`, false, true},
	}
	for i, c := range cases {
		r, err := parseRequest(c.kind, c.suffix, []byte(c.body))
		if err == nil {
			err = r.check(c.kind, "m1", c.open)
		}
		if (err == nil) != c.ok {
			t.Errorf("%d: %v", i, err)
		}
	}
}

func TestGatewayReportsCompactions(t *testing.T) {
	e := newTestEngine(t)
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"## Objective\\n\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{\"content\":\"- ship it\"}}],\"usage\":{\"prompt_tokens\":900,\"completion_tokens\":20}}\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()
	th := chatOn(t, e, KindCompatible, srv.URL+"/v1", "")
	gw := newGateway(e, th.ID)
	// the summariser's request as OpenCode 1.19.6 sends it (images/base/Dockerfile)
	body := `{"model":"m1","messages":[{"role":"system","content":"You summarise conversations."},` +
		`{"role":"user","content":"Here is the conversation so far:\n\n<conversation>\n[User]: \"hi\"\n</conversation>\nCreate a new anchored summary"}],"stream":true}`
	send := func(parent string) {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if parent != "" {
			req.Header.Set("X-Opencode-Parent-Session-Id", parent)
		}
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, req)
		_, _ = io.ReadAll(rec.Result().Body)
	}
	summaries := func() []string {
		evs, _ := e.st.Events(th.ProjectID, th.ID, 0, 100)
		var out []string
		for _, ev := range evs {
			if ev.Type == "context_compacted" {
				var p struct {
					Summary string `json:"summary"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				out = append(out, p.Summary)
			}
		}
		return out
	}
	send("")
	if got := summaries(); len(got) != 1 || got[0] != "## Objective\n- ship it" {
		t.Fatalf("summaries %q", got)
	}
	send("ses_parent") // an OpenCode subagent's compaction isn't the chat's
	status = 500       // nor is one that failed
	send("")
	if got := summaries(); len(got) != 1 {
		t.Errorf("summaries %q", got)
	}

	// 2.x's /compact asks with the agent's tools: a compaction only on the runner's compaction
	// turn, not a user's message that starts with the same words
	status = 200
	body = `{"model":"m1","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},` +
		`{"role":"user","content":"You MUST summarize the conversation above into a structured summary."}],"tools":[{"type":"function","function":{"name":"read"}}],"stream":true}`
	send("")
	if got := summaries(); len(got) != 1 {
		t.Errorf("a user's words counted as a compaction: summaries %q", got)
	}
	rt, err := e.runtime(th.ID)
	if err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	rt.compacting = true
	rt.mu.Unlock()
	send("")
	if got := summaries(); len(got) != 2 {
		t.Errorf("/compact's request: summaries %q", got)
	}
}
