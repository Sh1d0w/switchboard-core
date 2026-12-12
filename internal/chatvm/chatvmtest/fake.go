// Package chatvmtest fakes what Docker for agents' manager drives (systemd units and the
// guests in the VMs), for tests: a unit's "VM" is a goroutine that answers the guest
// agent's protocol, with a Docker that answers /_ping.
package chatvmtest

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
)

// VMs is the fake: Units for chatvm.Config.Units, Dial for chatvm.Config.Dial.
type VMs struct {
	mu       sync.Mutex
	active   map[string]bool
	guests   map[uint32]*guest
	Started  []string // units started, in order
	Stopped  []string // units stopped
	FailBoot bool     // starts fail as a VM that exits at once
	// Containers is what each guest says runs in it (by unit)
	Containers map[string]int
}

type guest struct {
	unit, token string
}

// New makes the fake.
func New() *VMs {
	return &VMs{active: map[string]bool{}, guests: map[uint32]*guest{}, Containers: map[string]int{}}
}

func (f *VMs) Start(ctx context.Context, name string, s chatvm.UnitSpec) error {
	if len(s.Argv) < 4 {
		return errors.New("fake: bad argv")
	}
	b, err := os.ReadFile(s.Argv[3])
	if err != nil {
		return err
	}
	var spec chatvm.LaunchSpec
	if err := json.Unmarshal(b, &spec); err != nil {
		return err
	}
	seed, err := chatvm.ReadSeed(spec.Seed)
	if err != nil {
		return fmt.Errorf("fake: the seed: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Started = append(f.Started, name)
	if f.FailBoot {
		return nil // (started, and gone at once)
	}
	f.active[name] = true
	f.guests[spec.CID] = &guest{unit: name, token: seed.Token}
	return nil
}

func (f *VMs) Stop(ctx context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.active[name] {
		f.Stopped = append(f.Stopped, name)
	}
	delete(f.active, name)
	for cid, g := range f.guests {
		if g.unit == name {
			delete(f.guests, cid)
		}
	}
	return nil
}

func (f *VMs) Active(ctx context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active[name], nil
}

func (f *VMs) List(ctx context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for n, ok := range f.active {
		if ok {
			out = append(out, n)
		}
	}
	return out, nil
}

// Crash ends a unit as if its VM died.
func (f *VMs) Crash(name string) { _ = f.Stop(context.Background(), name) }

// Run starts a unit nothing tracks (left by an earlier run).
func (f *VMs) Run(name string) {
	f.mu.Lock()
	f.active[name] = true
	f.mu.Unlock()
}

// Dial reaches a fake guest.
func (f *VMs) Dial(ctx context.Context, cid, port uint32) (net.Conn, error) {
	f.mu.Lock()
	g := f.guests[cid]
	f.mu.Unlock()
	if g == nil {
		return nil, errors.New("fake: connection refused")
	}
	a, b := net.Pipe()
	go f.serve(g, b)
	return a, nil
}

func (f *VMs) serve(g *guest, c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	fl := strings.Fields(line)
	if len(fl) < 2 || fl[0] != g.token {
		return
	}
	switch fl[1] {
	case "stats":
		f.mu.Lock()
		n := f.Containers[g.unit]
		f.mu.Unlock()
		b, _ := json.Marshal(chatvm.GuestStats{Containers: n, Ports: []uint16{}, MemUsed: 1 << 20})
		_, _ = c.Write(append(b, '\n'))
	case "shutdown":
		_, _ = io.WriteString(c, "OK\n")
		f.Crash(g.unit)
	case "docker":
		_, _ = io.WriteString(c, "OK\n")
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		body := "OK"
		if req.URL.Path != "/_ping" {
			body = `{"path":"` + req.URL.Path + `"}`
		}
		fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
	}
}

// Image puts a stand-in for the built guest image in a manager's directory (Config.Dir), so
// a test's first Docker call boots at once instead of building it.
func Image(dir string) error {
	img := filepath.Join(dir, "images", chatvm.ImageID)
	if err := os.MkdirAll(filepath.Join(img, "client"), 0o755); err != nil {
		return err
	}
	for _, f := range []string{"vmlinuz", "initrd.img", "root.img", "client/docker", ".complete"} {
		if err := os.WriteFile(filepath.Join(img, f), []byte("x"), 0o644); err != nil {
			return err
		}
	}
	return nil
}
