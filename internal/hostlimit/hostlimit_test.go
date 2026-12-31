package hostlimit

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBudget(t *testing.T) {
	for total, most := range map[uint64]float64{1: 0.5, 2: 1, 4: 2.5, 8: 6.5, 16: 14, 32: 28, 64: 56, 256: 248} {
		high, got := Budget(total * gib)
		if float64(got)/gib != most {
			t.Errorf("%d GB: a ceiling of %.2f GB, want %.2f", total, float64(got)/gib, most)
		}
		if high >= got || got-high > gib/2 || got-high > got/64 || high < got/2 {
			t.Errorf("%d GB: high %d, max %d", total, high, got)
		}
		if !ceilingHolds(got, total*gib) {
			t.Errorf("%d GB: its own ceiling doesn't hold", total)
		}
	}
	for _, most := range []uint64{0, 32 * gib, 64 * gib} { // (none; the memory shrank)
		if ceilingHolds(most, 32*gib) {
			t.Errorf("%d holds on 32 GB", most)
		}
	}
}

func TestParseMemory(t *testing.T) {
	for in, want := range map[string]uint64{"24G": 24 * gib, "24gb": 24 * gib, "2048M": 2 * gib, "1.5G": 3 * gib / 2, "75%": 24 * gib} {
		if got, err := ParseMemory(in, 32*gib); err != nil || got != want {
			t.Errorf("%s: %d %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "G", "24", "x%", "-1G", "NaNG", "0G", "100M", "32G", "31.5G", "100%", "1e99G"} {
		if got, err := ParseMemory(in, 32*gib); err == nil {
			t.Errorf("%q taken as %d", in, got)
		}
	}
}

// fake is a 32 GB computer; systemMax is what its systemd says of the slice.
func fake(t *testing.T, uid int, systemMax string) (Host, *[]string) {
	t.Helper()
	dir := t.TempDir()
	put(t, dir, "proc/meminfo", "MemTotal:       33554432 kB\nMemFree: 1 kB\n")
	put(t, dir, "cg/cgroup.controllers", "cpu memory\n")
	put(t, dir, "run/systemd/system/x", "")
	put(t, dir, "proc/self/oom_score_adj", "200")
	var ran []string
	h := Host{Cgroup: filepath.Join(dir, "cg"), Proc: filepath.Join(dir, "proc"), Run: filepath.Join(dir, "run"), UID: uid}
	h.Ctl = func(_ context.Context, args ...string) (string, error) {
		if args[0] == "show" {
			if systemMax == "" {
				return "", errors.New("no systemd")
			}
			return systemMax, nil
		}
		ran = append(ran, strings.Join(args, " "))
		return "", nil
	}
	return h, &ran
}

func put(t *testing.T, dir, name, text string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// What chats take is both slices' together, without what the kernel can drop at once; the
// ceiling is the system's where it has a slice.
func TestRead(t *testing.T) {
	h, _ := fake(t, 1000, "infinity")
	if u, ok := h.Read(); ok {
		t.Fatalf("no slice: %+v", u)
	}
	put(t, h.Cgroup, "switchboard.slice/memory.current", "5000\n")
	put(t, h.Cgroup, "switchboard.slice/memory.stat", "anon 1\ninactive_file 1000\n")
	put(t, h.Cgroup, "switchboard.slice/memory.max", "max\n")
	if u, ok := h.Read(); !ok || u != (Usage{Memory: 4000}) {
		t.Fatalf("the system's: %+v", u)
	}
	put(t, h.Cgroup, "user.slice/user-1000.slice/user@1000.service/switchboard.slice/memory.current", "300")
	put(t, h.Cgroup, "user.slice/user-1000.slice/user@1000.service/switchboard.slice/memory.max", "9000")
	if u, _ := h.Read(); u != (Usage{Memory: 4300}) { // (the containers have no ceiling)
		t.Fatalf("both: %+v", u)
	}
	put(t, h.Cgroup, "switchboard.slice/memory.max", "8000\n")
	if u, _ := h.Read(); u != (Usage{Memory: 4300, Max: 8000}) {
		t.Fatalf("both, limited: %+v", u)
	}
	if err := os.RemoveAll(filepath.Join(h.Cgroup, Slice)); err != nil {
		t.Fatal(err)
	}
	if u, ok := h.Read(); !ok || u != (Usage{Memory: 300, Max: 9000}) {
		t.Fatalf("the user's: %+v", u)
	}
}

func TestEnsure(t *testing.T) {
	const limits28 = "MemoryHigh=29595009024 MemoryMax=30064771072 CPUWeight=50"
	for _, c := range []struct {
		name      string
		uid       int
		systemMax string
		want      []string
	}{
		{"a user without a system ceiling", 1000, "infinity", []string{"--user set-property --runtime switchboard.slice " + limits28}},
		{"a user follows the system's", 1000, "17179869184", []string{"--user set-property --runtime switchboard.slice MemoryHigh=16911433728 MemoryMax=17179869184 CPUWeight=50"}},
		{"a ceiling from when there was more memory", 1000, "60129542144", []string{"--user set-property --runtime switchboard.slice " + limits28}},
		{"root", 0, "infinity", []string{"set-property switchboard.slice " + limits28 + " IOWeight=50"}},
		{"root keeps one set by hand", 0, "17179869184", nil},
	} {
		h, ran := fake(t, c.uid, c.systemMax)
		if err := h.ensure(context.Background()); err != nil || !slices.Equal(*ran, c.want) {
			t.Errorf("%s: %v %q, want %q", c.name, err, *ran, c.want)
		}
	}
	h, ran := fake(t, 1000, "")
	if err := h.ensure(context.Background()); err == nil || len(*ran) != 0 {
		t.Errorf("systemd didn't say, and %q ran", *ran)
	}
	if err := h.Setup(context.Background(), io.Discard, ""); err == nil || !strings.Contains(err.Error(), "root") {
		t.Errorf("a user set the system's: %v", err)
	}
}

// Setting up again keeps a ceiling set by hand; "auto" doesn't.
func TestSetup(t *testing.T) {
	for _, c := range []struct{ systemMax, memory, want string }{
		{"infinity", "", "30064771072"},
		{"17179869184", "", "17179869184"},
		{"60129542144", "", "30064771072"}, // (from when there was more memory)
		{"17179869184", "auto", "30064771072"},
		{"17179869184", "8G", "8589934592"},
	} {
		h, ran := fake(t, 0, c.systemMax)
		if err := h.Setup(context.Background(), io.Discard, c.memory); err != nil || len(*ran) != 1 || !strings.Contains((*ran)[0], " MemoryMax="+c.want+" ") {
			t.Errorf("%s, --memory %q: %v %q", c.systemMax, c.memory, err, *ran)
		}
	}
}

func TestProtectSelf(t *testing.T) {
	h, _ := fake(t, 0, "infinity")
	if got := h.ProtectSelf(); got != "-500" {
		t.Fatalf("%q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(h.Proc, "self/oom_score_adj")); string(b) != "-500" {
		t.Fatalf("wrote %q", b)
	}
	h.Proc = t.TempDir()
	if got := h.ProtectSelf(); got != "" {
		t.Fatalf("nothing to write to: %q", got)
	}
}

func TestNeedsSetup(t *testing.T) {
	for _, c := range []struct {
		uid       int
		systemMax string
		want      bool
	}{{1000, "infinity", true}, {1000, "17179869184", false}, {1000, "60129542144", true}, {1000, "", false}, {0, "infinity", false}} {
		h, _ := fake(t, c.uid, c.systemMax)
		if got := h.NeedsSetup(context.Background()); got != c.want {
			t.Errorf("uid %d, %q: %v", c.uid, c.systemMax, got)
		}
	}
	h, _ := fake(t, 1000, "infinity")
	h.Run = t.TempDir() // (no systemd)
	if h.NeedsSetup(context.Background()) {
		t.Error("asked for where it can't be set")
	}
}
