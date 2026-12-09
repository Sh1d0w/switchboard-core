package core

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// fakeGitHubUsers answers GET /users/<login> from users (login -> the JSON to answer; a
// missing one is a 404, "500" an outage; one in private only to the installation token
// "tok-7", a 404 to anyone else), and counts the requests per login and those with
// credentials; it also converts the manifest code "code" into the app sb-new, and "priv" into
// priv-app with the key pemKey, whose installation 7 serves every repository.
type fakeGitHubUsers struct {
	mu      sync.Mutex
	users   map[string]string
	private map[string]bool
	hits    map[string]int
	authed  map[string][]string // login -> the Authorization of each request
	pemKey  string
	auth    atomic.Int32 // requests to /users/ that carried credentials
}

func newFakeGitHubUsers(t *testing.T, users map[string]string) *fakeGitHubUsers {
	f := &fakeGitHubUsers{users: users, private: map[string]bool{}, hits: map[string]int{}, authed: map[string][]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/app-manifests/code/conversions":
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"id":21,"slug":"sb-new","name":"sb new","pem":"x","owner":{"login":"octo","type":"User"}}`))
			return
		case r.Method == "POST" && r.URL.Path == "/app-manifests/priv/conversions":
			f.mu.Lock()
			key, _ := json.Marshal(f.pemKey)
			f.mu.Unlock()
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"id":22,"slug":"priv-app","name":"priv app","pem":` + string(key) + `,"owner":{"login":"octo","type":"User"}}`))
			return
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/") && strings.HasSuffix(r.URL.Path, "/installation"):
			_, _ = w.Write([]byte(`{"id":7}`))
			return
		case r.Method == "POST" && r.URL.Path == "/app/installations/7/access_tokens":
			w.WriteHeader(201)
			_, _ = w.Write([]byte(`{"token":"tok-7","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
			return
		}
		login, ok := strings.CutPrefix(r.URL.Path, "/users/")
		if r.Method != "GET" || !ok {
			w.WriteHeader(404)
			return
		}
		authz := r.Header.Get("Authorization")
		if authz != "" {
			f.auth.Add(1)
		}
		f.mu.Lock()
		f.hits[login]++
		f.authed[login] = append(f.authed[login], authz)
		body, known := f.users[login]
		if f.private[login] && authz != "Bearer tok-7" {
			known = false
		}
		f.mu.Unlock()
		switch {
		case !known:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		case body == "500":
			w.WriteHeader(500)
		default:
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(SetGitHubAPIForTest(srv.URL))
	return f
}

func (f *fakeGitHubUsers) count(login string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[login]
}

// requests is the Authorization header of each request for login ("": none).
func (f *fakeGitHubUsers) requests(login string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.authed[login]...)
}

func (f *fakeGitHubUsers) set(login, body string) {
	f.mu.Lock()
	f.users[login] = body
	f.mu.Unlock()
}

func storedBotID(t *testing.T, e *Engine, id string) int64 {
	t.Helper()
	c, err := e.st.Connection(id)
	if err != nil {
		t.Fatal(err)
	}
	var sec githubSecret
	if err := json.Unmarshal(c.Secret, &sec); err != nil {
		t.Fatal(err)
	}
	return sec.BotID
}

// Agents' commits in a repository reached through a GitHub App are the app's bot's; a token's
// repositories, GitLab's and one without a connection keep the chat's own identity (empty).
// The bot's id is looked up once (an app connected before it was kept: on first need) and kept
// with the app's credentials; a failed lookup falls back and isn't repeated for botRetry, or
// until the connection is forgotten.
func TestCommitIdentityPerConnection(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()
	gh := newFakeGitHubUsers(t, map[string]string{
		"sb-app[bot]":   `{"login":"sb-app[bot]","id":4242,"type":"Bot"}`,
		"down-app[bot]": "500",
		"odd-app[bot]":  `{"login":"odd-app[bot]","id":7,"type":"User"}`,
	})
	put := func(c *store.Connection) *store.Connection {
		t.Helper()
		if err := e.st.PutConnection(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	app := put(&store.Connection{Kind: "github", Name: "App", BaseURL: "https://github.com", Account: "octo", Secret: json.RawMessage(`{"auth":"app","app_id":1,"slug":"sb-app","pem":"x"}`)})
	legacy := put(&store.Connection{Kind: "github", Name: "Old", BaseURL: "https://github.com", Account: "octo", Secret: json.RawMessage(`{"app_id":2,"slug":"sb-app","pem":"x","bot_id":99}`)})
	pat := put(&store.Connection{Kind: "github", Name: "Token", BaseURL: "https://github.com", Account: "me", Secret: json.RawMessage(`{"auth":"pat","token":"t"}`)})
	gl := put(&store.Connection{Kind: "gitlab", Name: "GitLab", BaseURL: "https://gitlab.com", Account: "me", Secret: json.RawMessage(`{"token":"t"}`)})
	down := put(&store.Connection{Kind: "github", Name: "Down", BaseURL: "https://github.com", Account: "octo", Secret: json.RawMessage(`{"auth":"app","app_id":3,"slug":"down-app","pem":"x"}`)})
	odd := put(&store.Connection{Kind: "github", Name: "Odd", BaseURL: "https://github.com", Account: "octo", Secret: json.RawMessage(`{"auth":"app","app_id":4,"slug":"odd-app","pem":"x"}`)})

	const botName, botEmail = "sb-app[bot]", "4242+sb-app[bot]@users.noreply.github.com"
	for _, c := range []struct {
		what        string
		repo        store.Repo
		name, email string
	}{
		{"app", store.Repo{Name: "a", URL: "https://github.com/octo/a.git", Conn: app.ID}, botName, botEmail},
		{"app, again (kept)", store.Repo{Name: "a", URL: "https://github.com/octo/a.git", Conn: app.ID}, botName, botEmail},
		{"app with the id kept before", store.Repo{Name: "b", URL: "https://github.com/octo/b.git", Conn: legacy.ID}, "sb-app[bot]", "99+sb-app[bot]@users.noreply.github.com"},
		{"token", store.Repo{Name: "c", URL: "https://github.com/me/c.git", Conn: pat.ID}, "", ""},
		{"gitlab", store.Repo{Name: "d", URL: "https://gitlab.com/me/d.git", Conn: gl.ID}, "", ""},
		{"no connection", store.Repo{Name: "e", URL: "https://github.com/octo/e.git"}, "", ""},
		{"local", store.Repo{Name: "f"}, "", ""},
		{"app on another host", store.Repo{Name: "g", URL: "https://gitlab.com/octo/g.git", Conn: app.ID}, "", ""},
		{"lookup fails", store.Repo{Name: "h", URL: "https://github.com/octo/h.git", Conn: down.ID}, "", ""},
		{"not a bot", store.Repo{Name: "i", URL: "https://github.com/octo/i.git", Conn: odd.ID}, "", ""},
	} {
		name, email := e.commitIdentity(ctx, c.repo)
		if name != c.name || email != c.email {
			t.Errorf("%s: %q <%s>, want %q <%s>", c.what, name, email, c.name, c.email)
		}
	}
	if n := gh.count("sb-app[bot]"); n != 1 {
		t.Errorf("the bot looked up %d times, want once", n)
	}
	if id := storedBotID(t, e, app.ID); id != 4242 {
		t.Errorf("kept bot id %d", id)
	}
	if gh.auth.Load() != 0 {
		t.Error("the lookup sent credentials")
	}

	// a failed lookup: not again for a while, again once the connection is forgotten
	if _, email := e.commitIdentity(ctx, store.Repo{Name: "h", URL: "https://github.com/octo/h.git", Conn: down.ID}); email != "" || gh.count("down-app[bot]") != 1 {
		t.Errorf("a failed lookup repeated at once: %d", gh.count("down-app[bot]"))
	}
	gh.set("down-app[bot]", `{"login":"down-app[bot]","id":55,"type":"Bot"}`)
	e.ForgetConnection(down.ID)
	if _, email := e.commitIdentity(ctx, store.Repo{Name: "h", URL: "https://github.com/octo/h.git", Conn: down.ID}); email != "55+down-app[bot]@users.noreply.github.com" {
		t.Errorf("after the connection was forgotten: %q", email)
	}
	if id := storedBotID(t, e, down.ID); id != 55 {
		t.Errorf("kept bot id %d", id)
	}

	// kept only for the app that was looked up: a connection given another app meanwhile isn't changed
	if err := e.keepBotID(odd.ID, githubSecret{AppID: 999, Slug: "odd-app"}, 1); err != nil || storedBotID(t, e, odd.ID) != 0 {
		t.Errorf("kept for another app: %v", err)
	}
	if err := e.keepBotID(pat.ID, githubSecret{Slug: "sb-app"}, 1); err != nil || storedBotID(t, e, pat.ID) != 0 {
		t.Errorf("kept for a token: %v", err)
	}
	// the rest of the credentials stay as they were
	c, _ := e.st.Connection(app.ID)
	var sec githubSecret
	_ = json.Unmarshal(c.Secret, &sec)
	if sec.Auth != "app" || sec.AppID != 1 || sec.Slug != "sb-app" || sec.PEM != "x" || c.Name != "App" || c.Account != "octo" {
		t.Errorf("credentials changed: %+v %+v", sec, c)
	}
}

// A new app's bot is looked up when it's connected, and the chat's spec carries its identity
// for the app's repositories only (SB_REPOS: git_name, git_email).
func TestBotIdentityAtConnectAndInChatSpec(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()
	gh := newFakeGitHubUsers(t, map[string]string{"sb-new[bot]": `{"login":"sb-new[bot]","id":31,"type":"Bot"}`})
	conn, _, err := e.CompleteGitHubApp(ctx, "code", "New")
	if err != nil {
		t.Fatal(err)
	}
	if id := storedBotID(t, e, conn.ID); id != 31 {
		t.Fatalf("bot id at connect: %d", id)
	}
	c := chatOn(t, e, KindCompatible, "http://127.0.0.1:1/v1", "")
	th := &store.Thread{ProjectID: c.ProjectID, Kind: "chat", ModelID: c.ModelID}
	if err := e.st.CreateThread(th); err != nil {
		t.Fatal(err)
	}
	p, err := e.st.Project(th.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	p.Repos = []store.Repo{{Name: "app", URL: "https://github.com/octo/app.git", Conn: conn.ID}, {Name: "local"}}
	spec, err := e.chatSpec(ctx, th, p)
	if err != nil {
		t.Fatal(err)
	}
	repos := specRepos(t, spec)
	if len(repos) != 2 || repos[0].GitName != "sb-new[bot]" || repos[0].GitEmail != "31+sb-new[bot]@users.noreply.github.com" || repos[1].GitName != "" || repos[1].GitEmail != "" {
		t.Errorf("SB_REPOS: %+v", repos)
	}
	if gh.count("sb-new[bot]") != 1 {
		t.Errorf("looked up %d times", gh.count("sb-new[bot]"))
	}
}

// With an installation token, the bot account is asked with the app's own credentials (a
// private app's bot may show to nobody else); without one (at connect, before the app is
// installed) without credentials. A bot GitHub hides from an unauthenticated request (404)
// is found once the app is installed.
func TestBotLookupUsesTheAppsToken(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()
	t.Cleanup(func() { e.ForgetConnection("") })
	e.ForgetConnection("")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	gh := newFakeGitHubUsers(t, map[string]string{
		"priv-app[bot]": `{"login":"priv-app[bot]","id":61,"type":"Bot"}`,
		"pub-app[bot]":  `{"login":"pub-app[bot]","id":62,"type":"Bot"}`,
	})
	gh.mu.Lock()
	gh.private["priv-app[bot]"] = true
	gh.pemKey = pemKey
	gh.mu.Unlock()

	// connected, not installed yet: asked without credentials, hidden (404), nothing kept
	conn, _, err := e.CompleteGitHubApp(ctx, "priv", "Private")
	if err != nil {
		t.Fatal(err)
	}
	if id := storedBotID(t, e, conn.ID); id != 0 {
		t.Fatalf("bot id kept from a hidden account: %d", id)
	}
	if a := gh.requests("priv-app[bot]"); len(a) != 1 || a[0] != "" {
		t.Fatalf("at connect: %q, want one request without credentials", a)
	}
	// a chat starts on one of its repositories: asked with the installation's token, found
	name, email := e.commitIdentity(ctx, store.Repo{Name: "a", URL: "https://github.com/octo/a.git", Conn: conn.ID})
	if name != "priv-app[bot]" || email != "61+priv-app[bot]@users.noreply.github.com" {
		t.Errorf("after the install: %q <%s>", name, email)
	}
	if a := gh.requests("priv-app[bot]"); len(a) != 2 || a[1] != "Bearer tok-7" {
		t.Errorf("requests %q, want the second with the installation token", a)
	}
	if id := storedBotID(t, e, conn.ID); id != 61 {
		t.Errorf("kept bot id %d", id)
	}

	// a public bot too is asked with the token when there is one
	sec, _ := json.Marshal(githubSecret{Auth: "app", AppID: 23, Slug: "pub-app", PEM: pemKey})
	pub := &store.Connection{Kind: "github", Name: "Public", BaseURL: "https://github.com", Account: "octo", Secret: sec}
	if err := e.st.PutConnection(pub); err != nil {
		t.Fatal(err)
	}
	if _, email := e.commitIdentity(ctx, store.Repo{Name: "b", URL: "https://github.com/octo/b.git", Conn: pub.ID}); email != "62+pub-app[bot]@users.noreply.github.com" {
		t.Errorf("public bot: %q", email)
	}
	if a := gh.requests("pub-app[bot]"); len(a) != 1 || a[0] != "Bearer tok-7" {
		t.Errorf("public bot asked with %q, want the installation token", a)
	}
}
