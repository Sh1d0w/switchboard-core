package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// opModel is a model endpoint (OpenAI-compatible SSE) answering with the calls queued, then
// "Done.".
type opModel struct {
	mu    sync.Mutex
	calls [][2]string // name, arguments
}

func (m *opModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.ReadAll(r.Body)
	m.mu.Lock()
	var call *[2]string
	if len(m.calls) > 0 {
		call, m.calls = &m.calls[0], m.calls[1:]
	}
	m.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(v map[string]any) {
		v["id"], v["object"], v["model"] = "c1", "chat.completion.chunk", "m"
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	choice := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	finish := "stop"
	if call != nil {
		send(choice(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "call_1", "type": "function",
			"function": map[string]any{"name": call[0], "arguments": call[1]}}}}, nil))
		finish = "tool_calls"
	} else {
		send(choice(map[string]any{"role": "assistant", "content": "Done."}, nil))
	}
	send(choice(map[string]any{}, finish))
	send(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 400, "completion_tokens": 10}})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// Operator's routes: the snapshot, settings, conversations, messages (429 at the daily cap),
// events, stop, proposals and their answers (409 once answered), deletes; whoami says it's
// served, and writes from web pages are refused.
func TestOperatorRoutes(t *testing.T) {
	_, st, h := newStreamTestAPI(t)
	model := &opModel{}
	srv := httptest.NewServer(model)
	defer srv.Close()
	pv, err := st.CreateProvider("local", "openai-compatible", srv.URL+"/v1", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SyncModels(pv.ID, []string{"m"}, nil)
	yes := true
	_ = st.UpdateModelTest(pv.ID+"/m", func(c *store.Caps) { c.Tools = &yes })
	p := &store.Project{Name: "Harbor Lights"}
	if err := st.CreateProject(p); err != nil {
		t.Fatal(err)
	}
	chat := &store.Thread{ProjectID: p.ID, Kind: "chat", Title: "Booking regression tests", ModelID: pv.ID + "/m", Status: "idle"}
	if err := st.CreateThread(chat); err != nil {
		t.Fatal(err)
	}

	if _, r := do(t, h, "GET", "/api/v1/whoami", "", ""); r["operator"] != true {
		t.Errorf("whoami: %v", r)
	}
	code, snap := do(t, h, "GET", "/api/v1/operator", "", "")
	if code != 200 || snap["settings"].(map[string]any)["model_ok"] != false || len(snap["conversations"].([]any)) != 0 {
		t.Fatalf("snapshot: %d %v", code, snap)
	}
	if code, r := do(t, h, "PUT", "/api/v1/operator/settings", "", `{"model_id": "`+pv.ID+`/m"}`); code != 200 || r["model_ok"] != true || r["model_local"] != true {
		t.Errorf("settings: %d %v", code, r)
	}
	if code, _ := do(t, h, "PUT", "/api/v1/operator/settings", "", `{"daily_cap": -1}`); code != 400 {
		t.Errorf("a negative cap: %d", code)
	}
	if code, _ := do(t, h, "POST", "/api/v1/operator/conversations", "", `{"scope": "pj_missing"}`); code != 400 {
		t.Errorf("an unknown project: %d", code)
	}
	if code, _ := do(t, h, "POST", "/api/v1/operator/conversations", "", `{"scope": "`+p.ID+`", "chat": "th_missing"}`); code != 400 {
		t.Errorf("a chat of no project: %d", code)
	}
	code, conv := do(t, h, "POST", "/api/v1/operator/conversations", "", `{"scope": "`+p.ID+`", "chat": "`+chat.ID+`"}`)
	if code != 200 || conv["scope_name"] != "Harbor Lights" || conv["chat"] != chat.ID {
		t.Fatalf("conversation: %d %v", code, conv)
	}
	id := conv["id"].(string)
	base := "/api/v1/operator/conversations/" + id

	// a turn that proposes a change, then answers
	model.calls = append(model.calls, [2]string{"propose", `{"kind":"set_project_effort","target":"` + p.ID + `","value":"high","note":"Think harder."}`})
	if code, r := do(t, h, "POST", base+"/messages", "", `{"text": "make it think harder"}`); code != 200 || r["ok"] != true {
		t.Fatalf("message: %d %v", code, r)
	}
	idle := func() {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if c, err := st.OpConversation(id); err == nil && !c.Running && strings.Contains(eventsOf(t, h, base+"/events"), "run_finished") {
				return
			}
		}
		t.Fatal("the turn didn't end")
	}
	idle()
	all := eventsOf(t, h, base+"/events")
	for _, want := range []string{`"type":"user_message"`, `"type":"op_proposal"`, `"text":"Done."`, `"thread_id":"` + id + `"`, `"project_id":"` + p.ID + `"`} {
		if !strings.Contains(all, want) {
			t.Errorf("events lack %s", want)
		}
	}
	var every, page []store.Event
	_ = json.Unmarshal([]byte(all), &every)
	_ = json.Unmarshal([]byte(eventsOf(t, h, base+"/events?last=2")), &page)
	if len(every) < 4 || len(page) != 2 || page[0].ID != every[len(every)-2].ID || page[1].ID != every[len(every)-1].ID {
		t.Errorf("last=2: %+v", page)
	}
	_ = json.Unmarshal([]byte(eventsOf(t, h, fmt.Sprintf("%s/events?before=%d&last=1", base, every[1].ID))), &page)
	if len(page) != 1 || page[0].ID != every[0].ID {
		t.Errorf("before: %+v", page)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/operator/proposals?state=waiting", nil))
	var props []map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &props)
	if len(props) != 1 || props[0]["title"] != "Change Harbor Lights · Default effort" || props[0]["note"] != "Think harder." {
		t.Fatalf("proposals: %s", rec.Body.String())
	}
	answer := "/api/v1/operator/proposals/" + props[0]["id"].(string) + "/answer"
	if code, _ := do(t, h, "POST", answer, "", `{"answer": "sure"}`); code != 400 {
		t.Errorf("a bad answer: %d", code)
	}
	if code, r := do(t, h, "POST", answer, "", `{"answer": "approve"}`); code != 200 || r["state"] != "applied" {
		t.Errorf("approve: %d %v", code, r)
	}
	if cur, _ := st.Project(p.ID); cur.DefaultEffort != "high" {
		t.Errorf("not applied: %q", cur.DefaultEffort)
	}
	if code, _ := do(t, h, "POST", answer, "", `{"answer": "deny"}`); code != 409 {
		t.Errorf("answered twice: %d", code)
	}
	if code, _ := do(t, h, "POST", "/api/v1/operator/proposals/opp_missing/answer", "", `{"answer": "deny"}`); code != 404 {
		t.Errorf("a missing proposal: %d", code)
	}
	_, snap = do(t, h, "GET", "/api/v1/operator", "", "")
	if last, _ := snap["last_event"].(float64); last < 5 || len(snap["conversations"].([]any)) != 1 {
		t.Errorf("snapshot: %v", snap)
	}

	// the daily cap: 429
	if code, _ := do(t, h, "PUT", "/api/v1/operator/settings", "", `{"daily_cap": 1}`); code != 200 {
		t.Fatal("cap")
	}
	if code, r := do(t, h, "POST", base+"/messages", "", `{"text": "again"}`); code != 429 || !strings.Contains(fmt.Sprint(r["error"]), "daily cap") {
		t.Errorf("over the cap: %d %v", code, r)
	}
	if code, r := do(t, h, "POST", base+"/stop", "", ""); code != 200 || r["ok"] != true {
		t.Errorf("stop: %d", code)
	}

	// writes from a web page are refused
	req := httptest.NewRequest("POST", "/api/v1/operator/conversations", strings.NewReader(`{"scope": ""}`))
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Errorf("cross-site: %d", rec.Code)
	}

	// none of it is in the chats' lists, a chat's events or the stream
	proposal := props[0]["id"].(string)
	for _, path := range []string{"/api/v1/threads", "/api/v1/inbox", "/api/v1/threads/" + chat.ID + "/events"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		body := rec.Body.String()
		if rec.Code != 200 || strings.Contains(body, id) || strings.Contains(body, proposal) || strings.Contains(body, "make it think harder") {
			t.Errorf("%s: %d %s", path, rec.Code, body)
		}
	}
	if !strings.Contains(eventsOf(t, h, "/api/v1/threads"), chat.ID) {
		t.Error("the chat isn't listed")
	}
	if chats := streamUntilReady(t, h, "/api/v1/stream?since=0"); strings.Contains(chats, id) || strings.Contains(chats, proposal) || strings.Contains(chats, `"type":"op_`) {
		t.Errorf("the chats' stream: %s", chats)
	}
	if ops := streamUntilReady(t, h, "/api/v1/operator/stream?since=0"); !strings.Contains(ops, `"type":"op_conversation"`) || !strings.Contains(ops, `"type":"assistant_text"`) {
		t.Errorf("Operator's stream: %.500s", ops)
	}

	// deletes
	if code, _ := do(t, h, "DELETE", base, "", ""); code != 200 {
		t.Errorf("delete: %d", code)
	}
	if code, _ := do(t, h, "GET", base+"/events", "", ""); code != 404 {
		t.Errorf("events of a deleted conversation: %d", code)
	}
	_, _ = do(t, h, "POST", "/api/v1/operator/conversations", "", `{"scope": ""}`)
	if code, _ := do(t, h, "DELETE", "/api/v1/operator/conversations", "", ""); code != 200 {
		t.Errorf("delete all: %d", code)
	}
	if _, snap := do(t, h, "GET", "/api/v1/operator", "", ""); len(snap["conversations"].([]any)) != 0 {
		t.Errorf("left: %v", snap["conversations"])
	}
}

func eventsOf(t *testing.T, h http.Handler, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	if rec.Code != 200 {
		t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// streamUntilReady is what a stream replays before it says ready.
func streamUntilReady(t *testing.T, h http.Handler, path string) string {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+path, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var b strings.Builder
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "event: ready") {
			return b.String()
		}
		b.WriteString(sc.Text() + "\n")
	}
	t.Fatalf("%s: no ready", path)
	return ""
}
