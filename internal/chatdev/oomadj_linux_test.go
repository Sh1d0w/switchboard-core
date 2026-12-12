package chatdev

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The emulator (and what it starts) is the kernel's first choice in an out-of-memory kill;
// the launcher keeps its own score.
func TestStartOOMFirst(t *testing.T) {
	was, err := os.ReadFile("/proc/self/oom_score_adj")
	if err != nil {
		t.Skip("no /proc")
	}
	cmd := exec.Command("sh", "-c", "cat /proc/self/oom_score_adj; sh -c 'cat /proc/self/oom_score_adj'")
	var out strings.Builder
	cmd.Stdout = &out
	if err := startOOMFirst(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(out.String()); len(got) != 2 || got[0] != "1000" || got[1] != "1000" {
		t.Fatalf("the child's scores: %q", out.String())
	}
	if now, _ := os.ReadFile("/proc/self/oom_score_adj"); string(now) != string(was) {
		t.Fatalf("the launcher's score went from %q to %q", was, now)
	}
}
