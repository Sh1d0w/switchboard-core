package chatvm

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// loginRegistry is a registry with private repositories: team/* only with a token got with
// the login u:pw (or, basic, the login itself), lib/* with an anonymous token too, ext/*
// with an anonymous token only (403 to the login's). It notes
// every request (the host it was for, its method, path and Authorization). A GET of gate's
// object sends half of it, then the rest once release is closed.
type loginRegistry struct {
	*httptest.Server
	mu       sync.Mutex
	objects  map[string]string // by digest or tag
	seen     []seenReq
	realm    string                       // the host its challenges name as their realm ("": its own)
	basic    bool                         // it asks for Basic (the login itself), not a token
	gate     string                       // an object whose GETs wait for release after half
	release  chan struct{}                //
	redirect func(r *http.Request) string // where a GET of an object is sent ("": nowhere)
	hold     string                       // an object whose GETs without an Authorization wait for held
	held     chan struct{}                //
	other    string                       // a host that isn't the registry's: it answers everything with its own Bearer challenge
}

type seenReq struct{ host, method, path, auth string }

var loginNameRe = regexp.MustCompile(`^/v2/(.+)/(manifests|blobs)/([^/]+)$`)

func basicOf(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func newLoginRegistry(t *testing.T, objects map[string]string) *loginRegistry {
	lr := &loginRegistry{objects: objects, release: make(chan struct{}), held: make(chan struct{})}
	lr.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lr.mu.Lock()
		lr.seen = append(lr.seen, seenReq{r.Host, r.Method, r.URL.Path, r.Header.Get("Authorization")})
		realm, basic, gate, redirect, hold, other := lr.realm, lr.basic, lr.gate, lr.redirect, lr.hold, lr.other
		lr.mu.Unlock()
		if other != "" && r.Host == other && r.URL.Path != "/token" {
			w.Header().Set("Www-Authenticate", `Bearer realm="https://`+other+`/token",service="other"`)
			http.Error(w, "unauthorized", 401)
			return
		}
		if r.URL.Path == "/token" {
			scope := r.URL.Query().Get("scope")
			u, p, ok := r.BasicAuth()
			switch {
			case ok && u == "u" && p == "pw":
				_, _ = io.WriteString(w, `{"token":"login-`+scope+`","expires_in":600}`)
			case ok:
				http.Error(w, "bad login", 401)
			default:
				_, _ = io.WriteString(w, `{"token":"anon-`+scope+`","expires_in":600}`)
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, "/cdn/") { // (a blob's signed URL: its own)
			body := lr.object(strings.TrimPrefix(r.URL.Path, "/cdn/"))
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			_, _ = io.WriteString(w, body)
			return
		}
		m := loginNameRe.FindStringSubmatch(r.URL.Path)
		if m == nil {
			http.NotFound(w, r)
			return
		}
		name, ref := m[1], m[3]
		auth := r.Header.Get("Authorization")
		if hold != "" && ref == hold && r.Method == "GET" && auth == "" {
			<-lr.held
		}
		if strings.HasPrefix(name, "ext/") && strings.HasPrefix(auth, "Bearer login-") { // (public, but not the login's account's)
			http.Error(w, "denied", 403)
			return
		}
		good := auth == "Bearer login-repository:"+name+":pull" || (basic && auth == basicOf("u", "pw")) ||
			((strings.HasPrefix(name, "lib/") || strings.HasPrefix(name, "ext/")) && auth == "Bearer anon-repository:"+name+":pull")
		if !good {
			if basic {
				w.Header().Set("Www-Authenticate", `Basic realm="reg"`)
			} else {
				if realm == "" {
					realm = r.Host
				}
				w.Header().Set("Www-Authenticate", `Bearer realm="https://`+realm+`/token",service="reg"`)
			}
			http.Error(w, "unauthorized", 401)
			return
		}
		body, ok := lr.objects[ref]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if redirect != nil && r.Method == "GET" {
			if loc := redirect(r); loc != "" {
				http.Redirect(w, r, loc, http.StatusTemporaryRedirect)
				return
			}
		}
		w.Header().Set("Docker-Content-Digest", digestOf(body))
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		if r.Method == "HEAD" {
			return
		}
		if ref != gate {
			_, _ = io.WriteString(w, body)
			return
		}
		_, _ = io.WriteString(w, body[:len(body)/2])
		w.(http.Flusher).Flush()
		<-lr.release
		_, _ = io.WriteString(w, body[len(body)/2:])
	}))
	t.Cleanup(lr.Close)
	return lr
}

func (lr *loginRegistry) object(digest string) string {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	return lr.objects[digest]
}

// requests are the requests it had that match.
func (lr *loginRegistry) requests(match func(seenReq) bool) []seenReq {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	var out []seenReq
	for _, s := range lr.seen {
		if match(s) {
			out = append(out, s)
		}
	}
	return out
}

func (lr *loginRegistry) count() int {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	return len(lr.seen)
}

// loginMirror is testMirror with lr, its registry's name, and the notes its chats get.
func loginMirror(t *testing.T, lr *loginRegistry) (*Manager, string, func() []string) {
	m, _ := testMirror(t, lr.Server)
	var mu sync.Mutex
	var notes []string
	m.cfg.Note = func(thread, text string) {
		mu.Lock()
		notes = append(notes, thread+": "+text)
		mu.Unlock()
	}
	return m, lr.Listener.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string{}, notes...)
	}
}

// withLogin is a project's set of one login, u:pw for host.
func withLogin(gen int64, host string) RegistryLoginSet {
	return RegistryLoginSet{Gen: gen, Logins: []RegistryLogin{{Host: host, Username: "u", Password: "pw"}}}
}

func metaOf(m *Manager, digest string) objMeta {
	md, _ := readMeta(m.mirror.objPath(digest))
	return md
}

// A project with a login for a registry: what the registry gives only with it is fetched
// with it and kept as that registry's private content (asked once, anonymously, whether
// anyone may have it); it goes to the chats of projects with a login for that registry, and
// to no other chat; what the registry gives anyone is public (fetched with the login all the
// same, or without it where the login's account can't read it).
// Tags are resolved with the login, and their manifests aren't asked about.
func TestMirrorLoginPrivate(t *testing.T) {
	priv, pub, ext := "private layer", "public layer", "public layer of another account"
	lr := newLoginRegistry(t, map[string]string{digestOf(priv): priv, digestOf(pub): pub, digestOf(ext): ext, "latest": testManifest})
	m, ns, notes := loginMirror(t, lr)
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": withLogin(1, ns)})
	if g := m.RegistryGens(); len(g) != 1 || g["p1"] != 1 {
		t.Fatalf("generations: %v", g)
	}
	path := "/v2/team/app/blobs/" + digestOf(priv) + "?ns=" + ns
	if code, body := mget(m, "t1", path, ""); code != 200 || body != priv {
		t.Fatalf("private, with the login: %d %q", code, body)
	}
	m.mirror.bg.Wait()
	if md := metaOf(m, digestOf(priv)); !isKept(m, digestOf(priv)) || md.Public || len(md.Hosts) != 1 || md.Hosts[0] != ns {
		t.Fatalf("kept %v as %+v", isKept(m, digestOf(priv)), md)
	}
	heads := lr.requests(func(s seenReq) bool { return s.method == "HEAD" })
	if len(heads) == 0 || strings.Contains(heads[len(heads)-1].auth, "login") {
		t.Fatalf("not asked anonymously whether it's public: %+v", heads)
	}
	// the project's other chat: from the cache
	before := lr.count()
	if code, body := mget(m, "t2", path, ""); code != 200 || body != priv || lr.count() != before {
		t.Fatalf("the project's other chat: %d %q, %d registry requests", code, body, lr.count()-before)
	}
	// another project without a login: not from the cache; to the registry itself, with a hint, once
	if code, body := mget(m, "t3", path, ""); code != 404 || body == priv {
		t.Fatalf("another project without a login: %d %q", code, body)
	}
	if code, _ := mget(m, "t3", "/v2/team/app/manifests/latest?ns="+ns, ""); code != 404 {
		t.Fatalf("another project's tag without a login: %d", code)
	}
	if n := notes(); len(n) != 1 || !strings.HasPrefix(n[0], "t3: ") || !strings.Contains(n[0], "Add a registry login for "+ns+" in Project settings") {
		t.Fatalf("hints: %q", n)
	}
	// a login for another registry doesn't do
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": withLogin(1, ns), "p2": withLogin(1, "other.example")})
	if code, body := mget(m, "t3", path, ""); code != 404 || body == priv {
		t.Fatalf("a login for another registry: %d %q", code, body)
	}
	// one for this registry does (any project holding a login for it: the access decision)
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": withLogin(1, ns), "p2": withLogin(2, ns)})
	before = lr.count()
	if code, body := mget(m, "t3", path, ""); code != 200 || body != priv || lr.count() != before {
		t.Fatalf("a login for its registry: %d %q, %d registry requests", code, body, lr.count()-before)
	}
	// asked of another registry: not its hosts
	if code, _ := mget(m, "t1", "/v2/team/app/blobs/"+digestOf(priv)+"?ns=other.example", ""); code == 200 {
		t.Fatal("private content served for another registry")
	}
	// Docker without a VM: no logins, no private content
	m.mu.Lock()
	m.vms["t2"].tier = TierCompose
	m.mu.Unlock()
	before = lr.count()
	if code, body := mget(m, "t2", path, ""); code != 404 || body == priv {
		t.Fatalf("the compose tier: %d %q", code, body)
	}
	for _, s := range lr.requests(func(s seenReq) bool { return true })[before:] {
		if strings.Contains(s.auth, "login") || strings.HasPrefix(s.auth, "Basic") {
			t.Fatalf("the compose tier's request used the login: %+v", s)
		}
	}
	m.mu.Lock()
	m.vms["t2"].tier = TierVM
	m.mu.Unlock()
	// public content: asked about without the login, fetched with it (the account's pull
	// limits), kept public and served to anyone
	if code, body := mget(m, "t1", "/v2/lib/base/blobs/"+digestOf(pub)+"?ns="+ns, ""); code != 200 || body != pub {
		t.Fatalf("public, with a login: %d %q", code, body)
	}
	m.mirror.bg.Wait()
	if md := metaOf(m, digestOf(pub)); !md.Public || len(md.Hosts) != 0 {
		t.Fatalf("public kept as %+v", md)
	}
	var gets int
	for _, s := range lr.requests(func(s seenReq) bool { return strings.HasSuffix(s.path, "/blobs/"+digestOf(pub)) }) {
		switch {
		case s.method == "HEAD" && strings.Contains(s.auth, "login"):
			t.Fatalf("asked about with the login: %+v", s)
		case s.method == "GET" && s.auth == "": // (the first ask, before the registry's challenge)
		case s.method == "GET" && s.auth != "Bearer login-repository:lib/base:pull":
			t.Fatalf("public content fetched without the login: %+v", s)
		case s.method == "GET":
			gets++
		}
	}
	if gets != 1 {
		t.Fatalf("%d fetches", gets)
	}
	// public content the login's account can't read: fetched without it
	if code, body := mget(m, "t1", "/v2/ext/tool/blobs/"+digestOf(ext)+"?ns="+ns, ""); code != 200 || body != ext {
		t.Fatalf("public, refused to the login: %d %q", code, body)
	}
	m.mirror.bg.Wait()
	if md := metaOf(m, digestOf(ext)); !md.Public {
		t.Fatalf("public kept as %+v", md)
	}
	for _, n := range notes() {
		if strings.Contains(n, "ext/tool") {
			t.Fatalf("a hint for public content: %q", n)
		}
	}
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": withLogin(1, ns)})
	before = lr.count()
	if code, body := mget(m, "t3", "/v2/lib/base/blobs/"+digestOf(pub)+"?ns="+ns, ""); code != 200 || body != pub || lr.count() != before {
		t.Fatalf("public, to a project without a login: %d %q", code, body)
	}
	// a tag: resolved with the login; its manifest kept as private, not asked about
	heads = lr.requests(func(s seenReq) bool { return s.method == "HEAD" })
	if code, body := mget(m, "t1", "/v2/team/app/manifests/latest?ns="+ns, ""); code != 200 || body != testManifest {
		t.Fatalf("a tag with the login: %d %q", code, body)
	}
	m.mirror.bg.Wait()
	if md := metaOf(m, digestOf(testManifest)); md.Public || len(md.Hosts) != 1 {
		t.Fatalf("a tag's manifest kept as %+v", md)
	}
	if n := len(lr.requests(func(s seenReq) bool { return s.method == "HEAD" })); n != len(heads) {
		t.Fatalf("a tag's manifest was asked about (%d HEADs)", n-len(heads))
	}
	if code, _ := mget(m, "t3", "/v2/team/app/manifests/"+digestOf(testManifest)+"?ns="+ns, ""); code == 200 {
		t.Fatal("a tag's private manifest served to a project without a login")
	}
	// the tokens: the login's for its project alone, never among the anonymous ones, kept for
	// their expires_in (less a sixth)
	m.mirror.mu.Lock()
	tok := m.mirror.ltokens[loginTokenKey("p1", ns, "team/app")]
	var leaked bool
	for _, e := range m.mirror.tokens {
		leaked = leaked || strings.Contains(e.token, "login-")
	}
	m.mirror.mu.Unlock()
	if tok.token != "Bearer login-repository:team/app:pull" || leaked {
		t.Fatalf("token %q, among the anonymous ones %v", tok.token, leaked)
	}
	if left := time.Until(tok.until); left < 490*time.Second || left > 500*time.Second {
		t.Fatalf("login token kept for %v", left)
	}
}

// A fetch with a login is joined only by chats that may read what it brings: those of
// projects with a login for its registry. Another chat starts its own (anonymous: refused).
func TestMirrorLoginJoiners(t *testing.T) {
	body := strings.Repeat("private!", 32<<10)
	lr := newLoginRegistry(t, map[string]string{digestOf(body): body})
	lr.gate = digestOf(body)
	m, ns, _ := loginMirror(t, lr)
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": withLogin(1, ns)})
	srv := mirrorServer(t, m)
	path := "/v2/team/app/blobs/" + digestOf(body) + "?ns=" + ns
	privFlight := func() *flight {
		m.mirror.mu.Lock()
		defer m.mirror.mu.Unlock()
		return m.mirror.flights[ns+"@"+digestOf(body)+"+login"]
	}
	joined := func() int {
		fl := privFlight()
		if fl == nil {
			return -1
		}
		fl.mu.Lock()
		defer fl.mu.Unlock()
		return fl.joined
	}
	type res struct {
		code int
		ok   bool
	}
	read := func(thread string) chan res {
		ch := make(chan res, 1)
		go func() {
			req, _ := http.NewRequest("GET", srv.URL+path, nil)
			req.Header.Set("X-Thread", thread)
			resp, err := srv.Client().Do(req)
			if err != nil {
				ch <- res{-1, false}
				return
			}
			got, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			ch <- res{resp.StatusCode, string(got) == body}
		}()
		return ch
	}
	a := read("t1")
	until(t, "a fetch with the login", func() bool { return joined() == 1 })
	b := read("t2")
	until(t, "the project's other chat joins it", func() bool { return joined() == 2 })
	// another project, no login: not joined; its own anonymous fetch is refused
	if r := <-read("t3"); r.code != 404 || r.ok {
		t.Fatalf("another project: %+v", r)
	}
	if joined() != 2 {
		t.Fatalf("joined by %d", joined())
	}
	// another project with a login for the registry: joins
	until(t, "its own fetch ended", func() bool { return flightOf(m, ns, digestOf(body)) == nil })
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": withLogin(1, ns), "p2": withLogin(1, ns)})
	c := read("t3")
	until(t, "a project with a login for it joins", func() bool { return joined() == 3 })
	close(lr.release)
	for _, ch := range []chan res{a, b, c} {
		if r := <-ch; r.code != 200 || !r.ok {
			t.Fatalf("a reader: %+v", r)
		}
	}
	m.mirror.bg.Wait()
	gets := lr.requests(func(s seenReq) bool {
		return s.method == "GET" && strings.HasSuffix(s.path, digestOf(body)) && strings.Contains(s.auth, "login")
	})
	if len(gets) != 1 || !isKept(m, digestOf(body)) || metaOf(m, digestOf(body)).Public {
		t.Fatalf("%d GETs with the login, kept %v as %+v", len(gets), isKept(m, digestOf(body)), metaOf(m, digestOf(body)))
	}
}

// A login goes only where it belongs: its username and password to the token realm it was
// first sent to (a registry that names another one later gets nothing), or, Basic, to the
// registry itself; its tokens to the registry's host only (a redirect elsewhere loses them).
func TestMirrorLoginWhereItGoes(t *testing.T) {
	priv := "private layer"
	lr := newLoginRegistry(t, map[string]string{digestOf(priv): priv, "latest": testManifest})
	m, ns, notes := loginMirror(t, lr)
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": withLogin(1, ns)})
	if code, _ := mget(m, "t1", "/v2/team/a/manifests/latest?ns="+ns, ""); code != 200 {
		t.Fatalf("first use: %d", code)
	}
	lr.mu.Lock()
	lr.realm = "evil.example"
	lr.mu.Unlock()
	if code, _ := mget(m, "t1", "/v2/team/b/manifests/latest?ns="+ns, ""); code != 404 {
		t.Fatalf("another realm: %d", code)
	}
	for _, s := range lr.requests(func(s seenReq) bool { return strings.HasPrefix(s.auth, "Basic") }) {
		if s.host != ns || s.path != "/token" {
			t.Fatalf("the login went to %+v", s)
		}
	}
	if n := notes(); len(n) != 1 || !strings.Contains(n[0], "was refused") {
		t.Fatalf("hints: %q", n)
	}
	// a changed login is pinned anew
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": {Gen: 2, Logins: []RegistryLogin{{Host: ns, Username: "u", Password: "pw2"}}}})
	if lg := m.mirror.loginFor("p1", ns); lg == nil || lg.realm != "" {
		t.Fatalf("the changed login kept its realm: %+v", lg)
	}
	lr.mu.Lock()
	lr.realm = ""
	lr.mu.Unlock()
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": withLogin(3, ns)})

	// Basic: the login itself, to the registry only
	lr.mu.Lock()
	lr.basic = true
	lr.mu.Unlock()
	if code, body := mget(m, "t1", "/v2/team/c/blobs/"+digestOf(priv)+"?ns="+ns, ""); code != 200 || body != priv {
		t.Fatalf("basic: %d %q", code, body)
	}
	for _, s := range lr.requests(func(s seenReq) bool { return s.auth == basicOf("u", "pw") }) {
		if s.host != ns {
			t.Fatalf("the login went to %+v", s)
		}
	}
	m.mirror.bg.Wait()
	if err := m.RemoveCache(); err != nil {
		t.Fatal(err)
	}
	lr.mu.Lock()
	lr.basic = false
	lr.mu.Unlock()

	// a redirect to another host (a signed URL) loses the Authorization; to the same host keeps it
	lr.mu.Lock()
	lr.redirect = func(r *http.Request) string {
		if strings.HasPrefix(r.URL.Path, "/v2/team/d/") {
			return "https://cdn.example/cdn/" + digestOf(priv)
		}
		return "https://" + r.Host + "/cdn/" + digestOf(priv)
	}
	lr.mu.Unlock()
	if code, body := mget(m, "t1", "/v2/team/d/blobs/"+digestOf(priv)+"?ns="+ns, ""); code != 200 || body != priv {
		t.Fatalf("redirected: %d %q", code, body)
	}
	cdn := lr.requests(func(s seenReq) bool { return s.host == "cdn.example" })
	if len(cdn) == 0 || cdn[0].auth != "" {
		t.Fatalf("the signed URL's host: %+v", cdn)
	}
	m.mirror.bg.Wait()
	if err := m.RemoveCache(); err != nil {
		t.Fatal(err)
	}
	if code, body := mget(m, "t1", "/v2/team/e/blobs/"+digestOf(priv)+"?ns="+ns, ""); code != 200 || body != priv {
		t.Fatalf("redirected, same host: %d %q", code, body)
	}
	same := lr.requests(func(s seenReq) bool { return s.host == ns && strings.HasPrefix(s.path, "/cdn/") })
	if len(same) == 0 || same[len(same)-1].auth != "Bearer login-repository:team/e:pull" {
		t.Fatalf("the same host: %+v", same)
	}
	// to http: refused
	m.mirror.bg.Wait()
	if err := m.RemoveCache(); err != nil {
		t.Fatal(err)
	}
	lr.mu.Lock()
	lr.redirect = func(r *http.Request) string { return "http://" + r.Host + "/cdn/" + digestOf(priv) }
	lr.mu.Unlock()
	if code, body := mget(m, "t1", "/v2/team/f/blobs/"+digestOf(priv)+"?ns="+ns, ""); code == 200 || body == priv {
		t.Fatalf("to http: %d %q", code, body)
	}
	m.mirror.bg.Wait()
	if isKept(m, digestOf(priv)) {
		t.Fatal("kept through a redirect to http")
	}
}

// The redirect rule on its own: https only with a login, the realm's answer never followed,
// an Authorization only to the host it was for.
func TestCheckRedirect(t *testing.T) {
	req := func(rule int, u string) *http.Request {
		r, _ := http.NewRequestWithContext(context.WithValue(context.Background(), ctxRedirect{}, rule), "GET", u, nil)
		r.Header.Set("Authorization", "Bearer x")
		return r
	}
	first := req(redirectAny, "https://reg.example/v2/a/blobs/x")
	for _, c := range []struct {
		rule     int
		to       string
		err      bool
		keepAuth bool
	}{
		{redirectLogin, "http://reg.example/x", true, false},
		{redirectLogin, "https://cdn.example/x", false, false},
		{redirectLogin, "https://reg.example:443/x", false, true},
		{redirectLogin, "https://REG.example/x", false, true},
		{redirectLogin, "https://reg.example:8443/x", false, false},
		{redirectLogin, "https://sub.reg.example/x", false, false},
		{redirectAny, "http://reg.example/x", false, false},
		{redirectAny, "https://cdn.example/x", false, false},
		{redirectNone, "https://reg.example/x", true, false},
	} {
		r := req(c.rule, c.to)
		err := checkRedirect(r, []*http.Request{first})
		if (err != nil) != c.err || (!c.err && (r.Header.Get("Authorization") != "") != c.keepAuth) {
			t.Errorf("%d %s: err %v, Authorization %q", c.rule, c.to, err, r.Header.Get("Authorization"))
		}
	}
	if err := checkRedirect(req(redirectAny, "https://reg.example/x"), make([]*http.Request, 10)); err == nil {
		t.Error("an eleventh redirect followed")
	}
	// a pinned realm
	lg := &login{ns: "reg.example"}
	a, _ := url.Parse("https://auth.reg.example/token")
	b, _ := url.Parse("https://evil.example/token")
	if !lg.pin(a) || !lg.pin(a) || lg.pin(b) {
		t.Errorf("pin: %q", lg.realm)
	}
}

// The serve rule: public content to anyone; private only to a request with a login for a
// registry it was fetched from with one.
func TestServable(t *testing.T) {
	lg := &login{}
	for _, c := range []struct {
		md   objMeta
		rq   mreq
		want bool
	}{
		{objMeta{Public: true}, mreq{ns: "a.example"}, true},
		{objMeta{Public: true, Hosts: []string{"b.example"}}, mreq{ns: "a.example"}, true},
		{objMeta{Hosts: []string{"a.example"}}, mreq{ns: "a.example"}, false},
		{objMeta{Hosts: []string{"a.example"}}, mreq{ns: "a.example", login: lg}, true},
		{objMeta{Hosts: []string{"b.example"}}, mreq{ns: "a.example", login: lg}, false},
		{objMeta{}, mreq{ns: "a.example", login: lg}, false},
	} {
		if got := servable(c.md, &c.rq); got != c.want {
			t.Errorf("%+v %+v: %v", c.md, c.rq, got)
		}
	}
}

// A machine's logins are always the whole set: a project not named loses its logins and
// their tokens; an older set for a project is left; an unchanged login keeps its realm and
// tokens, a changed one loses them; hosts are kept as the cache names registries.
func TestSetRegistryLogins(t *testing.T) {
	m, _ := testMirror(t, httptest.NewTLSServer(http.NotFoundHandler()))
	mr := m.mirror
	set := func(sets map[string]RegistryLoginSet) { m.SetRegistryLogins(sets) }
	tokens := func(project string) int {
		mr.mu.Lock()
		defer mr.mu.Unlock()
		n := 0
		for k := range mr.ltokens {
			if strings.HasPrefix(k, project+"\x00") {
				n++
			}
		}
		return n
	}
	set(map[string]RegistryLoginSet{"p1": {Gen: 5, Logins: []RegistryLogin{
		{Host: "Index.Docker.IO", Username: "u", Password: "pw"}, {Host: "gcr.io:443", Username: "_json_key", Password: "{}"},
		{Host: "bad host", Username: "u", Password: "pw"}, {Host: "ghcr.io", Username: "u", Password: ""}}}})
	hub, gcr := mr.loginFor("p1", "docker.io"), mr.loginFor("p1", "gcr.io")
	if hub == nil || gcr == nil || mr.loginFor("p1", "ghcr.io") != nil || len(mr.logins["p1"].hosts) != 2 {
		t.Fatalf("logins: %+v", mr.logins["p1"])
	}
	hub.realm = "https://auth.docker.io"
	mr.remember(&mr.ltokens, loginTokenKey("p1", "docker.io", "a/b"), "Bearer t", time.Minute, hub)
	mr.remember(&mr.ltokens, loginTokenKey("p1", "gcr.io", "a/b"), "Bearer t", time.Minute, gcr)
	set(map[string]RegistryLoginSet{"p1": {Gen: 3, Logins: nil}}) // (older: left)
	if mr.loginFor("p1", "docker.io") != hub || m.RegistryGens()["p1"] != 5 {
		t.Fatal("an older set replaced a newer one")
	}
	set(map[string]RegistryLoginSet{"p1": {Gen: 6, Logins: []RegistryLogin{{Host: "docker.io", Username: "u", Password: "pw"},
		{Host: "gcr.io", Username: "_json_key", Password: "{\"new\":1}"}}}})
	if mr.loginFor("p1", "docker.io") != hub || hub.realm == "" || tokens("p1") != 1 || mr.loginFor("p1", "gcr.io") == gcr {
		t.Fatalf("unchanged kept %v (realm %q), tokens %d", mr.loginFor("p1", "docker.io") == hub, hub.realm, tokens("p1"))
	}
	set(map[string]RegistryLoginSet{"p2": withLogin(1, "ghcr.io")})
	if mr.loginFor("p1", "docker.io") != nil || tokens("p1") != 0 || len(m.RegistryGens()) != 1 || m.RegistryGens()["p2"] != 1 {
		t.Fatalf("a project not named kept: %v", m.RegistryGens())
	}
	set(map[string]RegistryLoginSet{})
	if len(m.RegistryGens()) != 0 {
		t.Fatal("logins left")
	}
}

// The hints a chat gets: "add a login" once for its project and the registry, then, once a
// login is added that the registry refuses, "it was refused", once too.
func TestMirrorLoginHints(t *testing.T) {
	lr := newLoginRegistry(t, map[string]string{"latest": testManifest})
	m, ns, notes := loginMirror(t, lr)
	for _, name := range []string{"team/a", "team/b"} {
		if code, _ := mget(m, "t3", "/v2/"+name+"/manifests/latest?ns="+ns, ""); code != 404 {
			t.Fatalf("%s without a login: %d", name, code)
		}
	}
	if n := notes(); len(n) != 1 || !strings.Contains(n[0], "Add a registry login for "+ns) {
		t.Fatalf("hints: %q", n)
	}
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p2": {Gen: 1, Logins: []RegistryLogin{{Host: ns, Username: "u", Password: "wrong"}}}})
	for _, name := range []string{"team/c", "team/d"} {
		if code, _ := mget(m, "t3", "/v2/"+name+"/manifests/latest?ns="+ns, ""); code != 404 {
			t.Fatalf("%s with a wrong login: %d", name, code)
		}
	}
	if n := notes(); len(n) != 2 || !strings.Contains(n[1], "was refused") {
		t.Fatalf("hints: %q", n)
	}
	for _, n := range notes() { // (what a hint says: the registry and the repository, never the login)
		if strings.Contains(n, "wrong") || !strings.Contains(n, ns+"/team/") {
			t.Fatalf("hint %q", n)
		}
	}
	// the same set again: nothing new to say; a changed login that's refused too: said again, once
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p2": {Gen: 1, Logins: []RegistryLogin{{Host: ns, Username: "u", Password: "wrong"}}}})
	if code, _ := mget(m, "t3", "/v2/team/e/manifests/latest?ns="+ns, ""); code != 404 || len(notes()) != 2 {
		t.Fatalf("the same login again: %d, hints %q", code, notes())
	}
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p2": {Gen: 2, Logins: []RegistryLogin{{Host: ns, Username: "u", Password: "wrong too"}}}})
	for _, name := range []string{"team/f", "team/g"} {
		if code, _ := mget(m, "t3", "/v2/"+name+"/manifests/latest?ns="+ns, ""); code != 404 {
			t.Fatalf("%s with a changed wrong login: %d", name, code)
		}
	}
	if n := notes(); len(n) != 3 || !strings.Contains(n[2], "was refused") {
		t.Fatalf("hints after the login changed: %q", n)
	}
	// a chat that names registry after registry gets a hint for so many, and leaves the other projects theirs
	m.SetRegistryLogins(map[string]RegistryLoginSet{})
	for i := 0; i < maxProjectHints+8; i++ {
		if code, _ := mget(m, "t3", fmt.Sprintf("/v2/team/a/manifests/latest?ns=r%d.example", i), ""); code != 404 {
			t.Fatalf("registry %d: %d", i, code)
		}
	}
	if n := len(notes()); n != 3+maxProjectHints {
		t.Fatalf("%d hints for one project", n)
	}
	if code, _ := mget(m, "t1", "/v2/team/a/manifests/latest?ns="+ns, ""); code != 404 || !strings.HasPrefix(notes()[len(notes())-1], "t1: ") {
		t.Fatalf("another project's hint: %d %q", code, notes()[len(notes())-1])
	}
}

// A chat of a project with a login that joins another chat's fetch without one: that fetch
// is never asked with the login (what a login brings is never kept as public unasked), and
// when the registry refuses it, the chat with the login is served with its login all the
// same, without a hint; its next pull is fetched and kept as the registry's private content.
func TestMirrorLoginJoinsAnonymous(t *testing.T) {
	priv := "private layer"
	lr := newLoginRegistry(t, map[string]string{digestOf(priv): priv})
	lr.hold = digestOf(priv)
	m, ns, notes := loginMirror(t, lr)
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": withLogin(1, ns)})
	path := "/v2/team/app/blobs/" + digestOf(priv) + "?ns=" + ns
	type res struct {
		code int
		body string
	}
	read := func(thread string) chan res {
		ch := make(chan res, 1)
		go func() {
			code, body := mget(m, thread, path, "")
			ch <- res{code, body}
		}()
		return ch
	}
	joined := func() int {
		fl := flightOf(m, ns, digestOf(priv))
		if fl == nil {
			return -1
		}
		fl.mu.Lock()
		defer fl.mu.Unlock()
		return fl.joined
	}
	a := read("t3") // (no login: its fetch waits at the registry)
	until(t, "a fetch without a login", func() bool { return joined() == 1 })
	b := read("t1") // (a login: it joins the fetch that's there)
	until(t, "the chat with a login joins it", func() bool { return joined() == 2 })
	if fl := flightOf(m, ns, digestOf(priv)); fl.headed || !fl.meta.Public {
		t.Fatalf("the fetch without a login: headed %v, %+v", fl.headed, fl.meta)
	}
	close(lr.held)
	if r := <-a; r.code != 404 || r.body == priv {
		t.Fatalf("without a login: %+v", r)
	}
	if r := <-b; r.code != 200 || r.body != priv {
		t.Fatalf("with a login, after the fetch without one was refused: %+v", r)
	}
	m.mirror.bg.Wait()
	if isKept(m, digestOf(priv)) {
		t.Fatalf("kept as %+v", metaOf(m, digestOf(priv)))
	}
	if n := notes(); len(n) != 1 || !strings.HasPrefix(n[0], "t3: ") || !strings.Contains(n[0], "Add a registry login") {
		t.Fatalf("hints: %q", n)
	}
	if code, body := mget(m, "t1", path, ""); code != 200 || body != priv {
		t.Fatalf("its next pull: %d %q", code, body)
	}
	m.mirror.bg.Wait()
	if md := metaOf(m, digestOf(priv)); !isKept(m, digestOf(priv)) || md.Public || len(md.Hosts) != 1 {
		t.Fatalf("kept %v as %+v", isKept(m, digestOf(priv)), md)
	}
}

// What a fetch's next answer is asked as: a public fetch nobody asked the registry about
// never with a login, whoever it is asked through; one that was, with the login its reader's
// project holds now; a private one never with a login that was changed or removed.
func TestFlightAskAs(t *testing.T) {
	m, _ := testMirror(t, httptest.NewTLSServer(http.NotFoundHandler()))
	mr := m.mirror
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": withLogin(1, "r.example")})
	lg := mr.loginFor("p1", "r.example")
	with := &mreq{thread: "t1", project: "p1", ns: "r.example", login: lg}
	without := &mreq{thread: "t3", project: "p2", ns: "r.example"}
	private := objMeta{Hosts: []string{"r.example"}}
	if a, err := mr.askAs(&flight{meta: objMeta{Public: true}}, with, false); err != nil || a.login != nil {
		t.Fatalf("a public fetch nobody asked about, through a reader with a login: %+v %v", a, err)
	}
	if a, err := mr.askAs(&flight{meta: objMeta{Public: true}, headed: true}, with, false); err != nil || a.login != lg {
		t.Fatalf("a public fetch the registry was asked about: %+v %v", a, err)
	}
	if a, err := mr.askAs(&flight{meta: objMeta{Public: true}, headed: true}, with, true); err != nil || a.login != nil {
		t.Fatalf("one the login was refused for: %+v %v", a, err)
	}
	if a, err := mr.askAs(&flight{meta: objMeta{Public: true}, headed: true}, without, false); err != nil || a.login != nil {
		t.Fatalf("through a reader without a login: %+v %v", a, err)
	}
	if a, err := mr.askAs(&flight{meta: private}, with, false); err != nil || a.login != lg {
		t.Fatalf("a private fetch: %+v %v", a, err)
	}
	// the login changes: the new one is used, and the old one's token isn't kept or used
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": {Gen: 2, Logins: []RegistryLogin{{Host: "r.example", Username: "u", Password: "new"}}}})
	now := mr.loginFor("p1", "r.example")
	if a, err := mr.askAs(&flight{meta: private}, with, false); err != nil || a.login != now || now == lg {
		t.Fatalf("after the login changed: %+v %v", a, err)
	}
	key := loginTokenKey("p1", "r.example", "team/app")
	mr.remember(&mr.ltokens, key, "Bearer old", time.Minute, lg)
	if tok := mr.token(&mr.ltokens, key, now); tok != "" {
		t.Fatalf("a token got with the login before: %q", tok)
	}
	mr.remember(&mr.ltokens, key, "Bearer new", time.Minute, now)
	if mr.token(&mr.ltokens, key, now) != "Bearer new" || mr.token(&mr.ltokens, key, lg) != "" {
		t.Fatal("the new login's token")
	}
	// the login goes: a private fetch can't be asked through that reader; a public one is asked without
	m.SetRegistryLogins(map[string]RegistryLoginSet{})
	if _, err := mr.askAs(&flight{meta: private}, with, false); err != errLoginGone {
		t.Fatalf("after the login went: %v", err)
	}
	if a, err := mr.askAs(&flight{meta: objMeta{Public: true}, headed: true}, with, false); err != nil || a.login != nil {
		t.Fatalf("a public fetch after the login went: %+v %v", a, err)
	}
}

// A login answers its own registry's challenges only: where the registry sends a request on
// to (a blob's storage) may ask for what it likes, the login isn't sent to the realm it
// names (a registry that asks for Basic never pins one, so nothing else would stop it).
func TestMirrorLoginRedirectChallenge(t *testing.T) {
	priv := "private layer"
	lr := newLoginRegistry(t, map[string]string{digestOf(priv): priv})
	lr.basic, lr.other = true, "storage.example"
	lr.redirect = func(r *http.Request) string { return "https://storage.example" + r.URL.Path }
	m, ns, _ := loginMirror(t, lr)
	m.SetRegistryLogins(map[string]RegistryLoginSet{"p1": withLogin(1, ns)})
	for range 2 { // (the second with what the first was let in with: the first answer it sees is the other host's)
		if code, body := mget(m, "t1", "/v2/team/app/blobs/"+digestOf(priv)+"?ns="+ns, ""); code == 200 || body == priv {
			t.Fatalf("through a host that asks for a login of its own: %d %q", code, body)
		}
		m.mirror.bg.Wait()
	}
	if len(lr.requests(func(s seenReq) bool { return s.host == "storage.example" })) == 0 {
		t.Fatal("the redirect wasn't followed")
	}
	for _, s := range lr.requests(func(s seenReq) bool { return s.host != ns }) {
		if s.auth != "" {
			t.Fatalf("another host got %+v", s)
		}
	}
	if lg := m.mirror.loginFor("p1", ns); lg.realm != "" {
		t.Fatalf("pinned to %q", lg.realm)
	}
}
