package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

func newStreamTestAPI(t *testing.T) (*core.Engine, *store.Store, http.Handler) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := core.New(core.Config{DataDir: dir, RunDir: filepath.Join(dir, "run"), UID: os.Getuid(), GID: os.Getgid()}, st)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e, st, New(e, "https://box.example.ts.net", nil)
}

// The stream replays what was stored, says ready, then sends live events in order, stored
// and ephemeral, each stored one once.
func TestStreamReplayThenLive(t *testing.T) {
	e, _, h := newStreamTestAPI(t)
	for i := 0; i < 3; i++ {
		e.Emit("p", "t", "status", map[string]any{"n": i}, false)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/stream?since=0", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(nil, 1<<20)
	var got []string
	ready := false
	for sc.Scan() && len(got) < 8 {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: ready"):
			ready = true
			for i := 3; i < 6; i++ { // live, a burst (one flush)
				e.Emit("p", "t", "status", map[string]any{"n": i}, i == 4)
			}
			e.Emit("p", "t", "status", map[string]any{"n": 6}, false)
			e.Emit("p", "t", "status", map[string]any{"n": 7}, false)
		case strings.HasPrefix(line, "data: ") && ready || strings.HasPrefix(line, "data: {\"id\""):
			var ev store.Event
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil && ev.Type == "status" {
				var p struct{ N int }
				_ = json.Unmarshal(ev.Payload, &p)
				got = append(got, fmt.Sprint(p.N, ev.Ephemeral))
			}
		}
	}
	want := "[0 false 1 false 2 false 3 false 4 true 5 false 6 false 7 false]"
	if fmt.Sprint(got) != want {
		t.Fatalf("got %v\nwant %s", got, want)
	}
}

// A client that stops reading doesn't hold its stream for ever: a write that can't finish
// within streamWriteWait ends it, and the connection closes.
func TestStreamGivesUpOnAStalledClient(t *testing.T) {
	old := streamWriteWait
	streamWriteWait = 300 * time.Millisecond
	defer func() { streamWriteWait = old }()
	e, _, h := newStreamTestAPI(t)
	srv := httptest.NewUnstartedServer(h)
	closed := make(chan struct{}, 1)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	srv.Start()
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096) // (the client's own buffer stays small: it reads nothing)
	}
	fmt.Fprintf(conn, "GET /api/v1/stream HTTP/1.1\r\nHost: %s\r\n\r\n", srv.Listener.Addr())
	big := strings.Repeat("x", 128<<10)
	stop := time.After(10 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-closed:
			return
		case <-stop:
			t.Fatal("the stream still holds a client that reads nothing")
		case <-tick.C:
			e.Emit("p", "t", "assistant_delta", map[string]any{"text": big}, true)
		}
	}
}
