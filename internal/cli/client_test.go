package cli

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/api"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// fakeServer answers /api/v1/* with handler, after recording the client level it was sent.
func fakeServer(t *testing.T, rangeHeader string, health string, handler http.HandlerFunc) (*atomic.Value, *bytes.Buffer) {
	t.Helper()
	var level atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		level.Store(r.Header.Get(api.ClientAPIHeader))
		if rangeHeader != "" {
			w.Header().Set(api.APIRangeHeader, rangeHeader)
		}
		if r.URL.Path == "/api/v1/health" {
			fmt.Fprint(w, health)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	oldBase, oldAPI, oldMin, oldHint := base, clientAPI, clientMin, hintOut
	var hints bytes.Buffer
	base, hintOut = srv.URL, &hints
	serverLevels.checked, serverLevels.known, serverLevels.hinted, serverLevels.version = false, false, false, ""
	t.Cleanup(func() { base, clientAPI, clientMin, hintOut = oldBase, oldAPI, oldMin, oldHint })
	return &level, &hints
}

func ok200(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `[]`) }

func TestClientSendsItsLevel(t *testing.T) {
	level, _ := fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, ok200)
	var out []any
	if err := call("GET", "/projects", nil, &out); err != nil {
		t.Fatal(err)
	}
	if level.Load() != fmt.Sprint(core.APIVersion) {
		t.Errorf("sent %v, want %d", level.Load(), core.APIVersion)
	}
	if _, err := stream("p1", 0); err != nil {
		t.Fatal(err)
	}
	if level.Load() != fmt.Sprint(core.APIVersion) {
		t.Errorf("the stream sent %v", level.Load())
	}
}

// 426: the server's words and how to update swbctl.
func TestClientTooOld(t *testing.T) {
	fakeServer(t, "3-4", `{"version":"0.5.0","api":4,"api_min":3}`, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUpgradeRequired)
		fmt.Fprintf(w, `{"error":%q}`, "this app is too old for this server (it speaks level 2; the server needs 3 or newer): update the app")
	})
	err := call("GET", "/projects", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "it speaks level 2; the server needs 3 or newer") || !strings.Contains(err.Error(), "swbctl self-update") {
		t.Errorf("got %v", err)
	}
}

// A server older than swbctl needs: refused before a change is sent, with its version.
func TestClientServerTooOld(t *testing.T) {
	var changes atomic.Int32
	fakeServer(t, "1-2", `{"version":"0.2.0","api":2,"api_min":1}`, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			changes.Add(1)
		}
		ok200(w, r)
	})
	clientMin = 3
	err := call("POST", "/projects", map[string]string{"name": "x"}, nil)
	want := "this server (0.2.0, level 2) is older than swbctl needs (3): swbctl server update"
	if err == nil || err.Error() != want {
		t.Errorf("got %v, want %q", err, want)
	}
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != ExitFailed {
		t.Errorf("exit: %v", err)
	}
	if changes.Load() != 0 {
		t.Error("the change was sent to a server that's too old")
	}
}

// A server from before the range sends no header: /health's api is used, api_min = api.
func TestClientOldServerWithoutHeader(t *testing.T) {
	fakeServer(t, "", `{"version":"0.1.0.r900.gabcdef0","api":1}`, ok200)
	clientMin = 2
	err := call("GET", "/projects", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "this server (0.1.0.r900.gabcdef0, level 1) is older than swbctl needs (2)") {
		t.Errorf("got %v", err)
	}
	// and one that's fine: no complaint
	fakeServer(t, "", `{"version":"0.1.0.r900.gabcdef0","api":2}`, ok200)
	if err := call("GET", "/projects", nil, nil); err != nil {
		t.Error(err)
	}
}

// No level is 0 or below: a server that says api 0 (in the header or /health) isn't compared;
// a present api_min of 0 is taken as given.
func TestClientLevelZeroIsNoLevel(t *testing.T) {
	for _, c := range []struct{ header, health string }{{"0-0", `{"version":"x","api":0,"api_min":0}`}, {"", `{"version":"x","api":0}`}, {"", `{"version":"x","api":-1}`}} {
		fakeServer(t, c.header, c.health, ok200)
		clientMin = 2
		if err := call("POST", "/projects", map[string]string{"name": "x"}, nil); err != nil {
			t.Errorf("%q %s: %v", c.header, c.health, err)
		}
	}
	fakeServer(t, "", `{"version":"x","api":2,"api_min":0}`, ok200)
	clientMin = 2
	if err := call("POST", "/projects", map[string]string{"name": "x"}, nil); err != nil || serverLevels.min != 0 || serverLevels.max != 2 {
		t.Errorf("%v: levels %d-%d, want 0-2", err, serverLevels.min, serverLevels.max)
	}
}

// Inside the range but a different level: silent on success, one hint on a 404 or 400.
func TestClientLevelHint(t *testing.T) {
	_, hints := fakeServer(t, fmt.Sprintf("1-%d", core.APIVersion+1), `{}`, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/projects" {
			ok200(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"not found"}`)
	})
	if err := call("GET", "/projects", nil, nil); err != nil || hints.Len() != 0 {
		t.Fatalf("%v %q", err, hints)
	}
	for range 2 {
		if err := call("GET", "/gone", nil, nil); err == nil || err.Error() != "not found" {
			t.Errorf("got %v", err)
		}
	}
	want := fmt.Sprintf("(the server is newer than this swbctl: it speaks level %d, this swbctl %d; swbctl self-update brings them together)\n", core.APIVersion+1, core.APIVersion)
	if hints.String() != want {
		t.Errorf("hints %q, want %q once", hints, want)
	}
	// the same level: no hint
	_, hints = fakeServer(t, fmt.Sprintf("1-%d", core.APIVersion), `{}`, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"no such chat"}`)
	})
	_ = call("GET", "/threads/x", nil, nil)
	if hints.Len() != 0 {
		t.Errorf("hint for a server of the same level: %q", hints)
	}
}

func TestParseRange(t *testing.T) {
	for in, want := range map[string][3]int{"1-2": {1, 2, 1}, " 2-2 ": {2, 2, 1}, "3-2": {0, 0, 0}, "2": {0, 0, 0}, "a-b": {0, 0, 0}, "": {0, 0, 0}, "0-0": {0, 0, 0}, "0-2": {0, 2, 1}} {
		lo, hi, ok := parseRange(in)
		okI := 0
		if ok {
			okI = 1
		}
		if ok && (lo != want[0] || hi != want[1]) || okI != want[2] {
			t.Errorf("%q: %d %d %v", in, lo, hi, ok)
		}
	}
}

// A /health that failed is asked again on the next request, not taken as "checked": a server
// that was briefly away still gets its levels checked.
func TestClientLevelsRetried(t *testing.T) {
	var up atomic.Bool
	fakeServer(t, "", `{}`, ok200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			http.Error(w, "starting", http.StatusBadGateway) // (no JSON, no levels)
			return
		}
		w.Header().Set(api.APIRangeHeader, fmt.Sprintf("1-%d", core.APIVersion-1))
		fmt.Fprint(w, `{"version":"0.1.9","api":1,"api_min":1}`)
	}))
	t.Cleanup(srv.Close)
	base = srv.URL
	clientMin = core.APIVersion
	if err := checkLevels(nil); err != nil {
		t.Fatalf("an unreachable /health is no verdict: %v", err)
	}
	if serverLevels.checked {
		t.Error("checked after /health failed")
	}
	up.Store(true)
	err := checkLevels(nil)
	if err == nil || !strings.Contains(err.Error(), "swbctl server update") || !strings.Contains(err.Error(), "0.1.9") {
		t.Errorf("not checked again: %v", err)
	}
	if !serverLevels.checked {
		t.Error("not checked once answered")
	}
}
