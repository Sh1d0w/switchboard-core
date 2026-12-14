package chatvm

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeChat is a chat's egress for the cache: its policy and its way out (to the test registry).
type fakeChat struct {
	http.Handler
	mu      sync.Mutex
	denied  bool
	dials   int
	address string
}

func (f *fakeChat) Allowed(host string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.denied {
		return errors.New("Blocked by Switchboard network policy")
	}
	return nil
}

func (f *fakeChat) DialUpstream(ctx context.Context, _, _ string) (net.Conn, error) {
	f.mu.Lock()
	f.dials++
	f.mu.Unlock()
	if err := f.Allowed(""); err != nil {
		return nil, err
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", f.address)
}

func digestOf(b string) string {
	s := sha256.Sum256([]byte(b))
	return "sha256:" + hex.EncodeToString(s[:])
}

// testRegistry: lib/pub pulls with an anonymous token; lib/priv only with "Bearer user".
func testRegistry(t *testing.T, blobs map[string]string) (*httptest.Server, *int) {
	hits := new(int)
	var mu sync.Mutex
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_, _ = io.WriteString(w, `{"token":"anon-`+strings.TrimPrefix(r.URL.Query().Get("scope"), "repository:")+`","expires_in":600}`)
			return
		}
		mu.Lock()
		*hits++
		mu.Unlock()
		auth := r.Header.Get("Authorization")
		priv := strings.HasPrefix(r.URL.Path, "/v2/lib/priv/")
		if (!priv && auth != "Bearer anon-lib/pub:pull") || (priv && auth != "Bearer user") {
			w.Header().Set("Www-Authenticate", `Bearer realm="https://`+r.Host+`/token",service="reg"`)
			http.Error(w, "unauthorized", 401)
			return
		}
		i := strings.LastIndex(r.URL.Path, "/")
		mu.Lock()
		body, ok := blobs[r.URL.Path[i+1:]]
		mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Docker-Content-Digest", digestOf(body))
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

func testMirror(t *testing.T, reg *httptest.Server) (*Manager, map[string]*fakeChat) {
	chats := map[string]*fakeChat{}
	for _, th := range []string{"t1", "t2", "t3"} {
		chats[th] = &fakeChat{address: reg.Listener.Addr().String()}
	}
	m, err := New(Config{Dir: t.TempDir(), Program: "/bin/true", Units: nopUnits{}, Egress: func(th string) http.Handler {
		if c := chats[th]; c != nil {
			return c
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	pool := reg.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	m.mirror.tls = &tls.Config{RootCAs: pool, ServerName: "example.com"}
	for th, p := range map[string]string{"t1": "p1", "t2": "p1", "t3": "p2"} {
		v := m.vmLocked(th)
		v.project, v.state = p, Running
	}
	m.mirror.maxWait = 0
	t.Cleanup(m.mirror.bg.Wait) // (its fetches and sweeps, before the folders go)
	return m, chats
}

// mget asks the cache as a chat; code -1: the answer was broken off.
func mget(m *Manager, thread, path, auth string) (code int, body string) {
	req := httptest.NewRequest("GET", path, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, thread))
	rec := httptest.NewRecorder()
	aborted := false
	func() {
		defer func() {
			if v := recover(); v != nil {
				if v != http.ErrAbortHandler {
					panic(v)
				}
				aborted = true
			}
		}()
		m.mirror.ServeHTTP(rec, req)
	}()
	if aborted {
		return -1, rec.Body.String()
	}
	return rec.Code, rec.Body.String()
}

// mgetNS asks for a path of registry ns (its connections still go to the test registry).
func mgetNS(m *Manager, thread, path, ns string) (int, string) {
	return mget(m, thread, path+"?ns="+ns, "")
}

// mirrorServer serves the cache over HTTP, each request as the chat its X-Thread names.
func mirrorServer(t *testing.T, m *Manager) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mirror.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, r.Header.Get("X-Thread"))))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func sget(t *testing.T, srv *httptest.Server, thread, path string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("GET", srv.URL+path, nil)
	req.Header.Set("X-Thread", thread)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// isKept: the store holds digest's object, with its meta, as what it says.
func isKept(m *Manager, digest string) bool {
	p := m.mirror.objPath(digest)
	b, err := os.ReadFile(p)
	if _, ok := readMeta(p); !ok || err != nil {
		return false
	}
	return digestOf(string(b)) == digest
}

type nopUnits struct{}

func (nopUnits) Start(context.Context, string, UnitSpec) error { return nil }
func (nopUnits) Stop(context.Context, string) error            { return nil }
func (nopUnits) Active(context.Context, string) (bool, error)  { return false, nil }
func (nopUnits) List(context.Context) ([]string, error)        { return nil, nil }

// Public content is shared by digest, whatever registry asks for it; private content is never
// kept, nor a login passed on; the chat's policy applies to what's kept too; a tag always
// goes to the registry.
func TestMirror(t *testing.T) {
	pubLayer, privLayer := "public layer", "private layer"
	blobs := map[string]string{digestOf(pubLayer): pubLayer, digestOf(privLayer): privLayer, "latest": `{"manifest":1}`, "bad": "x"}
	reg, hits := testRegistry(t, blobs)
	m, chats := testMirror(t, reg)
	ns := "?ns=" + reg.Listener.Addr().String()
	pub := "/v2/lib/pub/blobs/" + digestOf(pubLayer) + ns
	if code, body := mget(m, "t1", pub, ""); code != 200 || body != pubLayer {
		t.Fatalf("public blob: %d %q", code, body)
	}
	m.mirror.bg.Wait()
	before := *hits
	if code, body := mget(m, "t3", pub, ""); code != 200 || body != pubLayer || *hits != before { // (another project: from the cache)
		t.Fatalf("public blob, cached: %d %q, %d registry calls", code, body, *hits-before)
	}
	// its token is kept as long as its expires_in says (less a sixth)
	m.mirror.mu.Lock()
	tok := m.mirror.tokens[reg.Listener.Addr().String()+"/lib/pub"]
	m.mirror.mu.Unlock()
	if left := time.Until(tok.until); left < 490*time.Second || left > 500*time.Second {
		t.Fatalf("token kept for %v", left)
	}
	// a tag: asked of the registry each time, what it is kept by digest
	if code, body := mget(m, "t1", "/v2/lib/pub/manifests/latest"+ns, ""); code != 200 || body != `{"manifest":1}` {
		t.Fatalf("tag: %d %q", code, body)
	}
	before = *hits
	if code, _ := mget(m, "t3", "/v2/lib/pub/manifests/"+digestOf(`{"manifest":1}`)+ns, ""); code != 200 || *hits != before {
		t.Fatalf("manifest by digest: %d", code)
	}
	// private: without the login, Docker is sent to the registry itself
	priv := "/v2/lib/priv/blobs/" + digestOf(privLayer) + ns
	if code, _ := mget(m, "t1", priv, ""); code != 404 {
		t.Fatalf("private without a login: %d", code)
	}
	before = *hits
	if code, _ := mget(m, "t1", priv, "Bearer user"); code != 404 || *hits != before { // (a login: never passed on)
		t.Fatalf("private with a login: %d, %d registry calls", code, *hits-before)
	}
	if code, _ := mget(m, "t2", priv, ""); code != 404 || isKept(m, digestOf(privLayer)) {
		t.Fatalf("private, kept: %d", code)
	}
	// one store by digest: the same content asked of another registry is served from it
	before = *hits
	if code, body := mgetNS(m, "t3", "/v2/lib/pub/blobs/"+digestOf(pubLayer), "other.example:1"); code != 200 || body != pubLayer || *hits != before {
		t.Fatalf("by digest, another registry: %d, %d registry calls", code, *hits-before)
	}
	// policy: refused, cached or not
	chats["t3"].denied = true
	if code, _ := mget(m, "t3", pub, ""); code != 403 {
		t.Fatalf("refused by policy: %d", code)
	}
	// content that isn't what its digest says isn't kept, nor given whole
	zero := "sha256:" + strings.Repeat("0", 64)
	blobs[zero] = "not this"
	mget(m, "t1", "/v2/lib/pub/blobs/"+zero+ns, "") // (broken off; or, the fetch ended first, the registry's own answer as it is)
	m.mirror.bg.Wait()
	if isKept(m, zero) {
		t.Fatal("kept content that isn't its digest's")
	}
	if err := m.RemoveCache(); err != nil || m.CacheSize() != 0 || isKept(m, digestOf(pubLayer)) {
		t.Fatalf("emptied: %v %d", err, m.CacheSize())
	}
}

// Registries' names are one name each, and nothing else gets through.
func TestNormNS(t *testing.T) {
	for in, want := range map[string]string{
		"docker.io": "docker.io", "index.docker.io": "docker.io", "registry-1.docker.io": "docker.io", "Docker.IO": "docker.io",
		"docker.io:443": "docker.io", "gcr.io:443": "gcr.io", "GCR.io.": "gcr.io", "localhost:5000": "localhost:5000",
		"10.0.0.1:5000": "10.0.0.1:5000", "europe-docker.pkg.dev": "europe-docker.pkg.dev",
	} {
		if got, ok := normNS(in); !ok || got != want {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
	for _, in := range []string{"", ".", "..", "a/b", "../x", "a..b", "-a", "a b", "[::1]:5000", strings.Repeat("a", 256)} {
		if got, ok := normNS(in); ok {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
	if upstreamHost("docker.io") != "registry-1.docker.io" || upstreamHost("gcr.io") != "gcr.io" {
		t.Fatal("upstream hosts")
	}
}

// Past its cap a fetch's sweep lets the least recently used go, to 90%.
func TestMirrorLimit(t *testing.T) {
	blobs := map[string]string{}
	var digests []string
	for i := range 5 {
		b := fmt.Sprintf("%0100d", i)
		blobs[digestOf(b)] = b
		digests = append(digests, digestOf(b))
	}
	reg, _ := testRegistry(t, blobs)
	m, _ := testMirror(t, reg)
	m.mirror.max = 450 // (four fit; the fifth makes it let the oldest go, to 90%)
	ns := "?ns=" + reg.Listener.Addr().String()
	for i, d := range digests {
		if code, _ := mget(m, "t1", "/v2/lib/pub/blobs/"+d+ns, ""); code != 200 {
			t.Fatal(code)
		}
		m.mirror.bg.Wait()
		old := time.Now().Add(time.Duration(i-10) * time.Minute) // (each older than the next)
		_ = os.Chtimes(m.mirror.objPath(d), old, old)
	}
	m.mirror.sweep(false)
	if n := m.CacheSize(); n > 405 {
		t.Fatalf("over 90%% of the cap: %d", n)
	}
	if !isKept(m, digests[4]) || isKept(m, digests[0]) || !isKept(m, digests[1]) {
		t.Fatalf("kept: %v %v %v", isKept(m, digests[0]), isKept(m, digests[1]), isKept(m, digests[4]))
	}
}

// An answer without a length is passed on in full, never kept.
func TestMirrorEndless(t *testing.T) {
	reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Docker-Content-Digest", digestOf("x"))
		chunk := strings.Repeat("y", 1000)
		for range 50 { // (chunked: no length given)
			_, _ = io.WriteString(w, chunk)
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(reg.Close)
	m, _ := testMirror(t, reg)
	m.mirror.max = 4000
	code, body := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf("x")+"?ns="+reg.Listener.Addr().String(), "")
	if code != 200 || len(body) != 50000 {
		t.Fatalf("%d, %d bytes", code, len(body))
	}
	m.mirror.bg.Wait()
	if n := m.CacheSize(); n != 0 {
		t.Fatalf("kept %d bytes", n)
	}
	if parts, _ := os.ReadDir(m.mirror.partsDir()); len(parts) != 0 {
		t.Fatalf("left %d parts", len(parts))
	}
}

// A registry's name is a folder of nothing: nothing else gets through.
func TestMirrorRegistryNames(t *testing.T) {
	reg, _ := testRegistry(t, map[string]string{})
	m, _ := testMirror(t, reg)
	for _, ns := range []string{".", "..", "a/b", "..%2Fx", "a..b", "-a", "a b"} {
		if code, _ := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf("x")+"?ns="+url.QueryEscape(ns), ""); code != 404 {
			t.Errorf("ns %q: %d", ns, code)
		}
	}
}

// Docker Hub's mirror (registry-mirrors) is asked without ns: it is Docker Hub's content.
func TestMirrorDockerHub(t *testing.T) {
	layer := "hub layer"
	reg, _ := testRegistry(t, map[string]string{digestOf(layer): layer})
	m, _ := testMirror(t, reg)
	if code, body := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf(layer), ""); code != 200 || body != layer {
		t.Fatalf("%d %q", code, body)
	}
	m.mirror.bg.Wait()
	if !isKept(m, digestOf(layer)) {
		t.Fatal("not kept")
	}
}

// A guest names the registries and repositories, and their answers are as long as they like:
// the tokens remembered stay within their number and length; each for its expires_in.
func TestMirrorTokensBounded(t *testing.T) {
	m, _ := testMirror(t, httptest.NewTLSServer(http.NotFoundHandler()))
	for i := range maxTokens * 3 {
		m.mirror.remember(fmt.Sprintf("r%d.example/lib/x", i), "Bearer t", time.Minute)
	}
	m.mirror.remember("big.example/lib/x", "Bearer "+strings.Repeat("t", maxTokenLen), time.Minute)
	m.mirror.mu.Lock()
	n := len(m.mirror.tokens)
	_, big := m.mirror.tokens["big.example/lib/x"]
	m.mirror.mu.Unlock()
	if n > maxTokens || big {
		t.Fatalf("%d tokens kept, the long one kept: %v", n, big)
	}
	if code, _ := mgetNS(m, "t1", "/v2/"+strings.Repeat("a", maxRepoName+1)+"/manifests/latest", "example.com"); code != 404 {
		t.Fatalf("a name too long: %d", code)
	}
	for in, want := range map[int64]time.Duration{0: 50 * time.Second, -5: 50 * time.Second, 6: 5 * time.Second, 300: 250 * time.Second,
		3600: 50 * time.Minute, 1 << 40: 50 * time.Minute} {
		if got := tokenTTL(in); got != want {
			t.Errorf("expires_in %d: %v", in, got)
		}
	}
	m.mirror.remember("short.example/lib/x", "Bearer t", 0)
	if m.mirror.token("short.example/lib/x") != "" {
		t.Fatal("a token without a life kept")
	}
}

// What is being fetched into the cache at once stays within half its cap.
func TestMirrorPartsBudget(t *testing.T) {
	m, _ := testMirror(t, httptest.NewTLSServer(http.NotFoundHandler()))
	m.mirror.max = 1000
	if !m.mirror.reserve(400) || m.mirror.reserve(200) {
		t.Fatal("past half the cap")
	}
	m.mirror.reserve(-400)
	if !m.mirror.reserve(500) {
		t.Fatal("room not given back")
	}
}

// gatedRegistry serves one blob: half of it, then the rest once release is closed. Each GET
// of the blob is counted, its Range noted.
type gatedRegistry struct {
	*httptest.Server
	body    string
	release chan struct{}
	mu      sync.Mutex
	gets    int
	ranges  []string
	// breakFirst: the first answer stops after half (its connection closed); then a Range
	// is answered 206 (or 200 with all of it, ignoreRange)
	breakFirst, ignoreRange bool
}

func newGatedRegistry(t *testing.T, body string) *gatedRegistry {
	g := &gatedRegistry{body: body, release: make(chan struct{})}
	g.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_, _ = io.WriteString(w, `{"token":"anon"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer anon" {
			w.Header().Set("Www-Authenticate", `Bearer realm="https://`+r.Host+`/token",service="reg"`)
			http.Error(w, "unauthorized", 401)
			return
		}
		g.mu.Lock()
		g.gets++
		first := g.gets == 1
		g.ranges = append(g.ranges, r.Header.Get("Range"))
		g.mu.Unlock()
		half := len(g.body) / 2
		w.Header().Set("Docker-Content-Digest", digestOf(g.body))
		if rg := r.Header.Get("Range"); rg != "" && !g.ignoreRange {
			var from int
			fmt.Sscanf(rg, "bytes=%d-", &from)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(g.body)-1, len(g.body)))
			w.Header().Set("Content-Length", fmt.Sprint(len(g.body)-from))
			w.WriteHeader(206)
			_, _ = io.WriteString(w, g.body[from:])
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(g.body)))
		_, _ = io.WriteString(w, g.body[:half])
		w.(http.Flusher).Flush()
		if first && g.breakFirst {
			panic(http.ErrAbortHandler)
		}
		<-g.release
		_, _ = io.WriteString(w, g.body[half:])
	}))
	t.Cleanup(g.Close)
	return g
}

// One fetch per digest, whichever chats ask: the first one goes away midway, the fetch goes
// on, and another chat's request (another project's) gets all of it from the same fetch.
func TestMirrorSingleFlight(t *testing.T) {
	body := strings.Repeat("abcdefgh", 64<<10) // (512 KiB)
	g := newGatedRegistry(t, body)
	m, _ := testMirror(t, g.Server)
	srv := mirrorServer(t, m)
	path := "/v2/lib/pub/blobs/" + digestOf(body) + "?ns=" + g.Listener.Addr().String()
	a := sget(t, srv, "t1", path)
	if a.StatusCode != 200 {
		t.Fatal(a.Status)
	}
	if _, err := io.ReadFull(a.Body, make([]byte, len(body)/4)); err != nil {
		t.Fatal(err)
	}
	a.Body.Close() // (the first client goes away)
	done := make(chan string)
	go func() {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("X-Thread", "t3")
		b, err := srv.Client().Do(req)
		if err != nil {
			done <- err.Error()
			return
		}
		got, _ := io.ReadAll(b.Body)
		b.Body.Close()
		done <- fmt.Sprint(b.StatusCode, " ", len(got), " ", string(got) == body)
	}()
	for deadline := time.Now().Add(10 * time.Second); ; { // (the second one joins the fetch)
		m.mirror.mu.Lock()
		fl := m.mirror.flights[digestOf(body)]
		m.mirror.mu.Unlock()
		if fl == nil {
			t.Fatal("the fetch stopped with its first client")
		}
		fl.mu.Lock()
		joins := fl.joins
		fl.mu.Unlock()
		if joins == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d joined", joins)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(g.release)
	if got := <-done; got != fmt.Sprint(200, " ", len(body), " ", true) {
		t.Fatalf("second client: %s", got)
	}
	m.mirror.bg.Wait()
	if g.gets != 1 || !isKept(m, digestOf(body)) {
		t.Fatalf("%d fetches, kept %v", g.gets, isKept(m, digestOf(body)))
	}
}

// An answer that breaks off is asked for again from where it stopped (Range); a registry
// that answers that with all of it again has what's there skipped.
func TestMirrorResume(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		t.Run(fmt.Sprint("ignoreRange=", ignore), func(t *testing.T) {
			body := strings.Repeat("0123456789abcdef", 16<<10) // (256 KiB)
			g := newGatedRegistry(t, body)
			g.breakFirst, g.ignoreRange = true, ignore
			close(g.release)
			m, _ := testMirror(t, g.Server)
			code, got := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf(body)+"?ns="+g.Listener.Addr().String(), "")
			if code != 200 || got != body {
				t.Fatalf("%d, %d bytes", code, len(got))
			}
			m.mirror.bg.Wait()
			var from int
			if g.gets == 2 {
				fmt.Sscanf(g.ranges[1], "bytes=%d-", &from)
			}
			if g.gets != 2 || from <= 0 || from > len(body)/2 || !isKept(m, digestOf(body)) {
				t.Fatalf("%d fetches, ranges %q, kept %v", g.gets, g.ranges, isKept(m, digestOf(body)))
			}
		})
	}
}

// A client's Range is served from a kept object, and from a fetch in flight.
func TestMirrorRange(t *testing.T) {
	body := strings.Repeat("0123456789", 10<<10)
	g := newGatedRegistry(t, body)
	m, _ := testMirror(t, g.Server)
	srv := mirrorServer(t, m)
	path := "/v2/lib/pub/blobs/" + digestOf(body) + "?ns=" + g.Listener.Addr().String()
	a := sget(t, srv, "t1", path) // (in flight, held at half)
	defer a.Body.Close()
	ranged := func() (int, string) {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("X-Thread", "t2")
		req.Header.Set("Range", "bytes=10-19")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, got := ranged(); code != 206 || got != body[10:20] {
		t.Fatalf("from the fetch: %d %q", code, got)
	}
	close(g.release)
	_, _ = io.ReadAll(a.Body)
	m.mirror.bg.Wait()
	if code, got := ranged(); code != 206 || got != body[10:20] || g.gets != 1 {
		t.Fatalf("from the store: %d %q, %d fetches", code, got, g.gets)
	}
	for in, want := range map[string][3]int64{"bytes=0-": {0, 99, 1}, "bytes=5-9": {5, 9, 1}, "bytes=-10": {90, 99, 1}, "bytes=95-200": {95, 99, 1}, "bytes=100-": {0, 0, 0}} {
		rg, ok := parseRange(in)
		from, to, ok2 := rg.within(100)
		if !ok || from != want[0] || to != want[1] || ok2 != (want[2] == 1) {
			t.Errorf("%s: %d-%d %v %v", in, from, to, ok, ok2)
		}
	}
	for _, in := range []string{"", "bytes=1-2,4-5", "items=1-2", "bytes=5-1", "bytes=x-"} {
		if _, ok := parseRange(in); ok {
			t.Errorf("%q read as a range", in)
		}
	}
}

// What a fetch keeps is synced before it is moved in; an object is checked against its
// digest at its first serve after a start, and a damaged one is fetched again.
func TestMirrorDurable(t *testing.T) {
	layer := strings.Repeat("layer", 1000)
	reg, hits := testRegistry(t, map[string]string{digestOf(layer): layer})
	m, _ := testMirror(t, reg)
	var mu sync.Mutex
	var synced []string
	m.mirror.syncFile = func(f interface{ Sync() error }) error {
		mu.Lock()
		defer mu.Unlock()
		synced = append(synced, f.(*os.File).Name())
		return nil
	}
	ns := "?ns=" + reg.Listener.Addr().String()
	if code, _ := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf(layer)+ns, ""); code != 200 {
		t.Fatal(code)
	}
	m.mirror.bg.Wait()
	obj := m.mirror.objPath(digestOf(layer))
	if len(synced) != 2 || filepath.Dir(synced[0]) != m.mirror.partsDir() || synced[1] != filepath.Dir(obj) {
		t.Fatalf("synced %q", synced)
	}
	// a start: what's there is checked once
	restart := func() {
		m.mirror.mu.Lock()
		m.mirror.verified = map[string]bool{}
		m.mirror.mu.Unlock()
	}
	restart()
	before := *hits
	if code, body := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf(layer)+ns, ""); code != 200 || body != layer || *hits != before {
		t.Fatalf("intact: %d, %d registry calls", code, *hits-before)
	}
	restart()
	if err := os.WriteFile(obj, []byte(strings.Repeat("x", len(layer))), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, body := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf(layer)+ns, ""); code != 200 || body != layer || *hits == before {
		t.Fatalf("damaged: %d, %d registry calls", code, *hits-before)
	}
	m.mirror.bg.Wait()
	if !isKept(m, digestOf(layer)) {
		t.Fatal("not fetched again")
	}
}

// A 429 or a 5xx is never kept, nor remembered: the next request asks again.
func TestMirrorErrorsNotKept(t *testing.T) {
	layer := "rate limited layer"
	var mu sync.Mutex
	answers := []int{429, 503, 200}
	reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		code := answers[0]
		if len(answers) > 1 {
			answers = answers[1:]
		}
		mu.Unlock()
		if code != 200 {
			http.Error(w, "slow down", code)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(layer)))
		_, _ = io.WriteString(w, layer)
	}))
	t.Cleanup(reg.Close)
	m, _ := testMirror(t, reg)
	path := "/v2/lib/pub/blobs/" + digestOf(layer) + "?ns=" + reg.Listener.Addr().String()
	for i, want := range []int{404, 404, 200} {
		code, _ := mget(m, "t1", path, "")
		m.mirror.bg.Wait()
		m.mirror.mu.Lock()
		left := len(m.mirror.flights)
		m.mirror.mu.Unlock()
		if code != want || left != 0 || isKept(m, digestOf(layer)) != (want == 200) {
			t.Fatalf("answer %d: %d, %d fetches left, kept %v", i, code, left, isKept(m, digestOf(layer)))
		}
	}
}

// Emptying the cache while a fetch is in flight: its readers still get all of it; it isn't kept.
func TestMirrorEmptiedInFlight(t *testing.T) {
	body := strings.Repeat("z", 64<<10)
	g := newGatedRegistry(t, body)
	m, _ := testMirror(t, g.Server)
	srv := mirrorServer(t, m)
	a := sget(t, srv, "t1", "/v2/lib/pub/blobs/"+digestOf(body)+"?ns="+g.Listener.Addr().String())
	defer a.Body.Close()
	if _, err := io.ReadFull(a.Body, make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if err := m.RemoveCache(); err != nil {
		t.Fatal(err)
	}
	close(g.release)
	rest, err := io.ReadAll(a.Body)
	if err != nil || len(rest) != len(body)-100 {
		t.Fatalf("%v, %d bytes", err, len(rest))
	}
	m.mirror.bg.Wait()
	if isKept(m, digestOf(body)) || m.CacheSize() != 0 {
		t.Fatal("kept after the cache was emptied")
	}
}

// putObj puts content in the store as an object used at at (meta: with its meta).
func putObj(t *testing.T, mr *mirror, content string, at time.Time, meta bool) string {
	t.Helper()
	d := digestOf(content)
	p := mr.objPath(d)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if meta {
		if err := os.WriteFile(p+".meta", []byte(`{"public":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(p, at, at)
	return p
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// The sweep's rules: its cap (least recently used first, to 90%), 30 days unused, a disk
// running low (to half), parts no fetch writes, metas without their object, objects without
// their meta.
func TestMirrorSweep(t *testing.T) {
	m, _ := testMirror(t, httptest.NewTLSServer(http.NotFoundHandler()))
	mr := m.mirror
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	mr.now = func() time.Time { return now }
	mr.free = func() int64 { return 100 << 30 }
	mr.max = 1000
	var objs []string
	for i := range 5 { // (300 bytes each, the first the least recently used)
		objs = append(objs, putObj(t, mr, fmt.Sprintf("%0300d", i), now.Add(time.Duration(i-10)*time.Minute), true))
	}
	old := putObj(t, mr, "unused for a month", now.Add(-31*24*time.Hour), true)
	bare := putObj(t, mr, "no meta", now, false)
	orphan := mr.objPath(digestOf("gone")) + ".meta"
	_ = os.MkdirAll(filepath.Dir(orphan), 0o700)
	_ = os.WriteFile(orphan, []byte(`{"public":true}`), 0o600)
	_ = os.MkdirAll(mr.partsDir(), 0o700)
	stale, fresh, writing := filepath.Join(mr.partsDir(), "part-1"), filepath.Join(mr.partsDir(), "part-2"), filepath.Join(mr.partsDir(), "part-3")
	for _, p := range []string{stale, fresh, writing} {
		_ = os.WriteFile(p, []byte("part"), 0o600)
	}
	_ = os.Chtimes(stale, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	_ = os.Chtimes(fresh, now.Add(-time.Minute), now.Add(-time.Minute))
	_ = os.Chtimes(writing, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	mr.flights["sha256:x"] = &flight{path: writing, wake: make(chan struct{}), started: make(chan struct{})}
	mr.sweep(false)
	if exists(objs[0]) || exists(objs[1]) || !exists(objs[2]) || !exists(objs[4]) || exists(objs[0]+".meta") {
		t.Fatalf("cap: %v %v %v %v", exists(objs[0]), exists(objs[1]), exists(objs[2]), exists(objs[4]))
	}
	if exists(old) || exists(bare) || exists(orphan) {
		t.Fatalf("unused %v, no meta %v, orphan meta %v", exists(old), exists(bare), exists(orphan))
	}
	if exists(stale) || !exists(fresh) || !exists(writing) {
		t.Fatalf("parts: stale %v, fresh %v, writing %v", exists(stale), exists(fresh), exists(writing))
	}
	if n := m.CacheSize(); n != 900 {
		t.Fatalf("size %d", n)
	}
	// at start: every part no fetch writes
	mr.sweep(true)
	if exists(fresh) || !exists(writing) {
		t.Fatalf("parts at start: fresh %v, writing %v", exists(fresh), exists(writing))
	}
	// a disk running low: to half
	mr.free = func() int64 { return 1 << 30 }
	mr.sweep(false)
	if exists(objs[2]) || !exists(objs[4]) || m.CacheSize() > 450 {
		t.Fatalf("low disk: %v %v %d", exists(objs[2]), exists(objs[4]), m.CacheSize())
	}
	delete(mr.flights, "sha256:x")
}

// The old layout (public/<registry>/<hex>, its .type beside it) moves into the store and is
// served from it.
func TestMirrorMigrate(t *testing.T) {
	layer := "an old layer"
	reg, hits := testRegistry(t, map[string]string{digestOf(layer): layer})
	m, _ := testMirror(t, reg)
	h := strings.TrimPrefix(digestOf(layer), "sha256:")
	dir := filepath.Join(m.mirror.dir, "public", "docker.io")
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, h), []byte(layer), 0o600)
	_ = os.WriteFile(filepath.Join(dir, h+".type"), []byte("application/vnd.oci.image.layer.v1.tar+gzip"), 0o600)
	_ = os.MkdirAll(m.mirror.partsDir(), 0o700)
	_ = os.WriteFile(filepath.Join(m.mirror.partsDir(), "part-old"), []byte("x"), 0o600)
	m.mirror.start()
	md, ok := readMeta(m.mirror.objPath(digestOf(layer)))
	if !ok || !md.Public || md.Type != "application/vnd.oci.image.layer.v1.tar+gzip" || !isKept(m, digestOf(layer)) {
		t.Fatalf("moved: %+v %v", md, ok)
	}
	if exists(filepath.Join(m.mirror.dir, "public")) || exists(m.mirror.partsDir()) {
		t.Fatal("the old layout or a part left")
	}
	before := *hits
	if code, body := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf(layer)+"?ns="+reg.Listener.Addr().String(), ""); code != 200 || body != layer || *hits != before {
		t.Fatalf("served: %d, %d registry calls", code, *hits-before)
	}
}

// The machine's setting: kept across a restart, 0 the default.
func TestCacheMaxSetting(t *testing.T) {
	m, _ := testMirror(t, httptest.NewTLSServer(http.NotFoundHandler()))
	if m.CacheMax() != defaultCacheMax {
		t.Fatal(m.CacheMax())
	}
	if err := m.SetCacheMax(5 << 30); err != nil || m.CacheMax() != 5<<30 || readCacheMax(m.cfg.Dir) != 5<<30 {
		t.Fatalf("%v %d", err, m.CacheMax())
	}
	if err := m.SetCacheMax(0); err != nil || m.CacheMax() != defaultCacheMax || readCacheMax(m.cfg.Dir) != defaultCacheMax {
		t.Fatalf("%v %d", err, m.CacheMax())
	}
	if m.SetCacheMax(-1) == nil {
		t.Fatal("negative taken")
	}
}

// A link that keeps breaking: each answer brings a little more, so the fetch goes on past
// flightTries answers until all of it is there.
func TestMirrorResumeMany(t *testing.T) {
	body := strings.Repeat("0123456789abcdef", 4<<10) // (64 KiB, 10 KiB an answer)
	var mu sync.Mutex
	gets := 0
	reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gets++
		mu.Unlock()
		from := 0
		if rg := r.Header.Get("Range"); rg != "" {
			fmt.Sscanf(rg, "bytes=%d-", &from)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(body)-1, len(body)))
			w.Header().Set("Content-Length", fmt.Sprint(len(body)-from))
			w.WriteHeader(206)
		} else {
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		}
		end := min(from+10<<10, len(body))
		_, _ = io.WriteString(w, body[from:end])
		w.(http.Flusher).Flush()
		if end < len(body) {
			panic(http.ErrAbortHandler)
		}
	}))
	t.Cleanup(reg.Close)
	m, _ := testMirror(t, reg)
	code, got := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf(body)+"?ns="+reg.Listener.Addr().String(), "")
	m.mirror.bg.Wait()
	if code != 200 || got != body || gets <= flightTries || !isKept(m, digestOf(body)) {
		t.Fatalf("%d, %d bytes, %d answers, kept %v", code, len(got), gets, isKept(m, digestOf(body)))
	}
	if w := (&mirror{maxWait: time.Minute}).retryWait(4); w != 10*time.Second {
		t.Fatalf("wait %v", w)
	}
}
