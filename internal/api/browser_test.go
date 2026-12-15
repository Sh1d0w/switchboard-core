package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/chatweb"
	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// The browser's routes: take control's two need the client header (400) and a browser it
// can hand over, the device's have none (404), the live view needs the header and a running browser, the user's start, the
// machine's limit and the server's settings are checked.
func TestBrowserRoutes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as a non-root install")
	}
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
	webDir, err := os.MkdirTemp("", "aweb") // (a short folder: the sockets' paths must fit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(webDir) })
	m, err := chatweb.New(chatweb.Config{Dir: webDir, Program: "/bin/true", Units: chatweb.NewFakeUnits(), Facts: chatweb.FactsForTests(false)})
	if err != nil {
		t.Fatal(err)
	}
	if err := chatweb.SeedRootForTests(m); err != nil {
		t.Fatal(err)
	}
	e.UseBrowsersForTests(m)
	p := &store.Project{Name: "p", Browser: "on"}
	_ = st.CreateProject(p)
	th := &store.Thread{ProjectID: p.ID, Kind: "chat"}
	_ = st.CreateThread(th)
	srv := httptest.NewServer(New(e, "https://box.example.ts.net", nil))
	defer srv.Close()
	do := func(method, path, body string, header bool) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if header {
			req.Header.Set("Switchboard-Client-Api", "2")
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, string(b)
	}
	base := "/api/v1/threads/" + th.ID + "/resources/browser/"
	for _, route := range []string{"control", "input"} {
		if c, _ := do("POST", base+route, "{}", false); c != 400 {
			t.Errorf("%s without the header: %d", route, c)
		}
	}
	// (no action; no control: input is refused as control gone)
	if c, _ := do("POST", base+"control", "{}", true); c != 400 {
		t.Errorf("control without an action: %d", c)
	}
	if c, _ := do("POST", base+"input", "{}", true); c != 409 {
		t.Errorf("input without control: %d", c)
	}
	// a message's size: a text event's 16 KB fits however JSON escapes it (six bytes a
	// character at most: read, then refused only for the control it doesn't have); past
	// 128 KB the body isn't read
	paste := `{"control":"x","seq":1,"m":1,"events":[{"type":"text","paste":true,"text":"` + strings.Repeat(`\u0001`, sidecar.InputTextMax) + `"}]}`
	if c, b := do("POST", base+"input", paste, true); c != 409 {
		t.Errorf("a 16 KB paste, all escapes (%d bytes): %d %s", len(paste), c, b)
	}
	if c, b := do("POST", base+"input", `{"control":"x","pad":"`+strings.Repeat("a", sidecar.InputMsgMax)+`"}`, true); c != 400 || !strings.Contains(b, "128 KB") {
		t.Errorf("a message past 128 KB: %d %s", c, b)
	}
	if c, _ := do("POST", base+"control", `{"action":"take","viewer":"x"}`, true); c != 404 {
		t.Errorf("take, a browser that never started: %d", c)
	}
	for _, route := range []string{"control", "input"} {
		if c, _ := do("POST", "/api/v1/threads/"+th.ID+"/resources/android/"+route, "{}", true); c != 404 && c != 405 {
			t.Errorf("android %s: %d", route, c)
		}
	}
	if c, _ := do("GET", base+"screen", "", false); c != 400 {
		t.Errorf("screen without the header: %d", c)
	}
	if c, _ := do("GET", base+"screen", "", true); c != 404 {
		t.Errorf("screen, a browser that never started: %d", c)
	}
	// (the chat's container never started: nothing serves its browser)
	if c, body := do("POST", base+"start", "", true); c != 409 || !strings.Contains(body, "isn't running") {
		t.Errorf("start without the chat's container: %d %s", c, body)
	}
	off := &store.Project{Name: "off", Browser: "off"}
	_ = st.CreateProject(off)
	thOff := &store.Thread{ProjectID: off.ID, Kind: "chat"}
	_ = st.CreateThread(thOff)
	if c, body := do("POST", "/api/v1/threads/"+thOff.ID+"/resources/browser/start", "", true); c != 409 || !strings.Contains(body, "off") {
		t.Errorf("start, the project's browser off: %d %s", c, body)
	}
	if c, body := do("PUT", "/api/v1/machines/"+store.LocalMachine+"/resources/browser-limit", `{"limit":2}`, true); c != 200 || !strings.Contains(body, `"limit":2`) {
		t.Errorf("limit: %d %s", c, body)
	}
	if c, _ := do("PUT", "/api/v1/machines/"+store.LocalMachine+"/resources/browser-limit", `{"limit":-1}`, true); c != 400 {
		t.Errorf("a limit below zero: %d", c)
	}
	if c, _ := do("PUT", "/api/v1/settings/resources", `{"browser_idle_quiet_min":21}`, true); c != 400 {
		t.Errorf("quiet minutes past 20: %d", c)
	}
	if c, body := do("PUT", "/api/v1/settings/resources", `{"browser_idle_quiet_min":0,"browser_memory_gb":3}`, true); c != 200 || !strings.Contains(body, `"browser_memory_gb":3`) {
		t.Errorf("settings: %d %s", c, body)
	}
	if s := e.ResourceSettings(); s.BrowserIdleQuietMin != 0 || s.BrowserMemoryGB != 3 || !s.BrowserOn {
		t.Errorf("stored: %+v", s)
	}
}
