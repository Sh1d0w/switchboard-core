package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Review S2: every address swbctl may be given (SB_ADDR as the setup prints it, the default)
// works; plain http to a name, or to a public or link-local address, is refused before anything
// is sent.
func TestCheckAddr(t *testing.T) {
	for _, ok := range []string{
		"http://127.0.0.1:7777", "http://[::1]:7777", "http://localhost:7777", "https://box.tail1.ts.net",
		"https://box.example.com:8443", "http://100.101.102.103:7777", "http://10.8.0.1:7777", "http://192.168.1.5:7777",
		"http://[fd7a:115c:a1e0::1]:7777",
	} {
		if err := checkAddr(ok); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"http://box.tail1.ts.net", "http://box.local:7777", "http://8.8.8.8:7777", "http://169.254.1.1:7777",
		"http://[fe80::1%25eth0]:7777", "ftp://127.0.0.1", "127.0.0.1:7777", "", "http://",
	} {
		if err := checkAddr(bad); err == nil {
			t.Errorf("%q taken", bad)
		}
	}
}

// A refused SB_ADDR is said plainly, and nothing is sent.
func TestRefusedAddrSendsNothing(t *testing.T) {
	old := base
	t.Cleanup(func() { base = old })
	base = "http://switchboard.example:7777"
	err := call("GET", "/projects", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "plain http goes only to this computer") {
		t.Errorf("a name over plain http: %v", err)
	}
}

// No proxy, ever (HTTP_PROXY would see the keys and secrets), and a redirect to another address
// isn't followed.
func TestServerTransportNoProxyNoRedirectAway(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the redirect was followed: %s", r.URL)
	}))
	t.Cleanup(other.Close)
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			http.Redirect(w, r, other.URL+"/api/v1/projects", http.StatusTemporaryRedirect)
			return
		}
		fmt.Fprint(w, `[]`)
	})
	t.Setenv("HTTP_PROXY", other.URL)
	t.Setenv("HTTPS_PROXY", other.URL)
	if err := call("GET", "/projects", nil, nil); err == nil || !strings.Contains(err.Error(), "another address") {
		t.Errorf("a redirect away: %v", err)
	}
	if err := call("GET", "/inbox", nil, nil); err != nil {
		t.Errorf("a plain request: %v", err)
	}
	for _, b := range []string{"https://box.tail1.ts.net", "http://10.8.0.1:7777", base} {
		base = b
		tr, err := serverTransport()
		if err != nil || tr.Proxy != nil {
			t.Errorf("%s: proxied (%v)", b, err)
		}
	}
}
