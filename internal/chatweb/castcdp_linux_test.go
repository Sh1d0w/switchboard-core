package chatweb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// castChrome is a Chrome for the cast's own session: one page (T1), announced on every
// connection; each connection's session on it is S<n>; hold says which calls get no answer.
// It notes every call as "method@session#connection".
type castChrome struct {
	t     *testing.T
	srv   *httptest.Server
	hold  func(method string) bool
	mu    sync.Mutex
	calls []string
	raws  []string // each call's message as it came
	conns []net.Conn
	// answer, when it gives one, is a call's result (take control's tests)
	answer func(method string) any
}

func newCastChrome(t *testing.T, hold func(string) bool) *castChrome {
	f := &castChrome{t: t, hold: hold}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /json/version", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "HeadlessChrome/159.0.8154.59",
			"webSocketDebuggerUrl": "ws://" + strings.TrimPrefix(f.srv.URL, "http://") + "/devtools/browser/abc"})
	})
	mux.HandleFunc("GET /devtools/browser/abc", func(w http.ResponseWriter, r *http.Request) {
		c, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		f.mu.Lock()
		f.conns = append(f.conns, c)
		n := len(f.conns)
		f.mu.Unlock()
		brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + wsAccept(r.Header.Get("Sec-WebSocket-Key")) + "\r\n\r\n")
		brw.Flush()
		var wmu sync.Mutex
		send := func(v any) {
			b, _ := json.Marshal(v)
			wmu.Lock()
			serverFrame(c, opText, true, b)
			wmu.Unlock()
		}
		for {
			op, p, err := readClientFrame(brw.Reader)
			if err != nil || op == opClose {
				return
			}
			var req struct {
				ID        int64  `json:"id"`
				Method    string `json:"method"`
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(p, &req) != nil {
				return
			}
			f.mu.Lock()
			f.calls = append(f.calls, fmt.Sprintf("%s@%s#%d", req.Method, req.SessionID, n))
			f.raws = append(f.raws, string(p))
			answer := f.answer
			f.mu.Unlock()
			if f.hold != nil && f.hold(req.Method) {
				continue
			}
			var result any = map[string]any{}
			switch req.Method {
			case "Target.setDiscoverTargets":
				send(map[string]any{"method": "Target.targetCreated", "params": map[string]any{"targetInfo": map[string]any{
					"targetId": "T1", "type": "page", "url": "about:blank", "title": ""}}})
			case "Target.attachToTarget":
				result = map[string]string{"sessionId": fmt.Sprintf("S%d", n)}
			case "Runtime.evaluate", "Page.captureScreenshot":
				result = map[string]any{"result": map[string]any{"type": "undefined"}}
			}
			if answer != nil {
				if r := answer(req.Method); r != nil {
					result = r
				}
			}
			send(map[string]any{"id": req.ID, "result": result})
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *castChrome) addr() string { return strings.TrimPrefix(f.srv.URL, "http://") }

// seen: the calls so far of these methods, in order.
func (f *castChrome) seen(methods ...string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		for _, m := range methods {
			if strings.HasPrefix(c, m+"@") {
				out = append(out, c)
			}
		}
	}
	return out
}

// drop ends Chrome's connections (Chrome restarting its DevTools side, a lost socket).
func (f *castChrome) drop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		c.Close()
	}
}

func watchView(t *testing.T, v *browserView) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = v.hub.Watch(ctx, &recBuf{}, nil); close(done) }()
	return func() { cancel(); <-done }
}

// A start whose answer doesn't come in time may have started the screencast all the same:
// the cast's stop is sent whatever start said, so a Chrome that started late doesn't send
// frames to nobody.
func TestCastStopsWhatItStarted(t *testing.T) {
	was := callWait
	callWait = time.Second
	t.Cleanup(func() { callWait = was })
	f := newCastChrome(t, func(m string) bool { return m == "Page.startScreencast" })
	v := newBrowserView("159.0.8154.59", 1280, 800)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go v.run(ctx, f.addr())
	stop := watchView(t, v)
	waitFor(t, "the start", func() bool { return len(f.seen("Page.startScreencast")) == 1 })
	time.Sleep(callWait + 300*time.Millisecond) // (its answer never comes)
	stop()
	waitFor(t, "the stop", func() bool { return len(f.seen("Page.stopScreencast")) == 1 })
	if got := f.seen("Page.stopScreencast"); got[0] != "Page.stopScreencast@S1#1" {
		t.Errorf("stopped %v", got)
	}
}

// A viewer leaving and another joining: one capture at a time, so the first's stop lands
// before the second's start, never after it (a still picture until the page changed). The
// hub starts the next capture as the last one's viewer leaves; here the two overlap
// outright, the second started while the first still runs.
func TestCaptureOneAtATime(t *testing.T) {
	f := newCastChrome(t, nil)
	v := newBrowserView("159.0.8154.59", 1280, 800)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go v.run(ctx, f.addr())
	waitFor(t, "the page", func() bool { return v.castTarget() == "T1" })
	ctx1, end1 := context.WithCancel(ctx)
	done1 := make(chan struct{})
	go func() { v.capture(ctx1, 1); close(done1) }()
	waitFor(t, "the first start", func() bool { return len(f.seen("Page.startScreencast")) == 1 })
	ctx2, end2 := context.WithCancel(ctx)
	done2 := make(chan struct{})
	go func() { v.capture(ctx2, 2); close(done2) }()
	time.Sleep(time.Second)
	if got := f.seen("Page.startScreencast", "Page.stopScreencast"); len(got) != 1 {
		t.Fatalf("two captures at once: %v", got)
	}
	end1()
	<-done1
	waitFor(t, "the second start", func() bool { return len(f.seen("Page.startScreencast")) == 2 })
	end2()
	<-done2
	waitFor(t, "the second stop", func() bool { return len(f.seen("Page.stopScreencast")) == 2 })
	got := f.seen("Page.startScreencast", "Page.stopScreencast")
	if strings.Join(got, " ") != "Page.startScreencast@S1#1 Page.stopScreencast@S1#1 Page.startScreencast@S1#1 Page.stopScreencast@S1#1" {
		t.Errorf("%v", got)
	}
}

// Chrome's connection lost: what the view knew of it goes with it (its pages, its sessions
// on them, the cast's); the next connection's discovery says the pages, the cast attaches
// anew (not with the old connection's session) and shows the page again.
func TestReconnectStartsAfresh(t *testing.T) {
	f := newCastChrome(t, nil)
	v := newBrowserView("159.0.8154.59", 1280, 800)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go v.run(ctx, f.addr())
	stop := watchView(t, v)
	defer stop()
	waitFor(t, "the cast", func() bool { return len(f.seen("Page.startScreencast")) == 1 })
	f.drop()
	waitFor(t, "the view cleared", func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.sess == nil && len(v.targets) == 0 && v.cast.sid == ""
	})
	waitFor(t, "the cast again", func() bool { return len(f.seen("Page.startScreencast")) == 2 })
	if got := f.seen("Target.attachToTarget", "Page.startScreencast"); strings.Join(got, " ") !=
		"Target.attachToTarget@#1 Page.startScreencast@S1#1 Target.attachToTarget@#2 Page.startScreencast@S2#2" {
		t.Errorf("%v", got)
	}
}

// A Chrome that doesn't read what it is sent holds the launcher's writer writeWait at most
// (and the session's reader, whose pongs wait for it, with it).
func TestWriteHasADeadline(t *testing.T) {
	a, b := net.Pipe() // (b never reads)
	defer b.Close()
	c := &cdpConn{c: a, wait: 200 * time.Millisecond}
	defer a.Close()
	start := time.Now()
	err := c.write(opText, []byte(`{"id":1,"method":"Browser.getVersion"}`))
	var ne net.Error
	if err == nil || !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("a write nobody reads: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the write was held %v", d)
	}
}
