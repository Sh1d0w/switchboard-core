package core

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// fakeGitHubPAT answers /user and /user/repos for the tokens it knows.
func fakeGitHubPAT(t *testing.T, expiry map[string]string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		exp, known := expiry[tok]
		if !known {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}
		if exp != "" {
			w.Header().Set("github-authentication-token-expiration", exp)
		}
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"user-` + tok + `"}`))
		case "/user/repos":
			_, _ = w.Write([]byte(`[{"name":"app","full_name":"me/app","clone_url":"https://github.com/me/app.git","private":true}]`))
		default:
			w.WriteHeader(404)
		}
	}))
	old := githubAPI
	githubAPI = srv.URL
	t.Cleanup(func() { githubAPI = old; srv.Close() })
	return srv
}

func TestGitHubPATConnections(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()
	soon := time.Now().Add(3 * 24 * time.Hour).UTC().Format("2006-01-02 15:04:05 MST")
	fakeGitHubPAT(t, map[string]string{"work": "", "personal": soon})

	// A legacy App connection stored without a name keeps working and shows a default name.
	legacy := &store.Connection{Kind: "github", BaseURL: "https://github.com", Account: "old", Secret: json.RawMessage(`{"app_id":1,"slug":"s","pem":"x"}`)}
	if err := e.st.PutConnection(legacy); err != nil {
		t.Fatal(err)
	}

	work, err := e.ConnectGitHubToken(ctx, " Work ", "work")
	if err != nil || work.Name != "Work" || work.Account != "user-work" {
		t.Fatalf("connect work: %v %+v", err, work)
	}
	pers, err := e.ConnectGitHubToken(ctx, "Personal", "personal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ConnectGitHubToken(ctx, "work", "personal"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate name (case-insensitive) must be refused: %v", err)
	}
	if _, err := e.ConnectGitHubToken(ctx, "github", "work"); err == nil {
		t.Fatal("the legacy row's default name must count as taken")
	}
	if _, err := e.ConnectGitHubToken(ctx, "  ", "work"); err == nil {
		t.Fatal("a name is required")
	}
	if _, err := e.ConnectGitHubToken(ctx, "Bad", "nope"); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("bad token: %v", err)
	}

	// Each repo gets its own connection's token.
	for _, c := range []struct{ conn, want string }{{work.ID, "work"}, {pers.ID, "personal"}} {
		_, tok, err := e.hostToken(ctx, store.Repo{URL: "https://github.com/me/app", Conn: c.conn})
		if err != nil || tok != c.want {
			t.Fatalf("hostToken %s: %q %v", c.conn, tok, err)
		}
	}
	repos, err := e.Repos(ctx, pers.ID, "")
	if err != nil || len(repos) != 1 || repos[0].FullName != "me/app" {
		t.Fatalf("repos: %v %+v", err, repos)
	}

	// Rename: own name in another case is fine, another's name is not.
	if _, err := e.RenameConnection(work.ID, "WORK"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RenameConnection(work.ID, "personal"); err == nil {
		t.Fatal("rename onto another's name must be refused")
	}
	if _, err := e.RenameConnection("cn_missing", "x"); err == nil {
		t.Fatal("renaming a missing connection")
	}

	views, err := e.ConnectionViews(ctx)
	if err != nil || len(views) != 3 {
		t.Fatalf("views: %v %d", err, len(views))
	}
	byID := map[string]ConnectionView{}
	for _, v := range views {
		byID[v.ID] = v
	}
	if v := byID[legacy.ID]; v.Name != "GitHub" || v.Auth != "app" {
		t.Fatalf("legacy view: %+v", v)
	}
	if v := byID[work.ID]; v.Name != "WORK" || v.Auth != "pat" || !v.Ready || v.Expires != 0 || v.Expiry != "" {
		t.Fatalf("work view: %+v", v)
	}
	if v := byID[pers.ID]; v.Expires == 0 || v.Expiry != "soon" || !v.Ready {
		t.Fatalf("personal view: %+v", v)
	}
	b, _ := json.Marshal(views)
	if strings.Contains(string(b), `"token"`) || strings.Contains(string(b), `"pem"`) {
		t.Fatalf("a token leaked into the view: %s", b)
	}

	// An expired token: not ready, and hostToken explains.
	sec, _ := json.Marshal(githubSecret{Auth: "pat", Token: "personal", Expires: time.Now().Add(-time.Hour).Unix()})
	pers.Secret = sec
	if err := e.st.PutConnection(pers); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.hostToken(ctx, store.Repo{URL: "https://github.com/me/app", Conn: pers.ID}); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired: %v", err)
	}
	views, _ = e.ConnectionViews(ctx)
	for _, v := range views {
		if v.ID == pers.ID && (v.Ready || v.Expiry != "expired") {
			t.Fatalf("expired view: %+v", v)
		}
	}
}

func TestGitHubSetupNames(t *testing.T) {
	e := newTestEngine(t)
	n, err := e.GitHubSetupName("")
	if err != nil || n != "GitHub" {
		t.Fatalf("default: %q %v", n, err)
	}
	_ = e.st.PutConnection(&store.Connection{Kind: "github", Name: "GitHub", BaseURL: "https://github.com", Secret: json.RawMessage(`{}`)})
	if n, _ = e.GitHubSetupName(""); n != "GitHub 2" {
		t.Fatalf("second default: %q", n)
	}
	if _, err := e.GitHubSetupName("github"); err == nil {
		t.Fatal("taken name")
	}
	s := e.NewGitHubSetup("Work")
	if name, ok := e.TakeGitHubState(s); !ok || name != "Work" {
		t.Fatalf("state: %q %v", name, ok)
	}
	if _, ok := e.TakeGitHubState(s); ok {
		t.Fatal("state is single use")
	}
	perms := GitHubManifest("https://x")["default_permissions"].(map[string]string)
	want := map[string]string{"contents": "write", "pull_requests": "write", "issues": "write", "workflows": "write",
		"metadata": "read", "checks": "read", "statuses": "read"}
	if !maps.Equal(perms, want) {
		t.Fatalf("manifest permissions: %v, want %v", perms, want)
	}
}

func TestGitHubTokenExpiryHeader(t *testing.T) {
	if githubTokenExpiry("") != 0 {
		t.Fatal("absent")
	}
	want := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC).Unix()
	for _, h := range []string{"2026-12-31 00:00:00 UTC", "2026-12-31 00:00:00 +0000"} {
		if got := githubTokenExpiry(h); got != want {
			t.Fatalf("%q: %d", h, got)
		}
	}
}

func TestConnNamesS1(t *testing.T) {
	e := newTestEngine(t)
	long := strings.Repeat("a", 60)
	_ = e.st.PutConnection(&store.Connection{Kind: "github", Name: long, BaseURL: "https://github.com", Secret: json.RawMessage(`{}`)})
	done := make(chan string, 1)
	go func() { n, _ := e.freeConnName(long); done <- n }()
	select {
	case n := <-done:
		if len([]rune(n)) > 60 || !strings.HasSuffix(n, " 2") {
			t.Fatalf("got %q", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("freeConnName looped")
	}
	if _, err := e.freeConnName("bad\nname"); err == nil {
		t.Fatal("invalid base must fail, not loop")
	}
	// taken -> ErrConflict; invalid -> not
	if _, err := e.checkConnName(strings.ToUpper(long), ""); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("taken: %v", err)
	}
	if _, err := e.checkConnName("a\x07b", ""); err == nil || errors.Is(err, store.ErrConflict) {
		t.Fatalf("control: %v", err)
	}
	if n, err := e.checkConnName("  a   b ", ""); err != nil || n != "a b" {
		t.Fatalf("normalise: %q %v", n, err)
	}
}

func TestCompleteGitHubAppNumbering(t *testing.T) {
	e := newTestEngine(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":7,"slug":"sb","pem":"x","owner":{"login":"me"}}`))
	}))
	defer srv.Close()
	defer SetGitHubAPIForTest(srv.URL)()
	ctx := context.Background()
	_ = e.st.PutConnection(&store.Connection{Kind: "gitlab", Name: "Work", BaseURL: "https://gitlab.com", Secret: json.RawMessage(`{}`)})
	c, _, err := e.CompleteGitHubApp(ctx, "code", "work")
	if err != nil || c.Name != "work 2" {
		t.Fatalf("collision across kinds: %v %+v", err, c)
	}
	c, _, err = e.CompleteGitHubApp(ctx, "code", strings.Repeat("z", 60))
	if err != nil || c.Name != strings.Repeat("z", 60) {
		t.Fatalf("%v %+v", err, c)
	}
	c, _, err = e.CompleteGitHubApp(ctx, "code", strings.Repeat("z", 60))
	if err != nil || len([]rune(c.Name)) > 60 {
		t.Fatalf("long collision: %v %+v", err, c)
	}
}

func TestGitLabNamesAndDuplicates(t *testing.T) {
	e := newTestEngine(t)
	for i := 0; i < 2; i++ {
		_ = e.st.PutConnection(&store.Connection{Kind: "gitlab", Name: "GitLab", BaseURL: "https://gitlab.com", Secret: json.RawMessage(`{}`)})
	}
	_ = e.st.PutConnection(&store.Connection{Kind: "github", Name: "", BaseURL: "https://github.com", Secret: json.RawMessage(`{}`)})
	_ = e.st.PutConnection(&store.Connection{Kind: "github", Name: "github", BaseURL: "https://github.com", Secret: json.RawMessage(`{}`)})
	if err := e.NumberDuplicateConnNames(); err != nil {
		t.Fatal(err)
	}
	list, _ := e.st.Connections()
	seen := map[string]bool{}
	for _, c := range list {
		n := strings.ToLower(c.Name)
		if n == "" {
			n = "github"
		}
		if seen[n] {
			t.Fatalf("duplicate left: %q", n)
		}
		seen[n] = true
	}
	// rename-to-self with a case change
	if _, err := e.RenameConnection(list[0].ID, strings.ToUpper(list[0].Name)); err != nil {
		t.Fatal(err)
	}
}

func TestHostTokenFallbackAndProbe(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()
	fakeGitHubPAT(t, map[string]string{"good": time.Now().Add(30 * 24 * time.Hour).UTC().Format("2006-01-02 15:04:05 MST")})
	sec := func(tok string) json.RawMessage {
		b, _ := json.Marshal(githubSecret{Auth: "pat", Token: tok, Expires: time.Now().Add(30 * 24 * time.Hour).Unix()})
		return b
	}
	a := &store.Connection{Kind: "github", Name: "A", BaseURL: "https://github.com", Account: "user-good", Secret: sec("good")}
	_ = e.st.PutConnection(a)
	repo := store.Repo{URL: "https://github.com/me/app", Conn: "cn_gone"}
	if _, tok, err := e.hostToken(ctx, repo); err != nil || tok != "good" {
		t.Fatalf("single fallback (non-expired PAT): %q %v", tok, err)
	}
	b := &store.Connection{Kind: "github", Name: "B", BaseURL: "https://github.com", Account: "x", Secret: sec("revoked")}
	_ = e.st.PutConnection(b)
	if _, _, err := e.hostToken(ctx, repo); err == nil || !strings.Contains(err.Error(), "several") {
		t.Fatalf("ambiguous fallback: %v", err)
	}
	v := e.ConnectionView(ctx, *b)
	if v.Ready || !strings.Contains(v.Error, "revoked") {
		t.Fatalf("revoked view: %+v", v)
	}
	if v := e.ConnectionView(ctx, *a); !v.Ready {
		t.Fatalf("good view: %+v", v)
	}
	// replace token: other account refused, same account accepted
	if _, err := e.ReplaceToken(ctx, b.ID, "good"); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Fatalf("other account: %v", err)
	}
	b.Account = "user-good"
	_ = e.st.PutConnection(b)
	if _, err := e.ReplaceToken(ctx, b.ID, "good"); err != nil {
		t.Fatal(err)
	}
	if v := e.ConnectionView(ctx, *mustConn(t, e, b.ID)); !v.Ready {
		t.Fatalf("after replace: %+v", v)
	}
}

func mustConn(t *testing.T, e *Engine, id string) *store.Connection {
	c, err := e.st.Connection(id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A token check: only 401 is a rejection (a 403 rate limit or a slow GitHub isn't); the
// result is the token's own, so a replaced token isn't marked by its predecessor; a rename
// and a token change go together or not at all; a deleted connection stays deleted.
func TestTokenProbeAndUpdate(t *testing.T) {
	var limited atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); {
		case limited.Load():
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
		case tok == "old" || tok == "new":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		default:
			w.WriteHeader(401)
		}
	}))
	defer srv.Close()
	defer SetGitHubAPIForTest(srv.URL)()
	e := newTestEngine(t)
	ctx := context.Background()
	sec := func(tok string) json.RawMessage {
		b, _ := json.Marshal(githubSecret{Auth: "pat", Token: tok})
		return b
	}
	c := &store.Connection{Kind: "github", Name: "Work", BaseURL: "https://github.com", Account: "me", Secret: sec("revoked")}
	_ = e.st.PutConnection(c)
	other := &store.Connection{Kind: "github", Name: "Personal", BaseURL: "https://github.com", Account: "me", Secret: sec("old")}
	_ = e.st.PutConnection(other)

	if v := e.ConnectionView(ctx, *c); v.Ready || !strings.Contains(v.Error, "revoked") {
		t.Fatalf("a revoked token: %+v", v)
	}
	limited.Store(true)
	if v := e.ConnectionView(ctx, *other); !v.Ready {
		t.Errorf("a rate limit marked a good token rejected: %+v", v)
	}
	limited.Store(false)
	// the replaced token's own check: not the old token's cached rejection
	if _, err := e.UpdateConnection(ctx, c.ID, nil, ptr("new")); err != nil {
		t.Fatal(err)
	}
	got := mustConn(t, e, c.ID)
	var s githubSecret
	_ = json.Unmarshal(got.Secret, &s)
	if s.Token != "new" {
		t.Fatalf("the token wasn't stored: %q", s.Token)
	}
	conns.mu.Lock()
	conns.probes[probeKey(c.ID, "revoked")] = cachedProbe{errors.New("revoked (late)"), time.Now()} // a probe of the old token finishing late
	conns.mu.Unlock()
	if v := e.ConnectionView(ctx, *got); !v.Ready {
		t.Errorf("a late probe of the old token marked the new one: %+v", v)
	}
	// a name that's taken: neither the name nor the token changes
	if _, err := e.UpdateConnection(ctx, c.ID, ptr("Personal"), ptr("old")); err == nil {
		t.Fatal("a taken name was accepted")
	}
	_ = json.Unmarshal(mustConn(t, e, c.ID).Secret, &s)
	if s.Token != "new" || mustConn(t, e, c.ID).Name != "Work" {
		t.Errorf("a refused update changed something: %q %q", s.Token, mustConn(t, e, c.ID).Name)
	}
	// deleted meanwhile: it stays deleted
	_ = e.st.DeleteConnection(c.ID)
	if _, err := e.UpdateConnection(ctx, c.ID, ptr("Again"), nil); err == nil {
		t.Error("updating a deleted connection succeeded")
	}
	if _, err := e.st.Connection(c.ID); err == nil {
		t.Error("an update brought a deleted connection back")
	}
}

// Listings of one connection that come together share one walk of the host: a picker asking
// every account at once as it opens doesn't page through GitHub once per request.
func TestReposComeTogetherFetchOnce(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()
	var lists atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case "/user/repos":
			lists.Add(1)
			time.Sleep(200 * time.Millisecond) // (the others arrive while it's on the way)
			_, _ = w.Write([]byte(`[{"name":"app","full_name":"me/app","clone_url":"https://github.com/me/app.git"}]`))
		default:
			w.WriteHeader(404)
		}
	}))
	old := githubAPI
	githubAPI = srv.URL
	t.Cleanup(func() { githubAPI = old; srv.Close() })
	c, err := e.ConnectGitHubToken(ctx, "Mine", "tok")
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		go func() {
			repos, err := e.Repos(ctx, c.ID, "")
			if err == nil && (len(repos) != 1 || repos[0].FullName != "me/app") {
				err = errors.New("wrong list")
			}
			errs <- err
		}()
	}
	for i := 0; i < 5; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n := lists.Load(); n != 1 {
		t.Fatalf("the host was listed %d times for 5 requests that came together", n)
	}
}
