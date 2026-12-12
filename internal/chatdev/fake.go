package chatdev

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
)

// Fakes for tests (here and in core): FakeUnits runs each unit's "launcher" in-process,
// answering the control socket the manager talks to (status, stop, the screen) and echoing
// on the device's adb socket; SeedForTests makes a data folder's shared files ready, so a
// start needs no download. Nothing here runs an emulator.

// FakeUnits implements Units.
type FakeUnits struct {
	mu       sync.Mutex
	units    map[string]*fakeLauncher
	Started  []string
	Stopped  []string
	FailBoot bool // the next starts end at once, failed
	// Hold, when set, keeps the devices booting (not booted) until it is closed
	Hold chan struct{}
	// Captures counts the screen frames the fake launchers made
	Captures int
	// Rotations: what POST /rotation was told, in order ("ask": a question starts; 0..3 an
	// answer; "none": one without an answer)
	Rotations []string
}

type fakeLauncher struct {
	name, run string
	lns       []net.Listener
	st        launchState
	lastADB   time.Time
	done      chan struct{}
	ended     sync.Once
}

// NewFakeUnits makes the fake.
func NewFakeUnits() *FakeUnits { return &FakeUnits{units: map[string]*fakeLauncher{}} }

func (f *FakeUnits) Start(ctx context.Context, name string, s UnitSpec) error {
	if len(s.Argv) < 4 {
		return errors.New("fake: bad argv")
	}
	b, err := os.ReadFile(s.Argv[3])
	if err != nil {
		return err
	}
	var spec LaunchSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		return err
	}
	run := filepath.Join(spec.Dev, "run")
	if err := os.MkdirAll(run, 0o700); err != nil {
		return err
	}
	l := &fakeLauncher{name: name, run: run, done: make(chan struct{}), lastADB: time.Now(), // (as the launcher: its start counts as use)
		st: launchState{State: "running", Booted: true, StartedAt: time.Now().UnixMilli(), Width: 720, Height: 1600, Version: "fake"}}
	f.mu.Lock()
	f.Started = append(f.Started, name)
	fail := f.FailBoot
	f.mu.Unlock()
	if fail || spec.Mode == "base" {
		st := launchState{State: "stopped", By: ByMachine}
		if fail {
			st = launchState{State: "failed", Reason: "the emulator exited at once (fake)"}
		}
		bb, _ := json.Marshal(st)
		return os.WriteFile(filepath.Join(run, stateFile), bb, 0o600)
	}
	ctl, err := listenUnix(filepath.Join(run, ctlSock))
	if err != nil {
		return err
	}
	adb, err := listenUnix(filepath.Join(run, adbSock))
	if err != nil {
		ctl.Close()
		return err
	}
	l.lns = []net.Listener{ctl, adb}
	f.mu.Lock()
	f.units[name] = l
	f.mu.Unlock()
	go func() {
		for {
			c, err := adb.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			l.lastADB = time.Now()
			f.mu.Unlock()
			go func() { // (an "adbd" that answers each write with it, prefixed)
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						_, _ = c.Write(append([]byte("adbd:"), buf[:n]...))
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		st := l.st
		if !l.lastADB.IsZero() {
			st.LastADB = l.lastADB.UnixMilli()
		}
		hold := f.Hold
		f.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			default:
				st.State, st.Booted = "starting", false
			}
		}
		_ = json.NewEncoder(w).Encode(st)
	})
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		go f.end(name, launchState{State: "stopped", By: r.URL.Query().Get("by"), Reason: r.URL.Query().Get("reason")})
	})
	mux.HandleFunc("POST /rotation", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		rv := q.Get("r")
		switch {
		case q.Has("ask"):
			rv = "ask"
		case !q.Has("r"):
			rv = "none"
		}
		f.Rotations = append(f.Rotations, rv)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /screen", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ScreenType)
		fl, _ := w.(http.Flusher)
		meta, _ := json.Marshal(map[string]any{"width": 72, "height": 160, "rotation": 0})
		_ = WriteRecord(w, 'M', meta)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			frame := make([]byte, 8+4)
			copy(frame[8:], fmt.Sprintf("f%03d", i%1000))
			f.mu.Lock()
			f.Captures++
			f.mu.Unlock()
			if WriteRecord(w, 'F', frame) != nil {
				return
			}
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-l.done:
				end, _ := json.Marshal(map[string]string{"reason": "the device stopped"})
				_ = WriteRecord(w, 'E', end)
				return
			case <-tick.C:
			}
		}
	})
	go func() { _ = http.Serve(ctl, mux) }()
	return nil
}

// end ends a fake launcher with its last word.
func (f *FakeUnits) end(name string, st launchState) {
	f.mu.Lock()
	l := f.units[name]
	f.mu.Unlock()
	if l == nil {
		return
	}
	// (as a real unit: inactive only once its launcher is gone, sockets and all, so a start
	// right after never meets the last one's leftovers)
	l.ended.Do(func() {
		close(l.done)
		for _, ln := range l.lns {
			ln.Close()
		}
		b, _ := json.Marshal(st)
		_ = os.WriteFile(filepath.Join(l.run, stateFile), b, 0o600)
		_ = os.Remove(filepath.Join(l.run, ctlSock))
		_ = os.Remove(filepath.Join(l.run, adbSock))
		f.mu.Lock()
		if f.units[name] == l {
			delete(f.units, name)
		}
		f.mu.Unlock()
	})
}

// TickForTests runs the manager's periodic check once (what Run does every 15 s).
func (m *Manager) TickForTests() { m.tick(context.Background()) }

// Crash ends a unit as an emulator crash (or an out-of-memory kill: reason) would.
func (f *FakeUnits) Crash(name, reason string) {
	f.end(name, launchState{State: "failed", Reason: reason})
}

// SelfStop ends a unit as its launcher's own rules would (by: idle, agent gone…).
func (f *FakeUnits) SelfStop(name, by string) {
	f.end(name, launchState{State: "stopped", By: by})
}

func (f *FakeUnits) Stop(ctx context.Context, name string) error {
	f.mu.Lock()
	_, on := f.units[name]
	f.Stopped = append(f.Stopped, name)
	f.mu.Unlock()
	if on { // (killed: no word of its own)
		f.end(name, launchState{State: "failed", Reason: "killed"})
	}
	return nil
}

func (f *FakeUnits) Active(ctx context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, on := f.units[name]
	return on, nil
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

// Running lists the units that run now.
func (f *FakeUnits) Running() []string { n, _ := f.List(context.Background()); return n }

// RotationsTold is a copy of Rotations.
func (f *FakeUnits) RotationsTold() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Rotations...)
}

// ADB says something on a chat's adb socket (in sockDir) and returns the fake adbd's answer.
func ADB(sockDir, say string) (string, error) {
	c, err := net.DialTimeout("unix", filepath.Join(sockDir, adbSock), 2*time.Second)
	if err != nil {
		return "", err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(c, say); err != nil {
		return "", err
	}
	buf := make([]byte, 256)
	n, err := c.Read(buf)
	return string(buf[:n]), err
}

// SeedForTests makes every pinned version ready in a manager's data folder dir (the
// emulator, adb, the images and each version's phone base device), as fakes.
func SeedForTests(dir string) error {
	sh := func(p ...string) string { return filepath.Join(append([]string{dir, "shared"}, p...)...) }
	files := map[string]string{
		sh("emulator", emulatorID(), "emulator", "emulator"):     "#!/bin/sh\n",
		sh("platform-tools", toolsID(), "platform-tools", "adb"): "#!/bin/sh\n",
	}
	for _, im := range pins.Images {
		files[sh("images", im.ImageID(), "x86_64", "system.img")] = "fake"
		base := sh("bases", BaseID(im, DefaultProfile))
		files[filepath.Join(base, "ready")] = "fake"
		files[filepath.Join(avdDir(base), "emulator-user.ini")] = "window.x = 0\n"
	}
	for p, body := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			return err
		}
	}
	for _, im := range pins.Images {
		base := sh("bases", BaseID(im, DefaultProfile))
		for _, d := range thinDisks {
			if err := chatvm.CreateQcow2(filepath.Join(avdDir(base), d+".qcow2"), 64<<20, "", ""); err != nil {
				return err
			}
		}
	}
	return nil
}
