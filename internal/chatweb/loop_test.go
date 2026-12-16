package chatweb

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost":           true,
		"app.localhost":       true,
		"a.b.localhost":       true,
		"127.0.0.1":           true,
		"127.1.2.3":           true,
		"::1":                 true,
		"localhost.evil.com":  false,
		"notlocalhost":        false,
		"localhostx":          false,
		"evillocalhost":       false,
		"lvh.me":              false, // (resolves to 127.0.0.1: routed by name, to the egress, which refuses it)
		"::ffff:127.0.0.1":    false,
		"0.0.0.0":             false,
		"::":                  false,
		"10.0.0.1":            false,
		"169.254.169.254":     false,
		"100.64.0.1":          false,
		"example.com":         false,
		"128.0.0.1":           false,
		"0:0:0:0:0:0:0:2":     false,
		"fe80::1":             false,
		"2130706433":          false, // (Chrome sends 127.0.0.1 for it; as a name it isn't one)
		"localhost.localhost": true,
	} {
		if got := loopbackHost(host); got != want {
			t.Errorf("%s: %v, want %v", host, got, want)
		}
	}
}

// What the launcher's proxy does with each of Chrome's targets: where it goes, or refused.
func TestProxyRoutes(t *testing.T) {
	type route struct{ to, host string }
	for in, want := range map[string]route{
		"localhost:3000":       {"loop", "localhost"},
		"LOCALHOST.:3000":      {"loop", "localhost"},
		"app.localhost:5173":   {"loop", "app.localhost"},
		"127.0.0.1:8080":       {"loop", "127.0.0.1"},
		"127.0.0.9:80":         {"loop", "127.0.0.9"},
		"[::1]:3000":           {"loop", "::1"},
		"[::ffff:127.0.0.1]:3": {"egress", "::ffff:127.0.0.1"},
		"lvh.me:3000":          {"egress", "lvh.me"},
		"localhost.evil.com:1": {"egress", "localhost.evil.com"},
		"example.com:443":      {"egress", "example.com"},
		"169.254.169.254:80":   {"egress", "169.254.169.254"},
		"10.0.0.1:22":          {"egress", "10.0.0.1"},
		"100.100.100.100:80":   {"egress", "100.100.100.100"},
		// Switchboard's ports go out as any other: only the chat's own are its listeners
		"example.com:4000":   {"egress", "example.com"},
		"0.0.0.0:80":         {"refused", ""},
		"[::]:80":            {"refused", ""},
		"localhost:4000":     {"refused", ""},
		"localhost:3128":     {"refused", ""},
		"127.0.0.1:5555":     {"refused", ""},
		"[::1]:9222":         {"refused", ""},
		"app.localhost:9222": {"refused", ""},
		"localhost:0":        {"refused", ""},
		"localhost:65536":    {"refused", ""},
		"localhost:08":       {"refused", ""},
		"localhost:+80":      {"refused", ""},
		// addresses in the forms Chrome never sends (it sends 127.0.0.1 for each): no names
		"127.1:80":           {"refused", ""},
		"2130706433:80":      {"refused", ""},
		"0x7f000001:80":      {"refused", ""},
		"0x7f.1:80":          {"refused", ""},
		"0177.0.0.1:80":      {"refused", ""},
		"127.0.0.1.:80":      {"refused", ""},
		"example.0x:80":      {"refused", ""},
		"1.example.com:80":   {"egress", "1.example.com"},
		"0xcafe.dev:443":     {"egress", "0xcafe.dev"},
		"user@localhost:80":  {"refused", ""},
		"[::1%lo]:80":        {"refused", ""},
		"[fe80::1%eth0]:80":  {"refused", ""},
		"xn--lcalhost-9ib:1": {"egress", "xn--lcalhost-9ib"},
		"ｌocalhost:80":       {"refused", ""},
	} {
		h, _, err := proxyTarget(in)
		got := route{"refused", ""}
		if err == nil {
			got = route{"egress", h}
			if (loopRoute{}).Claims(h) {
				got.to = "loop"
			}
		}
		if got != want {
			t.Errorf("%s: %+v (%v), want %+v", in, got, err, want)
		}
	}
}

// s3Case is one of spike S3's 66 requests, with the headers Chrome sent through the proxy
// (browser-spikes/evidence/s3-headers.json, trimmed to what the rule reads). Its pages: A an
// https public page, B an http public page, C a page on localhost:3000, D the agent's own
// navigation (Page.navigate).
type s3Case struct {
	Page, Target, Kind string
	Seen               []map[string]string
}

func s3Cases(t *testing.T) []s3Case {
	b, err := os.ReadFile("testdata/s3-headers.json")
	if err != nil {
		t.Fatal(err)
	}
	var cs []s3Case
	if err := json.Unmarshal(b, &cs); err != nil {
		t.Fatal(err)
	}
	if len(cs) != 66 {
		t.Fatalf("%d cases", len(cs))
	}
	return cs
}

// D14 (b), row by row against what Chrome sent (spike S3): only the agent's own navigation,
// a loopback page's requests and a public page's top-level GET navigation reach the chat's
// localhost.
func TestLoopRuleOnChromesRequests(t *testing.T) {
	checked := 0
	for _, c := range s3Cases(t) {
		host, _, err := proxyTarget(c.Target)
		if err != nil {
			t.Fatalf("%s: %v", c.Target, err)
		}
		if !loopbackHost(host) {
			if c.Target != "loop.test:3000" {
				t.Errorf("%s isn't loopback", c.Target)
			}
			continue // (a name the project maps to itself: the egress's, D19)
		}
		for _, s := range c.Seen {
			want := c.Page == "C" || c.Page == "D" || c.Kind == "nav" || c.Kind == "form-get" || c.Kind == "window-open"
			var got error
			if m, ok := strings.CutPrefix(s["m"], "CONNECT→"); ok {
				want = c.Page == "C" // (a WebSocket: only from a loopback page)
				head := m + "\r\nHost: " + c.Target + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
				if o := s["origin"]; o != "" {
					head += "Origin: " + o + "\r\n"
				}
				got = loopTunnel(bufio.NewReader(strings.NewReader(head + "\r\n")))
			} else {
				r := &http.Request{Method: s["m"], Header: http.Header{}}
				for k, h := range map[string]string{"origin": "Origin", "referer": "Referer", "sfs": "Sec-Fetch-Site",
					"sfm": "Sec-Fetch-Mode", "sfd": "Sec-Fetch-Dest", "sfu": "Sec-Fetch-User"} {
					if v := s[k]; v != "" {
						r.Header.Set(h, v)
					}
				}
				got = loopRequest(r)
			}
			if (got == nil) != want {
				t.Errorf("page %s → %s %s %v: %v, want allowed=%v", c.Page, c.Target, c.Kind, s, got, want)
			}
			checked++
		}
	}
	if checked < 55 {
		t.Errorf("only %d of S3's requests checked", checked)
	}
}

func TestLoopRuleEdges(t *testing.T) {
	h := func(kv ...string) http.Header {
		out := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			out.Set(kv[i], kv[i+1])
		}
		return out
	}
	for _, c := range []struct {
		name   string
		method string
		header http.Header
		allow  bool
	}{
		{"no Sec-Fetch at all (Chrome's own, a broken client)", "GET", h(), false},
		{"no Sec-Fetch, a loopback Referer", "GET", h("Referer", "http://localhost:3000/"), false},
		{"an unknown site", "GET", h("Sec-Fetch-Site", "same-planet"), false},
		{"the agent's navigation", "GET", h("Sec-Fetch-Site", "none", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document"), true},
		{"upper case values", "GET", h("Sec-Fetch-Site", "Cross-Site", "Sec-Fetch-Mode", "Navigate", "Sec-Fetch-Dest", "Document"), true},
		{"a cross-site link loaded ahead (prefetch)", "GET", h("Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document", "Sec-Purpose", "prefetch"), false},
		{"a cross-site prerender", "GET", h("Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document", "Sec-Purpose", "prefetch;prerender"), false},
		{"a localhost page's own prefetch", "GET", h("Sec-Fetch-Site", "same-origin", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document", "Sec-Purpose", "prefetch"), true},
		{"a cross-site POST navigation", "POST", h("Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document"), false},
		{"a cross-site HEAD navigation", "HEAD", h("Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document"), false},
		{"a cross-site frame", "GET", h("Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "iframe"), false},
		{"a cross-site object", "GET", h("Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "object"), false},
		{"Origin null, a loopback Referer", "POST", h("Sec-Fetch-Site", "cross-site", "Origin", "null", "Referer", "http://localhost:3000/"), true},
		{"Origin null, no Referer (https form POST)", "POST", h("Sec-Fetch-Site", "cross-site", "Origin", "null"), false},
		{"a public Origin, a loopback Referer", "POST", h("Sec-Fetch-Site", "cross-site", "Origin", "https://evil.example", "Referer", "http://localhost/"), false},
		{"a loopback-looking public Origin", "GET", h("Sec-Fetch-Site", "cross-site", "Origin", "http://localhost.evil.example"), false},
		{"an Origin of another scheme", "GET", h("Sec-Fetch-Site", "cross-site", "Origin", "chrome-extension://localhost"), false},
		{"a cross-site subresource of 127.0.0.1 from localhost (Referer only)", "GET", h("Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "no-cors", "Sec-Fetch-Dest", "image", "Referer", "http://localhost:3000/a"), true},
		{"the same, with no-referrer (fail-closed, documented)", "GET", h("Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "no-cors", "Sec-Fetch-Dest", "image"), false},
		{"an [::1] page", "POST", h("Sec-Fetch-Site", "cross-site", "Origin", "http://[::1]:3000"), true},
	} {
		if err := loopRequest(&http.Request{Method: c.method, Header: c.header}); (err == nil) != c.allow {
			t.Errorf("%s: %v, want allowed=%v", c.name, err, c.allow)
		}
	}
}

func TestLoopTunnel(t *testing.T) {
	for _, c := range []struct {
		name, first string
		allow       bool
	}{
		{"TLS (https://localhost, wss://)", "\x16\x03\x01\x02\x00\x01", true},
		{"a WebSocket from a loopback page", "GET /hmr HTTP/1.1\r\nHost: localhost:5173\r\nUpgrade: websocket\r\nOrigin: http://localhost:5173\r\n\r\n", true},
		{"a WebSocket from app.localhost", "GET / HTTP/1.1\r\nHost: api.localhost:3000\r\nUpgrade: WebSocket\r\nOrigin: http://app.localhost:3000\r\n\r\n", true},
		{"a WebSocket from a public page", "GET / HTTP/1.1\r\nHost: localhost:3000\r\nUpgrade: websocket\r\nOrigin: https://example.com\r\n\r\n", false},
		{"a WebSocket without Origin", "GET / HTTP/1.1\r\nHost: localhost:3000\r\nUpgrade: websocket\r\n\r\n", false},
		{"a WebSocket with Origin null", "GET / HTTP/1.1\r\nHost: localhost:3000\r\nUpgrade: websocket\r\nOrigin: null\r\n\r\n", false},
		{"a plain request in a tunnel", "GET / HTTP/1.1\r\nHost: localhost:3000\r\nOrigin: http://localhost:3000\r\nSec-Fetch-Site: same-origin\r\n\r\n", false},
		{"bytes of no protocol", "SSH-2.0-OpenSSH_9.6\r\n\r\n", false},
		{"a head that never ends", strings.Repeat("A", 100), false},
		{"nothing", "", false},
	} {
		if err := loopTunnel(bufio.NewReaderSize(strings.NewReader(c.first), 4096)); (err == nil) != c.allow {
			t.Errorf("%s: %v, want allowed=%v", c.name, err, c.allow)
		}
	}
	// the bytes it read go on as they came
	br := bufio.NewReader(strings.NewReader("GET / HTTP/1.1\r\nUpgrade: websocket\r\nOrigin: http://localhost\r\n\r\nframes"))
	if err := loopTunnel(br); err != nil {
		t.Fatal(err)
	}
	if b, _ := br.Peek(3); string(b) != "GET" {
		t.Errorf("the tunnel's first bytes were taken: %q", b)
	}
}

func TestParseDial(t *testing.T) {
	for line, want := range map[string]int{"DIAL 1": 1, "DIAL 3000": 3000, "DIAL 65535": 65535} {
		if got, ok := parseDial(line); !ok || got != want {
			t.Errorf("%q: %d %v", line, got, ok)
		}
	}
	for _, line := range []string{"", "DIAL", "DIAL ", "DIAL 0", "DIAL 65536", "DIAL -1", "DIAL +80", "DIAL 3000 ", "DIAL 0x50", "dial 80", "DIAL 123456", "DIAL 80\x00"} {
		if _, ok := parseDial(line); ok {
			t.Errorf("%q taken", line)
		}
	}
	if _, err := readLine(bufio.NewReader(strings.NewReader(strings.Repeat("x", dialLineMax+1) + "\n"))); err == nil {
		t.Error("a long line read")
	}
	if l, err := readLine(bufio.NewReader(strings.NewReader("OK\r\nrest"))); err != nil || l != "OK" {
		t.Errorf("%q %v", l, err)
	}
}
