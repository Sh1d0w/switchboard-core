package chatweb

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// The live view of a real browser unit: the real launcher (SB_TEST_VIEW_SWBCTL, a static
// swbctl of this tree) in its real root (built with Docker under SB_TEST_VIEW_DIR, a scratch
// folder for the manager, if it isn't there), a systemd unit of this machine's, the agent
// driving it through the chat's cdp.sock and a viewer watching through the manager. Skipped
// without SB_TEST_VIEW_DIR. The egress is a stand-in: site.example is a page, anything else is
// refused.
func TestViewOfAUnit(t *testing.T) {
	dir := os.Getenv("SB_TEST_VIEW_DIR")
	if dir == "" {
		t.Skip("SB_TEST_VIEW_DIR is not set")
	}
	var mu sync.Mutex
	var refused []Refusal
	var m *Manager
	cfg := Config{Dir: dir, Program: os.Getenv("SB_TEST_VIEW_SWBCTL"), Machine: "view", Build: DockerBuild, IdleAfter: 10 * time.Minute,
		Egress: func(thread string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.Host == "site.example" {
					w.Header().Set("Content-Type", "text/html")
					io.WriteString(w, testPage)
					return
				}
				m.Refusals(thread)(strings.Split(r.Host, ":")[0], "not in the allowlist")
				http.Error(w, "refused", http.StatusForbidden)
			})
		},
		Refused: func(thread string, r Refusal) { mu.Lock(); refused = append(refused, r); mu.Unlock() },
		Note:    func(th, s string) { t.Logf("note %s: %s", th, s) }}
	var err error
	if m, err = New(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.Run(ctx)
	if c := m.Capability(); !c.Runs {
		t.Fatalf("browsers can't run here: %s", c.Reason)
	}
	if !m.RootReady() {
		t0 := time.Now()
		if err := m.Prepare(ctx, func(Progress) {}); err != nil {
			t.Fatal(err)
		}
		t.Logf("built the root in %s", time.Since(t0).Round(time.Second))
	}
	const th = "tviewunit01"
	socks := filepath.Join(dir, "chat-"+th)
	if err := os.MkdirAll(socks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.Attach(th, "pview", socks, Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		sctx, scancel := context.WithTimeout(context.Background(), time.Minute)
		defer scancel()
		_ = m.Forget(sctx, th)
	}()
	s, err := m.Start(ctx, th, "pview", StartOpts{})
	if err != nil {
		t.Fatalf("start: %v (chrome.log: %s)", err, unitLogTail(filepath.Join(m.chatDir(th), "run", chromeLog)))
	}
	t.Logf("started in %d ms, Chrome %s", s.StartMs, s.Version)

	// the chat's cdp.sock, reached over TCP as the chat's relay does
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				up, err := sidecar.DialUnix(ctx, filepath.Join(socks, cdpSock))
				if err != nil {
					return
				}
				defer up.Close()
				go func() { _, _ = io.Copy(up, c) }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	bv, err := browserVersion(ctx, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ws := strings.Replace(bv.WS, "127.0.0.1:9222", ln.Addr().String(), 1)
	agent := newTestAgent(t, ws)

	w := &recBuf{}
	wctx, wcancel := context.WithCancel(ctx)
	defer wcancel()
	go func() { _ = m.Screen(wctx, th, w, nil) }()

	agent.newPage("http://site.example/?token=secret-canary")
	if ua := agent.evalString("navigator.userAgent"); strings.Contains(ua, "Headless") || !strings.Contains(ua, "Chrome/159.0.0.0") {
		t.Errorf("user agent %q", ua)
	}
	agent.click(agent.center("#b"))
	agent.click(agent.center("#email"))
	agent.call("Input.insertText", map[string]any{"text": "hunter"}, nil)
	agent.key("Tab", "Tab", 9, "")
	agent.call("Page.navigate", map[string]any{"url": "https://blocked.example/x"}, nil)
	time.Sleep(3 * time.Second)
	lines := w.lines(t)
	for _, want := range []string{"went to http://site.example/?token=…", "clicked 'Sign in'", "typed 6 characters into 'Email address'",
		"pressed Tab", "blocked blocked.example · not in the allowlist"} {
		if !strings.Contains(lines, "\n"+want+"\n") {
			t.Errorf("no line %q in\n%s", want, lines)
		}
	}
	mu.Lock()
	askable := false
	for _, r := range refused {
		askable = askable || r.Host == "blocked.example" && r.Askable
	}
	mu.Unlock()
	if !askable {
		t.Errorf("the agent's own navigation wasn't askable: %+v", refused)
	}
	if w.count('F') == 0 {
		t.Error("no frame")
	}
	if meta := w.lastMeta(t); meta.Chrome != s.Version || meta.CSSWidth != 1280 || meta.CSSHeight != 800 {
		t.Errorf("M: %+v", meta)
	}
	for _, sec := range []string{"hunter", "secret-canary"} {
		if strings.Contains(string(w.raw()), sec) {
			t.Errorf("%q in the stream", sec)
		}
	}
	if err := m.Stop(ctx, th, ByUser); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the end record", func() bool { return w.count('E') == 1 })
	types, ps := w.records()
	if end := string(ps[len(ps)-1]); types[len(types)-1] != 'E' || !strings.Contains(end, "the browser stopped: you stopped it") {
		t.Errorf("end: %s", end)
	}
	t.Logf("log:%s", lines)
}

func unitLogTail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	return clip(string(b[max(0, len(b)-1500):]), 1500)
}
