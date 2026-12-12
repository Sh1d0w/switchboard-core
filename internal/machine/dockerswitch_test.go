package machine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm/chatvmtest"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// The control plane's "resource" command for a chat's Docker stopped by its project's Docker
// for agents switch names the reason (why: switch_off): it then reads stopped by the user for
// the switch, not "you stopped it" (the user's own Stop, which names none). Words in `why`
// are no reason.
func TestMachineDockerSwitchedOffReason(t *testing.T) {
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
	a := &Agent{vms: m}
	const th = "tdoff000001"
	sock, work := filepath.Join(dir, "sock"), filepath.Join(dir, "work")
	for _, d := range []string{sock, work} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ action, why, reason string }{
		{"stop", "", "you stopped it"},
		{"stop", chatvm.WhySwitchedOff, chatvm.SwitchedOffReason},
		{"detach", chatvm.WhySwitchedOff, chatvm.SwitchedOffReason},
		{"stop", "anything the control plane says", "you stopped it"},
	} {
		if err := m.Attach(th, "pj1", sock, work, chatvm.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
			t.Fatal(err)
		}
		hc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(sock, "docker.sock"))
		}}}
		resp, err := hc.Get("http://docker/_ping") // (the chat's first call starts its VM)
		if err != nil {
			t.Fatalf("%s %q: %v", c.action, c.why, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		hc.CloseIdleConnections()
		payload, _ := json.Marshal(map[string]string{"thread_id": th, "kind": core.KindDocker, "action": c.action, "by": chatvm.ByUser, "why": c.why})
		if err := a.resource(context.Background(), payload); err != nil {
			t.Fatalf("%s %q: %v", c.action, c.why, err)
		}
		var s chatvm.Status
		for _, x := range m.List() {
			if x.Thread == th {
				s = x
			}
		}
		if s.State != chatvm.Stopped || s.By != chatvm.ByUser || s.Reason != c.reason {
			t.Fatalf("%s %q: %+v, want stopped by user: %s", c.action, c.why, s, c.reason)
		}
	}
}
