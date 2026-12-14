package chatvm

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The registry cache: each VM's Docker pulls through the host (its mirror for every registry:
// images/vm/hosts.toml, and daemon.json's registry-mirrors for Docker Hub; MirrorAddr in the
// guest, relayed over vsock like the proxy), and so can what runs in its containers (k3s,
// kind, BuildKit: ContainerMirrorAddr, guestmirror.go). What a registry gives is kept once
// per machine by its digest, checked as it arrives (cachestore.go), and shared by every chat
// of the machine; a chat gets only what its policy lets it fetch.
//
// Docker gives a registry's login only to that registry, never to its mirror (measured on
// Docker 29: the mirror's token request came without it), and a request that carries a login
// anyway (one for the mirror's own address) is sent to the registry itself. The cache uses
// the project's own registry logins instead (logins.go): what it fetches with one is kept as
// that registry's private content, served again only to chats of projects that hold a login
// for the registry it was asked from; what any registry gives without a login is public.
//
// A request for a registry the chat's network policy refuses is refused, cached or not.
// Tags are always asked of the registry (they move); what they point at is served from the
// cache when it's there. A registry this can't serve (a private image without the login
// reaching it here) answers so that Docker goes to the registry itself, through the proxy.

// UpstreamDialer is what a chat's egress handler (Config.Egress) offers the cache: its policy
// applied to a host, and connections out under it.
type UpstreamDialer interface {
	Allowed(host string) error
	DialUpstream(ctx context.Context, network, addr string) (net.Conn, error)
}

const (
	defaultCacheMax = 20 << 30         // bytes the cache keeps (the machine's setting: SetCacheMax)
	defaultTokenTTL = 60 * time.Second // a token answer without expires_in (the registries' default)
	maxTokenTTL     = time.Hour
	maxTokens       = 512      // anonymous tokens remembered at once
	maxTokenLen     = 16 << 10 // a longer one is used, not remembered
	maxRepoName     = 255      // a repository's name (the registries' own limit)
	maxManifest     = 4 << 20  // a tag's manifest, kept from memory (the registries' own limit)
	maxFlights      = 8        // fetches into the cache at once, per machine (its link is shared)
	maxChatFlights  = 6        // and those one chat began, among them (the rest are the other chats')
)

type mirror struct {
	m   *Manager
	dir string

	tls *tls.Config // (tests: their registry's certificate)

	// (tests: their clock, their disk, their sync)
	now      func() time.Time
	free     func() int64 // the cache's disk's free bytes (-1: unknown)
	syncFile func(f interface{ Sync() error }) error

	maxWait time.Duration // the longest wait between a fetch's answers (tests: none)

	ctx  context.Context // its fetches' life: ended when the manager stops (stop)
	stop context.CancelFunc
	bg   sync.WaitGroup // its fetches and sweeps (tests wait for them)

	sweepMu sync.Mutex // held by a sweep's walk, and by start while it moves the old layout in

	tokenSrc tokenSource // how tokens are got (logins.go)

	mu        sync.Mutex
	max       int64
	tokens    map[string]tokenEntry     // "<registry>/<name>": an anonymous pull token
	ltokens   map[string]tokenEntry     // "<project>\x00<registry>/<name>": one got with the project's login (never shared)
	logins    map[string]*projectLogins // by project: its registry logins (in memory only)
	hinted    map[string]bool           // "<project>\x00<registry>": told of a pull that went past the cache
	size      int64                     // bytes of objects (-1: not counted yet)
	fresh     map[string]bool           // (while a sweep walks) the objects that came or went meanwhile, by path
	parts     int64                     // bytes reserved by the fetches in flight (their part files)
	flights   map[string]*flight        // by registry and digest ("<registry>@<digest>"; "+login" after a private one)
	flying    int                       // fetches that hold one of the maxFlights places
	flyingBy  map[string]int            // and how many of them each chat began
	slotFree  chan struct{}             // closed when a place is given back, then made again
	gen       int64                     // RemoveCache's: a fetch begun before it isn't kept
	verified  map[string]bool           // objects checked since this start (or kept by it)
	verifying map[string]chan struct{}  // objects being checked: closed when it's known
	sweeping  bool                      // a sweep runs
	again     bool                      // and is asked for again when it ends
	lowCap    int64                     // a low disk's halved size, kept to until lowAt+sweepEvery (0: none)
	lowAt     time.Time                 // when the disk, running low, last halved the store
}

// bgo runs f on its own, counted in bg.
func (mr *mirror) bgo(f func()) {
	mr.bg.Add(1)
	go func() {
		defer mr.bg.Done()
		f()
	}()
}

type tokenEntry struct {
	token string
	until time.Time
	owner *login // the login it was got with (nil: none): it is used with that very login only
}

func newMirror(m *Manager) *mirror {
	mr := &mirror{m: m, dir: filepath.Join(m.cfg.Dir, "cache"), max: readCacheMax(m.cfg.Dir), tokens: map[string]tokenEntry{}, size: -1,
		ltokens: map[string]tokenEntry{}, logins: map[string]*projectLogins{}, hinted: map[string]bool{}, tokenSrc: challengeTokensDefault,
		flights: map[string]*flight{}, verified: map[string]bool{}, verifying: map[string]chan struct{}{},
		flyingBy: map[string]int{}, slotFree: make(chan struct{}), now: time.Now, maxWait: time.Minute}
	mr.ctx, mr.stop = context.WithCancel(context.Background())
	mr.free = func() int64 { return freeBytes(mr.dir) }
	mr.syncFile = func(f interface{ Sync() error }) error { return f.Sync() }
	return mr
}

var (
	mirrorPathRe = regexp.MustCompile(`^/v2/([a-z0-9]+(?:[._-][a-z0-9]+)*(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*)/(manifests|blobs)/([A-Za-z0-9_.:+-]{1,200})$`)
	digestRe     = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	registryRe   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?)*(:[0-9]{1,5})?$`) // (a host name or address, a port: never "." nor "..")
)

// normNS is a registry's name as the cache knows it: lower case, without HTTPS's own port or
// a final dot, Docker Hub's names as one ("docker.io"). ok is false for anything that isn't
// a registry's name (a path, a space…): it never reaches a map or the disk.
func normNS(ns string) (string, bool) {
	ns = strings.ToLower(ns)
	if len(ns) > 255 {
		return "", false
	}
	ns = strings.TrimSuffix(ns, ":443")
	if h, p, ok := strings.Cut(ns, ":"); ok {
		ns = strings.TrimSuffix(h, ".") + ":" + p
	} else {
		ns = strings.TrimSuffix(ns, ".")
	}
	switch ns {
	case "docker.io", "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com":
		ns = "docker.io"
	}
	if !registryRe.MatchString(ns) {
		return "", false
	}
	return ns, true
}

// upstreamHost is where a registry's API is ("docker.io" is Docker Hub's).
func upstreamHost(ns string) string {
	if ns == "docker.io" {
		return "registry-1.docker.io"
	}
	return ns
}

// mreq is one request to the cache: the chat that asked (its project from this machine's own
// record of its VM, never from the request), the registry it named and what of it.
type mreq struct {
	thread, project string
	ns, host        string // the registry (normNS's) and where its API is
	name, kind, ref string
	d               UpstreamDialer // the chat's way out
	login           *login         // the project's login for the registry (nil: none)
	noLogins        bool           // a chat of Docker without a VM: logins aren't used for it
}

// anonymous is rq without its login.
func (rq *mreq) anonymous() *mreq {
	a := *rq
	a.login = nil
	return &a
}

func (mr *mirror) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t, _ := r.Context().Value(ctxKey{}).(string)
	if r.URL.Path == "/v2/" || r.URL.Path == "/v2" {
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		_, _ = io.WriteString(w, "{}")
		return
	}
	m := mirrorPathRe.FindStringSubmatch(r.URL.Path)
	raw := r.URL.Query().Get("ns")
	if raw == "" { // (Docker Hub's mirror, images/vm/daemon.json's registry-mirrors: asked without it; the containers' listener never is)
		raw = "docker.io"
	}
	ns, ok := normNS(raw)
	if m == nil || len(m[1]) > maxRepoName || !ok || methodOther(r) {
		http.NotFound(w, r)
		return
	}
	rq := &mreq{thread: t, ns: ns, host: upstreamHost(ns), name: m[1], kind: m[2], ref: m[3]}
	if mr.m.cfg.Egress != nil {
		rq.d, _ = mr.m.cfg.Egress(t).(UpstreamDialer)
	}
	project, tier, known := mr.m.chatOf(t)
	if rq.d == nil || !known {
		http.Error(w, "no network for this chat", http.StatusForbidden)
		return
	}
	rq.project = project
	if rq.noLogins = tier == TierCompose; !rq.noLogins { // (the compose tier's socket is the chats' shared user's: logins.go)
		rq.login = mr.loginFor(project, ns)
	}
	if err := rq.d.Allowed(strings.Split(rq.host, ":")[0]); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	byDigest := digestRe.MatchString(rq.ref)
	fetch := byDigest && r.Method == http.MethodGet // (into the cache, with whoever else asks for it)
	if byDigest {
		served, there := mr.serveKept(w, r, rq)
		if served {
			return
		}
		fetch = fetch && !there
	} else if rq.kind == "blobs" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != "" {
		http.NotFound(w, r) // (a login: the registry's own business)
		return
	}
	if fetch && mr.fly(w, r, rq) {
		return
	}
	mr.pass(w, r, rq)
}

// methodOther: r.Method is neither GET nor HEAD.
func methodOther(r *http.Request) bool {
	return r.Method != http.MethodGet && r.Method != http.MethodHead
}

// servable: a kept object may go to the chat that asks (and a fetch in flight to a chat that
// joins it). Content fetched without a login (public) goes to any chat whose policy allows
// the registry it named (checked before). Content fetched only with a login goes only to a
// chat whose project holds a login for the registry it asks (rq.login), that registry among
// the ones the object was fetched from with a login (its hosts).
func servable(md objMeta, rq *mreq) bool {
	return md.Public || (rq.login != nil && slices.Contains(md.Hosts, rq.ns))
}

// client is a chat's way to the registry: under its policy, no proxy (the dialer is it).
// Answers come as they are (no gzip asked for behind the caller's back: an answer unpacked
// on the way has no length, and one without a length isn't kept). Redirects: checkRedirect.
func (mr *mirror) client(d UpstreamDialer) *http.Client {
	return &http.Client{
		Transport: &http.Transport{DialContext: d.DialUpstream, ForceAttemptHTTP2: true, ResponseHeaderTimeout: time.Minute, DisableCompression: true,
			TLSHandshakeTimeout: 15 * time.Second, IdleConnTimeout: 30 * time.Second,
			TLSClientConfig: mr.tls.Clone()}, // (each transport its own: a transport writes to its config at first use; nil stays nil)
		CheckRedirect: checkRedirect,
	}
}

// upstream asks the registry for rq's ref: with rq's login when it has one (a token got with
// it, kept for its project alone), else without (an anonymous token where it wants one).
func (mr *mirror) upstream(ctx context.Context, c *http.Client, method string, rq *mreq, hdr http.Header) (*http.Response, error) {
	u := (&url.URL{Scheme: "https", Host: rq.host, Path: "/v2/" + rq.name + "/" + rq.kind + "/" + rq.ref}).String()
	lg := rq.login
	tokens, key := &mr.tokens, rq.ns+"/"+rq.name
	if lg != nil {
		tokens, key = &mr.ltokens, loginTokenKey(lg.project, rq.ns, rq.name)
		ctx = context.WithValue(ctx, ctxRedirect{}, redirectLogin)
	}
	do := func(auth string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return nil, err
		}
		for k, vs := range hdr {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		return c.Do(req)
	}
	resp, err := do(mr.token(tokens, key, lg))
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		if lg != nil && (resp.Request == nil || !sameHost(resp.Request.URL, &url.URL{Scheme: "https", Host: rq.host})) {
			// a challenge from where the registry sent the request on (a blob's storage,
			// say), not the registry's own: a login answers its registry's challenges only
			return resp, nil
		}
		challenge := resp.Header.Get("Www-Authenticate")
		auth, ttl := mr.tokenSrc.authorize(ctx, c, challenge, rq, lg)
		if auth == "" {
			return resp, nil // (the registry's word: no way in)
		}
		resp.Body.Close()
		mr.remember(tokens, key, auth, ttl, lg)
		resp, err = do(auth)
	}
	return resp, err
}

// clientHeaders are the request's headers the registry is asked with.
func clientHeaders(r *http.Request, names ...string) http.Header {
	h := http.Header{}
	for _, n := range names {
		for _, v := range r.Header.Values(n) {
			h.Add(n, v)
		}
	}
	return h
}

var answerHeaders = []string{"Content-Type", "Content-Length", "Docker-Content-Digest", "Content-Range", "Accept-Ranges", "Etag", "Last-Modified"}

// pass serves a request from the registry as the chat's own (a tag, a HEAD, a range of
// something not in the cache, an object the cache doesn't keep): what a tag's manifest is,
// is kept by its digest.
func (mr *mirror) pass(w http.ResponseWriter, r *http.Request, rq *mreq) {
	c := mr.client(rq.d)
	defer c.CloseIdleConnections()
	hdr := clientHeaders(r, "Accept", "Range")
	resp, err := mr.upstream(r.Context(), c, r.Method, rq, hdr)
	md := objMeta{Public: true} // (what an answer without a login is; with one: the registry's private content)
	if rq.login != nil {
		md = objMeta{Hosts: []string{rq.ns}}
		if err == nil && denied(resp.StatusCode) { // (a login that can't: what anyone may have, without it)
			resp.Body.Close()
			resp, err = mr.upstream(r.Context(), c, r.Method, rq.anonymous(), hdr)
			md = objMeta{Public: true}
			if err == nil && denied(resp.StatusCode) {
				mr.hint(rq, true)
			}
		}
	} else if err == nil && denied(resp.StatusCode) {
		mr.hint(rq, false)
	}
	// Anything but an answer sends Docker to the registry itself (a 404 always does): a login
	// that's for the registry, its own error messages, its own retries. (A 429 or a 5xx is
	// never kept, nor taken for anything.)
	if err != nil {
		http.Error(w, "registry: "+err.Error(), http.StatusNotFound)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		http.Error(w, "registry: "+resp.Status, http.StatusNotFound)
		return
	}
	for _, h := range answerHeaders {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if r.Method == http.MethodGet && resp.StatusCode == http.StatusOK && rq.kind == "manifests" && !digestRe.MatchString(rq.ref) &&
		resp.Header.Get("Content-Range") == "" && resp.ContentLength <= maxManifest {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifest+1))
		if err != nil {
			http.Error(w, "registry: "+err.Error(), http.StatusNotFound)
			return
		}
		if len(body) > maxManifest { // (no length said, and more: passed on whole, not kept)
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(body)
			_, _ = io.Copy(w, resp.Body)
			return
		}
		mr.keepBytes(body, resp.Header.Get("Docker-Content-Digest"), md) // (by tag: never asked again without the login to say whether it's public)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
		return
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// keepBytes keeps a tag's manifest by what it is (its digest, which the registry's own
// header must match when it gives one), as md says it was fetched.
func (mr *mirror) keepBytes(body []byte, claimed string, md objMeta) {
	sum := sha256.Sum256(body)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if claimed != "" && claimed != digest {
		return // (not what it says: not kept)
	}
	if manifestType(body) == "" {
		return // (it couldn't be served as a manifest: answer)
	}
	mr.mu.Lock()
	gen := mr.gen
	mr.mu.Unlock()
	part, err := mr.newPart()
	if err != nil {
		return
	}
	defer removeQuiet(part.Name())
	_, err = part.Write(body)
	if err == nil {
		err = mr.syncFile(part)
	}
	if cerr := part.Close(); err == nil {
		err = cerr
	}
	if err == nil && mr.commit(part.Name(), digest, md, int64(len(body)), gen, nil) == nil {
		mr.bgo(mr.kept)
	}
}

// The manifests the cache serves as manifests, by what they say they are.
const (
	typeDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	typeDockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
	typeOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	typeOCIIndex       = "application/vnd.oci.image.index.v1+json"
)

// manifestType is what a manifest says itself it is: its mediaType (an OCI one may leave it
// out: an index lists manifests, an image has a config). "": not a manifest the cache serves.
// The type a registry gave with it is never kept: the store is shared by digest, and one
// chat's registry would decide how every other chat's client reads that manifest.
func manifestType(body []byte) string {
	var m struct {
		MediaType string          `json:"mediaType"`
		Manifests json.RawMessage `json:"manifests"`
		Config    json.RawMessage `json:"config"`
	}
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	switch m.MediaType {
	case typeDockerManifest, typeDockerList, typeOCIManifest, typeOCIIndex:
		return m.MediaType
	case "":
		if len(m.Manifests) > 0 {
			return typeOCIIndex
		}
		if len(m.Config) > 0 {
			return typeOCIManifest
		}
	}
	return ""
}

// token is the token kept under key for a request with the login lg (nil: without one): one
// got with that very login, never with the one the project held before.
func (mr *mirror) token(tokens *map[string]tokenEntry, key string, lg *login) string {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if e, ok := (*tokens)[key]; ok && e.owner == lg && mr.now().Before(e.until) {
		return e.token
	}
	return ""
}

// remember keeps a token (an Authorization value) for ttl in tokens (the anonymous ones, or
// those got with logins), within maxTokens: a guest names the registries and repositories,
// and their answers are as long as they like. One got with a login (lg) that isn't its
// project's any more (changed or removed while the token was asked for) isn't kept.
func (mr *mirror) remember(tokens *map[string]tokenEntry, key, token string, ttl time.Duration, lg *login) {
	if len(token) > maxTokenLen || len(key) > 600 || ttl <= 0 {
		return
	}
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if lg != nil {
		if pl := mr.logins[lg.project]; pl == nil || pl.hosts[lg.ns] != lg {
			return
		}
	}
	m := *tokens
	now := mr.now()
	if len(m) >= maxTokens {
		for k, e := range m {
			if !now.Before(e.until) {
				delete(m, k)
			}
		}
	}
	for k := range m { // (still full: any of them goes; one is asked for again)
		if len(m) < maxTokens {
			break
		}
		delete(m, k)
	}
	m[key] = tokenEntry{token, now.Add(ttl), lg}
}

// tokenTTL is how long a token is used: what its answer's expires_in says (60 seconds
// without one, at most an hour), less a sixth of it, so that it never goes stale in flight.
func tokenTTL(expiresIn int64) time.Duration {
	d := defaultTokenTTL
	if expiresIn > 0 {
		d = min(time.Duration(min(expiresIn, int64(maxTokenTTL/time.Second)))*time.Second, maxTokenTTL)
	}
	return d - d/6
}

var challengeRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

// ---------- the manager's side ----------

// chatOf is a chat's project and tier, from this machine's own record of its VM (never from
// a request); ok is false for a chat that has none here.
func (m *Manager) chatOf(t string) (project, tier string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.vms[t]
	if v == nil {
		return "", "", false
	}
	return v.project, v.tier, true
}

// CacheSize is the registry cache's size on this machine.
func (m *Manager) CacheSize() int64 { return m.mirror.Size() }

// listenMirror serves the registry cache to the VMs on a vsock port of its own.
func (m *Manager) listenMirror() error {
	ln, port, err := listenPort(filepath.Join(m.cfg.Dir, "mirror-port"))
	if err != nil {
		return err
	}
	m.mirrorLn, m.mirrorPort = ln, port
	srv := &http.Server{
		Handler:           m.mirror,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, ctxKey{}, m.threadOfConn(c))
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go func() { _ = srv.Serve(egressListener{ln, m, &m.mirrorConn}) }()
	return nil
}
