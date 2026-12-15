package chatweb

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/internal/sidecar"
)

// What the control plane relies on: the per-start caps and switch, the shared folder the
// chat's container binds, a switch-off that holds nothing, Recheck, the screen's hook.

func TestStartCapsAndWebGL(t *testing.T) {
	m, f, _ := newTestManager(t, debian13)
	ctx := context.Background()
	s, err := m.Start(ctx, "c1", "p1", StartOpts{MemCap: 3 << 30, DiskCap: 64 << 10, WebGL: true})
	if err != nil {
		t.Fatal(err)
	}
	if s.MemLimit != 3<<30 || !s.WebGL {
		t.Fatalf("%+v", s)
	}
	if us := f.Started()[0]; us.MemoryMax != 3<<30 {
		t.Errorf("the unit's memory: %d", us.MemoryMax)
	}
	b, _ := os.ReadFile(m.specPath(m.UnitName("c1")))
	if !strings.Contains(string(b), `"webgl":true`) {
		t.Errorf("spec: %s", b)
	}
	// the start's disk cap, not the manager's 2 GiB
	if err := os.WriteFile(filepath.Join(m.chatDir("c1"), "share", "downloads", "big.bin"), bytes.Repeat([]byte("x"), 256<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	m.TickForTests()
	if s, _ := m.Get("c1"); s.State != Failed || !strings.Contains(s.Reason, "passed its") {
		t.Fatalf("%+v", s)
	}
	if _, err := m.Start(ctx, "c1", "", StartOpts{MemCap: -1}); err == nil {
		t.Error("a cap below zero taken")
	}
}

func TestShareDirAndFresh(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	ctx := context.Background()
	me := Owner{UID: os.Getuid(), GID: os.Getgid()}
	dir, err := m.ShareDir("c1", me)
	if err != nil {
		t.Fatal(err)
	}
	if dir != filepath.Join(m.chatDir("c1"), "share") {
		t.Errorf("dir %s", dir)
	}
	for _, sub := range []string{"downloads", "uploads"} {
		if fi, err := os.Stat(filepath.Join(dir, sub)); err != nil || !fi.IsDir() {
			t.Errorf("%s: %v", sub, err)
		}
	}
	if _, err := m.ShareDir("c1", Owner{UID: me.UID + 1}); err == nil {
		t.Error("a chat of another user got the folder")
	}
	if _, err := m.ShareDir("../c", me); err == nil {
		t.Error("a bad chat id taken")
	}
	// fresh empties the folder the container binds, and keeps the folder itself
	fi0, _ := os.Stat(dir)
	if err := os.WriteFile(filepath.Join(dir, "uploads", "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(ctx, "c1", "", StartOpts{Fresh: true}); err != nil {
		t.Fatal(err)
	}
	fi1, err := os.Stat(dir)
	if err != nil || !os.SameFile(fi0, fi1) {
		t.Error("fresh made the shared folder again: the container's bind would be lost")
	}
	if _, err := os.Stat(filepath.Join(dir, "uploads", "a.txt")); !os.IsNotExist(err) {
		t.Error("fresh kept an upload")
	}
	if _, err := os.Stat(filepath.Join(dir, "uploads")); err != nil {
		t.Error("fresh left no uploads folder")
	}
	// Forget (the chat ends): everything goes
	if err := m.Forget(ctx, "c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.chatDir("c1")); !os.IsNotExist(err) {
		t.Errorf("forget kept the chat's folder: %v", err)
	}
}

func TestSwitchOffHoldsNothing(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	ctx := context.Background()
	if _, err := m.Start(ctx, "c1", "", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	m.DetachWhy(ctx, "c1", ByUser, StopReasonOf(WhySwitchedOff))
	s, _ := m.Get("c1")
	if s.State != Stopped || s.Reason != SwitchedOffReason || s.Held || m.Held("c1") {
		t.Fatalf("%+v", s)
	}
	if StopReasonOf("anything") != "" {
		t.Error("an unknown why has a reason")
	}
	if err := m.Stop(ctx, "c1", ByUser); err != nil {
		t.Fatal(err)
	}
	if s, _ := m.Get("c1"); !s.Held {
		t.Errorf("the user's own Stop: %+v", s)
	}
}

func TestRecheck(t *testing.T) {
	facts := hostFacts{systemd: 257, root: false, restricted: true}
	m, _, _ := newTestManager(t, facts)
	if c := m.Capability(); c.Runs || c.Fix != FixAppArmor {
		t.Fatalf("%+v", c)
	}
	m.cfg.Facts = func() hostFacts { f := facts; f.profile = true; return f }
	if c := m.Recheck(); !c.Runs {
		t.Fatalf("after the profile: %+v", c)
	}
	if _, err := m.Start(context.Background(), "c1", "", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	// a machine that can run them keeps its plan whatever the facts say now
	m.cfg.Facts = func() hostFacts { return hostFacts{noUserns: "it says no"} }
	if c := m.Recheck(); !c.Runs {
		t.Errorf("a running machine's plan changed: %+v", c)
	}
}

func TestScreenSaysNoCastYet(t *testing.T) {
	m, _, _ := newTestManager(t, debian13)
	ctx := context.Background()
	var buf bytes.Buffer
	if err := m.Screen(ctx, "c1", &buf, func() {}); err != ErrNotRunning {
		t.Errorf("not running: %v", err)
	}
	if _, err := m.Start(ctx, "c1", "", StartOpts{}); err != nil {
		t.Fatal(err)
	}
	if err := m.Screen(ctx, "c1", &buf, func() {}); err != nil {
		t.Fatal(err)
	}
	typ, p, err := sidecar.ReadRecord(&buf)
	if err != nil || typ != sidecar.RecEnd || !strings.Contains(string(p), NoCastReason) {
		t.Errorf("%c %s %v", typ, p, err)
	}
}
