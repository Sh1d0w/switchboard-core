package machine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// The agent's containers carry its data directory's instance: the same on every start, and
// another for a copy of the directory elsewhere (a twin agent with the same machine id).
func TestPairingInstanceLabelsTheContainers(t *testing.T) {
	dir := t.TempDir()
	one, err := pairingInstance(dir)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := pairingInstance(dir); again != one || len(one) != 16 {
		t.Fatalf("instance %q, then %q", one, again)
	}
	copied := filepath.Join(t.TempDir(), "copy")
	_ = os.MkdirAll(copied, 0o700)
	b, _ := os.ReadFile(filepath.Join(dir, "instance"))
	_ = os.WriteFile(filepath.Join(copied, "instance"), b, 0o600)
	if twin, _ := pairingInstance(copied); twin == one {
		t.Error("a copied data directory keeps the original's instance")
	}
	a := &Agent{id: "mc_1", instance: one}
	if got := a.hostLabel(); got != "machine:mc_1@"+one {
		t.Errorf("label %q", got)
	}
}

// Usage queries don't pile up behind a slow one: only the newest waits.
func TestUsageQueueKeepsNewest(t *testing.T) {
	a := &Agent{queues: map[string][]core.MachineCommand{"usage": {{ID: "old0", Type: "usage"}}}, seen: map[string]time.Time{}}
	for _, id := range []string{"u1", "u2", "u3"} { // the queue is busy: its worker takes them
		a.enqueue(t.Context(), core.MachineCommand{ID: id, Type: "usage", Payload: []byte("{}")})
	}
	if q := a.queues["usage"]; len(q) != 1 || q[0].ID != "u3" {
		t.Fatalf("queue: %+v", q)
	}
}

func TestCheckSpec(t *testing.T) {
	good := func() core.ChatSpec {
		return core.ChatSpec{ThreadID: "t0123456789", ProjectID: "pj_0123456789", Branch: "sb/t0123456789",
			Image: core.ImageRequest{ProjectID: "pj_0123456789", BuildSecrets: map[string]string{"NPM_TOKEN": "x"}},
			Env:   []string{"A=1"}, StartSecrets: map[string]string{"UNITY_LICENSE": "x"}, Repos: []string{"app"},
			Policy: core.NetPolicy{Network: "open"}}
	}
	s := good()
	if err := checkSpec(&s); err != nil {
		t.Fatalf("a good spec was refused: %v", err)
	}
	bad := map[string]func(*core.ChatSpec){
		"thread traversal":  func(s *core.ChatSpec) { s.ThreadID = "../../etc" },
		"project traversal": func(s *core.ChatSpec) { s.ProjectID = "../x"; s.Image.ProjectID = "../x" },
		"image elsewhere":   func(s *core.ChatSpec) { s.Image.ProjectID = "pj_other00000" },
		"branch":            func(s *core.ChatSpec) { s.Branch = "sb/../../x" },
		"option branch":     func(s *core.ChatSpec) { s.Branch = "-x" },
		"repo traversal":    func(s *core.ChatSpec) { s.Repos = []string{"../x"} },
		"build secret name": func(s *core.ChatSpec) { s.Image.BuildSecrets = map[string]string{"../x": "y"} },
		"start secret name": func(s *core.ChatSpec) { s.StartSecrets = map[string]string{"a/b": "y"} },
		"env name":          func(s *core.ChatSpec) { s.Env = []string{"A B=1"} },
		"unknown network":   func(s *core.ChatSpec) { s.Policy.Network = "everything" },
	}
	for name, change := range bad {
		s := good()
		change(&s)
		if checkSpec(&s) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSecureServer(t *testing.T) {
	for u, ok := range map[string]bool{"https://box.tail1.ts.net": true, "http://127.0.0.1:7777": true,
		"http://100.101.102.103:7777": true, "http://box.example.com": false, "http://192.168.1.5:7777": false, "ftp://x": false} {
		if (SecureServer(u) == nil) != ok {
			t.Errorf("SecureServer(%q) ok = %v", u, !ok)
		}
	}
	// SB_PLAIN_OK=1 (the install command for a mesh listener): http to a private IP too, never
	// to a name or a public address
	for u, ok := range map[string]bool{"http://10.8.0.1:7777": true, "http://192.168.50.1:7777": true, "http://172.20.0.1:7777": true,
		"http://[fd00:8::1]:7777": true, "http://100.101.102.103:7777": true, "https://box.example.com": true,
		"http://box.wg:7777": false, "http://8.8.8.8:7777": false, "http://[2001:db8::1]:7777": false, "http://169.254.1.1": false,
		"http://[fe80::1%25wg0]:7777": false, "http://10.8.0.1.nip.io:7777": false} {
		if (secureServer(u, true) == nil) != ok {
			t.Errorf("secureServer(%q, plain) ok = %v", u, !ok)
		}
	}
}
