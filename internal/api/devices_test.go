package api

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The live screen through the real route: the client header is required; a device that
// doesn't run is 409; the stream comes as records, flushed one by one, uncompressed; a
// fifth viewer is 429; a viewer that goes stops counting.
func TestScreenRoute(t *testing.T) {
	t.Cleanup(chatdev.SetProbeForTests(chatdev.Capability{Tier: chatdev.TierDevice}))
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
	devDir := filepath.Join(dir, "devs")
	if err := chatdev.SeedForTests(devDir); err != nil {
		t.Fatal(err)
	}
	m, err := chatdev.New(chatdev.Config{Dir: devDir, Program: "/bin/true", Units: chatdev.NewFakeUnits()})
	if err != nil {
		t.Fatal(err)
	}
	e.UseDevicesForTests(m)
	p := &store.Project{Name: "p", Android: "on"}
	_ = st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	_ = st.CreateThread(th)
	srv := httptest.NewServer(New(e, "https://box.example.ts.net", nil))
	defer srv.Close()
	url := srv.URL + "/api/v1/threads/" + th.ID + "/resources/android/screen"
	get := func(ctx context.Context, header bool) *http.Response {
		req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
		if header {
			req.Header.Set("Switchboard-Client-Api", "2")
		}
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if r := get(context.Background(), true); r.StatusCode != 404 && r.StatusCode != 409 {
		t.Fatalf("no device: %d", r.StatusCode)
	} else {
		r.Body.Close()
	}
	sock := e.SockDir(th.ID)
	_ = os.MkdirAll(sock, 0o700)
	if err := m.Attach(th.ID, p.ID, sock, chatdev.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(context.Background(), th.ID, p.ID, chatdev.StartOpts{}); err != nil {
		t.Fatal(err)
	}
	if r := get(context.Background(), false); r.StatusCode != 400 {
		t.Fatalf("without the client header: %d", r.StatusCode)
	} else {
		r.Body.Close()
	}
	ctx, cancel := context.WithCancel(context.Background())
	var bodies []*http.Response
	for range 4 {
		r := get(ctx, true)
		if r.StatusCode != 200 || r.Header.Get("Content-Type") != chatdev.ScreenType || r.Header.Get("Content-Encoding") != "" {
			t.Fatalf("watch: %d %v", r.StatusCode, r.Header)
		}
		bodies = append(bodies, r)
	}
	br := bufio.NewReader(bodies[0].Body)
	if typ, _, err := chatdev.ReadRecord(br); err != nil || typ != 'M' {
		t.Fatalf("first record %c %v", typ, err)
	}
	for range 2 { // (each arrives as it's made: the fake makes one every 50 ms)
		if typ, _, err := chatdev.ReadRecord(br); err != nil || typ != 'F' {
			t.Fatalf("frame %c %v", typ, err)
		}
	}
	if r := get(context.Background(), true); r.StatusCode != 429 {
		t.Fatalf("a fifth viewer: %d", r.StatusCode)
	} else {
		r.Body.Close()
	}
	cancel()
	for _, b := range bodies {
		b.Body.Close()
	}
	ok := false
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		ctx2, cancel2 := context.WithCancel(context.Background())
		r := get(ctx2, true)
		code := r.StatusCode
		cancel2()
		r.Body.Close()
		if code == 200 {
			ok = true
			break
		}
	}
	if !ok {
		t.Fatal("viewers that went still count")
	}
}

// The quiet rule's setting through PUT /settings/resources: 5 by default, kept when another
// field is sent alone, 0 to turn it off, out of range refused.
func TestAndroidQuietSetting(t *testing.T) {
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
	srv := httptest.NewServer(New(e, "https://box.example.ts.net", nil))
	defer srv.Close()
	put := func(body string) (int, string) {
		req, _ := http.NewRequest("PUT", srv.URL+"/api/v1/settings/resources", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Switchboard-Client-Api", "2")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if e.ResourceSettings().AndroidIdleQuietMin != 5 {
		t.Fatal("default")
	}
	if code, b := put(`{"android_idle_quiet_min": 0}`); code != 200 || !strings.Contains(b, `"android_idle_quiet_min":0`) {
		t.Fatalf("0: %d %s", code, b)
	}
	if code, b := put(`{"docker_keep": true}`); code != 200 || !strings.Contains(b, `"android_idle_quiet_min":0`) {
		t.Fatalf("kept: %d %s", code, b)
	}
	if code, _ := put(`{"android_idle_quiet_min": 500}`); code != 400 {
		t.Fatalf("out of range: %d", code)
	}
}

// A live screen's viewer that stops reading doesn't hold its stream (one of the device's
// four places, the capture and the rotation questions) for ever: a record that can't be
// written within screenWriteWait ends it.
func TestScreenGivesUpOnAStalledViewer(t *testing.T) {
	old := screenWriteWait
	screenWriteWait = 300 * time.Millisecond
	defer func() { screenWriteWait = old }()
	ended := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f := screenFlusher{w: w, rc: http.NewResponseController(w)}
		w.WriteHeader(200)
		frame := make([]byte, 128<<10)
		for {
			if _, err := f.Write(frame); err != nil {
				ended <- err
				return
			}
			if err := f.Flush(); err != nil {
				ended <- err
				return
			}
		}
	}))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(4096) // (the client's own buffer stays small: it reads nothing)
	}
	fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\n\r\n", srv.Listener.Addr())
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("ended without an error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stream still holds a viewer that reads nothing")
	}
}
