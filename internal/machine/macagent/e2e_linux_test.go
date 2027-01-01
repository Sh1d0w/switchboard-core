package macagent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
	"github.com/Sh1d0w/switchboard-core/internal/machine"
	"github.com/Sh1d0w/switchboard-core/internal/machine/upstream"
	"github.com/Sh1d0w/switchboard-core/internal/store"
)

// localDocker is this computer's Docker in a Docker app's place.
type localDocker struct{}

func (localDocker) Name() string { return "docker-desktop" }
func (localDocker) Command(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", args...)
}
func (localDocker) Start(context.Context) error { return nil }

// plane is a control plane as far as an idle machine needs one.
type plane struct {
	*httptest.Server
	binary  string
	hellos  chan store.MachineInfo
	polls   chan string // the boot of the agent that polled
	removed atomic.Bool
}

func newPlane(t *testing.T, binary string) *plane {
	p := &plane{binary: binary, hellos: make(chan store.MachineInfo, 100), polls: make(chan string, 1)}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+tokOld {
			http.Error(w, "unknown machine", http.StatusUnauthorized)
			return
		}
		if p.removed.Load() {
			w.Header().Set(core.MachineRemovedHeader, "1")
			http.Error(w, "removed", http.StatusUnauthorized)
			return
		}
		var in struct {
			Info store.MachineInfo `json:"info"`
			Boot string            `json:"boot"`
		}
		switch r.URL.Path {
		case "/machine/v1/binary":
			http.ServeFile(w, r, p.binary)
		case "/machine/v1/hello":
			_ = json.NewDecoder(r.Body).Decode(&in)
			p.hellos <- in.Info
			_ = json.NewEncoder(w).Encode(map[string]string{"machine_id": "mc_e2e0000001", "name": "mac"})
		case "/machine/v1/poll":
			_ = json.NewDecoder(r.Body).Decode(&in)
			select { // (a held poll: until the test looks, or the agent goes)
			case p.polls <- in.Boot:
			case <-r.Context().Done():
			}
			_, _ = w.Write([]byte("[]"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.Close)
	return p
}

// next is ch's next, or the test's end.
func next[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-t.Context().Done():
	case <-time.After(5 * time.Minute): // (only a hang takes this long: the image is built within it)
	}
	t.Fatalf("no %s", what)
	panic("unreachable")
}

// The Mac agent's whole life against a real Docker: it gets and builds the helper, which says hello
// as this computer over the link; a restart of either end brings the link back, to the same helper;
// and once the machine is removed nothing of it is left in Docker.
func TestMacAgentEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the helper's container")
	}
	docker := func(args ...string) string {
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("docker", "version").CombinedOutput(); err != nil {
		t.Skipf("no Docker here: %v: %s", err, out)
	}
	binary := filepath.Join(t.TempDir(), "swbctl")
	build := exec.Command("go", "build", "-o", binary, "github.com/Sh1d0w/switchboard-core/cmd/swbctl")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building swbctl: %v: %s", err, out)
	}
	p := newPlane(t, binary)
	name := "sbtest-" + strings.ToLower(rand.Text()[:10])
	dir := t.TempDir()
	run := func() (stop func(), ended chan error) {
		up, err := upstream.New(p.URL, tokOld, filepath.Join(dir, "token"), false)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		a := &Agent{Up: up, Provider: localDocker{}, Name: name, DataDir: dir}
		go func() { done <- a.Run(ctx) }()
		t.Cleanup(cancel)
		return cancel, done
	}
	t.Cleanup(func() {
		_ = (&Agent{Provider: localDocker{}, Name: name}).RemoveHelper(context.Background())
	})

	stop, ended := run()
	info := next(t, "hello", p.hellos)
	if host, _ := os.Hostname(); info.Hostname != host || info.Provider != "docker-desktop" || info.Cant[core.KindAndroid] == "" || info.CPUs == 0 || info.MemoryMB == 0 {
		t.Errorf("the hello: %+v", info)
	}
	boot, id := next(t, "poll", p.polls), docker("inspect", "-f", "{{.Id}}", name+"-helper")
	if env := docker("inspect", "-f", "{{json .Config}}{{json .HostConfig}}", name+"-helper"); strings.Contains(env, tokOld) {
		t.Error("the helper's container names the token")
	}
	stop()
	if err := next(t, "end of the agent", ended); err != nil {
		t.Fatal(err)
	}

	_, ended = run() // the Mac's agent again: the helper went on meanwhile
	_ = next(t, "poll", p.polls)
	if b := next(t, "poll", p.polls); b != boot {
		t.Error("the helper's agent is another one after the Mac's restarted")
	}
	docker("restart", "-t", "1", name+"-helper")
	for next(t, "poll after the helper restarted", p.polls) == boot {
	}
	if now := docker("inspect", "-f", "{{.Id}}", name+"-helper"); now != id {
		t.Error("the helper was made anew for a restart")
	}

	p.removed.Store(true)
	select { // (a held poll ends; the next call is told)
	case <-p.polls:
	default:
	}
	if err := next(t, "end after the removal", ended); !errors.Is(err, machine.ErrRemoved) {
		t.Errorf("removed: %v", err)
	}
	for _, list := range []string{"ps -aq", "volume ls -q", "images -q"} {
		if left := docker(append(strings.Fields(list), "--filter", "label=switchboard.helper="+name)...); left != "" {
			t.Errorf("docker %s after the removal: %s", list, left)
		}
	}
}
