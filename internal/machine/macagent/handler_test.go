package macagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/machine"
	"github.com/Sh1d0w/switchboard-core/internal/machine/link"
	"github.com/Sh1d0w/switchboard-core/internal/machine/upstream"
)

var tokOld, tokNew = "sbm_" + strings.Repeat("a", 64), "sbm_" + strings.Repeat("b", 64)

// The helper's calls reach the control plane with the machine's token, a rotation happens here,
// and nothing the helper is answered holds a token, the old one or the new.
func TestHelperNeverSeesTheToken(t *testing.T) {
	good, removed := tokOld, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case removed:
			w.Header().Set(core.MachineRemovedHeader, "1")
			http.Error(w, "removed", http.StatusUnauthorized)
		case r.Header.Get("Authorization") != "Bearer "+good:
			http.Error(w, "unknown machine", http.StatusUnauthorized)
		case r.URL.Path == rotatePath:
			good = tokNew
			_ = json.NewEncoder(w).Encode(map[string]string{"token": tokNew})
		default:
			b, _ := io.ReadAll(r.Body)
			fmt.Fprintf(w, "%s %s %s", r.Method, r.URL, b)
		}
	}))
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "token")
	up, err := upstream.New(srv.URL, tokOld, file, false)
	if err != nil {
		t.Fatal(err)
	}
	a := &Agent{Up: up, host: machine.HostInfo{Hostname: "mac", OS: "darwin", Provider: "docker-desktop"}}
	a.ctx, a.cancel = context.WithCancelCause(t.Context())
	h, err := a.handler()
	if err != nil {
		t.Fatal(err)
	}
	var all bytes.Buffer // every answer, with its headers
	ask := func(method, path, body string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer something-of-the-helper's")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		_ = w.Result().Header.Write(&all)
		all.Write(w.Body.Bytes())
		return w.Code, strings.TrimSpace(w.Body.String())
	}
	if code, got := ask("POST", "/machine/v1/poll?x=1", "state"); code != 200 || got != "POST /machine/v1/poll?x=1 state" {
		t.Errorf("a call to the control plane: %d %q", code, got)
	}
	if code, got := ask("GET", link.PathHello, ""); code != 200 || !strings.Contains(got, `"os":"darwin"`) || !strings.Contains(got, srv.URL) {
		t.Errorf("hello: %d %s", code, got)
	}
	for _, p := range []string{rotatePath, "/machine/v1/../v1/token/rotate", "/machine/v1/token//rotate", "/machine/v1/token/rotate/", "/machine/v1/token/%72otate"} {
		if code, got := ask("POST", p, `{"rotation_id":"x"}`); code == 200 || good != tokOld {
			t.Fatalf("the helper rotated the token itself with %s: %d %s", p, code, got)
		}
	}
	if code, got := ask("POST", link.PathRotate, `{"boot":"b1"}`); code != 200 || got != "" {
		t.Errorf("rotation: %d %q", code, got)
	}
	if b, _ := os.ReadFile(file); strings.TrimSpace(string(b)) != tokNew {
		t.Errorf("the new token isn't kept: %q", b)
	}
	if code, _ := ask("GET", "/machine/v1/poll", ""); code != 200 {
		t.Errorf("after the rotation: %d", code)
	}
	good = "another"
	if code, got := ask("GET", "/machine/v1/poll", ""); code != http.StatusUnauthorized {
		t.Errorf("a refusal: %d %s", code, got)
	}
	if code, _ := ask("GET", "/api/v1/projects", ""); code != http.StatusNotFound {
		t.Errorf("another route of the control plane: %d", code)
	}
	for _, good = range []string{tokNew, "another"} { // (a refused token isn't a removal)
		if code, _ := ask("POST", link.PathRemoved, ""); code != http.StatusConflict || a.ctx.Err() != nil {
			t.Errorf("removed, says only the helper: %d, %v", code, context.Cause(a.ctx))
		}
	}
	removed = true
	if code, _ := ask("POST", link.PathRemoved, ""); code != http.StatusAccepted || !errors.Is(context.Cause(a.ctx), machine.ErrRemoved) {
		t.Errorf("removed: %d, %v", code, context.Cause(a.ctx))
	}
	if s := all.String(); strings.Contains(s, tokNew) || strings.Contains(s, tokOld) {
		t.Errorf("a token reached the helper:\n%s", s)
	}
}
