package machine

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// The agent's turn state for its polls: what the runner's relayed control calls say about
// each chat, reported so the control plane can take a chat back as running or idle.
func TestObserveCtlTurnState(t *testing.T) {
	a := &Agent{busy: map[string]bool{}}
	observe := func(threadID, method, target, body string) {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		a.observeCtl(threadID, r, []byte(body))
	}
	observe("t1", "GET", "/hello", "")
	if a.busy["t1"] {
		t.Error("a fresh runner is not mid-turn")
	}
	observe("t1", "POST", "/events", `[{"type":"run_started","payload":{}}]`)
	if !a.busy["t1"] {
		t.Error("run_started: mid-turn")
	}
	observe("t1", "GET", "/next?idle=0", "") // (a turn runs: it watches for commands)
	if !a.busy["t1"] {
		t.Error("a turn's command watch is not idle")
	}
	observe("t1", "POST", "/interject", "")
	if !a.busy["t1"] {
		t.Error("an interjection is mid-turn")
	}
	observe("t1", "POST", "/events", `[{"type":"run_started","payload":{}},{"type":"run_finished","payload":{}}]`)
	if a.busy["t1"] {
		t.Error("run_finished after run_started in one batch: the turn ended")
	}
	// The strings inside a payload's text are not the chat's turn state: escaped in JSON they
	// can't even pass the byte gate, and the batch is parsed to be sure.
	observe("t1", "POST", "/events", `[{"type":"tool_result","payload":{"text":"the runner said \"run_started\" again"}}]`)
	if a.busy["t1"] {
		t.Error("a payload's text started a turn")
	}
	// A consult agent's calls in this container are its own chat's, not the host's.
	observe("t2", "POST", "/events", `[{"type":"run_started","payload":{}}]`)
	observe("t1", "GET", "/consult/t2/next?idle=0", "")
	if !a.busy["t2"] {
		t.Error("the consult agent's own turn was not recorded")
	}
	if a.busy["t1"] {
		t.Error("a consult agent's calls marked the host chat mid-turn")
	}
	// ...but they keep the Docker the two share in use, until its turn ends or it goes quiet.
	if !a.boxInTurn("t1") {
		t.Error("a consult agent's turn doesn't count for the container's Docker")
	}
	observe("t1", "GET", "/consult/t2/next?idle=1", "")
	if a.boxInTurn("t1") {
		t.Error("the consult agent's turn ended")
	}
	observe("t1", "GET", "/consult/t2/next?idle=0", "")
	a.consults["t1"]["t2"] = time.Now().Add(-2 * consultQuiet)
	if a.boxInTurn("t1") {
		t.Error("a consult agent that went quiet still counts")
	}
	// Reported with the poll: only the chats running here, and never null (an empty list
	// vouches "nothing mid-turn"; an absent field says nothing).
	if got := a.busyChats([]string{"t2", "t3"}); len(got) != 1 || got[0] != "t2" {
		t.Errorf("busyChats: %v", got)
	}
	if got := a.busyChats(nil); got == nil || len(got) != 0 {
		t.Errorf("busyChats with nothing: %v (nil: %v)", got, got == nil)
	}
}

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
