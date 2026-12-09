package api

import (
	"bytes"
	"encoding/json"
	"image/png"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// connectGet GETs a setup page the way a browser that followed a link from another site does
// (headers: extra request headers).
func connectGet(t *testing.T, h http.Handler, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// The icon the setup pages offer for the GitHub App's logo is a square PNG GitHub accepts
// (PNG, under 1 MB), served like its sibling pages: outside the web-page guard, so a browser
// sent from github.com (or anywhere) gets it, with nothing else needed.
func TestGitHubLogoRoute(t *testing.T) {
	h := newTestAPI(t)
	rec := connectGet(t, h, "/connect/github/logo.png", nil)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("logo: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("logo: no nosniff")
	}
	body := rec.Body.Bytes()
	if len(body) == 0 || len(body) >= 1<<20 {
		t.Fatalf("logo: %d bytes, want 1 to 1 MB", len(body))
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("logo is not a PNG: %v", err)
	}
	if cfg.Width != 512 || cfg.Height != 512 {
		t.Fatalf("logo is %dx%d, want 512x512", cfg.Width, cfg.Height)
	}
	if _, err := png.Decode(bytes.NewReader(body)); err != nil {
		t.Fatalf("logo doesn't decode: %v", err)
	}

	// The same answer as the page that GitHub sends the browser to, for each kind of request.
	for _, hdr := range []map[string]string{
		nil,
		{"Sec-Fetch-Site": "cross-site"},
		{"Sec-Fetch-Site": "same-site"},
		{"Origin": "https://github.com", "Sec-Fetch-Site": "cross-site"},
		{"Authorization": "Bearer nothing"},
	} {
		logoCode := connectGet(t, h, "/connect/github/logo.png", hdr).Code
		installed := connectGet(t, h, "/connect/github/installed", hdr).Code
		icon := connectGet(t, h, "/connect/github/icon", hdr).Code
		if logoCode != 200 || installed != 200 || icon != 200 {
			t.Errorf("headers %v: logo %d, installed %d, icon %d, want 200 each", hdr, logoCode, installed, icon)
		}
	}
}

// fakeGitHubConversion answers the manifest conversion: the code names the owner's type.
func fakeGitHubConversion(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/app-manifests/user-code/conversions":
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"id":11,"slug":"switchboard-box-ab12","name":"Switchboard box ab12","pem":"x","owner":{"login":"octo","type":"User"}}`))
		case r.Method == "POST" && r.URL.Path == "/app-manifests/org-code/conversions":
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"id":12,"slug":"switchboard-box-cd34","name":"Switchboard box cd34","pem":"x","owner":{"login":"acme","type":"Organization"}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(core.SetGitHubAPIForTest(srv.URL))
}

var nextState = regexp.MustCompile(`settings/apps/new\?state=([0-9a-f]+)`)

// connectApp walks the browser through the setup: start, GitHub's callback with code, and
// the setup URL GitHub sends it to after the install. It returns the last page.
func connectApp(t *testing.T, h http.Handler, name, code string) *httptest.ResponseRecorder {
	t.Helper()
	status, out := do(t, h, "POST", "/api/v1/connections/github", "", `{"name":"`+name+`"}`)
	if status != 200 {
		t.Fatalf("setup %s: %d %v", name, status, out)
	}
	start, _ := out["url"].(string)
	i := strings.Index(start, "/connect/github/start?")
	if i < 0 {
		t.Fatalf("setup url: %q", start)
	}
	m := nextState.FindStringSubmatch(connectGet(t, h, start[i:], nil).Body.String())
	if m == nil {
		t.Fatalf("start page has no form to GitHub")
	}
	rec := connectGet(t, h, "/connect/github/callback?state="+m[1]+"&code="+code, nil)
	if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "https://github.com/apps/") {
		t.Fatalf("callback: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	return connectGet(t, h, "/connect/github/installed?installation_id=5&setup_action=install", map[string]string{"Sec-Fetch-Site": "cross-site"})
}

// The page the setup ends on offers the icon, a download of it, and a link to the app's
// settings page on GitHub (where the logo is uploaded): under the user's settings for an app
// the user owns, under the organization's for an organization's.
func TestGitHubInstalledPageIconStep(t *testing.T) {
	fakeGitHubConversion(t)
	common := func(t *testing.T, body string, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
			t.Fatalf("installed: %d %q", rec.Code, rec.Header().Get("Content-Type"))
		}
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "img-src 'self'") {
			t.Errorf("the CSP blocks the icon: %q", rec.Header().Get("Content-Security-Policy"))
		}
		for _, want := range []string{"GitHub is connected", "Give the app Switchboard's icon", `<img src="/connect/github/logo.png"`,
			`href="/connect/github/logo.png" download=`, "Download the icon", "Upload a logo"} {
			if !strings.Contains(body, want) {
				t.Errorf("installed page lacks %q:\n%s", want, body)
			}
		}
	}

	t.Run("user", func(t *testing.T) {
		h := newTestAPI(t)
		rec := connectApp(t, h, "Mine", "user-code")
		body := rec.Body.String()
		common(t, body, rec)
		if !strings.Contains(body, `href="https://github.com/settings/apps/switchboard-box-ab12"`) || strings.Contains(body, "/organizations/") {
			t.Errorf("user-owned app: no link to its settings:\n%s", body)
		}
	})
	t.Run("organization", func(t *testing.T) {
		h := newTestAPI(t)
		rec := connectApp(t, h, "Acme", "org-code")
		body := rec.Body.String()
		common(t, body, rec)
		if !strings.Contains(body, `href="https://github.com/organizations/acme/settings/apps/switchboard-box-cd34"`) {
			t.Errorf("organization's app: no link to its settings:\n%s", body)
		}
	})
	t.Run("both, and the icon page for one", func(t *testing.T) {
		h := newTestAPI(t)
		connectApp(t, h, "Mine", "user-code")
		body := connectApp(t, h, "Acme", "org-code").Body.String()
		for _, want := range []string{"https://github.com/settings/apps/switchboard-box-ab12", "https://github.com/organizations/acme/settings/apps/switchboard-box-cd34", "“Mine”", "“Acme”"} {
			if !strings.Contains(body, want) {
				t.Errorf("two apps: the page lacks %q:\n%s", want, body)
			}
		}
		// The icon page, for an app connected before: one connection, or all of them.
		var acme string
		for _, c := range listConnections(t, h) {
			if c["name"] == "Acme" {
				acme, _ = c["id"].(string)
				if c["settings"] != "https://github.com/organizations/acme/settings/apps/switchboard-box-cd34/advanced" {
					t.Errorf("the organization's app's settings: %v", c["settings"])
				}
			}
		}
		if acme == "" {
			t.Fatal("no Acme connection")
		}
		one := connectGet(t, h, "/connect/github/icon?connection="+acme, nil).Body.String()
		if !strings.Contains(one, `href="https://github.com/organizations/acme/settings/apps/switchboard-box-cd34"`) || strings.Contains(one, "switchboard-box-ab12") ||
			!strings.Contains(one, "Download the icon") {
			t.Errorf("icon page for one connection:\n%s", one)
		}
		all := connectGet(t, h, "/connect/github/icon", nil).Body.String()
		if !strings.Contains(all, "switchboard-box-ab12") || !strings.Contains(all, "switchboard-box-cd34") {
			t.Errorf("icon page for all:\n%s", all)
		}
	})
	t.Run("no app", func(t *testing.T) {
		// Nothing connected (or a token only): the step still offers the icon, and GitHub's list
		// of the user's apps. It never blocks the page.
		h := newTestAPI(t)
		body := connectGet(t, h, "/connect/github/installed", nil).Body.String()
		if !strings.Contains(body, "GitHub is connected") || !strings.Contains(body, "Download the icon") || !strings.Contains(body, `href="https://github.com/settings/apps"`) {
			t.Errorf("no app:\n%s", body)
		}
	})
}

// listConnections is GET /api/v1/connections (a JSON array, which do doesn't decode).
func listConnections(t *testing.T, h http.Handler) []map[string]any {
	t.Helper()
	rec := connectGet(t, h, "/api/v1/connections", nil)
	var out []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("connections: %d %v %s", rec.Code, err, rec.Body.String())
	}
	return out
}
