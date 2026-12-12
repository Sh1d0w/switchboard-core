package chatvm_test

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatvm"
	"github.com/Sh1d0w/switchboard-core/internal/chatvm/chatvmtest"
)

// writeGuestTar writes a whole guest.tar into out (the files a VM image has).
func writeGuestTar(out string) error {
	f, err := os.Create(filepath.Join(out, "guest.tar"))
	if err != nil {
		return err
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	if err := tw.WriteHeader(&tar.Header{Name: "client/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		return err
	}
	for _, n := range []string{"vmlinuz", "initrd.img", "root.img", "client/docker"} {
		if err := tw.WriteHeader(&tar.Header{Name: n, Typeflag: tar.TypeReg, Mode: 0o644, Size: 4}); err != nil {
			return err
		}
		if _, err := tw.Write([]byte("data")); err != nil {
			return err
		}
	}
	return tw.Close()
}

// buildRig: a manager whose builds do what results says, one a call (the last again past the
// end), and remember whether each used the cache.
type buildRig struct {
	m       *chatvm.Manager
	mu      sync.Mutex
	noCache []bool
}

func newBuildRig(t *testing.T, results ...string) *buildRig {
	t.Helper()
	t.Cleanup(chatvm.SetProbeForTests(chatvm.Capability{Tier: chatvm.TierVM}))
	b := &buildRig{}
	exe, _ := os.Executable()
	m, err := chatvm.New(chatvm.Config{Dir: filepath.Join(t.TempDir(), "vm"), Program: exe, Units: chatvmtest.New(), IdleAfter: time.Hour, MemMB: 1024, CPUs: 1,
		Build: func(ctx context.Context, spec chatvm.BuildSpec, _ func(string)) error {
			b.mu.Lock()
			b.noCache = append(b.noCache, spec.NoCache)
			r := results[min(len(b.noCache), len(results))-1]
			b.mu.Unlock()
			switch r {
			case "ok":
				return writeGuestTar(spec.Out)
			case "zeros": // (a cache record a disk's write failure zeroed)
				return os.WriteFile(filepath.Join(spec.Out, "guest.tar"), make([]byte, 1<<20), 0o644)
			case "empty":
				return os.WriteFile(filepath.Join(spec.Out, "guest.tar"), nil, 0o644)
			case "garbage":
				return os.WriteFile(filepath.Join(spec.Out, "guest.tar"), []byte(strings.Repeat("not a tar archive ", 100)), 0o644)
			case "nokernel":
				f, _ := os.Create(filepath.Join(spec.Out, "guest.tar"))
				tw := tar.NewWriter(f)
				_ = tw.WriteHeader(&tar.Header{Name: "root.img", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
				_, _ = tw.Write([]byte("x"))
				_ = tw.Close()
				return f.Close()
			}
			return errors.New("docker build: exit status 1: network down")
		}})
	if err != nil {
		t.Fatal(err)
	}
	b.m = m
	return b
}

func (b *buildRig) calls() []bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]bool(nil), b.noCache...)
}

// A build from the cache whose image is damaged (zeros, empty, not a tar, a file missing) is
// built again once from scratch, which gives the image.
func TestBuildDamagedRetriesFromScratch(t *testing.T) {
	for _, damage := range []string{"zeros", "empty", "garbage", "nokernel"} {
		b := newBuildRig(t, damage, "ok")
		if err := b.m.Prepare(context.Background()); err != nil {
			t.Fatalf("%s: %v", damage, err)
		}
		if c := b.calls(); len(c) != 2 || c[0] || !c[1] {
			t.Fatalf("%s: builds (no cache) %v", damage, c)
		}
		if !b.m.ImageReady() {
			t.Fatalf("%s: no image", damage)
		}
	}
}

// Damaged from scratch too: one retry only, and the failure says what and that Try again
// builds from scratch; Try again does (one build, no cache). A build that fails (not a
// damaged image) isn't retried at once.
func TestBuildFailureSaysTryAgain(t *testing.T) {
	b := newBuildRig(t, "zeros", "zeros", "ok")
	err := b.m.Prepare(context.Background())
	if err == nil || !strings.HasPrefix(err.Error(), "the VM image build failed: the VM image's archive is zeros") ||
		!strings.HasSuffix(err.Error(), "Try again builds it from scratch") {
		t.Fatalf("%v", err)
	}
	if why := b.m.PrepareFailed(); why != err.Error() {
		t.Fatalf("shared item's reason %q", why)
	}
	if c := b.calls(); len(c) != 2 {
		t.Fatalf("builds %v", c)
	}
	b.m.RetryPrepare()
	if err := b.m.Prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c := b.calls(); len(c) != 3 || !c[2] {
		t.Fatalf("Try again: builds (no cache) %v", c)
	}

	b = newBuildRig(t, "fail")
	if err := b.m.Prepare(context.Background()); err == nil || !strings.Contains(err.Error(), "network down") {
		t.Fatalf("%v", err)
	}
	if c := b.calls(); len(c) != 1 || c[0] {
		t.Fatalf("a failed build: builds %v", c)
	}
}
