package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// swbctl project registry-login: the password from all of stdin (a key file's lines kept,
// the last newline not) or typed without echo, never from the command line; list and remove.
func TestProjectRegistryLogin(t *testing.T) {
	type sent struct {
		method, path string
		body         map[string]any
	}
	var mu sync.Mutex
	var reqs []sent
	fakeServer(t, "1-2", `{}`, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		reqs = append(reqs, sent{r.Method, r.URL.Path, m})
		mu.Unlock()
		switch r.Method {
		case "GET":
			fmt.Fprint(w, `[{"host":"gcr.io","username":"_json_key"}]`)
		case "PUT":
			fmt.Fprint(w, `{"host":"gcr.io","username":"_json_key"}`)
		default:
			fmt.Fprint(w, `{"ok":true}`)
		}
	})
	last := func() sent {
		mu.Lock()
		defer mu.Unlock()
		if len(reqs) == 0 {
			return sent{}
		}
		return reqs[len(reqs)-1]
	}
	var out bytes.Buffer
	old := cmdOut
	cmdOut = &out
	t.Cleanup(func() { cmdOut = old })

	key := "{\n  \"type\": \"service_account\"\n}\n"
	fakeSecrets(t, key, false, "")
	if err := projectCmd([]string{"registry-login", "p1", "GCR.io", "--username", "_json_key", "--password-stdin"}); err != nil {
		t.Fatal(err)
	}
	if s := last(); s.method != "PUT" || s.path != "/api/v1/projects/p1/registry-logins/GCR.io" || s.body["username"] != "_json_key" ||
		s.body["password"] != strings.TrimSuffix(key, "\n") {
		t.Fatalf("sent %+v", s)
	}
	if !strings.Contains(out.String(), "registry login set for gcr.io") {
		t.Fatalf("said %q", out.String())
	}
	fakeSecrets(t, "", true, "typed-token")
	if err := projectCmd([]string{"registry-login", "p1", "ghcr.io", "--username", "bot"}); err != nil {
		t.Fatal(err)
	}
	if s := last(); s.body["password"] != "typed-token" || s.body["username"] != "bot" {
		t.Fatalf("typed: %+v", s)
	}
	out.Reset()
	if err := projectCmd([]string{"registry-login", "p1"}); err != nil {
		t.Fatal(err)
	}
	if s := last(); s.method != "GET" || s.path != "/api/v1/projects/p1/registry-logins" || !strings.Contains(out.String(), "gcr.io  _json_key") {
		t.Fatalf("list: %+v %q", s, out.String())
	}
	if err := projectCmd([]string{"registry-login", "p1", "rm", "gcr.io"}); err != nil {
		t.Fatal(err)
	}
	if s := last(); s.method != "DELETE" || s.path != "/api/v1/projects/p1/registry-logins/gcr.io" {
		t.Fatalf("rm: %+v", s)
	}
	fakeSecrets(t, "", false, "")
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(reqs)
	}
	n := count()
	for _, args := range [][]string{
		{"registry-login", "p1", "gcr.io", "--password-stdin"}, // (no username)
		{"registry-login", "p1", "gcr.io", "--username", "u"},  // (no password: not a terminal)
		{"registry-login", "p1", "rm"},
		{"registry-login", "p1", "gcr.io", "extra"},
		{"registry-login"},
	} {
		var ue *usageError
		if err := projectCmd(args); !errors.As(err, &ue) {
			t.Errorf("%v: %v, want a usage error", args, err)
		}
	}
	if count() != n {
		t.Fatalf("a usage error reached the server: %+v", last())
	}
}
