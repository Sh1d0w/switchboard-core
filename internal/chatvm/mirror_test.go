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
	"path/filepath"
	"strings"
	"sync"
	"testing"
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
			_, _ = io.WriteString(w, `{"token":"anon-`+strings.TrimPrefix(r.URL.Query().Get("scope"), "repository:")+`"}`)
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
		body, ok := blobs[r.URL.Path[i+1:]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Docker-Content-Digest", digestOf(body))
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
	return m, chats
}

func mget(m *Manager, thread, path, auth string) (int, string) {
	req := httptest.NewRequest("GET", path, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req = req.WithContext(context.WithValue(req.Context(), ctxKey{}, thread))
	rec := httptest.NewRecorder()
	m.mirror.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// mgetNS asks for a path of registry ns (its connections still go to the test registry).
func mgetNS(m *Manager, thread, path, ns string) (int, string) {
	return mget(m, thread, path+"?ns="+ns, "")
}

type nopUnits struct{}

func (nopUnits) Start(context.Context, string, UnitSpec) error { return nil }
func (nopUnits) Stop(context.Context, string) error            { return nil }
func (nopUnits) Active(context.Context, string) (bool, error)  { return false, nil }
func (nopUnits) List(context.Context) ([]string, error)        { return nil, nil }

// Public content is shared by digest; private content is never kept, nor a login passed on;
// the chat's policy applies to what's kept too; a tag always goes to the registry.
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
	before := *hits
	if code, body := mget(m, "t3", pub, ""); code != 200 || body != pubLayer || *hits != before { // (another project: from the cache)
		t.Fatalf("public blob, cached: %d %q, %d registry calls", code, body, *hits-before)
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
	if code, _ := mget(m, "t2", priv, ""); code != 404 {
		t.Fatalf("private, kept: %d", code)
	}
	// kept by registry: the same digest asked of another registry is that registry's to give
	before = *hits
	if code, _ := mgetNS(m, "t3", "/v2/lib/pub/blobs/"+digestOf(pubLayer), "other.example:1"); code != 200 || *hits == before {
		t.Fatalf("served another registry's content from the cache: %d, %d registry calls", code, *hits-before)
	}
	// policy: refused, cached or not
	chats["t3"].denied = true
	if code, _ := mget(m, "t3", pub, ""); code != 403 {
		t.Fatalf("refused by policy: %d", code)
	}
	// content that isn't what its digest says isn't kept
	wrong := "/v2/lib/pub/blobs/sha256:" + strings.Repeat("0", 64) + ns
	blobs["sha256:"+strings.Repeat("0", 64)] = "not this"
	mget(m, "t1", wrong, "")
	if _, ok := m.mirror.lookup(reg.Listener.Addr().String(), "sha256:"+strings.Repeat("0", 64)); ok {
		t.Fatal("kept content that isn't its digest's")
	}
	if err := m.RemoveCache(); err != nil || m.CacheSize() != 0 {
		t.Fatalf("emptied: %v %d", err, m.CacheSize())
	}
}

// Past its limit the cache lets the oldest used go.
func TestMirrorLimit(t *testing.T) {
	blobs := map[string]string{}
	var paths []string
	for i := range 5 {
		b := fmt.Sprintf("%0100d", i)
		blobs[digestOf(b)] = b
		paths = append(paths, "/v2/lib/pub/blobs/"+digestOf(b))
	}
	reg, _ := testRegistry(t, blobs)
	m, _ := testMirror(t, reg)
	m.mirror.max = 450 // (four fit; the fifth makes it let the oldest go, to 90%)
	ns := "?ns=" + reg.Listener.Addr().String()
	for _, p := range paths {
		if code, _ := mget(m, "t1", p+ns, ""); code != 200 {
			t.Fatal(code)
		}
	}
	if n := m.CacheSize(); n > 450 {
		t.Fatalf("over the limit: %d", n)
	}
	if _, ok := m.mirror.lookup(reg.Listener.Addr().String(), strings.TrimPrefix(paths[4], "/v2/lib/pub/blobs/")); !ok {
		t.Fatal("the newest went")
	}
	all, _ := filepath.Glob(filepath.Join(m.mirror.tier(reg.Listener.Addr().String()), "*"))
	var files []string
	for _, f := range all {
		if !strings.Contains(filepath.Base(f), ".") {
			files = append(files, f)
		}
	}
	if len(files) != 4 {
		t.Fatalf("%d kept", len(files))
	}
	if _, ok := m.mirror.lookup(reg.Listener.Addr().String(), strings.TrimPrefix(paths[0], "/v2/lib/pub/blobs/")); ok {
		t.Fatal("the oldest stayed")
	}
}

// An answer without a length that goes on and on is passed on, never kept past the limit.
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
	m.mirror.max = 4000 // (keeps at most 1000)
	code, body := mget(m, "t1", "/v2/lib/pub/blobs/"+digestOf("x")+"?ns="+reg.Listener.Addr().String(), "")
	if code != 200 || len(body) != 50000 {
		t.Fatalf("%d, %d bytes", code, len(body))
	}
	if n := m.CacheSize(); n != 0 {
		t.Fatalf("kept %d bytes", n)
	}
	parts, _ := filepath.Glob(filepath.Join(m.mirror.dir, "public", "*", ".part-*"))
	if len(parts) != 0 {
		t.Fatalf("left %v", parts)
	}
}

// A registry's name is a folder of the cache: nothing else gets through.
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
	if _, ok := m.mirror.lookup("docker.io", digestOf(layer)); !ok {
		t.Fatal("not kept as Docker Hub's")
	}
}

// A guest names the registries and repositories, and their answers are as long as they like:
// the tokens remembered stay within their number and length.
func TestMirrorTokensBounded(t *testing.T) {
	m, _ := testMirror(t, httptest.NewTLSServer(http.NotFoundHandler()))
	for i := range maxTokens * 3 {
		m.mirror.remember(fmt.Sprintf("r%d.example/lib/x", i), "Bearer t")
	}
	m.mirror.remember("big.example/lib/x", "Bearer "+strings.Repeat("t", maxTokenLen))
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
}

// What is being kept of every answer at once stays within half the cache: past it an answer
// still goes on in full, unkept, and its partial file's disk goes back at once.
func TestMirrorPartsBudget(t *testing.T) {
	var took int64
	dropped := 0
	budget := func(n int64) bool {
		if n > 0 && took+n > 2500 {
			return false
		}
		took += n
		return true
	}
	var sink strings.Builder
	c := &capWriter{w: &sink, left: 1 << 20, budget: budget, drop: func() { dropped++ }}
	for range 5 {
		if n, err := c.Write(make([]byte, 1000)); n != 1000 || err != nil {
			t.Fatal(n, err)
		}
	}
	if !c.over || c.took != 2000 || sink.Len() != 2000 || dropped != 1 {
		t.Fatalf("over %v, took %d, wrote %d, dropped %d", c.over, c.took, sink.Len(), dropped)
	}
	budget(-c.took)
	if took != 0 {
		t.Fatalf("budget left at %d", took)
	}
}
