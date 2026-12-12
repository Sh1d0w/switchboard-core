package chatvm

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// The registry cache: each VM's Docker pulls through the host (its mirror for every registry:
// images/vm/hosts.toml, and daemon.json's registry-mirrors for Docker Hub; MirrorAddr in the
// guest, relayed over vsock like the proxy). What a registry gives without a login is kept
// by its digest, checked as it arrives, by the registry it came from, and shared by every
// chat of the machine (a chat gets only what its policy lets it fetch).
//
// Private images are never kept: Docker gives a registry's login only to that registry,
// never to its mirror (measured on Docker 29: the mirror's token request came without it),
// so it pulls them from the registry itself; a request that carries a login anyway (one for
// the mirror's own address) is sent there too.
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
	defaultCacheMax = 20 << 30 // bytes the cache keeps (oldest used go first)
	tokenTTL        = 50 * time.Second
	maxTokens       = 512      // anonymous tokens remembered at once
	maxTokenLen     = 16 << 10 // a longer one is used, not remembered
	maxRepoName     = 255      // a repository's name (the registries' own limit)
)

type mirror struct {
	m   *Manager
	dir string
	max int64

	tls *tls.Config // (tests: their registry's certificate)

	mu     sync.Mutex
	tokens map[string]tokenEntry // "<registry>/<name>": an anonymous pull token
	size   int64                 // -1: not counted yet
	parts  int64                 // bytes of answers being kept, not checked yet (.part files)
}

type tokenEntry struct {
	token string
	until time.Time
}

func newMirror(m *Manager) *mirror {
	max := m.cfg.CacheMax
	if max == 0 {
		max = defaultCacheMax
	}
	return &mirror{m: m, dir: filepath.Join(m.cfg.Dir, "cache"), max: max, tokens: map[string]tokenEntry{}, size: -1}
}

var (
	mirrorPathRe = regexp.MustCompile(`^/v2/([a-z0-9]+(?:[._-][a-z0-9]+)*(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*)/(manifests|blobs)/([A-Za-z0-9_.:+-]{1,200})$`)
	digestRe     = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	registryRe   = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,62}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,62}[A-Za-z0-9])?)*(:[0-9]{1,5})?$`) // (a host name or address, a port: never "." nor "..")
)

// upstreamHost is where a registry's API is ("docker.io" is Docker Hub's).
func upstreamHost(ns string) string {
	if ns == "docker.io" || ns == "index.docker.io" {
		return "registry-1.docker.io"
	}
	return ns
}

func (mr *mirror) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t, _ := r.Context().Value(ctxKey{}).(string)
	if r.URL.Path == "/v2/" || r.URL.Path == "/v2" {
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		_, _ = io.WriteString(w, "{}")
		return
	}
	m := mirrorPathRe.FindStringSubmatch(r.URL.Path)
	ns := r.URL.Query().Get("ns")
	if ns == "" { // (Docker Hub's mirror, images/vm/daemon.json's registry-mirrors: asked without it)
		ns = "docker.io"
	}
	if m == nil || len(m[1]) > maxRepoName || len(ns) > 255 || !registryRe.MatchString(ns) || methodOther(r) {
		http.NotFound(w, r)
		return
	}
	name, kind, ref := m[1], m[2], m[3]
	var d UpstreamDialer
	if mr.m.cfg.Egress != nil {
		d, _ = mr.m.cfg.Egress(t).(UpstreamDialer)
	}
	mr.m.mu.Lock()
	known := mr.m.vms[t] != nil
	mr.m.mu.Unlock()
	if d == nil || !known {
		http.Error(w, "no network for this chat", http.StatusForbidden)
		return
	}
	host := upstreamHost(ns)
	if err := d.Allowed(strings.Split(host, ":")[0]); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if digestRe.MatchString(ref) {
		if p, ok := mr.lookup(ns, ref); ok {
			mr.serveFile(w, r, p, ref)
			return
		}
	} else if kind == "blobs" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != "" {
		http.NotFound(w, r) // (a login: the registry's own business)
		return
	}
	mr.fetch(w, r, d, host, ns, name, kind, ref)
}

// methodOther: r.Method is neither GET nor HEAD.
func methodOther(r *http.Request) bool {
	return r.Method != http.MethodGet && r.Method != http.MethodHead
}

// tier is where a registry's content is kept.
func (mr *mirror) tier(ns string) string {
	return filepath.Join(mr.dir, "public", ns)
}

// lookup finds a registry's content.
func (mr *mirror) lookup(ns, digest string) (string, bool) {
	p := filepath.Join(mr.tier(ns), strings.TrimPrefix(digest, "sha256:"))
	if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() {
		now := time.Now()
		_ = os.Chtimes(p, now, now) // (the oldest used go first)
		return p, true
	}
	return "", false
}

func (mr *mirror) serveFile(w http.ResponseWriter, r *http.Request, p, digest string) {
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := "application/octet-stream"
	if b, err := os.ReadFile(p + ".type"); err == nil && len(b) < 200 {
		ct = strings.TrimSpace(string(b))
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Docker-Content-Digest", digest)
	w.Header().Set("Etag", `"`+digest+`"`)
	http.ServeContent(w, r, "", st.ModTime(), f)
}

// client is a chat's way to the registry: under its policy, no proxy (the dialer is it).
func (mr *mirror) client(d UpstreamDialer) *http.Client {
	return &http.Client{
		Transport: &http.Transport{DialContext: d.DialUpstream, ForceAttemptHTTP2: true, ResponseHeaderTimeout: time.Minute,
			TLSHandshakeTimeout: 15 * time.Second, IdleConnTimeout: 30 * time.Second, TLSClientConfig: mr.tls},
	}
}

// fetch asks the registry without a login (an anonymous token where it wants one).
func (mr *mirror) fetch(w http.ResponseWriter, r *http.Request, d UpstreamDialer, host, ns, name, kind, ref string) {
	c := mr.client(d)
	defer c.CloseIdleConnections()
	u := (&url.URL{Scheme: "https", Host: host, Path: "/v2/" + name + "/" + kind + "/" + ref}).String()
	key := ns + "/" + name
	do := func(auth string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(r.Context(), r.Method, u, nil)
		if err != nil {
			return nil, err
		}
		for _, h := range []string{"Accept", "Range"} {
			for _, v := range r.Header.Values(h) {
				req.Header.Add(h, v)
			}
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		return c.Do(req)
	}
	resp, err := do(mr.token(key))
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		challenge := resp.Header.Get("Www-Authenticate")
		resp.Body.Close()
		if tok := mr.anonymousToken(r.Context(), c, challenge, name); tok != "" {
			mr.remember(key, "Bearer "+tok)
			resp, err = do("Bearer " + tok)
		} else {
			resp, err = do("")
		}
	}
	// Anything but an answer sends Docker to the registry itself (a 404 always does): a login
	// that's for the registry, its own error messages, its own retries.
	if err != nil {
		http.Error(w, "registry: "+err.Error(), http.StatusNotFound)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		http.Error(w, "registry: "+resp.Status, http.StatusNotFound)
		return
	}
	for _, h := range []string{"Content-Type", "Content-Length", "Docker-Content-Digest", "Content-Range", "Accept-Ranges", "Etag", "Last-Modified"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead || resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Range") != "" {
		_, _ = io.Copy(w, resp.Body)
		return
	}
	digest := ref
	if !digestRe.MatchString(digest) {
		digest = resp.Header.Get("Docker-Content-Digest") // (a tag's manifest: kept by what it is)
	}
	mr.keep(w, resp, mr.tier(ns), digest)
}

// keep sends the answer on and keeps it, once its digest is checked.
func (mr *mirror) keep(w io.Writer, resp *http.Response, tier, digest string) {
	if !digestRe.MatchString(digest) || resp.ContentLength > mr.max/4 {
		_, _ = io.Copy(w, resp.Body)
		return
	}
	if err := os.MkdirAll(tier, 0o700); err != nil {
		_, _ = io.Copy(w, resp.Body)
		return
	}
	tmp, err := os.CreateTemp(tier, ".part-*")
	if err != nil {
		_, _ = io.Copy(w, resp.Body)
		return
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	// (what is being kept, of every answer at once, stays within half the cache's size: the
	// registries and the guests that ask decide how much comes, and how many at once)
	kept := &capWriter{w: io.MultiWriter(tmp, h), left: mr.max / 4, budget: func(n int64) bool {
		mr.mu.Lock()
		defer mr.mu.Unlock()
		if n > 0 && mr.parts+n > mr.max/2 {
			return false
		}
		mr.parts += n
		return true
	}}
	kept.drop = func() { _ = tmp.Truncate(0) } // (not kept after all: its disk back at once)
	defer func() { kept.budget(-kept.took) }()
	n, err := io.Copy(io.MultiWriter(w, kept), resp.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil || kept.over || "sha256:"+hex.EncodeToString(h.Sum(nil)) != digest {
		return // (not all of it, too big, or not what it says: not kept)
	}
	dst := filepath.Join(tier, strings.TrimPrefix(digest, "sha256:"))
	if ct := resp.Header.Get("Content-Type"); ct != "" && ct != "application/octet-stream" && len(ct) < 200 {
		_ = os.WriteFile(dst+".type", []byte(ct), 0o600)
	}
	if os.Rename(tmp.Name(), dst) == nil {
		mr.added(n)
	}
}

// capWriter takes up to left bytes, then drops the rest (the answer still goes on in full).
// budget, when set, is asked for each piece (false: no room among everything being kept);
// took is what it gave. drop is called once when the rest is dropped.
type capWriter struct {
	w      io.Writer
	left   int64
	over   bool
	budget func(n int64) bool
	took   int64
	drop   func()
}

func (c *capWriter) Write(b []byte) (int, error) {
	if c.over {
		return len(b), nil
	}
	n := int64(len(b))
	if n > c.left || (c.budget != nil && !c.budget(n)) {
		c.stop()
		return len(b), nil
	}
	if c.budget != nil {
		c.took += n
	}
	c.left -= n
	if _, err := c.w.Write(b); err != nil {
		c.stop()
	}
	return len(b), nil
}

func (c *capWriter) stop() {
	c.over = true
	if c.drop != nil {
		c.drop()
	}
}

func (mr *mirror) token(key string) string {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if e, ok := mr.tokens[key]; ok && time.Now().Before(e.until) {
		return e.token
	}
	return ""
}

// remember keeps an anonymous token for a while, within maxTokens: a guest names the
// registries and repositories, and their answers are as long as they like.
func (mr *mirror) remember(key, token string) {
	if len(token) > maxTokenLen || len(key) > 600 {
		return
	}
	mr.mu.Lock()
	defer mr.mu.Unlock()
	now := time.Now()
	if len(mr.tokens) >= maxTokens {
		for k, e := range mr.tokens {
			if !now.Before(e.until) {
				delete(mr.tokens, k)
			}
		}
	}
	for k := range mr.tokens { // (still full: any of them goes; one is asked for again)
		if len(mr.tokens) < maxTokens {
			break
		}
		delete(mr.tokens, k)
	}
	mr.tokens[key] = tokenEntry{token, now.Add(tokenTTL)}
}

var challengeRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

// anonymousToken follows a registry's Bearer challenge without a login.
func (mr *mirror) anonymousToken(ctx context.Context, c *http.Client, challenge, name string) string {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return ""
	}
	params := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(challenge, -1) {
		params[strings.ToLower(m[1])] = m[2]
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Scheme != "https" || realm.Host == "" {
		return ""
	}
	q := realm.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	q.Set("scope", "repository:"+name+":pull")
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return ""
	}
	resp, err := c.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var out struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil {
		return ""
	}
	if out.Token != "" {
		return out.Token
	}
	return out.AccessToken
}

// ---------- size ----------

type cacheFile struct {
	path string
	size int64
	at   time.Time
}

func (mr *mirror) files() ([]cacheFile, int64) {
	var out []cacheFile
	var total int64
	_ = filepath.WalkDir(mr.dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || !e.Type().IsRegular() || strings.HasSuffix(p, ".type") {
			return nil
		}
		if fi, err := e.Info(); err == nil {
			out = append(out, cacheFile{p, fi.Size(), fi.ModTime()})
			total += fi.Size()
		}
		return nil
	})
	return out, total
}

// added counts n more bytes, and lets the oldest used go past the limit.
func (mr *mirror) added(n int64) {
	mr.mu.Lock()
	if mr.size >= 0 {
		mr.size += n
	}
	over := mr.size < 0 || mr.size > mr.max
	mr.mu.Unlock()
	if !over {
		return
	}
	files, total := mr.files()
	sort.Slice(files, func(i, j int) bool { return files[i].at.Before(files[j].at) })
	for _, f := range files {
		if total <= mr.max*9/10 {
			break
		}
		if os.Remove(f.path) == nil {
			_ = os.Remove(f.path + ".type")
			total -= f.size
		}
	}
	mr.mu.Lock()
	mr.size = total
	mr.mu.Unlock()
}

// Size is what the cache holds, in bytes.
func (mr *mirror) Size() int64 {
	mr.mu.Lock()
	s := mr.size
	mr.mu.Unlock()
	if s >= 0 {
		return s
	}
	_, total := mr.files()
	mr.mu.Lock()
	mr.size = total
	mr.mu.Unlock()
	return total
}

// ---------- the manager's side ----------

// CacheSize is the registry cache's size on this machine.
func (m *Manager) CacheSize() int64 { return m.mirror.Size() }

// RemoveCache empties the registry cache (images the VMs already have stay on their disks).
func (m *Manager) RemoveCache() error {
	m.mirror.mu.Lock()
	m.mirror.tokens, m.mirror.size = map[string]tokenEntry{}, -1
	m.mirror.mu.Unlock()
	return os.RemoveAll(m.mirror.dir)
}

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
