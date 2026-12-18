package chatvm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Registry logins: a project's logins (project secrets of the scope "registry", from the control
// plane) let the cache fetch what the project's registries keep private, and serve it again
// to the chats of projects that hold a login for that registry. They are kept here in memory
// only (never on disk, never logged), always as the whole set of this machine's projects,
// replacing what was here (SetRegistryLogins).
//
// A request's project comes from this machine's own record of its chat (chatOf), never from
// the request, and its login is the one for the request's registry, by its exact normalised
// name (normNS). A chat of Docker without a VM uses none: its cache socket belongs to the
// chats' shared user, so the cache can't tell which chat is asking.
//
// What a login sends goes only where it belongs: the login's username and password to the
// registry's token realm (pinned at the login's first use: a registry that names another realm
// later gets nothing) or, for a registry that asks for Basic auth, to the registry itself;
// its tokens only to the registry's own host. A redirect of a request with a login never goes
// from https to http, and one to another host loses its Authorization (a blob's signed URL
// carries its own). The token realm's answer is never followed through a redirect.

// RegistryLogin is a project's login for one registry, as the control plane sends it.
type RegistryLogin struct {
	Host     string `json:"host"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// RegistryLoginSet is one project's logins on this machine, and their generation (it moves on
// with each change on the control plane).
type RegistryLoginSet struct {
	Gen    int64           `json:"gen"`
	Logins []RegistryLogin `json:"logins"`
}

// NormRegistry is a registry's name as the cache knows it (lower case, without :443 or a final
// dot, Docker Hub's names as "docker.io"). The control plane keeps logins under it, so a
// login's host and a request's registry compare as they are. ok: it is a registry's name.
func NormRegistry(host string) (string, bool) { return normNS(host) }

// login is one project's login for one registry on this machine.
type login struct {
	project, ns        string
	username, password string

	mu    sync.Mutex
	realm string // its token realm's "https://host[:port]", pinned at its first use
}

// projectLogins is a project's logins here, by registry.
type projectLogins struct {
	gen   int64
	hosts map[string]*login
}

const (
	maxHints        = 1024 // (project, registry) pairs told about a pull that went past the cache
	maxProjectHints = 32   // and those of one project among them (a chat names the registries)
)

// SetRegistryLogins replaces every project's registry logins on this machine with sets
// (project → its set): a project not named loses its logins, and the tokens they got go. A
// login that is the same as before keeps its pinned realm and its tokens. A set older than
// the one held for its project (a command overtaken) is left as it is. A project whose login
// for a registry came, went or changed may be told again when a pull goes past the cache
// (hint).
func (m *Manager) SetRegistryLogins(sets map[string]RegistryLoginSet) {
	mr := m.mirror
	mr.mu.Lock()
	defer mr.mu.Unlock()
	next := map[string]*projectLogins{}
	for project, set := range sets {
		if project == "" {
			continue
		}
		old := mr.logins[project]
		if old != nil && old.gen > set.Gen {
			next[project] = old
			continue
		}
		pl := &projectLogins{gen: set.Gen, hosts: map[string]*login{}}
		for _, l := range set.Logins {
			ns, ok := normNS(l.Host)
			if !ok || l.Password == "" {
				continue
			}
			if old != nil {
				if was := old.hosts[ns]; was != nil && was.username == l.Username && was.password == l.Password {
					pl.hosts[ns] = was
					continue
				}
			}
			pl.hosts[ns] = &login{project: project, ns: ns, username: l.Username, password: l.Password}
		}
		next[project] = pl
	}
	for project, old := range mr.logins { // (the tokens of logins that went or changed go too)
		for ns, was := range old.hosts {
			if pl := next[project]; pl == nil || pl.hosts[ns] != was {
				mr.dropLoginTokensLocked(project, ns)
				mr.dropHintsLocked(project, ns)
			}
		}
	}
	for project, pl := range next {
		for ns := range pl.hosts {
			if old := mr.logins[project]; old == nil || old.hosts[ns] == nil {
				mr.dropHintsLocked(project, ns)
			}
		}
	}
	mr.logins = next
}

// RegistryGens is the generation of each project's registry logins held here.
func (m *Manager) RegistryGens() map[string]int64 {
	mr := m.mirror
	mr.mu.Lock()
	defer mr.mu.Unlock()
	out := make(map[string]int64, len(mr.logins))
	for p, pl := range mr.logins {
		out[p] = pl.gen
	}
	return out
}

// loginFor is project's login for the registry ns (nil: none).
func (mr *mirror) loginFor(project, ns string) *login {
	mr.mu.Lock()
	defer mr.mu.Unlock()
	if pl := mr.logins[project]; pl != nil {
		return pl.hosts[ns]
	}
	return nil
}

func loginTokenKey(project, ns, name string) string { return project + "\x00" + ns + "/" + name }

func (mr *mirror) dropLoginTokensLocked(project, ns string) {
	prefix := project + "\x00" + ns + "/"
	for k := range mr.ltokens {
		if strings.HasPrefix(k, prefix) {
			delete(mr.ltokens, k)
		}
	}
}

func hintKey(project, ns string, refused bool) string {
	if refused {
		return project + "\x00" + ns + "\x00refused"
	}
	return project + "\x00" + ns
}

func (mr *mirror) dropHintsLocked(project, ns string) {
	delete(mr.hinted, hintKey(project, ns, false))
	delete(mr.hinted, hintKey(project, ns, true))
}

// ---------- tokens ----------

// tokenSource is how the cache gets what a request to a registry carries after the
// registry's challenge (an Authorization value, and how long to use it): without a login (lg
// nil) or with one. One place, so a source of tokens the control plane mints can take its
// place.
type tokenSource interface {
	authorize(ctx context.Context, c *http.Client, challenge string, rq *mreq, lg *login) (auth string, ttl time.Duration)
}

// challengeTokens follows the registry's challenge: Bearer (a token from its realm) or, with a
// login, Basic (the login itself, to the registry only).
type challengeTokens struct{}

var challengeTokensDefault tokenSource = challengeTokens{}

func (challengeTokens) authorize(ctx context.Context, c *http.Client, challenge string, rq *mreq, lg *login) (string, time.Duration) {
	scheme, _, _ := strings.Cut(strings.TrimSpace(challenge), " ")
	switch strings.ToLower(scheme) {
	case "basic":
		if lg == nil {
			return "", 0
		}
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(lg.username+":"+lg.password)), defaultTokenTTL
	case "bearer":
	default:
		return "", 0
	}
	params := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(challenge, -1) {
		params[strings.ToLower(m[1])] = m[2]
	}
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Scheme != "https" || realm.Host == "" || realm.User != nil {
		return "", 0
	}
	if lg != nil && !lg.pin(realm) {
		return "", 0
	}
	q := realm.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	q.Set("scope", "repository:"+rq.name+":pull")
	realm.RawQuery = q.Encode()
	ctx = context.WithValue(ctx, ctxRedirect{}, redirectNone) // (the realm's answer is its own: never followed elsewhere)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", 0
	}
	if lg != nil {
		req.SetBasicAuth(lg.username, lg.password)
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0
	}
	var out struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil {
		return "", 0
	}
	if out.Token == "" {
		out.Token = out.AccessToken
	}
	if out.Token == "" {
		return "", 0
	}
	return "Bearer " + out.Token, tokenTTL(out.ExpiresIn)
}

// pin: the login may go to realm. Its first realm is the only one it ever goes to (until the
// login changes): a registry that names another one later is refused.
func (lg *login) pin(realm *url.URL) bool {
	at := "https://" + strings.ToLower(realm.Host)
	lg.mu.Lock()
	defer lg.mu.Unlock()
	if lg.realm == "" {
		lg.realm = at
		return true
	}
	if lg.realm != at {
		log.Printf("docker for agents: registry cache: %s named another token realm (%s, pinned %s): its login isn't sent there", lg.ns, at, lg.realm)
		return false
	}
	return true
}

// ---------- redirects ----------

type ctxRedirect struct{}

const (
	redirectAny   = iota // (no login on it)
	redirectLogin        // a request with a login: https only
	redirectNone         // never followed
)

var errRedirect = errors.New("registry: a redirect a login can't follow")

// checkRedirect is the cache's rule for a registry's redirects: an Authorization goes only to
// the host the request was for (a signed URL elsewhere carries its own); a request with a
// login never goes to http; a token realm's answer is never followed.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("registry: too many redirects")
	}
	rule, _ := req.Context().Value(ctxRedirect{}).(int)
	switch {
	case rule == redirectNone:
		return errRedirect
	case rule == redirectLogin && req.URL.Scheme != "https":
		return errRedirect
	}
	if !sameHost(req.URL, via[0].URL) {
		req.Header.Del("Authorization")
	}
	return nil
}

// sameHost: a and b are the same host and port (the scheme's own when none is said).
func sameHost(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "http" {
			return "80"
		}
		return "443"
	}
	return strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

// ---------- hints ----------

// hint tells a chat, once per project and registry, that a pull went past the cache because
// the registry wants a login the cache doesn't have (refused: the project's login was refused
// too), and once more after the project's login for that registry came, went or changed
// (SetRegistryLogins). Never in Docker without a VM: logins aren't used there.
func (mr *mirror) hint(rq *mreq, refused bool) {
	if mr.m.cfg.Note == nil || rq.noLogins {
		return
	}
	key := hintKey(rq.project, rq.ns, refused) // (once for each: "add a login", then "it was refused" for the one added)
	mr.mu.Lock()
	if mr.hinted[key] || len(mr.hinted) >= maxHints {
		mr.mu.Unlock()
		return
	}
	own := 0
	for k := range mr.hinted {
		if strings.HasPrefix(k, rq.project+"\x00") {
			own++
		}
	}
	if own >= maxProjectHints { // (a chat that names registry after registry doesn't use up the other projects' hints)
		mr.mu.Unlock()
		return
	}
	mr.hinted[key] = true
	mr.mu.Unlock()
	text := "The image cache can't fetch " + rq.ns + "/" + rq.name + ": " + rq.ns + " wants a login, so it's pulled from the registry itself. " +
		"Add a registry login for " + rq.ns + " in Project settings to cache this project's pulls from it."
	if refused {
		text = "The image cache can't fetch " + rq.ns + "/" + rq.name + ": the project's registry login for " + rq.ns +
			" was refused, so it's pulled from the registry itself. Check it in Project settings (its account needs pull access)."
	}
	mr.m.cfg.Note(rq.thread, text)
}

// denied: a registry's answer that wants a login (or a better one).
func denied(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}
