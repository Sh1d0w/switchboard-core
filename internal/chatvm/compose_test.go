package chatvm_test

import (
	"archive/tar"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm/chatvmtest"
)

// Without KVM, Docker without a VM is offered (off), runs once the owner turns it on, and
// isn't offered where it can't run (with why) or where the cause isn't KVM.
func TestComposeOffer(t *testing.T) {
	defer chatvm.ProbeSeamsForTests(true, "")()
	c := chatvm.ProbeWith("sb-chat", false)
	if c.Tier != chatvm.TierNone || c.Offer != chatvm.TierCompose || !strings.HasPrefix(c.Reason, "no KVM") ||
		c.Docs != chatvm.DocsURL+"#docker-without-a-vm" || c.Command != "" {
		t.Fatalf("offer: %+v", c)
	}
	if c := chatvm.ProbeWith("sb-chat", true); c.Tier != chatvm.TierCompose || c.Offer != "" || c.Reason != "" {
		t.Fatalf("on: %+v", c)
	}
	defer chatvm.ProbeSeamsForTests(true, "newuidmap isn't installed (the uidmap package)")()
	for _, on := range []bool{false, true} {
		if c := chatvm.ProbeWith("sb-chat", on); c.Tier != chatvm.TierNone || c.Offer != "" || !strings.Contains(c.Reason, "Docker without a VM can't run either: newuidmap") {
			t.Fatalf("can't (on %v): %+v", on, c)
		}
	}
	defer chatvm.ProbeSeamsForTests(false, "")()
	if c := chatvm.ProbeWith("sb-chat", true); c.Tier != chatvm.TierNone || c.Offer != "" || c.Fix != "kvm" {
		t.Fatalf("not for want of KVM: %+v", c)
	}
}

// The setting is kept in the manager's folder (a machine agent knows it after a restart);
// turning it off with no engine running stops nothing.
func TestNoVMSetting(t *testing.T) {
	r := newRig(t, time.Hour)
	if r.m.NoVM() {
		t.Fatal("on by default")
	}
	if _, err := r.m.SetNoVM(r.ctx, true); err != nil || !r.m.NoVM() {
		t.Fatalf("on: %v", err)
	}
	if n, err := r.m.SetNoVM(r.ctx, false); err != nil || n != 0 || r.m.NoVM() {
		t.Fatalf("off: %d %v", n, err)
	}
}

// The engine's unit: as the chats' user, delegated control group, no network of its own, a
// read-only system, the data folders hidden once each (none inside another), and only its
// chat's folder and workspace bound in, at fixed paths.
func TestEngineUnit(t *testing.T) {
	dir := t.TempDir()
	exe, _ := os.Executable()
	m, err := chatvm.New(chatvm.Config{Dir: filepath.Join(dir, "data", "vm"), Program: exe, Units: chatvmtest.New(), User: "sb-chat", Group: "sb-chat",
		MemMB: 4096, CPUs: 2, Hide: []string{filepath.Join(dir, "data"), filepath.Join(dir, "data", "threads"), "/srv/other/"}})
	if err != nil {
		t.Fatal(err)
	}
	us := chatvm.EngineUnitForTests(m, "t1", "/w/t1", "/img")
	if !us.Engine || us.User != "sb-chat" || us.MemoryMax != 4096<<20 || us.CPUQuotaPct != 200 ||
		!slices.Equal(us.Argv, []string{"/sbvm/swbctl", "vm", "engine", "/sbvm/chat/engine.json"}) {
		t.Fatalf("%+v", us)
	}
	slices.Sort(us.Hide)
	want := []string{filepath.Join(dir, "data"), "/srv/other"}
	slices.Sort(want)
	if !slices.Equal(us.Hide, want) {
		t.Fatalf("hide %v", us.Hide)
	}
	if !slices.Equal(us.Binds, [][2]string{{filepath.Join(dir, "data", "vm", "chats", "t1"), "/sbvm/chat"}, {"/w/t1", "/work"}}) ||
		!slices.Equal(us.ROBinds, [][2]string{{"/img/engine", "/sbvm/engine"}, {exe, "/sbvm/swbctl"}}) {
		t.Fatalf("binds %v %v", us.Binds, us.ROBinds)
	}
	args := strings.Join(chatvm.EngineArgsForTests(us), " ")
	for _, want := range []string{"User=sb-chat", "Delegate=yes", "DelegateSubgroup=supervisor", "PrivateNetwork=yes", "ProtectSystem=strict",
		"ProtectHome=yes", "TemporaryFileSystem=" + filepath.Join(dir, "data") + ":ro", "BindPaths=/w/t1:/work", "BindReadOnlyPaths=/img/engine:/sbvm/engine"} {
		if !strings.Contains(args, want) {
			t.Fatalf("no %s in %s", want, args)
		}
	}
	for _, not := range []string{"NoNewPrivileges", "ProtectControlGroups", "RestrictAddressFamilies", "DeviceAllow"} {
		if strings.Contains(args, not) {
			t.Fatalf("%s in %s", not, args)
		}
	}
}

// The host writes nothing to an engine socket that isn't the chat's engine's: here one of the
// same user but outside the chat's unit (as a link in run/, which is the chats' user's, could
// make it), and one of another user.
func TestEnginePeerCheck(t *testing.T) {
	r := newRig(t, time.Hour)
	run := filepath.Join(r.dir, "vm", "chats", "t1", "run")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(run, "agent.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
				b, _ := io.ReadAll(c)
				got <- string(b)
				c.Close()
			}()
		}
	}()
	for _, uid := range []int{os.Getuid(), os.Getuid() + 1} {
		if err := chatvm.DialEngineForTests(r.m, "t1", uid); err == nil {
			t.Fatalf("uid %d: accepted a socket outside the chat's unit", uid)
		}
		if s := <-got; s != "" {
			t.Fatalf("wrote %q to it", s)
		}
	}
}

// What an engine's data takes: each file's blocks once (image layers share theirs through hard links).
func TestDirUsage(t *testing.T) {
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "a"), make([]byte, 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	one := chatvm.DirUsageForTests(d)
	if err := os.Link(filepath.Join(d, "a"), filepath.Join(d, "b")); err != nil {
		t.Fatal(err)
	}
	if two := chatvm.DirUsageForTests(d); one < 64<<10 || two != one {
		t.Fatalf("%d then %d", one, two)
	}
}

// The compose tier builds its own image (the engine target): its programs executable, in a
// folder of its own beside the VM's.
func TestEngineImageBuild(t *testing.T) {
	defer chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierCompose})()
	dir := t.TempDir()
	exe, _ := os.Executable()
	var target string
	m, err := chatvm.New(chatvm.Config{Dir: filepath.Join(dir, "vm"), Program: exe, Units: chatvmtest.New(), Machine: "box",
		Build: func(_ context.Context, spec chatvm.BuildSpec, _ func(string)) error {
			target = spec.Target
			f, err := os.Create(filepath.Join(spec.Out, "guest.tar"))
			if err != nil {
				return err
			}
			tw := tar.NewWriter(f)
			for _, n := range []string{"engine/dockerd", "engine/containerd", "engine/containerd-shim-runc-v2", "engine/runc",
				"engine/docker-init", "engine/docker-proxy", "engine/rootlesskit", "client/docker"} {
				_ = tw.WriteHeader(&tar.Header{Name: n, Mode: 0o600, Size: 2, Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte("#!"))
			}
			tw.Close()
			return f.Close()
		}})
	if err != nil {
		t.Fatal(err)
	}
	if c := m.Recheck(); c.Tier != chatvm.TierCompose {
		t.Fatal(c)
	}
	if err := m.Prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	img := chatvm.ImageDirForTests(m)
	if target != "sbvm-engine" || filepath.Base(img) != chatvm.ImageID+"-engine" || !m.ImageReady() {
		t.Fatalf("target %q dir %s", target, img)
	}
	for _, f := range []string{"engine/rootlesskit", "engine/dockerd"} {
		if fi, err := os.Stat(filepath.Join(img, f)); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("%s: %v %v", f, fi.Mode(), err)
		}
	}
}
