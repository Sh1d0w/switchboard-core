package core

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// An HTTP/2 vendor that sends GOAWAY now and then (every third answer says "Connection:
// close": the server finishes that stream and refuses new ones on the connection). The
// transport sends the requests it couldn't start there again, on a new connection: with
// the body's GetBody that is the whole body again, never an empty one (the closed reader)
// and never a "cannot retry … define Request.GetBody" failure. Many requests at once, so
// some race a connection that is going away. (Run with -race.)
func TestGatewayResendsTheWholeBodyAfterGoAway(t *testing.T) {
	pad := strings.Repeat("p", 64<<10)
	var answered, conns atomic.Int64
	var mu sync.Mutex
	var bad []string
	note := func(f string, a ...any) {
		mu.Lock()
		if len(bad) < 20 {
			bad = append(bad, fmt.Sprintf(f, a...))
		}
		mu.Unlock()
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		switch {
		case r.ProtoMajor != 2:
			note("not HTTP/2: %s", r.Proto)
		case err != nil || int64(len(b)) != r.ContentLength:
			note("a body of %d bytes for Content-Length %d (%v)", len(b), r.ContentLength, err)
		case json.Unmarshal(b, &req) != nil || len(req.Messages) != 1 || !strings.HasSuffix(req.Messages[0].Content, pad):
			note("a body that isn't the one sent: %.80q", b)
		}
		if answered.Add(1)%3 == 0 {
			w.Header().Set("Connection", "close") // (HTTP/2: a GOAWAY)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":1}}`)
	}))
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	e, th := breakdownSetup(t, KindCompatible, srv.URL+"/v1", 200_000)
	// the transport, counting the connections each request was given: more than one is a resend
	var resends atomic.Int64
	vendor := srv.Client().Transport
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var got atomic.Int64
		r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { got.Add(1) }}))
		resp, err := vendor.RoundTrip(r)
		if n := got.Load(); n > 1 {
			resends.Add(n - 1)
		}
		return resp, err
	})

	const workers, each = 12, 30
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gw := newGateway(e, th.ID) // (one per worker: a gateway lets a chat send 4 at once)
			gw.base = base
			for i := range each {
				body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"msg-%d-%d-%s"}]}`, w, i, pad)
				rec := httptest.NewRecorder()
				gw.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
				if rec.Code != 200 {
					note("%d: %.200s", rec.Code, rec.Body)
				}
			}
		}()
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	for _, b := range bad {
		t.Error(b)
	}
	if n := answered.Load(); n < workers*each {
		t.Errorf("the vendor answered %d requests, want at least %d", n, workers*each)
	}
	if c := conns.Load(); c < 10 {
		t.Errorf("only %d connections: the GOAWAYs didn't happen", c)
	}
	if resends.Load() == 0 {
		t.Error("no request was sent again: the test didn't exercise the resend")
	}
	t.Logf("%d connections, %d resends", conns.Load(), resends.Load())
}
