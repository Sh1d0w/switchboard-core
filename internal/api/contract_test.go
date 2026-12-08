package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// The version and compatibility contract (docs/site/reference/versions.md): the levels in the
// code equal docs/site/reference/compat.json, /health and /whoami answer exactly the keys it
// documents, every response carries the levels, a too-old client gets 426, and no level is
// raised before the clients can take it.

type compatTable struct {
	API         int `json:"api"`
	APIMin      int `json:"api_min"`
	Protocol    int `json:"protocol"`
	SetupSchema int `json:"setup_schema"`
	Levels      []struct {
		API   int    `json:"api"`
		Since string `json:"since"`
		What  string `json:"what"`
	} `json:"levels"`
	Clients map[string]struct {
		ReleasedAPI int     `json:"released_api"`
		RangeSince  *string `json:"range_since"`
	} `json:"clients"`
	Keys map[string][]string `json:"keys"`
}

func readCompat(t *testing.T) compatTable {
	t.Helper()
	b, err := os.ReadFile("../../docs/site/reference/compat.json")
	if err != nil {
		t.Fatal(err)
	}
	var c compatTable
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		t.Fatalf("compat.json: %v", err)
	}
	return c
}

// checkCompat is what keeps a level from being raised too early.
func checkCompat(c compatTable) []string {
	var errs []string
	if c.APIMin < 1 || c.APIMin > c.API {
		errs = append(errs, fmt.Sprintf("api_min %d must be 1..api (%d)", c.APIMin, c.API))
	}
	if len(c.Levels) == 0 || c.Levels[len(c.Levels)-1].API != c.API {
		errs = append(errs, fmt.Sprintf("the last levels row must be api %d", c.API))
	}
	for i, l := range c.Levels {
		if l.API != i+1 || l.Since == "" || l.What == "" {
			errs = append(errs, fmt.Sprintf("levels[%d] must be level %d with since and what", i, i+1))
		}
	}
	for _, name := range []string{"desktop", "android"} {
		if _, ok := c.Clients[name]; !ok {
			errs = append(errs, "no clients."+name)
		}
	}
	for name, cl := range c.Clients {
		// api_min may rise only to a level every client has released (else that client is
		// refused with a 426 everywhere)
		if c.APIMin > cl.ReleasedAPI {
			errs = append(errs, fmt.Sprintf("api_min %d is above %s's released level %d: its installs would be refused", c.APIMin, name, cl.ReleasedAPI))
		}
		// a client released before it compares ranges says "older than the server" to any api
		// above its own: api may exceed its released level only once it has range_since
		if c.API > cl.ReleasedAPI && cl.RangeSince == nil {
			errs = append(errs, fmt.Sprintf("api %d is above %s's released level %d, and %s doesn't compare ranges yet (range_since is null): every install would say it's older than the server", c.API, name, cl.ReleasedAPI, name))
		}
	}
	return errs
}

func TestContractLevelsMatchCompatJSON(t *testing.T) {
	c := readCompat(t)
	for _, x := range []struct {
		name       string
		code, json int
	}{
		{"core.APIVersion / api", core.APIVersion, c.API},
		{"core.APIMin / api_min", core.APIMin, c.APIMin},
		{"core.ProtocolVersion / protocol", core.ProtocolVersion, c.Protocol},
		{"core.SetupSchema / setup_schema", core.SetupSchema, c.SetupSchema},
	} {
		if x.code != x.json {
			t.Errorf("%s: the code says %d, compat.json %d (a level changes only with its compat.json row)", x.name, x.code, x.json)
		}
	}
	for _, e := range checkCompat(c) {
		t.Error(e)
	}
}

// The premature-raise guard itself, on tables it must refuse and accept.
func TestContractPrematureRaise(t *testing.T) {
	since := "0.3.0"
	table := func(api, apiMin, desktop, android int, desktopRange, androidRange *string) compatTable {
		var c compatTable
		c.API, c.APIMin = api, apiMin
		for i := 1; i <= api; i++ {
			c.Levels = append(c.Levels, struct {
				API   int    `json:"api"`
				Since string `json:"since"`
				What  string `json:"what"`
			}{i, "0.1.0", "x"})
		}
		c.Clients = map[string]struct {
			ReleasedAPI int     `json:"released_api"`
			RangeSince  *string `json:"range_since"`
		}{"desktop": {desktop, desktopRange}, "android": {android, androidRange}}
		return c
	}
	for _, x := range []struct {
		name string
		c    compatTable
		bad  bool
	}{
		{"today", table(2, 1, 2, 2, nil, nil), false},
		{"api raised before android compares ranges", table(3, 1, 2, 2, &since, nil), true},
		{"api raised before the desktop compares ranges", table(3, 1, 2, 2, nil, &since), true},
		{"api raised once both compare ranges", table(3, 1, 2, 2, &since, &since), false},
		{"api_min above a released client", table(3, 3, 3, 2, &since, &since), true},
		{"api_min at the released level of both", table(3, 2, 2, 2, &since, &since), false},
		{"api_min above api", table(2, 3, 3, 3, nil, nil), true},
	} {
		if errs := checkCompat(x.c); (len(errs) > 0) != x.bad {
			t.Errorf("%s: errors %v, want bad=%v", x.name, errs, x.bad)
		}
	}
	c := table(2, 1, 2, 2, nil, nil)
	c.Levels = c.Levels[:1]
	if len(checkCompat(c)) == 0 {
		t.Error("a missing levels row for api passed")
	}
}

func TestContractHealthAndWhoami(t *testing.T) {
	c := readCompat(t)
	h := newTestAPI(t)
	want := fmt.Sprintf("%d-%d", core.APIMin, core.APIVersion)
	for _, ep := range []string{"health", "whoami"} {
		req := httptest.NewRequest("GET", "/api/v1/"+ep, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s: %d", ep, rec.Code)
		}
		if got := rec.Header().Get(APIRangeHeader); got != want {
			t.Errorf("%s: %s %q, want %q", ep, APIRangeHeader, got, want)
		}
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		doc := slices.Clone(c.Keys[ep])
		sort.Strings(doc)
		if !slices.Equal(keys, doc) {
			t.Errorf("%s answers %v; compat.json documents %v", ep, keys, doc)
		}
		if m["api"] != float64(core.APIVersion) || m["api_min"] != float64(core.APIMin) || m["version"] != core.Build {
			t.Errorf("%s: %v", ep, m)
		}
	}
}

// Every response carries the levels: the API's, a 404, the machines' routes, and the host
// guard's 421.
func TestContractHeaderEverywhere(t *testing.T) {
	h := newTestAPI(t)
	want := fmt.Sprintf("%d-%d", core.APIMin, core.APIVersion)
	guard := HostGuard(h, "http://127.0.0.1:7777")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/health", nil)
	req.Host = "evil.example"
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusMisdirectedRequest || rec.Header().Get(APIRangeHeader) != want {
		t.Errorf("the 421: %d %q", rec.Code, rec.Header().Get(APIRangeHeader))
	}
	// an unknown host is refused as such, whatever level the request says it speaks
	rec = httptest.NewRecorder()
	req.Header.Set(ClientAPIHeader, "0")
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusMisdirectedRequest {
		t.Errorf("an unknown host with a too-old level: %d", rec.Code)
	}
	for _, r := range [][2]string{{"GET", "/api/v1/projects"}, {"GET", "/api/v1/nothing-here"}, {"POST", "/machine/v1/hello"}, {"GET", "/machine/install.sh"}} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(r[0], r[1], nil))
		if got := rec.Header().Get(APIRangeHeader); got != want {
			t.Errorf("%s %s (%d): %s %q, want %q", r[0], r[1], rec.Code, APIRangeHeader, got, want)
		}
	}
}

// A client that declares a level below api_min gets 426 with the documented text; no header,
// a level in range, a newer one or a value that isn't a number go through; /health and /whoami
// answer it anyway.
func TestContractTooOldClient(t *testing.T) {
	h := newTestAPI(t)
	send := func(method, path, level string) (int, map[string]any, http.Header) {
		req := httptest.NewRequest(method, path, nil)
		if level != "-" {
			req.Header.Set(ClientAPIHeader, level)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var m map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return rec.Code, m, rec.Header()
	}
	old := fmt.Sprint(core.APIMin - 1)
	code, m, hdr := send("GET", "/api/v1/projects", old)
	wantText := fmt.Sprintf("this app is too old for this server (it speaks level %d; the server needs %d or newer): update the app", core.APIMin-1, core.APIMin)
	if code != http.StatusUpgradeRequired || m["error"] != wantText {
		t.Errorf("level %s: %d %v, want 426 %q", old, code, m, wantText)
	}
	if hdr.Get(APIRangeHeader) == "" {
		t.Error("the 426 lacks the Switchboard-Api header")
	}
	if code, _, _ := send("POST", "/api/v1/projects", old); code != http.StatusUpgradeRequired {
		t.Errorf("a change from a too-old client: %d", code)
	}
	for _, lvl := range []string{"-", fmt.Sprint(core.APIMin), fmt.Sprint(core.APIVersion), fmt.Sprint(core.APIVersion + 5), "abc", ""} {
		if code, m, _ := send("GET", "/api/v1/projects", lvl); code != 200 {
			t.Errorf("level %q: %d %v", lvl, code, m)
		}
	}
	for _, ep := range []string{"/api/v1/health", "/api/v1/whoami"} {
		for _, method := range []string{"GET", "HEAD"} {
			if code, _, hdr := send(method, ep, old); code != 200 || hdr.Get(APIRangeHeader) == "" {
				t.Errorf("%s %s for a too-old client: %d", method, ep, code)
			}
		}
		// only reading them is exempt
		if code, _, _ := send("POST", ep, old); code != http.StatusUpgradeRequired {
			t.Errorf("POST %s for a too-old client: %d", ep, code)
		}
	}
	// machines' routes are exempt: a machine is matched by protocol and build, not by level
	for _, r := range [][2]string{{"POST", "/machine/v1/hello"}, {"GET", "/machine/v1/binary"}, {"GET", "/machine/install.sh"}} {
		if code, _, hdr := send(r[0], r[1], old); code == http.StatusUpgradeRequired || hdr.Get(APIRangeHeader) == "" {
			t.Errorf("%s %s with a too-old level: %d", r[0], r[1], code)
		}
	}
	// the design's example wording, for a server at api_min 2
	if TooOldText(1) != fmt.Sprintf("this app is too old for this server (it speaks level 1; the server needs %d or newer): update the app", core.APIMin) {
		t.Error(TooOldText(1))
	}
}
