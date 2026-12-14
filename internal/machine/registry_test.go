package machine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm/chatvmtest"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// The "registry_logins" command: the whole set goes to the image cache (in memory), and the
// polls report its generations. A bad one is refused without a word of what it held, in the
// log or in the result sent back.
func TestMachineRegistryLogins(t *testing.T) {
	t.Cleanup(chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierVM}))
	dir := t.TempDir()
	f := chatvmtest.New()
	cfg := chatvm.Config{Dir: filepath.Join(dir, "vms"), Program: "/bin/true", Units: f, Dial: f.Dial, MemMB: 4096, CPUs: 2,
		Build: func(context.Context, chatvm.BuildSpec, func(string)) error { return errors.New("no builds in tests") }}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := chatvmtest.Image(cfg.Dir); err != nil {
		t.Fatal(err)
	}
	m, err := chatvm.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var results []string
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		results = append(results, r.URL.Path+" "+string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(cp.Close)
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	const secret = "pw-never-shown"
	a := &Agent{Server: cp.URL, Token: "sbm_x", client: cp.Client(), vms: m}
	run := func(id, payload string) {
		a.handle(context.Background(), core.MachineCommand{ID: id, Type: "registry_logins", Payload: []byte(payload)})
	}
	run("c1", `{"sets":{"pj1":{"gen":7,"logins":[{"host":"gcr.io","username":"_json_key","password":"`+secret+`"}]}}}`)
	if got := a.registryGens(); !maps.Equal(got, map[string]int64{"pj1": 7}) {
		t.Fatalf("held %v", got)
	}
	run("c2", `{"sets":{"not a project!":{"gen":8,"logins":[{"host":"gcr.io","username":"u","password":"`+secret+`"}]}}}`)
	run("c3", `{"sets":{"pj1":{"gen":"`+secret+`"}}}`)
	if got := a.registryGens(); !maps.Equal(got, map[string]int64{"pj1": 7}) {
		t.Fatalf("a bad set changed what's held: %v", got)
	}
	mu.Lock()
	sentBack := strings.Join(results, "\n")
	mu.Unlock()
	if len(results) != 3 || !strings.Contains(sentBack, `"ok":true`) || strings.Count(sentBack, "bad registry logins") != 2 {
		t.Fatalf("results: %s", sentBack)
	}
	if strings.Contains(sentBack, secret) || strings.Contains(logged.String(), secret) {
		t.Fatalf("the password was shown: %s / %s", sentBack, logged.String())
	}
	run("c4", `{"sets":{}}`)
	if got := a.registryGens(); len(got) != 0 {
		t.Fatalf("held after an empty set: %v", got)
	}
	// without Docker for agents here: taken, nothing held, nothing reported
	b := &Agent{}
	if err := b.registryLogins([]byte(`{"sets":{"pj1":{"gen":1,"logins":[]}}}`)); err != nil || b.registryGens() != nil {
		t.Fatalf("no image cache: %v %v", err, b.registryGens())
	}
}
