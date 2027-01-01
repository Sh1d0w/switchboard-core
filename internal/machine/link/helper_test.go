package link

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/machine"
)

// far is a Mac's side of a link.
func far(hello Hello) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(PathHello, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(hello) })
	mux.HandleFunc(PathReload, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(Reloaded{true}) })
	mux.HandleFunc(PathRotate, func(w http.ResponseWriter, r *http.Request) {
		var in Rotate
		_ = json.NewDecoder(r.Body).Decode(&in)
		http.Error(w, "no rotation for "+in.Boot, http.StatusInternalServerError)
	})
	mux.HandleFunc("/machine/v1/", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.URL.String()) })
	return mux
}

// A helper takes its control plane and computer from its first link, keeps to them over the next
// ones, and says so when another build or control plane is at the other end.
func TestHelperKeepsToItsComputer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	lost := make(chan error, 1)
	got := make(chan *Helper, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		h, err := Listen(ctx, path, func(err error) { lost <- err })
		if err != nil {
			t.Error(err)
		}
		got <- h
	}()
	dial := func(hello Hello) <-chan error {
		t.Helper()
		in, out := pair(t)
		go func() { _ = Pipe(path, in, in); in.Close() }() // (waits for the socket; the exec ends with it)
		done := make(chan error, 1)
		go func() { done <- Serve(ctx, out, far(hello)) }()
		return done
	}
	mine := Hello{Build: core.Build, Server: "https://box.example", Host: machine.HostInfo{Hostname: "mac", OS: "darwin"}}
	other := mine
	other.Build = "another"
	<-dial(other) // (not taken as the first)
	dial(mine)
	h := <-got
	if h == nil {
		t.FailNow()
	}
	if h.URL() != mine.Server || h.Info() != mine.Host {
		t.Errorf("the helper's: %s, %+v", h.URL(), h.Info())
	}
	c := http.Client{Transport: h}
	resp, err := c.Get(mine.Server + "/machine/v1/poll?x=1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "/machine/v1/poll?x=1" {
		t.Errorf("a call to the control plane: %s", b)
	}
	if _, err := c.Get("https://elsewhere.example/"); err == nil || !strings.Contains(err.Error(), "control plane only") {
		t.Errorf("a call elsewhere: %v", err)
	}
	if !h.Reload(ctx) {
		t.Error("the other token isn't told")
	}
	if err := h.Rotate(ctx, "b1"); err == nil || err.Error() != "no rotation for b1" {
		t.Errorf("a failed rotation: %v", err)
	}
	other = mine
	other.Server = "https://another.example"
	dial(other)
	if err := <-lost; !errors.Is(err, ErrOtherBuild) {
		t.Errorf("another control plane: %v", err)
	}
}
