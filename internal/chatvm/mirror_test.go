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
	"sync/atomic"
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
func testRegistry(t *testing.T, blobs map[string]string) (*httptest.Server, *atomic.Int64) {
	hits := new(atomic.Int64)
	var mu sync.Mutex
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_, _ = io.WriteString(w, `{"token":"anon-`+strings.TrimPrefix(r.URL.Query().Get("scope"), "repository:")+`","expires_in":600}`)
			return
		}
		hits.Add(1)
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
	m.mirror.free = func() int64 { return 100 << 30 } // (the tests' disk is never the question, unless they say so)
	t.Cleanup(m.mirror.bg.Wait)                       // (its fetches and sweeps, before the folders go)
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

// mask asks the cache as a chat with method, and gives the whole answer.
func mask(m *Manager, thread, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, thread))
	rec := httptest.NewRecorder()
	m.mirror.ServeHTTP(rec, req)
	return rec
}

// testManifest is a manifest that says what it is.
const testManifest = `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"sha256:c"},"layers":[]}`

// flightOf is the fetch of digest from the registry at ns, if one runs.
func flightOf(m *Manager, ns, digest string) *flight {
	m.mirror.mu.Lock()
	defer m.mirror.mu.Unlock()
	return m.mirror.flights[ns+"@"+digest]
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
func (nopUnits) Cgroup(context.Context, string) string         { return "" }
func (nopUnits) Holds(context.Context, int, string) bool       { return false }

// Public content is shared by digest, whatever registry asks for it; private content is never
// kept, nor a login passed on; the chat's policy applies to what's kept too; a tag always
// goes to the registry.
func TestMirror(t *testing.T) {
	pubLayer, privLayer := "public layer", "private layer"
	zero := "sha256:" + strings.Repeat("0", 64)
	blobs := map[string]string{digestOf(pubLayer): pubLayer, digestOf(privLayer): privLayer, "latest": testManifest, "bad": "x", zero: "not this"}
	reg, hits := testRegistry(t, blobs)
	m, chats := testMirror(t, reg)
	ns := "?ns=" + reg.Listener.Addr().String()
	pub := "/v2/lib/pub/blobs/" + digestOf(pubLayer) + ns
	if code, body := mget(m, "t1", pub, ""); code != 200 || body != pubLayer {
		t.Fatalf("public blob: %d %q", code, body)
	}
	m.mirror.bg.Wait()
	before := hits.Load()
	if code, body := mget(m, "t3", pub, ""); code != 200 || body != pubLayer || hits.Load() != before { // (another project: from the cache)
		t.Fatalf("public blob, cached: %d %q, %d registry calls", code, body, hits.Load()-before)
	}
	// its token is kept as long as its expires_in says (less a sixth)
	m.mirror.mu.Lock()
	tok := m.mirror.tokens[reg.Listener.Addr().String()+"/lib/pub"]
	m.mirror.mu.Unlock()
	if left := time.Until(tok.until); left < 490*time.Second || left > 500*time.Second {
		t.Fatalf("token kept for %v", left)
	}
	// a tag: asked of the registry each time, what it is kept by digest
	if code, body := mget(m, "t1", "/v2/lib/pub/manifests/latest"+ns, ""); code != 200 || body != testManifest {
		t.Fatalf("tag: %d %q", code, body)
	}
	m.mirror.bg.Wait()
	before = hits.Load()
	if code, _ := mget(m, "t3", "/v2/lib/pub/manifests/"+digestOf(testManifest)+ns, ""); code != 200 || hits.Load() != before {
		t.Fatalf("manifest by digest: %d", code)
	}
	// private: without the login, Docker is sent to the registry itself
	priv := "/v2/lib/priv/blobs/" + digestOf(privLayer) + ns
	if code, _ := mget(m, "t1", priv, ""); code != 404 {
		t.Fatalf("private without a login: %d", code)
	}
	before = hits.Load()
	if code, _ := mget(m, "t1", priv, "Bearer user"); code != 404 || hits.Load() != before { // (a login: never passed on)
		t.Fatalf("private with a login: %d, %d registry calls", code, hits.Load()-before)
	}
	if code, _ := mget(m, "t2", priv, ""); code != 404 || isKept(m, digestOf(privLayer)) {
		t.Fatalf("private, kept: %d", code)
	}
	// one store by digest: the same content asked of another registry is served from it
	before = hits.Load()
	if code, body := mgetNS(m, "t3", "/v2/lib/pub/blobs/"+digestOf(pubLayer), "other.example:1"); code != 200 || body != pubLayer || hits.Load() != before {
		t.Fatalf("by digest, another registry: %d, %d registry calls", code, hits.Load()-before)
	}
	// policy: refused, cached or not
	chats["t3"].denied = true
	if code, _ := mget(m, "t3", pub, ""); code != 403 {
		t.Fatalf("refused by policy: %d", code)
	}
	// content that isn't what its digest says isn't kept, nor given whole by the cache: broken
	// off before its last byte (or, the fetch over before this request read it, the registry's
	// own answer, as the chat's own)
	if code, body := mget(m, "t1", "/v2/lib/pub/blobs/"+zero+ns, ""); (code != -1 || len(body) >= len("not this")) && (code != 200 || body != "not this") {
		t.Fatalf("not its digest's: %d %q", code, body)
	}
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
	m.mirror.sweep()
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
		m.mirror.remember(&m.mirror.tokens, fmt.Sprintf("r%d.example/lib/x", i), "Bearer t", time.Minute, nil)
	}
	m.mirror.remember(&m.mirror.tokens, "big.example/lib/x", "Bearer "+strings.Repeat("t", maxTokenLen), time.Minute, nil)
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
	m.mirror.remember(&m.mirror.tokens, "short.example/lib/x", "Bearer t", 0, nil)
	if m.mirror.token(&m.mirror.tokens, "short.example/lib/x", nil) != "" {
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
	m.mirror.reserve(-500)
	// and leaves the disk its free space
	m.mirror.free = func() int64 { return minFreeAfter + 100 }
	if m.mirror.reserve(200) || !m.mirror.reserve(60) || m.mirror.reserve(60) {
		t.Fatal("the disk's free space isn't left")
	}
}

// The machine's places for fetches: a chat's own fetches take at most its share, the rest
// stay the other chats'; a place given back goes to one that waits.
func TestMirrorSlots(t *testing.T) {
	m, _ := testMirror(t, httptest.NewTLSServer(http.NotFoundHandler()))
	mr := m.mirror
	gone, cancel := context.WithCancel(context.Background())
	cancel() // (a place that's free is taken; none free: false at once)
	for range maxChatFlights {
		if !mr.takeSlot(gone, "t1") {
			t.Fatal("a chat's share not given")
		}
	}
	if mr.takeSlot(gone, "t1") {
		t.Fatal("a chat took more than its share")
	}
	for range maxFlights - maxChatFlights {
		if !mr.takeSlot(gone, "t2") {
			t.Fatal("the rest not given to another chat")
		}
	}
	if mr.takeSlot(gone, "t3") {
		t.Fatal("more fetches than the machine's")
	}
	got := make(chan bool)
	go func() { got <- mr.takeSlot(context.Background(), "t3") }()
	mr.giveSlot("t2")
	if !<-got {
		t.Fatal("a place given back wasn't taken")
	}
	mr.giveSlot("t3")
	for range maxChatFlights {
		mr.giveSlot("t1")
	}
	for range maxFlights - maxChatFlights - 1 {
		mr.giveSlot("t2")
	}
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if mr.flying != 0 || len(mr.flyingBy) != 0 {
		t.Fatalf("%d places held, %v", mr.flying, mr.flyingBy)
	}
}

// A fetch that waits for its place is given up once no one waits for it: the registry is
// never asked.
func TestMirrorQueuedGivenUp(t *testing.T) {
	body := strings.Repeat("q", 4<<10)
	g := newGatedRegistry(t, body)
	close(g.release)
	m, _ := testMirror(t, g.Server)
	mr := m.mirror
	for range maxFlights - maxChatFlights {
		mr.takeSlot(context.Background(), "t2")
	}
	for range maxChatFlights {
		mr.takeSlot(context.Background(), "t3")
	}
	srv := mirrorServer(t, m)
	ns := g.Listener.Addr().String()
	ctx, leave := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v2/lib/pub/blobs/"+digestOf(body)+"?ns="+ns, nil)
	req.Header.Set("X-Thread", "t1")
	asked := make(chan error, 1)
	go func() {
		resp, err := srv.Client().Do(req)
		if err == nil {
			resp.Body.Close()
		}
		asked <- err
	}()
	until(t, "the fetch waits for its place", func() bool { return flightOf(m, ns, digestOf(body)) != nil })
	leave()
	if err := <-asked; err == nil {
		t.Fatal("answered without a place")
	}
	until(t, "the fetch is given up", func() bool { return flightOf(m, ns, digestOf(body)) == nil })
	if n := g.count(); n != 0 {
		t.Fatalf("the registry was asked %d times", n)
	}
	// with a place, the next request is served
	mr.giveSlot("t2")
	if code, got := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf(body)+"?ns="+ns, ""); code != 200 || got != body {
		t.Fatalf("with a place: %d, %d bytes", code, len(got))
	}
}

// until waits for what to hold (it does, soon: a deadline only for a test that fails).
func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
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
	// breakFirst: the first answer stops after half (its connection closed; once hold is
	// closed, when set); then a Range is answered 206 (or 200 with all of it, ignoreRange)
	breakFirst, ignoreRange bool
	hold                    chan struct{}
}

// count is how many GETs of the blob it had.
func (g *gatedRegistry) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.gets
}

// asked is the Range of its i-th GET.
func (g *gatedRegistry) asked(i int) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if i >= len(g.ranges) {
		return ""
	}
	return g.ranges[i]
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
			if g.hold != nil {
				<-g.hold
			}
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
	until(t, "the second one joins the fetch", func() bool { return joinedFlight(t, m, g, body) == 2 })
	close(g.release)
	if got := <-done; got != fmt.Sprint(200, " ", len(body), " ", true) {
		t.Fatalf("second client: %s", got)
	}
	m.mirror.bg.Wait()
	if g.count() != 1 || !isKept(m, digestOf(body)) {
		t.Fatalf("%d fetches, kept %v", g.count(), isKept(m, digestOf(body)))
	}
}

// joinedFlight is how many requests joined the fetch of body from g, which must be running.
func joinedFlight(t *testing.T, m *Manager, g *gatedRegistry, body string) int {
	t.Helper()
	fl := flightOf(m, g.Listener.Addr().String(), digestOf(body))
	if fl == nil {
		t.Fatal("the fetch stopped")
	}
	fl.mu.Lock()
	defer fl.mu.Unlock()
	return fl.joined
}

// The chat that began a fetch stops (its way out is gone) and the registry's answer breaks
// off: the fetch goes on through the chat that still waits for it, under that chat's own
// policy, from where it stopped.
func TestMirrorCarriedOn(t *testing.T) {
	body := strings.Repeat("carried on", 32<<10)
	g := newGatedRegistry(t, body)
	g.breakFirst, g.hold = true, make(chan struct{})
	m, chats := testMirror(t, g.Server)
	srv := mirrorServer(t, m)
	path := "/v2/lib/pub/blobs/" + digestOf(body) + "?ns=" + g.Listener.Addr().String()
	a := sget(t, srv, "t1", path)
	defer a.Body.Close()
	if a.StatusCode != 200 {
		t.Fatal(a.Status)
	}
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
	until(t, "the second one joins the fetch", func() bool { return joinedFlight(t, m, g, body) == 2 })
	chats["t1"].mu.Lock()
	chats["t1"].denied = true // (the first chat stopped: nothing goes out as it any more)
	chats["t1"].mu.Unlock()
	chats["t3"].mu.Lock()
	before := chats["t3"].dials
	chats["t3"].mu.Unlock()
	close(g.hold) // (and the answer breaks off)
	if got := <-done; got != fmt.Sprint(200, " ", len(body), " ", true) {
		t.Fatalf("the chat that waited: %s", got)
	}
	m.mirror.bg.Wait()
	chats["t3"].mu.Lock()
	dials := chats["t3"].dials - before
	chats["t3"].mu.Unlock()
	if dials == 0 || g.count() != 2 || g.asked(1) == "" || !isKept(m, digestOf(body)) {
		t.Fatalf("%d connections as the chat that waited, %d fetches, asked again with %q, kept %v", dials, g.count(), g.asked(1), isKept(m, digestOf(body)))
	}
}

// A manifest is served as what it says itself it is, a blob as bytes: never as what the
// registry it came from called it (the store is shared: one chat's registry would decide
// how another chat's client reads it). What doesn't say it is a manifest isn't served as one.
func TestMirrorTypes(t *testing.T) {
	notOne := `{"hello":"world"}`
	reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := notOne
		if strings.HasSuffix(r.URL.Path, digestOf(testManifest)) {
			body = testManifest
		}
		w.Header().Set("Content-Type", "text/html") // (a registry that lies)
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		if r.Method == "GET" {
			_, _ = io.WriteString(w, body)
		}
	}))
	t.Cleanup(reg.Close)
	m, _ := testMirror(t, reg)
	ns := "?ns=" + reg.Listener.Addr().String()
	const oci = "application/vnd.oci.image.manifest.v1+json"
	for i, thread := range []string{"t1", "t3"} { // (as it's fetched, then from the store)
		rec := mask(m, thread, "GET", "/v2/lib/pub/manifests/"+digestOf(testManifest)+ns)
		if rec.Code != 200 || rec.Body.String() != testManifest || rec.Header().Get("Content-Type") != oci {
			t.Fatalf("manifest %d: %d %q as %q", i, rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
		}
		m.mirror.bg.Wait()
		if !isKept(m, digestOf(testManifest)) {
			t.Fatal("not kept")
		}
	}
	if rec := mask(m, "t3", "GET", "/v2/lib/pub/blobs/"+digestOf(testManifest)+ns); rec.Code != 200 || rec.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("as a blob: %d as %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	// a HEAD of what's kept: its length, no body
	if rec := mask(m, "t3", "HEAD", "/v2/lib/pub/manifests/"+digestOf(testManifest)+ns); rec.Code != 200 || rec.Body.Len() != 0 ||
		rec.Header().Get("Content-Length") != fmt.Sprint(len(testManifest)) || rec.Header().Get("Content-Type") != oci {
		t.Fatalf("HEAD: %d %v", rec.Code, rec.Header())
	}
	// kept as a blob, asked for as a manifest: what it is isn't said, so the registry answers (as the chat's own)
	if rec := mask(m, "t1", "GET", "/v2/lib/pub/blobs/"+digestOf(notOne)+ns); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	m.mirror.bg.Wait()
	if !isKept(m, digestOf(notOne)) {
		t.Fatal("the blob isn't kept")
	}
	if rec := mask(m, "t3", "GET", "/v2/lib/pub/manifests/"+digestOf(notOne)+ns); rec.Code != 200 || rec.Header().Get("Content-Type") != "text/html" {
		t.Fatalf("not a manifest: %d as %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	for in, want := range map[string]string{
		`{"mediaType":"application/vnd.docker.distribution.manifest.v2+json"}`:      typeDockerManifest,
		`{"mediaType":"application/vnd.docker.distribution.manifest.list.v2+json"}`: typeDockerList,
		`{"mediaType":"application/vnd.oci.image.index.v1+json"}`:                   typeOCIIndex,
		`{"schemaVersion":2,"manifests":[{}]}`:                                      typeOCIIndex,
		`{"schemaVersion":2,"config":{},"layers":[]}`:                               typeOCIManifest,
		`{"mediaType":"text/html","config":{}}`:                                     "",
		`{"schemaVersion":1}`:                                                       "",
		`not json`:                                                                  "",
	} {
		if got := manifestType([]byte(in)); got != want {
			t.Errorf("%s: %q", in, got)
		}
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
			fmt.Sscanf(g.asked(1), "bytes=%d-", &from)
			if g.count() != 2 || from <= 0 || from > len(body)/2 || !isKept(m, digestOf(body)) {
				t.Fatalf("%d fetches, asked again with %q, kept %v", g.count(), g.asked(1), isKept(m, digestOf(body)))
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
	if code, got := ranged(); code != 206 || got != body[10:20] || g.count() != 1 {
		t.Fatalf("from the store: %d %q, %d fetches", code, got, g.count())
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
	before := hits.Load()
	if code, body := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf(layer)+ns, ""); code != 200 || body != layer || hits.Load() != before {
		t.Fatalf("intact: %d, %d registry calls", code, hits.Load()-before)
	}
	restart()
	if err := os.WriteFile(obj, []byte(strings.Repeat("x", len(layer))), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, body := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf(layer)+ns, ""); code != 200 || body != layer || hits.Load() == before {
		t.Fatalf("damaged: %d, %d registry calls", code, hits.Load()-before)
	}
	m.mirror.bg.Wait()
	if !isKept(m, digestOf(layer)) {
		t.Fatal("not fetched again")
	}
	// a request that found the old file damaged doesn't remove the one fetched since
	was, err := os.Lstat(obj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(obj+".again", []byte(layer), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(obj+".again", obj); err != nil {
		t.Fatal(err)
	}
	m.mirror.drop(digestOf(layer), was)
	if !isKept(m, digestOf(layer)) {
		t.Fatal("a good object removed for the damaged one it replaced")
	}
	now, _ := os.Lstat(obj)
	m.mirror.drop(digestOf(layer), now)
	if exists(obj) || exists(obj+".meta") {
		t.Fatal("a damaged object left")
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

// A registry's error is its word, however many chats wait for the fetch: asked once, each
// of them answered 404 at once.
func TestMirrorErrorShared(t *testing.T) {
	var gets atomic.Int64
	release := make(chan struct{})
	reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		<-release
		http.Error(w, "slow down", 429)
	}))
	t.Cleanup(reg.Close)
	m, _ := testMirror(t, reg)
	m.mirror.maxWait = time.Hour // (a wait before asking again would hang this test)
	ns := reg.Listener.Addr().String()
	d := digestOf("wanted by two")
	codes := make(chan int, 2)
	for _, thread := range []string{"t1", "t3"} {
		go func() {
			code, _ := mget(m, thread, "/v2/lib/pub/blobs/"+d+"?ns="+ns, "")
			codes <- code
		}()
	}
	until(t, "both chats wait for the fetch", func() bool {
		fl := flightOf(m, ns, d)
		if fl == nil {
			return false
		}
		fl.mu.Lock()
		defer fl.mu.Unlock()
		return fl.joined == 2
	})
	close(release)
	if a, b := <-codes, <-codes; a != 404 || b != 404 {
		t.Fatalf("%d %d", a, b)
	}
	m.mirror.bg.Wait()
	if n := gets.Load(); n != 1 || isKept(m, d) {
		t.Fatalf("the registry was asked %d times, kept %v", n, isKept(m, d))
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
	mr.sweep()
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
	// a disk running low: to half
	mr.free = func() int64 { return 1 << 30 }
	mr.sweep()
	if exists(objs[2]) || !exists(objs[4]) || m.CacheSize() > 450 {
		t.Fatalf("low disk: %v %v %d", exists(objs[2]), exists(objs[4]), m.CacheSize())
	}
	// still low: what comes in meanwhile is kept within that half, not halved again with each
	// object (a pull on a low disk would empty the store)
	newer := putObj(t, mr, fmt.Sprintf("%0100d", 9), now, true)
	mr.size += 100
	mr.kept()
	if !exists(objs[4]) || !exists(newer) || m.CacheSize() != 400 {
		t.Fatalf("within the half: %v %v %d", exists(objs[4]), exists(newer), m.CacheSize())
	}
	newest := putObj(t, mr, fmt.Sprintf("%0100d", 8), now.Add(time.Second), true)
	mr.size += 100
	mr.kept() // (past the half: the least recently used goes, down to it)
	if exists(objs[4]) || !exists(newer) || !exists(newest) || m.CacheSize() != 200 {
		t.Fatalf("past the half: %v %v %v %d", exists(objs[4]), exists(newer), exists(newest), m.CacheSize())
	}
	now = now.Add(sweepEvery) // an hour on, still low: halved again
	mr.sweep()
	if exists(newer) || !exists(newest) || m.CacheSize() != 100 {
		t.Fatalf("an hour on: %v %v %d", exists(newer), exists(newest), m.CacheSize())
	}
	mr.free = func() int64 { return 100 << 30 } // room again: the half is forgotten
	mr.sweep()
	if mr.lowCap != 0 || !exists(newest) {
		t.Fatalf("room again: cap %d, %v", mr.lowCap, exists(newest))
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
	// another, which an earlier start stopped at: its meta written, the object not moved yet
	half := "a layer half moved"
	_ = os.WriteFile(filepath.Join(dir, strings.TrimPrefix(digestOf(half), "sha256:")), []byte(half), 0o600)
	if err := os.MkdirAll(filepath.Dir(m.mirror.objPath(digestOf(half))), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeMeta(m.mirror.objPath(digestOf(half)), objMeta{Public: true}); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(m.mirror.partsDir(), 0o700)
	_ = os.WriteFile(filepath.Join(m.mirror.partsDir(), "part-old"), []byte("x"), 0o600)
	m.mirror.start()
	md, ok := readMeta(m.mirror.objPath(digestOf(layer)))
	if !ok || !md.Public || !isKept(m, digestOf(layer)) || !isKept(m, digestOf(half)) {
		t.Fatalf("moved: %+v %v, the half moved one %v", md, ok, isKept(m, digestOf(half)))
	}
	m.mirror.start() // (again: nothing to do, nothing lost)
	m.mirror.sweep()
	if !isKept(m, digestOf(layer)) || !isKept(m, digestOf(half)) || m.CacheSize() != int64(len(layer)+len(half)) {
		t.Fatalf("after another start: %v %v, %d bytes", isKept(m, digestOf(layer)), isKept(m, digestOf(half)), m.CacheSize())
	}
	if exists(filepath.Join(m.mirror.dir, "public")) || exists(m.mirror.partsDir()) {
		t.Fatal("the old layout or a part left")
	}
	before := hits.Load()
	if code, body := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf(layer)+"?ns="+reg.Listener.Addr().String(), ""); code != 200 || body != layer || hits.Load() != before {
		t.Fatalf("served: %d, %d registry calls", code, hits.Load()-before)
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
