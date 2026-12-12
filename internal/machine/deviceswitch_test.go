package machine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
	"github.com/Sh1d0w/switchboard-core/internal/core"
)

// The control plane's "resource" command for a device stopped by its project's Android
// devices switch names the reason (why: switch_off): the device then reads stopped by the
// user for the switch, not "you stopped it" (the user's own Stop, which names none). The
// machine takes the reason's name only: words in `why` are no reason.
func TestMachineDeviceSwitchedOffReason(t *testing.T) {
	t.Cleanup(chatdev.SetProbeForTests(chatdev.Capability{Tier: chatdev.TierDevice}))
	dir := t.TempDir()
	a := &Agent{DataDir: filepath.Join(dir, "data"), id: "mc_7", instance: "0123456789abcdef"}
	cfg := a.deviceConfig("/bin/true")
	cfg.Units, cfg.Rotation = chatdev.NewFakeUnits(), nil
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := chatdev.SeedForTests(cfg.Dir); err != nil {
		t.Fatal(err)
	}
	m, err := chatdev.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a.devs = m
	const th = "tmoff000001"
	sock := filepath.Join(dir, "sock")
	_ = os.MkdirAll(sock, 0o700)
	for _, c := range []struct{ action, why, reason string }{
		{"stop", "", "you stopped it"},
		{"stop", chatdev.WhySwitchedOff, chatdev.SwitchedOffReason},
		{"detach", chatdev.WhySwitchedOff, chatdev.SwitchedOffReason},
		{"stop", "anything the control plane says", "you stopped it"},
	} {
		if err := m.Attach(th, "pj1", sock, chatdev.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Start(context.Background(), th, "pj1", chatdev.StartOpts{}); err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(map[string]string{"thread_id": th, "kind": core.KindAndroid, "action": c.action, "by": chatdev.ByUser, "why": c.why})
		if err := a.resource(context.Background(), payload); err != nil {
			t.Fatalf("%s %q: %v", c.action, c.why, err)
		}
		s, ok := m.Get(th)
		if !ok || s.State != chatdev.Stopped || s.By != chatdev.ByUser || s.Reason != c.reason {
			t.Fatalf("%s %q: %+v, want stopped by user: %s", c.action, c.why, s, c.reason)
		}
	}
}
