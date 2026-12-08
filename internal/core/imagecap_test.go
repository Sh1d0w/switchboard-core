package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func TestParseImageLimit(t *testing.T) {
	for msg, want := range map[string]int{
		`{"error": {"message": "a request may hold at most 4 images (--vision-max-images); it has 5", "type": "invalid_request_error"}}`: 4,
		`At most 2 image(s) may be provided in one request.`:                                                                             2,
		`messages: a maximum of 100 images may be provided`:                                                                              100,
		`{"error":{"message":"rate limited"}}`:                                                                                           0,
		`at most 4 tools`:                                                                                                                0,
	} {
		if got := parseImageLimit([]byte(msg)); got != want {
			t.Errorf("%q: %d, want %d", msg, got, want)
		}
	}
}

// imgURL / imgAnthropic: an image part of each shape, told apart by n.
func imgURL(n int) string {
	return fmt.Sprintf(`{"type":"image_url","image_url":{"url":"data:image/png;base64,IMG%d"}}`, n)
}
func imgAnthropic(n int) string {
	return fmt.Sprintf(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"IMG%d"}}`, n)
}

// The newest images stay, each older one becomes a note; the other fields keep their bytes
// and order, numbers and markup in the messages come back as they were.
func TestCapImagesChatCompletions(t *testing.T) {
	var parts []string
	for i := 1; i <= 5; i++ {
		parts = append(parts, `{"role":"user","content":[{"type":"text","text":"shot <`+fmt.Sprint(i)+`> & more"},`+imgURL(i)+`]}`)
	}
	body := `{"model":"m","temperature":0.70,"messages":[` + strings.Join(parts, ",") + `],"tools":[{"type":"function"}]}`
	out, n, err := capImages(KindCompatible, "/chat/completions", []byte(body), 4)
	if err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	s := string(out)
	if !strings.HasPrefix(s, `{"model":"m","temperature":0.70,"messages":[`) || !strings.HasSuffix(s, `],"tools":[{"type":"function"}]}`) {
		t.Errorf("other fields changed: %s", s)
	}
	if strings.Contains(s, "IMG1") || !strings.Contains(s, "IMG2") || !strings.Contains(s, "IMG5") {
		t.Errorf("kept the wrong images: %s", s)
	}
	if strings.Count(s, "at most 4 images per request") != 1 || !strings.Contains(s, `shot <1> & more`) {
		t.Errorf("note or text: %s", s)
	}
	var v map[string]any
	if json.Unmarshal(out, &v) != nil {
		t.Fatalf("not JSON: %s", s)
	}
	// within the limit, or on another route: as it was
	if same, n, _ := capImages(KindCompatible, "/chat/completions", []byte(body), 5); n != 0 || string(same) != body {
		t.Errorf("within the limit: %d", n)
	}
	if same, n, _ := capImages(KindCompatible, "/embeddings", []byte(body), 1); n != 0 || string(same) != body {
		t.Errorf("another route: %d", n)
	}
	if out, n, _ := capImages(KindCompatible, "/chat/completions", []byte(body), 0); n != 5 || strings.Contains(string(out), "IMG") {
		t.Errorf("a model that takes none: %d", n)
	}
}

// Anthropic's images inside tool results count and are left out the same way; a tool's
// input that looks like one is the agent's data, left alone.
func TestCapImagesAnthropicToolResults(t *testing.T) {
	body := `{"model":"c","messages":[` +
		`{"role":"user","content":[` + imgAnthropic(1) + `]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[` + imgAnthropic(2) + `]}]},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"b","name":"x","input":` + imgAnthropic(9) + `}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"b","content":[` + imgAnthropic(3) + `]}]}]}`
	out, n, err := capImages(KindAnthropic, "/messages", []byte(body), 1)
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	if s := string(out); strings.Contains(s, "IMG1") || strings.Contains(s, "IMG2") || !strings.Contains(s, "IMG3") || !strings.Contains(s, `"tool_use_id":"a"`) || !strings.Contains(s, "IMG9") {
		t.Errorf("%s", s)
	}
}

// A chat that has read more screenshots than its model takes keeps working: the refused
// request goes again with the newest images only, and the model's requests are capped from
// then on (the server is asked once, not twice).
func TestGatewayLearnsImageLimit(t *testing.T) {
	e := newTestEngine(t)
	var mu sync.Mutex
	var got []string // what the server received
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n := strings.Count(string(b), `"type":"image_url"`); n > 4 {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error": {"message": "a request may hold at most 4 images (--vision-max-images); it has %d", "type": "invalid_request_error"}}`, n)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	t.Cleanup(srv.Close)
	pv, _ := e.st.CreateProvider("Local", KindCompatible, srv.URL+"/v1", "")
	_ = e.st.SyncModels(pv.ID, []string{"vision-mini"}, nil)
	p := &store.Project{Name: "p", DefaultModel: pv.ID + "/vision-mini"}
	_ = e.st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "sub", ModelID: p.DefaultModel}
	_ = e.st.CreateThread(th)
	t.Cleanup(func() { imageLimits.Delete(p.DefaultModel) })
	request := func(images int) string {
		var parts []string
		for i := 1; i <= images; i++ {
			parts = append(parts, imgURL(i))
		}
		return `{"model":"vision-mini","messages":[{"role":"user","content":[{"type":"text","text":"look"},` + strings.Join(parts, ",") + `]}]}`
	}
	send := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		newGateway(e, th.ID).ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
		return rec
	}

	if rec := send(request(5)); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("the fifth image wedged the chat: %d %s", rec.Code, rec.Body)
	}
	if len(got) != 2 || strings.Count(got[1], `"type":"image_url"`) != 4 || strings.Contains(got[1], "IMG1") || !strings.Contains(got[1], "IMG5") {
		t.Fatalf("server saw %d requests; the second: %.300s", len(got), got[len(got)-1])
	}
	if imageLimit(p.DefaultModel) != 4 {
		t.Errorf("limit not learned: %d", imageLimit(p.DefaultModel))
	}
	// from now on capped before it goes
	got = nil
	if rec := send(request(7)); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if len(got) != 1 || strings.Count(got[0], `"type":"image_url"`) != 4 || !strings.Contains(got[0], "IMG7") {
		t.Errorf("server saw %d requests: %.300s", len(got), got)
	}
	// any other refusal passes on whole, untouched and unretried
	got = nil
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, string(b))
		http.Error(w, `{"error":{"message":"context length exceeded"}}`, http.StatusBadRequest)
	}))
	t.Cleanup(other.Close)
	pv2, _ := e.st.CreateProvider("Other", KindCompatible, other.URL+"/v1", "")
	_ = e.st.SyncModels(pv2.ID, []string{"vision-mini"}, nil)
	th2 := &store.Thread{ProjectID: p.ID, Kind: "sub", ModelID: pv2.ID + "/vision-mini"}
	_ = e.st.CreateThread(th2)
	rec := httptest.NewRecorder()
	newGateway(e, th2.ID).ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(request(5))))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "context length exceeded") || len(got) != 1 {
		t.Errorf("%d %s, %d requests", rec.Code, rec.Body, len(got))
	}
}

// roundTripFunc is a transport made of a func.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The image retry lets go of its bodies: once the transport has answered, the request sent
// again (which the response keeps while it streams) holds neither its body nor a way to
// rewind it, and the first request's reader let go of its body when the transport read it.
func TestImageRetryLetsGoOfItsBodies(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":[` + imgURL(1) + `,` + imgURL(2) + `]}]}`)
	var sent []*http.Request
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		sent = append(sent, r)
		if len(sent) == 1 {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`At most 1 image(s) may be provided in one request`)), Request: r}, nil
		}
		if strings.Count(string(b), `"type":"image_url"`) != 1 {
			t.Errorf("sent again with %s", b)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})
	c := &imageCapTransport{base: base, kind: KindCompatible, suffix: "/chat/completions", modelID: "letgo/m", chat: "t", body: body}
	t.Cleanup(func() { imageLimits.Delete("letgo/m") })
	first := &sentBody{b: bytes.Clone(body)}
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	req.Body, req.ContentLength = first, int64(len(body))
	resp, err := c.RoundTrip(req)
	if err != nil || resp.StatusCode != 200 || len(sent) != 2 {
		t.Fatalf("%v %v, %d sent", resp, err, len(sent))
	}
	if first.b != nil {
		t.Error("the first request's reader still holds its body")
	}
	again := resp.Request
	if sb, ok := again.Body.(*sentBody); !ok || sb.b != nil {
		t.Errorf("the request sent again still holds its body (%T)", again.Body)
	}
	if again.GetBody == nil {
		t.Fatal("the request sent again has no GetBody")
	}
	if _, err := again.GetBody(); err == nil {
		t.Error("the request sent again can still rewind its body after the transport answered")
	}
	if c.resent == nil { // (the gateway reads it for the breakdown, then lets go: net.go)
		t.Error("the body sent again isn't there for the breakdown")
	}
}

// A sent body is read once and let go at its end, or when closed while being read (the
// transport's write loop and the proxy's Close run on different goroutines: -race).
func TestGatewaySentBodyLetsGo(t *testing.T) {
	s := &sentBody{b: []byte("hello")}
	if b, _ := io.ReadAll(s); string(b) != "hello" || s.b != nil {
		t.Errorf("read %q, holds %v", b, s.b)
	}
	big := &sentBody{b: make([]byte, 1<<20)}
	done := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, big); close(done) }()
	_ = big.Close()
	<-done
	if big.b != nil {
		t.Error("closed, still held")
	}
	h := &heldBody{b: []byte("again")}
	rc, err := h.open()
	if err != nil {
		t.Fatal(err)
	}
	h.release()
	if b, _ := io.ReadAll(rc); string(b) != "again" { // (a reader opened before the release reads on)
		t.Errorf("read %q", b)
	}
	if _, err := h.open(); err == nil {
		t.Error("opened after the release")
	}
}
