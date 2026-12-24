package core

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// A repository's GitHub App installation is asked once in repoInstTTL, not before every fetch;
// repositories fetched together share one new token; an installation that can't make a token
// any more (the app moved to another installation) is asked again. Forgetting one connection
// forgets its installations and tokens; a token made while it was forgotten isn't kept; a
// caller that gives up while another makes the token stops waiting.
func TestGitHubInstallationIsRemembered(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	var lookups, mints atomic.Int32
	var mu sync.Mutex
	inst, gone := int64(7), int64(0) // the installation serving the repositories; one that no longer exists
	mintTakes := 50 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/installation"):
			lookups.Add(1)
			fmt.Fprintf(w, `{"id":%d}`, inst)
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/access_tokens"):
			mints.Add(1)
			d := mintTakes
			mu.Unlock()
			time.Sleep(d) // (a token request takes a moment: others wait for it)
			mu.Lock()
			var id int64
			fmt.Sscanf(r.URL.Path, "/app/installations/%d/access_tokens", &id)
			if id == gone {
				http.Error(w, `{"message":"Not Found"}`, 404)
				return
			}
			fmt.Fprintf(w, `{"token":"tok-%d","expires_at":%q}`, id, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(SetGitHubAPIForTest(srv.URL))
	t.Cleanup(func() { e.ForgetConnection("") })
	e.ForgetConnection("")
	sec, _ := json.Marshal(githubSecret{AppID: 99, Slug: "sb-app", PEM: pemKey})
	c := &store.Connection{Kind: "github", Name: "App", BaseURL: "https://github.com", Secret: sec}
	if err := e.st.PutConnection(c); err != nil {
		t.Fatal(err)
	}
	repo := func(n string) store.Repo { return store.Repo{Name: n, URL: "https://github.com/me/" + n, Conn: c.ID} }
	token := func(n string) string {
		t.Helper()
		_, tok, err := e.hostToken(ctx, repo(n))
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	// three repositories at once: each asked once, one token for all of them
	var wg sync.WaitGroup
	for _, n := range []string{"app", "api", "web"} {
		wg.Add(1)
		go func() { defer wg.Done(); token(n) }()
	}
	wg.Wait()
	if lookups.Load() != 3 || mints.Load() != 1 {
		t.Fatalf("lookups %d (want 3), token requests %d (want 1)", lookups.Load(), mints.Load())
	}
	// the next fetches: nothing asked
	for range 5 {
		if tok := token("app"); tok != "tok-7" {
			t.Fatalf("token %q", tok)
		}
	}
	if lookups.Load() != 3 || mints.Load() != 1 {
		t.Fatalf("again: lookups %d, token requests %d (want 3, 1)", lookups.Load(), mints.Load())
	}

	// the app moved to installation 8 and its token ran out: installation 7 refuses, 8 is asked for
	mu.Lock()
	inst, gone = 8, 7
	mu.Unlock()
	conns.mu.Lock()
	conns.tokens = map[string]cachedToken{}
	conns.mu.Unlock()
	if tok := token("app"); tok != "tok-8" {
		t.Fatalf("after the move: %q", tok)
	}
	if lookups.Load() != 4 {
		t.Fatalf("lookups after the move: %d, want 4", lookups.Load())
	}

	// GitHub says installations changed: everything is asked again
	e.ForgetConnection("")
	token("app")
	if lookups.Load() != 5 {
		t.Fatalf("lookups after a change on GitHub: %d, want 5", lookups.Load())
	}

	// a push or merge refused for want of the Workflows permission says where to grant it, and
	// the next one asks for a new token: the cached one may lack a permission accepted since
	n := mints.Load()
	refusal := e.workflowPushRefused(repo("app"), "sb/t1", "refusing to allow a GitHub App to create or update workflow `.github/workflows/a b.yml` without `workflows` permission").Error()
	for _, want := range []string{"(.github/workflows/a b.yml)", "/settings/apps/sb-app/permissions"} {
		if !strings.Contains(refusal, want) {
			t.Fatalf("workflows refusal: %q missing from %s", want, refusal)
		}
	}
	if token("app"); mints.Load() != n+1 || lookups.Load() != 5 {
		t.Fatalf("after the refusal: %d token requests (want %d), %d lookups (want 5: only the token is forgotten)", mints.Load(), n+1, lookups.Load())
	}

	// this one connection forgotten (its secret replaced): its installation and token too
	m := mints.Load()
	e.ForgetConnection(c.ID)
	token("app")
	if lookups.Load() != 6 || mints.Load() != m+1 {
		t.Fatalf("after forgetting the connection: lookups %d (want 6), token requests %d (want %d)", lookups.Load(), mints.Load(), m+1)
	}

	// forgotten while a token is being made: that token isn't kept; and a caller that gives up
	// while waiting for it returns at once
	mu.Lock()
	mintTakes = 400 * time.Millisecond
	mu.Unlock()
	e.ForgetConnection(c.ID)
	done := make(chan string)
	go func() { done <- token("app") }()
	waitUntil(t, "the second token being made", func() bool { return mints.Load() == m+2 })
	waitCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	began := time.Now()
	_, err = e.installationToken(waitCtx, c.ID, githubSecret{AppID: 99, PEM: pemKey}, 8)
	cancel()
	if err == nil || time.Since(began) > 250*time.Millisecond {
		t.Errorf("a caller that gave up: %v after %v", err, time.Since(began))
	}
	e.ForgetConnection(c.ID)
	if tok := <-done; tok != "tok-8" {
		t.Fatalf("token made while forgotten: %q", tok)
	}
	conns.mu.Lock()
	kept := len(conns.tokens)
	conns.mu.Unlock()
	if kept != 0 {
		t.Errorf("a token made while the connection was forgotten was kept (%d)", kept)
	}
}
