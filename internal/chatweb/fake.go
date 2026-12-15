package chatweb

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// FakeUnits runs fake browser units for tests: each serves its ctl.sock (status, stop) and
// a cdp.sock that echoes, in the chat's run folder, as a launcher whose Chrome started would.
type FakeUnits struct {
	mu      sync.Mutex
	units   map[string]*fakeLauncher
	started []UnitSpec
	// FailStart: the next starts end at once, failed with this reason ("": they run)
	FailStart string
	lastUse   time.Time // (SetLastUse)
}

// SetLastUse makes every running launcher say the agent last used its browser at t.
func (f *FakeUnits) SetLastUse(t time.Time) {
	f.mu.Lock()
	f.lastUse = t
	f.mu.Unlock()
}

// SetUsedForTests sets when the manager last saw the chat's browser used.
func (m *Manager) SetUsedForTests(thread string, t time.Time) {
	m.mu.Lock()
	if b := m.webs[thread]; b != nil {
		b.used = t
	}
	m.mu.Unlock()
}

type fakeLauncher struct {
	run   string
	lns   []net.Listener
	ended bool
}

// NewFakeUnits makes an empty FakeUnits.
func NewFakeUnits() *FakeUnits { return &FakeUnits{units: map[string]*fakeLauncher{}} }

// runOf is the chat's run folder a unit's spec names (its bind, or the chain's spec).
func runOf(s UnitSpec) string {
	for _, b := range s.Binds {
		if b[1] == viewRun {
			return b[0]
		}
	}
	if len(s.Argv) == 4 {
		if f, err := os.Open(s.Argv[3]); err == nil {
			defer f.Close()
			var ls LaunchSpec
			if json.NewDecoder(f).Decode(&ls) == nil && ls.Chat != "" {
				return filepath.Join(ls.Chat, "run")
			}
		}
	}
	return ""
}

func (f *FakeUnits) Start(ctx context.Context, name string, s UnitSpec) error {
	run := runOf(s)
	l := &fakeLauncher{run: run}
	f.mu.Lock()
	f.started = append(f.started, s)
	fail := f.FailStart
	f.units[name] = l
	f.mu.Unlock()
	write := func(st launchState) {
		b, _ := json.Marshal(st)
		_ = writeFileAtomic(filepath.Join(run, stateFile), b, 0o600)
	}
	if fail != "" {
		write(launchState{State: "failed", By: ByError, Reason: fail})
		f.mu.Lock()
		l.ended = true
		f.mu.Unlock()
		return nil
	}
	var mu sync.Mutex
	st := launchState{State: "running", StartedAt: time.Now().UnixMilli(), Version: "143.0.7499.40", LastUse: time.Now().UnixMilli()}
	write(st)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		lu := f.lastUse
		f.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		if !lu.IsZero() {
			st.LastUse = lu.UnixMilli()
		}
		_ = json.NewEncoder(w).Encode(st)
	})
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		st.State, st.By, st.Reason = "stopped", r.URL.Query().Get("by"), r.URL.Query().Get("reason")
		write(st)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		go f.end(name)
	})
	ctl, err := sidecar.ListenUnix(filepath.Join(run, ctlSock))
	if err != nil {
		return err
	}
	cdp, err := sidecar.ListenUnix(filepath.Join(run, cdpSock))
	if err != nil {
		ctl.Close()
		return err
	}
	l.lns = []net.Listener{ctl, cdp}
	go func() { _ = http.Serve(ctl, mux) }()
	go func() {
		for {
			c, err := cdp.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return nil
}

func (f *FakeUnits) end(name string) {
	f.mu.Lock()
	l := f.units[name]
	f.mu.Unlock()
	if l == nil {
		return
	}
	for _, ln := range l.lns {
		ln.Close()
	}
	f.mu.Lock()
	l.ended = true
	f.mu.Unlock()
}

// Crash ends a unit as a launcher whose Chrome failed would.
func (f *FakeUnits) Crash(name, reason string) {
	f.mu.Lock()
	l := f.units[name]
	f.mu.Unlock()
	if l == nil {
		return
	}
	b, _ := json.Marshal(launchState{State: "failed", By: ByError, Reason: reason})
	_ = writeFileAtomic(filepath.Join(l.run, stateFile), b, 0o600)
	f.end(name)
}

func (f *FakeUnits) Stop(ctx context.Context, name string) error {
	f.end(name)
	f.mu.Lock()
	delete(f.units, name)
	f.mu.Unlock()
	return nil
}

func (f *FakeUnits) Active(ctx context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.units[name]
	return l != nil && !l.ended, nil
}

func (f *FakeUnits) List(ctx context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for n := range f.units {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

func (f *FakeUnits) Cgroup(ctx context.Context, name string) string { return "" }

// Started is every spec started so far.
func (f *FakeUnits) Started() []UnitSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]UnitSpec(nil), f.started...)
}

// SeedRootForTests marks the root built (an empty folder with its marker).
func SeedRootForTests(m *Manager) error {
	if err := os.MkdirAll(m.rootDir(), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(m.imageDir(), ".complete"), nil, 0o644)
}

// TickForTests runs one tick of the manager's loop.
func (m *Manager) TickForTests() { m.tick(context.Background()) }

// FactsForTests is a Config.Facts for tests in other packages: a non-root install on
// systemd 257 whose browsers run, or (restricted) one whose AppArmor keeps Chrome's sandbox
// from user namespaces until Switchboard's profile is loaded.
func FactsForTests(restricted bool) func() hostFacts {
	return func() hostFacts { return hostFacts{systemd: 257, restricted: restricted} }
}
