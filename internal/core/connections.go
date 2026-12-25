package core

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// Git host connections. GitHub uses a private GitHub App created from the user's account
// via the manifest flow (one click), installed on the repositories the user picks; clones
// use short-lived installation tokens. GitLab uses a personal access token (gitlab.com or
// self-hosted). Credentials stay on the control plane and reach git only through
// GIT_CONFIG_* environment variables of a single command, never containers or argv.

// githubSecret holds either GitHub App credentials (Auth "app", or empty in secrets stored
// before personal access tokens were supported) or a personal access token (Auth "pat").
type githubSecret struct {
	Auth    string `json:"auth,omitempty"` // app (default) | pat
	AppID   int64  `json:"app_id,omitempty"`
	Slug    string `json:"slug,omitempty"`
	PEM     string `json:"pem,omitempty"`
	Owner   string `json:"owner,omitempty"`   // app: who owns it ("Organization" or "User"; empty before it was kept: a user)
	BotID   int64  `json:"bot_id,omitempty"`  // app: its bot account's user id (ghbot.go; 0 until it was looked up)
	Token   string `json:"token,omitempty"`   // pat
	Expires int64  `json:"expires,omitempty"` // pat: unix seconds, 0 = never (or unknown)
}

func (s githubSecret) isPAT() bool { return s.Auth == "pat" }

type gitlabSecret struct {
	Token string `json:"token"`
}

// RepoInfo is a repository offered by a connection's picker.
type RepoInfo struct {
	Name        string `json:"name"`      // suggested local name
	FullName    string `json:"full_name"` // owner/repo or group/project
	URL         string `json:"url"`       // HTTPS clone URL
	Private     bool   `json:"private"`
	Description string `json:"description,omitempty"`
}

var githubAPI = "https://api.github.com"

type connState struct {
	mu      sync.Mutex
	pending map[string]pendingSetup // GitHub setup states (single use)
	tokens  map[string]cachedToken
	repos   map[string]cachedRepos // connection id -> full repository list (picker)
	insts   map[string]cachedInsts // connection id -> GitHub installations
	probes  map[string]cachedProbe // connection id -> last token check (personal access tokens)
	// connection id + app id + "owner/repo" (lower case) -> the installation serving it, for
	// repoInstTTL (a token that can't be made from it drops it: the app was moved or removed)
	repoInsts map[string]cachedRepoInst
	botMiss   map[string]time.Time // connection id -> when its app's bot account couldn't be looked up (ghbot.go)
	gen       int                  // counts ForgetConnection: a lookup or token begun before one isn't remembered
}

type cachedRepoInst struct {
	id      int64
	fetched time.Time
}

// repoInstTTL is how long a repository's installation is trusted without asking GitHub. A
// change made outside Switchboard's own setup pages (the app reinstalled by someone else, the
// repository moved to another installation or out of its selection) shows up after it at
// most: the changes made through those pages forget it at once.
const repoInstTTL = 10 * time.Minute

type cachedProbe struct {
	err     error
	fetched time.Time
}

type pendingSetup struct {
	at   time.Time
	name string // the name the user gave the new connection
}

type cachedRepos struct {
	list    []RepoInfo
	fetched time.Time
}

type cachedInsts struct {
	ids     []int64
	fetched time.Time
}

type cachedToken struct {
	token   string
	expires time.Time
}

var conns = &connState{pending: map[string]pendingSetup{}, tokens: map[string]cachedToken{}, repos: map[string]cachedRepos{}, insts: map[string]cachedInsts{}, probes: map[string]cachedProbe{}, repoInsts: map[string]cachedRepoInst{}, botMiss: map[string]time.Time{}}

// ForgetConnection drops cached tokens and lists (after a disconnect or a change on GitHub).
func (e *Engine) ForgetConnection(id string) {
	conns.mu.Lock()
	defer conns.mu.Unlock()
	delete(conns.repos, id)
	delete(conns.insts, id)
	conns.gen++
	if id == "" { // GitHub told us installations changed: forget all GitHub state
		conns.repos = map[string]cachedRepos{}
		conns.insts = map[string]cachedInsts{}
		conns.probes = map[string]cachedProbe{}
		conns.tokens = map[string]cachedToken{}
		conns.repoInsts = map[string]cachedRepoInst{}
		conns.botMiss = map[string]time.Time{}
		return
	}
	for k := range conns.repoInsts { // (by connection, app and repository)
		if strings.HasPrefix(k, id+":") {
			delete(conns.repoInsts, k)
		}
	}
	for k := range conns.probes { // (by connection and token)
		if strings.HasPrefix(k, id+":") {
			delete(conns.probes, k)
		}
	}
	dropTokensLocked(id)
	delete(conns.botMiss, id)
}

// forgetTokens drops a connection's cached installation tokens only: its next call to GitHub
// asks for a new one.
func forgetTokens(id string) {
	conns.mu.Lock()
	defer conns.mu.Unlock()
	conns.gen++
	dropTokensLocked(id)
}

func dropTokensLocked(id string) {
	for k := range conns.tokens { // (by connection, app and installation)
		if strings.HasPrefix(k, id+":") {
			delete(conns.tokens, k)
		}
	}
}

// gitHostClient refuses cross-host redirects, so tokens in custom headers (GitLab's
// PRIVATE-TOKEN) are never forwarded to another host.
var gitHostClient = &http.Client{
	Timeout: 60 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && req.URL.Host != via[0].URL.Host {
			return errors.New("refusing a redirect to another host")
		}
		return nil
	},
}

func randomState() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// NewGitHubSetup returns a one-time state for the browser-based GitHub App setup; name is
// the new connection's name, carried through to CompleteGitHubApp.
func (e *Engine) NewGitHubSetup(name string) string {
	conns.mu.Lock()
	defer conns.mu.Unlock()
	for s, p := range conns.pending {
		if time.Since(p.at) > 20*time.Minute {
			delete(conns.pending, s)
		}
	}
	s := randomState()
	conns.pending[s] = pendingSetup{at: time.Now(), name: name}
	return s
}

// TakeGitHubState validates and consumes a setup state, returning the name it carries.
func (e *Engine) TakeGitHubState(s string) (string, bool) {
	conns.mu.Lock()
	defer conns.mu.Unlock()
	p, ok := conns.pending[s]
	delete(conns.pending, s)
	return p.name, ok && time.Since(p.at) < 20*time.Minute
}

// connNames serialises name checks with the writes that depend on them.
var connNames sync.Mutex

// DefaultConnName is the name shown for a connection stored without one.
func DefaultConnName(kind string) string {
	if kind == "gitlab" {
		return "GitLab"
	}
	return "GitHub"
}

// nameTakenError is returned when another connection already has the name. It matches
// store.ErrConflict (HTTP 409), so clients can tell "taken" from "invalid" (400).
type nameTakenError struct{ shown string }

func (e *nameTakenError) Error() string {
	return fmt.Sprintf("a connection named %q already exists", e.shown)
}
func (e *nameTakenError) Is(target error) bool { return target == store.ErrConflict }

const maxConnName = 60

// checkConnName validates a connection name: required, short, no control characters, and
// unique (ignoring case) among the other connections' shown names. except is the connection
// being renamed. Inner runs of whitespace collapse to one space.
func (e *Engine) checkConnName(name, except string) (string, error) {
	for _, r := range name {
		switch {
		case r == '\t' || r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029':
			return "", errors.New("the connection name must be on one line")
		case unicode.IsControl(r) || (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069'): // incl. bidi overrides
			return "", errors.New("the connection name contains control characters")
		}
	}
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return "", errors.New("give the connection a name")
	}
	if len([]rune(name)) > maxConnName {
		return "", fmt.Errorf("the connection name is too long (at most %d characters)", maxConnName)
	}
	list, err := e.st.Connections()
	if err != nil {
		return "", err
	}
	for _, c := range list {
		shown := c.Name
		if shown == "" {
			shown = DefaultConnName(c.Kind)
		}
		if c.ID != except && strings.EqualFold(shown, name) {
			return "", &nameTakenError{shown}
		}
	}
	return name, nil
}

// freeConnName returns base, or base followed by the first free number ("GitHub 2"),
// shortening base so the result stays within the length limit. Callers hold connNames.
// It stops on any error other than "taken" (an invalid base, a store failure).
func (e *Engine) freeConnName(base string) (string, error) {
	for i := 1; i <= 1000; i++ {
		n := base
		if i > 1 {
			suffix := fmt.Sprintf(" %d", i)
			r := []rune(strings.Join(strings.Fields(base), " "))
			if keep := maxConnName - len(suffix); len(r) > keep {
				r = r[:keep]
			}
			n = strings.TrimSpace(string(r)) + suffix
		}
		got, err := e.checkConnName(n, "")
		if err == nil {
			return got, nil
		}
		var taken *nameTakenError
		if !errors.As(err, &taken) {
			return "", err
		}
	}
	return "", errors.New("no free connection name: choose another one")
}

// checkConnNameLocked is checkConnName under connNames (for checks before a network call).
func (e *Engine) checkConnNameLocked(name, except string) (string, error) {
	connNames.Lock()
	defer connNames.Unlock()
	return e.checkConnName(name, except)
}

// GitHubSetupName checks the name for a new GitHub App connection; an empty one (older
// clients send none) becomes a free default.
func (e *Engine) GitHubSetupName(name string) (string, error) {
	connNames.Lock()
	defer connNames.Unlock()
	if strings.TrimSpace(name) == "" {
		return e.freeConnName("GitHub")
	}
	return e.checkConnName(name, "")
}

// RenameConnection changes a connection's name.
func (e *Engine) RenameConnection(id, name string) (*store.Connection, error) {
	return e.UpdateConnection(context.Background(), id, &name, nil)
}

// UpdateConnection renames a connection and/or replaces its token, all or nothing: the new
// token is checked with its host first (outside the lock: a network call), then the name and
// both changes are applied at once, to the connection as it is then. A connection deleted
// meanwhile stays deleted.
func (e *Engine) UpdateConnection(ctx context.Context, id string, name, token *string) (*store.Connection, error) {
	c, err := e.st.Connection(id)
	if err != nil {
		return nil, err
	}
	var sec []byte
	if token != nil {
		if sec, err = e.tokenSecret(ctx, c, *token); err != nil {
			return nil, err
		}
	}
	connNames.Lock() // (serialises names; the row is rewritten whole)
	defer connNames.Unlock()
	if c, err = e.st.Connection(id); err != nil {
		return nil, err
	}
	if name != nil {
		if c.Name, err = e.checkConnName(*name, id); err != nil {
			return nil, err
		}
	}
	if sec != nil {
		c.Secret = sec
	}
	if err := e.st.UpdateConnection(c); err != nil {
		return nil, err
	}
	if sec != nil {
		e.ForgetConnection(id)
	}
	return c, nil
}

// GitHubManifest is posted by the user's browser to github.com to create the app.
func GitHubManifest(base string) map[string]any {
	host, _ := os.Hostname()
	if len(host) > 12 { // GitHub App names are limited to 34 characters
		host = host[:12]
	}
	return map[string]any{
		"name":         fmt.Sprintf("Switchboard %s %s", host, randomState()[:4]),
		"url":          "https://github.com",
		"redirect_url": base + "/connect/github/callback",
		"setup_url":    base + "/connect/github/installed",
		"public":       false,
		// No webhooks: Switchboard needs no events from GitHub, and serves no webhook route.
		// The block stays to switch them off (GitHub defaults to active, and its docs don't say
		// what leaving the block out does); its url is required, but never called.
		"hook_attributes": map[string]any{
			"url": base, "active": false,
		},
		// Contents: clone and push agent branches. Pull requests: open and merge them. Issues:
		// the issue tools. Workflows: push branches that change .github/workflows (GitHub refuses
		// them on Contents alone). Checks and statuses: read CI results. Nothing else: dispatching
		// or re-running workflows would need Actions, and no tool does that.
		"default_permissions": map[string]string{"contents": "write", "pull_requests": "write", "issues": "write", "workflows": "write", "metadata": "read", "checks": "read", "statuses": "read"},
		"setup_on_update":     true,
	}
}

func httpJSON(ctx context.Context, method, u string, headers map[string]string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := gitHostClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		// Only the API's own error messages, never raw bodies (no reading arbitrary pages).
		var e struct {
			Message any    `json:"message"` // GitLab sometimes sends a list
			Error   string `json:"error"`
			Errors  []struct {
				Message string `json:"message"`
			} `json:"errors"` // GitHub puts the detail here
		}
		_ = json.Unmarshal(b, &e)
		parts := []string{}
		switch m := e.Message.(type) {
		case string:
			parts = append(parts, m)
		case []any:
			for _, x := range m {
				parts = append(parts, fmt.Sprint(x))
			}
		}
		for _, x := range e.Errors {
			parts = append(parts, x.Message)
		}
		if e.Error != "" {
			parts = append(parts, e.Error)
		}
		host := u
		if pu, err := url.Parse(u); err == nil {
			host = pu.Host
		}
		return &httpError{Status: resp.StatusCode, Msg: fmt.Sprintf("%s answered HTTP %d: %s", host, resp.StatusCode, strings.Join(parts, "; "))}
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

type httpError struct {
	Status int
	Msg    string
}

func (e *httpError) Error() string { return e.Msg }

// statusOf returns the HTTP status of an API error (0 if it isn't one).
func statusOf(err error) int {
	var he *httpError
	if errors.As(err, &he) {
		return he.Status
	}
	return 0
}

// CompleteGitHubApp exchanges the manifest code for the new app's credentials.
// name is the one the user chose at the start (taken meanwhile, it gets a number).
func (e *Engine) CompleteGitHubApp(ctx context.Context, code, name string) (*store.Connection, string, error) {
	var r struct {
		ID    int64  `json:"id"`
		Slug  string `json:"slug"`
		Name  string `json:"name"`
		PEM   string `json:"pem"`
		Owner struct {
			Login string `json:"login"`
			Type  string `json:"type"` // User | Organization
		} `json:"owner"`
	}
	if err := httpJSON(ctx, "POST", githubAPI+"/app-manifests/"+url.PathEscape(code)+"/conversions", nil, nil, &r); err != nil {
		return nil, "", err
	}
	// its bot account, for agents' commits (ghbot.go): not installed yet, so asked without
	// credentials; looked up again on first need, with an installation's token, if GitHub
	// doesn't answer now
	bot, _ := githubBotID(ctx, r.Slug, "")
	sec, _ := json.Marshal(githubSecret{Auth: "app", AppID: r.ID, Slug: r.Slug, PEM: r.PEM, Owner: r.Owner.Type, BotID: bot})
	connNames.Lock()
	defer connNames.Unlock()
	if name = strings.TrimSpace(name); name == "" {
		name = "GitHub"
	}
	if checked, err := e.checkConnName(name, ""); err == nil {
		name = checked
	} else if name, err = e.freeConnName(name); err != nil { // the app exists on GitHub now: never lose it over a name
		if name, err = e.freeConnName("GitHub"); err != nil {
			return nil, "", err
		}
	}
	c := &store.Connection{Kind: "github", Name: name, BaseURL: "https://github.com", Account: r.Owner.Login, Secret: sec}
	if err := e.st.PutConnection(c); err != nil {
		return nil, "", err
	}
	return c, r.Slug, nil
}

func githubAppJWT(sec githubSecret) (string, error) {
	block, _ := pem.Decode([]byte(sec.PEM))
	if block == nil {
		return "", errors.New("GitHub App key is not PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		k8, err2 := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err2 != nil {
			return "", err
		}
		var ok bool
		if key, ok = k8.(*rsa.PrivateKey); !ok {
			return "", errors.New("GitHub App key is not RSA")
		}
	}
	enc := base64.RawURLEncoding
	now := time.Now().Unix()
	header := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]int64{"iat": now - 60, "exp": now + 540, "iss": sec.AppID})
	signing := header + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + enc.EncodeToString(sig), nil
}

func ghHeaders(token, kind string) map[string]string {
	return map[string]string{"Authorization": kind + " " + token, "X-GitHub-Api-Version": "2022-11-28", "Accept": "application/vnd.github+json"}
}

// installations lists the app's current installations (cached briefly). Nothing is stored:
// uninstalling or suspending on GitHub simply removes it from this list.
func (e *Engine) installations(ctx context.Context, connID string, sec githubSecret) ([]int64, error) {
	conns.mu.Lock()
	if c, ok := conns.insts[connID]; ok && time.Since(c.fetched) < 30*time.Second {
		conns.mu.Unlock()
		return c.ids, nil
	}
	conns.mu.Unlock()
	jwt, err := githubAppJWT(sec)
	if err != nil {
		return nil, err
	}
	var list []struct {
		ID          int64  `json:"id"`
		SuspendedAt string `json:"suspended_at"`
	}
	if err := httpJSON(ctx, "GET", githubAPI+"/app/installations?per_page=100", ghHeaders(jwt, "Bearer"), nil, &list); err != nil {
		return nil, err
	}
	var ids []int64
	for _, i := range list {
		if i.SuspendedAt == "" {
			ids = append(ids, i.ID)
		}
	}
	conns.mu.Lock()
	conns.insts[connID] = cachedInsts{ids, time.Now()}
	conns.mu.Unlock()
	return ids, nil
}

// installationToken is a token of the GitHub App installation id, for the connection connID
// (cached by connection, app and installation, so forgetting a connection forgets its tokens).
func (e *Engine) installationToken(ctx context.Context, connID string, sec githubSecret, id int64) (string, error) {
	key := fmt.Sprintf("%s:%d:%d", connID, sec.AppID, id)
	// one request for a new token at a time: repositories fetched together share it (a
	// caller that gives up while waiting stops waiting)
	v, _ := tokenMints.LoadOrStore(key, make(chan struct{}, 1))
	turn := v.(chan struct{})
	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return "", context.Cause(ctx)
	}
	defer func() { <-turn }()
	conns.mu.Lock()
	if t, ok := conns.tokens[key]; ok && time.Until(t.expires) > 5*time.Minute {
		conns.mu.Unlock()
		return t.token, nil
	}
	gen := conns.gen
	conns.mu.Unlock()
	jwt, err := githubAppJWT(sec)
	if err != nil {
		return "", err
	}
	var r struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := httpJSON(ctx, "POST", fmt.Sprintf("%s/app/installations/%d/access_tokens", githubAPI, id), ghHeaders(jwt, "Bearer"), nil, &r); err != nil {
		return "", err
	}
	conns.mu.Lock()
	if conns.gen == gen { // (not when it was forgotten meanwhile: the app may have changed)
		conns.tokens[key] = cachedToken{r.Token, r.ExpiresAt}
	}
	conns.mu.Unlock()
	tokenMinted(r.Token, r.ExpiresAt) // (the server's masks take it in: servermask.go)
	return r.Token, nil
}

// tokensMinted counts the installation tokens made: with Store.CredentialsVersion, the version
// of the credentials the server's masks were made from.
var tokensMinted atomic.Uint64

// minted: every installation token made and when it expires. The masks cover a token for as
// long as GitHub takes it, whether or not it is still cached (one made while its connection
// was forgotten never is, and a renewed one replaces the last while that still works).
var minted = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

// tokenMinted records an installation token for the masks.
func tokenMinted(token string, expires time.Time) {
	if token == "" {
		return
	}
	if expires.IsZero() { // (GitHub's tokens last an hour)
		expires = time.Now().Add(time.Hour)
	}
	minted.Lock()
	minted.m[token] = expires
	minted.Unlock()
	tokensMinted.Add(1)
}

// installationTokens are the installation tokens that may still work: the cached ones and
// every one made that hasn't expired.
func installationTokens() []string {
	conns.mu.Lock()
	out := make([]string, 0, len(conns.tokens))
	for _, t := range conns.tokens {
		out = append(out, t.token)
	}
	conns.mu.Unlock()
	minted.Lock()
	defer minted.Unlock()
	now := time.Now()
	for tok, exp := range minted.m {
		if now.After(exp.Add(time.Minute)) {
			delete(minted.m, tok)
			continue
		}
		out = append(out, tok)
	}
	return out
}

// connectionSecretValues are what a connection's secret holds as secrets (for masking): a
// GitHub App's private key, a personal access token, a GitLab token; the whole value when it
// can't be read.
func connectionSecretValues(secret []byte) []string {
	var v struct {
		PEM   string `json:"pem"`
		Token string `json:"token"`
	}
	if json.Unmarshal(secret, &v) != nil {
		return []string{string(secret)}
	}
	return []string{v.PEM, v.Token}
}

// tokenMints: installation key -> a one-slot channel, held while a token is made
var tokenMints sync.Map

// githubTokenExpiry parses GitHub's github-authentication-token-expiration header
// ("2026-12-31 00:00:00 UTC"); 0 when absent (a token without expiry) or unreadable.
func githubTokenExpiry(h string) int64 {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0
	}
	for _, layout := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700", time.RFC3339} {
		if t, err := time.Parse(layout, h); err == nil {
			return t.Unix()
		}
	}
	log.Printf("github: unreadable token expiry header %q; treating the token as not expiring", h)
	return 0
}

var errNoRepoScope = errors.New("the classic token lacks the repo scope (or use a fine-grained token)")

// githubUser checks a personal access token: its login and expiry. A classic token without
// the repo scope is refused (fine-grained tokens send no scopes header).
func githubUser(ctx context.Context, token string) (string, int64, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", githubAPI+"/user", nil)
	if err != nil {
		return "", 0, err
	}
	for k, v := range ghHeaders(token, "Bearer") {
		req.Header.Set(k, v)
	}
	resp, err := gitHostClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", 0, &httpError{Status: resp.StatusCode, Msg: fmt.Sprintf("GitHub answered HTTP %d", resp.StatusCode)}
	}
	var u struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(b, &u); err != nil || u.Login == "" {
		return "", 0, errors.New("GitHub sent no account for the token")
	}
	if sc, classic := resp.Header["X-Oauth-Scopes"]; classic {
		ok := false
		for _, x := range strings.Split(strings.Join(sc, ","), ",") {
			if strings.TrimSpace(x) == "repo" {
				ok = true
			}
		}
		if !ok {
			return "", 0, errNoRepoScope
		}
	}
	return u.Login, githubTokenExpiry(resp.Header.Get("github-authentication-token-expiration")), nil
}

// ConnectGitHubToken validates a personal access token (fine-grained recommended: Contents,
// Pull requests and Issues read/write, Commit statuses read, and Workflows read/write to
// change workflow files; classic: the repo scope, and workflow for those) and
// stores it as a GitHub connection named name. Fine-grained tokens can't read check runs
// (there is no such permission for them), so CI shows "unknown" unless commit statuses fail.
func (e *Engine) ConnectGitHubToken(ctx context.Context, name, token string) (*store.Connection, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("paste a GitHub personal access token")
	}
	if _, err := e.checkConnNameLocked(name, ""); err != nil {
		return nil, err
	}
	login, exp, err := githubUser(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("GitHub rejected the token: %w", err)
	}
	if exp != 0 && exp <= time.Now().Unix() {
		return nil, errors.New("the token has expired")
	}
	sec, _ := json.Marshal(githubSecret{Auth: "pat", Token: token, Expires: exp})
	connNames.Lock()
	defer connNames.Unlock()
	if name, err = e.checkConnName(name, ""); err != nil { // checked again: the network call let others in
		return nil, err
	}
	c := &store.Connection{Kind: "github", Name: name, BaseURL: "https://github.com", Account: login, Secret: sec}
	return c, e.st.PutConnection(c)
}

// ConnectGitLab validates a token and stores the connection named name (empty: a free
// default, "GitLab" or "GitLab 2").
func (e *Engine) ConnectGitLab(ctx context.Context, name, baseURL, token string) (*store.Connection, error) {
	token = strings.TrimSpace(token)
	if strings.TrimSpace(name) != "" {
		if _, err := e.checkConnNameLocked(name, ""); err != nil {
			return nil, err
		}
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = "https://gitlab.com"
	}
	if pu, err := url.Parse(baseURL); err != nil || pu.Scheme != "https" || pu.Host == "" {
		return nil, errors.New("the GitLab address must start with https://")
	}
	var u struct {
		Username string `json:"username"`
	}
	if err := httpJSON(ctx, "GET", baseURL+"/api/v4/user", map[string]string{"PRIVATE-TOKEN": token}, nil, &u); err != nil {
		return nil, fmt.Errorf("GitLab rejected the token: %w", err)
	}
	sec, _ := json.Marshal(gitlabSecret{Token: token})
	connNames.Lock()
	defer connNames.Unlock()
	var err error
	if strings.TrimSpace(name) == "" {
		name, err = e.freeConnName("GitLab")
	} else {
		name, err = e.checkConnName(name, "")
	}
	if err != nil {
		return nil, err
	}
	c := &store.Connection{Kind: "gitlab", Name: name, BaseURL: baseURL, Account: u.Username, Secret: sec}
	return c, e.st.PutConnection(c)
}

// ReplaceToken swaps the token of a personal-access-token connection (GitHub token or
// GitLab) for a new one of the same account, e.g. after it expired or was revoked.
func (e *Engine) ReplaceToken(ctx context.Context, id, token string) (*store.Connection, error) {
	return e.UpdateConnection(ctx, id, nil, &token)
}

// tokenSecret checks a new token for connection c with its host (it must be the same
// account's) and gives the secret to store.
func (e *Engine) tokenSecret(ctx context.Context, c *store.Connection, token string) ([]byte, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("paste the new token")
	}
	var login string
	var sec []byte
	var err error
	switch c.Kind {
	case "github":
		var old githubSecret
		_ = json.Unmarshal(c.Secret, &old)
		if !old.isPAT() {
			return nil, errors.New("this GitHub connection uses a GitHub App, not a token")
		}
		var exp int64
		if login, exp, err = githubUser(ctx, token); err != nil {
			return nil, fmt.Errorf("GitHub rejected the token: %w", err)
		}
		if exp != 0 && exp <= time.Now().Unix() {
			return nil, errors.New("the token has expired")
		}
		sec, _ = json.Marshal(githubSecret{Auth: "pat", Token: token, Expires: exp})
	case "gitlab":
		var u struct {
			Username string `json:"username"`
		}
		if err := httpJSON(ctx, "GET", c.BaseURL+"/api/v4/user", map[string]string{"PRIVATE-TOKEN": token}, nil, &u); err != nil {
			return nil, fmt.Errorf("GitLab rejected the token: %w", err)
		}
		login = u.Username
		sec, _ = json.Marshal(gitlabSecret{Token: token})
	default:
		return nil, fmt.Errorf("unknown connection kind %q", c.Kind)
	}
	if !strings.EqualFold(login, c.Account) {
		return nil, fmt.Errorf("the token belongs to %s, but this connection is %s's: add it as a new connection instead", login, c.Account)
	}
	return sec, nil
}

// NumberDuplicateConnNames gives connections whose shown names collide (rows stored before
// names were unique, e.g. several "GitLab") a number, once at startup.
func (e *Engine) NumberDuplicateConnNames() error {
	connNames.Lock()
	defer connNames.Unlock()
	list, err := e.st.Connections()
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for i := range list {
		c := &list[i]
		shown := c.Name
		if shown == "" {
			shown = DefaultConnName(c.Kind)
		}
		if !seen[strings.ToLower(shown)] {
			seen[strings.ToLower(shown)] = true
			continue
		}
		for n := 2; ; n++ {
			cand := fmt.Sprintf("%s %d", shown, n)
			if r := []rune(shown); len(r) > maxConnName-len(fmt.Sprint(n))-1 {
				cand = string(r[:maxConnName-len(fmt.Sprint(n))-1]) + fmt.Sprintf(" %d", n)
			}
			if !seen[strings.ToLower(cand)] && !nameUsed(list, cand) {
				c.Name = cand
				seen[strings.ToLower(cand)] = true
				break
			}
		}
		if err := e.st.PutConnection(c); err != nil {
			return err
		}
	}
	return nil
}

func nameUsed(list []store.Connection, name string) bool {
	for _, c := range list {
		shown := c.Name
		if shown == "" {
			shown = DefaultConnName(c.Kind)
		}
		if strings.EqualFold(shown, name) {
			return true
		}
	}
	return false
}

// Repos lists the repositories a connection can reach, filtered by q. The full list is
// fetched once and cached for a minute, so typing in the picker doesn't refetch it.
func (e *Engine) Repos(ctx context.Context, connID, q string) ([]RepoInfo, error) {
	c, err := e.st.Connection(connID)
	if err != nil {
		return nil, err
	}
	cache := func() ([]RepoInfo, bool) {
		conns.mu.Lock()
		defer conns.mu.Unlock()
		cached, ok := conns.repos[connID]
		return cached.list, ok && time.Since(cached.fetched) <= time.Minute
	}
	all, fresh := cache()
	if !fresh {
		// One listing at a time per connection: requests that come together (a picker
		// counting every account as it opens) wait for the first and take its answer,
		// rather than each paging through the host (and its rate limit).
		l := e.lock("repos:" + connID)
		l.Lock()
		if all, fresh = cache(); !fresh {
			if all, err = e.fetchRepos(ctx, c); err != nil {
				l.Unlock()
				return nil, err
			}
			conns.mu.Lock()
			conns.repos[connID] = cachedRepos{all, time.Now()}
			conns.mu.Unlock()
		}
		l.Unlock()
	}
	q = strings.ToLower(strings.TrimSpace(q))
	out := make([]RepoInfo, 0, len(all))
	for _, r := range all {
		if q == "" || strings.Contains(strings.ToLower(r.FullName+" "+r.Description), q) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (e *Engine) fetchRepos(ctx context.Context, c *store.Connection) ([]RepoInfo, error) {
	var out []RepoInfo
	switch c.Kind {
	case "github":
		var sec githubSecret
		if err := json.Unmarshal(c.Secret, &sec); err != nil {
			return nil, err
		}
		if sec.isPAT() {
			// A fine-grained token lists only the repositories it was granted.
			for page := 1; page <= 30; page++ {
				var r []struct {
					Name        string `json:"name"`
					FullName    string `json:"full_name"`
					CloneURL    string `json:"clone_url"`
					Private     bool   `json:"private"`
					Description string `json:"description"`
				}
				if err := httpJSON(ctx, "GET", fmt.Sprintf("%s/user/repos?affiliation=owner,collaborator,organization_member&sort=full_name&per_page=100&page=%d", githubAPI, page), ghHeaders(sec.Token, "Bearer"), nil, &r); err != nil {
					return nil, err
				}
				for _, x := range r {
					out = append(out, RepoInfo{Name: x.Name, FullName: x.FullName, URL: x.CloneURL, Private: x.Private, Description: x.Description})
				}
				if len(r) < 100 {
					break
				}
			}
			break
		}
		ids, err := e.installations(ctx, c.ID, sec)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return nil, errors.New("the GitHub App is not installed on any repositories yet")
		}
		for _, inst := range ids {
			tok, err := e.installationToken(ctx, c.ID, sec, inst)
			if err != nil {
				return nil, err
			}
			for page := 1; page <= 30; page++ {
				var r struct {
					Repositories []struct {
						Name        string `json:"name"`
						FullName    string `json:"full_name"`
						CloneURL    string `json:"clone_url"`
						Private     bool   `json:"private"`
						Description string `json:"description"`
					} `json:"repositories"`
				}
				if err := httpJSON(ctx, "GET", fmt.Sprintf("%s/installation/repositories?per_page=100&page=%d", githubAPI, page), ghHeaders(tok, "token"), nil, &r); err != nil {
					return nil, err
				}
				for _, x := range r.Repositories {
					out = append(out, RepoInfo{Name: x.Name, FullName: x.FullName, URL: x.CloneURL, Private: x.Private, Description: x.Description})
				}
				if len(r.Repositories) < 100 {
					break
				}
			}
		}
	case "gitlab":
		var sec gitlabSecret
		if err := json.Unmarshal(c.Secret, &sec); err != nil {
			return nil, err
		}
		for page := 1; page <= 10; page++ {
			v := url.Values{"membership": {"true"}, "simple": {"true"}, "per_page": {"100"}, "order_by": {"last_activity_at"}, "page": {fmt.Sprint(page)}}
			var r []struct {
				Path        string `json:"path"`
				FullPath    string `json:"path_with_namespace"`
				HTTPURL     string `json:"http_url_to_repo"`
				Visibility  string `json:"visibility"`
				Description string `json:"description"`
			}
			if err := httpJSON(ctx, "GET", c.BaseURL+"/api/v4/projects?"+v.Encode(), map[string]string{"PRIVATE-TOKEN": sec.Token}, nil, &r); err != nil {
				return nil, err
			}
			for _, x := range r {
				out = append(out, RepoInfo{Name: x.Path, FullName: x.FullPath, URL: x.HTTPURL, Private: x.Visibility != "public", Description: x.Description})
			}
			if len(r) < 100 {
				break
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].FullName < out[j].FullName })
	return out, nil
}

// gitCredentials returns environment for one git command that authenticates to the repo's
// host through its connection (an extra HTTP header scoped to that host). Repositories
// without a connection get no credentials at all: git reaching them never uses the server
// user's SSH keys, agent or credential helpers (remoteGitEnv).
func (e *Engine) gitCredentials(ctx context.Context, r store.Repo) ([]string, error) {
	if r.Conn == "" {
		return nil, nil
	}
	c, token, err := e.hostToken(ctx, r)
	if err != nil {
		return nil, err
	}
	user := "oauth2"
	if c.Kind == "github" {
		user = "x-access-token"
	}
	u, _ := url.Parse(r.URL)
	basic := base64.StdEncoding.EncodeToString([]byte(user + ":" + token))
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.https://" + u.Host + "/.extraheader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + basic,
	}, nil
}

// connectionServes reports whether credentials of c may be sent to host. Tokens only ever
// go to the host they belong to.
func connectionServes(c *store.Connection, host string) bool {
	switch c.Kind {
	case "github":
		return host == "github.com"
	case "gitlab":
		bu, err := url.Parse(c.BaseURL)
		return err == nil && bu.Host == host
	}
	return false
}

// connectionForHost is the fallback for a repository whose connection is gone: the only
// connection serving host. With several (say two GitHub accounts) it can't guess.
func (e *Engine) connectionForHost(host string) (*store.Connection, error) {
	list, err := e.st.Connections()
	if err != nil {
		return nil, err
	}
	var found []*store.Connection
	names := []string{}
	for i := range list {
		if connectionServes(&list[i], host) {
			found = append(found, &list[i])
			n := list[i].Name
			if n == "" {
				n = DefaultConnName(list[i].Kind)
			}
			names = append(names, fmt.Sprintf("%q", n))
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("no Git connection for %s; connect it in Settings → Git", host)
	case 1:
		return found[0], nil
	}
	return nil, fmt.Errorf("the repository's Git connection no longer exists and several connections serve %s (%s): choose one in the project's settings", host, strings.Join(names, ", "))
}

// ValidateRepoConns checks, when a project is saved, that each repository's connection
// exists and serves the repository's host.
func (e *Engine) ValidateRepoConns(repos []store.Repo) error {
	for _, r := range repos {
		if r.Conn == "" {
			continue
		}
		c, err := e.st.Connection(r.Conn)
		if err != nil {
			return fmt.Errorf("repository %s: its Git connection no longer exists", r.Name)
		}
		u, err := url.Parse(r.URL)
		if err != nil || u.Scheme != "https" || !connectionServes(c, u.Host) {
			return fmt.Errorf("repository %s: %s is not served by the %s connection", r.Name, r.URL, c.Kind)
		}
	}
	return nil
}

func githubOwnerRepo(raw string) (string, string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host != "github.com" {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/"), "/")
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// ConnectionView is what clients see (no secrets).
type ConnectionView struct {
	store.Connection
	Ready    bool   `json:"ready"`
	Detail   string `json:"detail"`            // GitHub App: choose repositories; token: its settings page
	Settings string `json:"settings"`          // GitHub App: the app's page (to update permissions or delete it)
	Auth     string `json:"auth,omitempty"`    // GitHub: app | pat
	Expires  int64  `json:"expires,omitempty"` // GitHub token: unix seconds it expires (0: never)
	Expiry   string `json:"expiry,omitempty"`  // GitHub token: "soon" (within 7 days) | "expired"
	Error    string `json:"error,omitempty"`   // why it isn't ready
}

// tokenExpiry classifies an expiry time for warnings.
func tokenExpiry(exp int64, now time.Time) string {
	switch {
	case exp == 0:
		return ""
	case exp <= now.Unix():
		return "expired"
	case exp <= now.Add(7*24*time.Hour).Unix():
		return "soon"
	}
	return ""
}

func (e *Engine) ConnectionViews(ctx context.Context) ([]ConnectionView, error) {
	list, err := e.st.Connections()
	if err != nil {
		return nil, err
	}
	out := make([]ConnectionView, len(list))
	var wg sync.WaitGroup
	for i := range list { // (each may ask GitHub: at once, not one after another)
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out[i] = e.ConnectionView(ctx, list[i])
		}(i)
	}
	wg.Wait()
	return out, nil
}

// ConnectionView is what clients see of one connection, with whether it works.
func (e *Engine) ConnectionView(ctx context.Context, c store.Connection) ConnectionView {
	v := ConnectionView{Connection: c, Ready: true}
	if v.Name == "" {
		v.Name = DefaultConnName(c.Kind)
	}
	if c.Kind != "github" {
		return v
	}
	var sec githubSecret
	_ = json.Unmarshal(c.Secret, &sec)
	if sec.isPAT() {
		v.Auth, v.Expires, v.Expiry = "pat", sec.Expires, tokenExpiry(sec.Expires, time.Now())
		v.Detail = "https://github.com/settings/personal-access-tokens"
		if v.Expiry == "expired" {
			v.Ready, v.Error = false, "the personal access token has expired: replace it with a new one"
		} else if err := e.probeToken(ctx, c.ID, sec.Token); err != nil {
			v.Ready, v.Error = false, err.Error()
		}
		return v
	}
	v.Auth = "app"
	ids, err := e.installations(ctx, c.ID, sec)
	if err != nil {
		v.Error = err.Error()
	} else if len(ids) == 0 {
		v.Error = "the GitHub App is not installed on any repositories yet"
	}
	v.Ready = err == nil && len(ids) > 0
	v.Detail = "https://github.com/apps/" + sec.Slug + "/installations/new"
	v.Settings = githubAppSettings(c.Account, sec) + "/advanced"
	return v
}

// githubAppSettings is the GitHub App's settings page on github.com (its General tab, where the
// name, the URLs and the logo are changed). Switchboard creates apps under the user's own
// account (connectRoutes posts the manifest to github.com/settings/apps/new), but keeps the
// owner's type GitHub answers: an organization's app has its page under the organization. (An
// app moved to an organization later still has the type it was created with.)
func githubAppSettings(account string, sec githubSecret) string {
	if sec.Owner == "Organization" && account != "" {
		return "https://github.com/organizations/" + url.PathEscape(account) + "/settings/apps/" + url.PathEscape(sec.Slug)
	}
	return "https://github.com/settings/apps/" + url.PathEscape(sec.Slug)
}

// GitHubAppPage is a GitHub App connection as the setup pages show it.
type GitHubAppPage struct {
	ID       string // the connection's
	Name     string // the connection's
	Settings string // the app's settings page on github.com (githubAppSettings)
}

// GitHubApps lists the GitHub App connections (not tokens), oldest first; only is a
// connection id to keep to (empty: all).
func (e *Engine) GitHubApps(only string) ([]GitHubAppPage, error) {
	list, err := e.st.Connections()
	if err != nil {
		return nil, err
	}
	var apps []GitHubAppPage
	for _, c := range list {
		if c.Kind != "github" || (only != "" && c.ID != only) {
			continue
		}
		var sec githubSecret
		if json.Unmarshal(c.Secret, &sec) != nil || sec.isPAT() || sec.Slug == "" {
			continue
		}
		name := c.Name
		if name == "" {
			name = DefaultConnName(c.Kind)
		}
		apps = append(apps, GitHubAppPage{ID: c.ID, Name: name, Settings: githubAppSettings(c.Account, sec)})
	}
	return apps, nil
}

// probeToken checks (cached for a minute) that GitHub still accepts a personal access
// token, so a revoked one shows as not ready. Only a rejection (401, or a classic token that
// lost the repo scope) counts: a rate limit (403, 429), a server or network failure leaves the
// connection as it was, remembered for half a minute so a slow GitHub doesn't stall every
// listing. The cache is by connection and token, so a probe of a replaced token that finishes
// late can't mark the new one.
func (e *Engine) probeToken(ctx context.Context, connID, token string) error {
	key := probeKey(connID, token)
	conns.mu.Lock()
	if p, ok := conns.probes[key]; ok && time.Since(p.fetched) < time.Minute {
		conns.mu.Unlock()
		return p.err
	}
	conns.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	var res error
	fetched := time.Now()
	if _, _, err := githubUser(ctx, token); err != nil {
		switch st := statusOf(err); {
		case st == 401:
			res = errors.New("GitHub rejects the personal access token (revoked or invalid): replace it with a new one")
		case errors.Is(err, errNoRepoScope):
			res = err
		default: // couldn't tell
			fetched = fetched.Add(-30 * time.Second)
		}
	}
	conns.mu.Lock()
	conns.probes[key] = cachedProbe{res, fetched}
	conns.mu.Unlock()
	return res
}

// probeTimeout bounds one token check while connections are listed.
var probeTimeout = 5 * time.Second

func probeKey(connID, token string) string {
	sum := sha256.Sum256([]byte(token))
	return connID + ":" + hex.EncodeToString(sum[:8])
}

// SetGitHubAPIForTest points GitHub API calls at u (tests in other packages); it returns
// a function restoring the old address.
func SetGitHubAPIForTest(u string) func() {
	old := githubAPI
	githubAPI = u
	return func() { githubAPI = old }
}
