package chatweb

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The reaper takes the end of an orphan that became the launcher's child, and leaves its own
// child's to its Wait. Run in a process of its own (a subreaper there stands for pid 1).
func TestReaperTakesOnlyOrphans(t *testing.T) {
	if os.Getenv("SB_REAPER_TEST") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestReaperTakesOnlyOrphans$", "-test.v")
		cmd.Env = append(os.Environ(), "SB_REAPER_TEST=1")
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "--- SKIP") {
			skipOrFail(t, string(out))
		}
		if err != nil || !strings.Contains(string(out), "--- PASS") {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Skip("no subreaper here:", err) // (the parent test decides whether that may be)
	}
	r := newReaper()
	own := exec.Command("sh", "-c", "sleep 0.3; exit 7")
	done, err := r.start(func() (int, error) {
		if err := own.Start(); err != nil {
			return 0, err
		}
		return own.Process.Pid, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// sh starts a sleep and ends: the sleep is an orphan, ours
	out, err := exec.Command("sh", "-c", "sleep 0.2 >/dev/null 2>&1 & echo $!").Output()
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	stat := filepath.Join("/proc", strconv.Itoa(orphan), "stat")
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		s, ppid, ok := procStat(stat)
		if ok && s == 'Z' && ppid == os.Getpid() {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("no zombie: %c %d %v", s, ppid, ok)
		}
	}
	time.Sleep(300 * time.Millisecond) // (its own child has ended too, unwaited)
	r.reap()
	if _, err := os.Stat(stat); !os.IsNotExist(err) {
		t.Errorf("the orphan is still there: %v", err)
	}
	err = own.Wait()
	done()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 7 {
		t.Errorf("its own child's end was taken: %v", err)
	}
}

// skipOrFail skips a test that can't run here. On GitHub's runners it can and must (go test
// says nothing of a skip, so a run that tested nothing would look like one that passed).
func skipOrFail(t *testing.T, why string) {
	t.Helper()
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		t.Fatal("this run must not skip this test: ", why)
	}
	t.Skip(why)
}

func TestProcStat(t *testing.T) {
	dir := t.TempDir()
	for text, want := range map[string]string{
		"123 (sh) Z 1 123 123 0":   "Z 1",
		"124 (a) b) c) S 77 1 1 0": "S 77",
		"125 (no close S 1":        "",
		"126 (x) ZZ 1":             "",
		"127 (x) R notanumber":     "",
		"128 (we ird\n) T 4 0":     "T 4",
	} {
		p := filepath.Join(dir, "stat")
		os.WriteFile(p, []byte(text), 0o600)
		s, ppid, ok := procStat(p)
		got := ""
		if ok {
			got = string(s) + " " + strconv.Itoa(ppid)
		}
		if got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}

// The /proc check: another cgroup's process whose root opens is a door; the unit's own, or
// one whose root is refused, isn't.
func TestProcClosed(t *testing.T) {
	proc := t.TempDir()
	own := []byte("0::/system.slice/sb-web-c1.service\n")
	mk := func(pid, cgroup string, root bool) {
		os.MkdirAll(filepath.Join(proc, pid), 0o755)
		if cgroup != "" {
			os.WriteFile(filepath.Join(proc, pid, "cgroup"), []byte(cgroup), 0o644)
		}
		if root {
			os.MkdirAll(filepath.Join(proc, pid, "root"), 0o755)
		}
	}
	mk("1", string(own), true)
	mk("40", string(own), true)
	mk("41", "0::/system.slice/sb-web-c2.service\n", false) // (in sight, its root refused)
	mk("self", "", true)
	if err := procClosed(proc, own); err != nil {
		t.Fatal(err)
	}
	mk("42", "0::/system.slice/sb-web-c2.service\n", true)
	if err := procClosed(proc, own); err == nil || !strings.Contains(err.Error(), "pid 42") {
		t.Errorf("%v", err)
	}
	os.RemoveAll(filepath.Join(proc, "42"))
	os.MkdirAll(filepath.Join(proc, "43", "root"), 0o755) // (its cgroup unreadable)
	os.Mkdir(filepath.Join(proc, "43", "cgroup"), 0o755)
	if err := procClosed(proc, own); err == nil {
		t.Error("a process of no known cgroup, its root open, passed")
	}
}
