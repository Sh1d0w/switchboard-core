package machine

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
)

// A machine's device's live screen: while it's watched, the machine's manager asks the
// chat's container on this machine's Docker (by its thread and this machine's host label)
// for the rotation, and tells the launcher; nothing is asked once the viewer is gone.
func TestMachineDeviceRotation(t *testing.T) {
	t.Cleanup(chatdev.SetProbeForTests(chatdev.Capability{Tier: chatdev.TierDevice}))
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	_ = os.MkdirAll(bin, 0o700)
	log := filepath.Join(dir, "docker.log")
	script := `#!/bin/sh
echo "$*" >> ` + log + `
case "$1" in
ps) echo c0ffee ;;
exec) echo "    mCurrentRotation=ROTATION_270" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	a := &Agent{DataDir: filepath.Join(dir, "data"), id: "mc_7", instance: "0123456789abcdef"}
	cfg := a.deviceConfig("/bin/true")
	if cfg.Rotation == nil {
		t.Fatal("the machine's devices don't ask for the rotation")
	}
	f := chatdev.NewFakeUnits()
	cfg.Units = f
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
	const th = "tmrot000001"
	sock := filepath.Join(dir, "sock")
	_ = os.MkdirAll(sock, 0o700)
	if err := m.Attach(th, "pj1", sock, chatdev.Owner{UID: os.Getuid(), GID: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(context.Background(), th, "pj1", chatdev.StartOpts{}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(log); len(b) != 0 {
		t.Fatalf("asked before anyone watched: %s", b)
	}
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() { _ = m.Screen(ctx, th, pw, func() {}); pw.Close(); close(done) }()
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	for end := time.Now().Add(5 * time.Second); !slices.Contains(f.RotationsTold(), "3"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the launcher wasn't told: %v", f.RotationsTold())
		}
	}
	cancel()
	<-done
	b, _ := os.ReadFile(log)
	want := "ps -q --filter label=switchboard.thread=" + th + " --filter label=switchboard.host=" + a.hostLabel()
	if !strings.Contains(string(b), want) || !strings.Contains(string(b), "exec c0ffee sh -c") {
		t.Fatalf("docker was asked:\n%s\nwant %q", b, want)
	}
	// (a question in flight when the viewer went still ends, with its "none")
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if r := f.RotationsTold(); len(r) > 0 && r[len(r)-1] != "ask" {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the last question never ended: %v", f.RotationsTold())
		}
	}
	n := len(f.RotationsTold())
	time.Sleep(2500 * time.Millisecond)
	if got := len(f.RotationsTold()); got != n {
		t.Fatalf("still asking after the viewer went: %d → %d", n, got)
	}
	_ = m.Stop(context.Background(), th, chatdev.ByAgent)
}
