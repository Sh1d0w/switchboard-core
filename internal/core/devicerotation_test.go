package core

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sh1d0w/switchboard-core/internal/chatdev"
)

// DeviceRotation asks the chat's container (found by its thread and host labels) and reads
// only a rotation out of what comes back.
func TestDeviceRotation(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	answer := filepath.Join(dir, "answer")
	script := `#!/bin/sh
echo "$*" >> ` + log + `
case "$1" in
ps) echo c0ffee; echo beef ;;
exec) cat ` + answer + ` ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for in, want := range map[string]int{
		"    mCurrentRotation=ROTATION_90\n":                        1,
		"mCurrentRotation=ROTATION_270":                             3,
		"mCurrentRotation=ROTATION_0":                               0,
		"mCurrentRotation=ROTATION_7":                               -1,
		"garbage":                                                   -1,
		strings.Repeat("x", 8000) + "mCurrentRotation=ROTATION_180": -1, // (past the 4 KB read)
	} {
		if err := os.WriteFile(answer, []byte(in), 0o600); err != nil {
			t.Fatal(err)
		}
		r, err := DeviceRotation(context.Background(), "host1", "tchat000001")
		if want < 0 && err == nil || want >= 0 && (err != nil || r != want) {
			t.Errorf("%.30q: %d %v, want %d", in, r, err, want)
		}
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "ps -q --filter label=switchboard.thread=tchat000001 --filter label=switchboard.host=host1") ||
		!strings.Contains(string(b), "exec c0ffee sh -c") || !strings.Contains(string(b), "/sb/android/bin/adb -e shell dumpsys window displays") {
		t.Errorf("docker was asked:\n%s", b)
	}
	if _, err := DeviceRotation(context.Background(), "host1", "../x"); err == nil {
		t.Error("a bad chat id was asked for")
	}
}

// A hung adb in the chat's container ends by itself within 2 s (a killed docker exec would
// leave it there): the stand-in docker runs the command as the container would.
func TestDeviceRotationHungAdb(t *testing.T) {
	dir := t.TempDir()
	pidf := filepath.Join(dir, "adb.pid")
	adb := filepath.Join(dir, "adb")
	if err := os.WriteFile(adb, []byte("#!/bin/sh\necho $$ > "+pidf+"\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
case "$1" in
ps) echo c0ffee ;;
exec) shift 2; exec "$@" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	old := rotationAdb
	rotationAdb = adb
	defer func() { rotationAdb = old }()
	t0 := time.Now()
	if _, err := DeviceRotation(context.Background(), "host1", "tchat000001"); err == nil {
		t.Fatal("a hung adb answered")
	}
	if d := time.Since(t0); d > chatdev.RotationBound+2*time.Second {
		t.Fatalf("took %v", d)
	}
	b, err := os.ReadFile(pidf)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	time.Sleep(100 * time.Millisecond)
	if pid <= 0 || syscall.Kill(pid, 0) == nil {
		t.Fatalf("the hung adb (%d) is still there", pid)
	}
}

// A quick answer comes back at once: the 4 s bound's sleep doesn't hold the question (docker
// exec waits for every holder of its output; measured, a sleep left holding it made each
// question 2 s long and held the chat's own adb back).
func TestDeviceRotationQuickAnswer(t *testing.T) {
	dir := t.TempDir()
	adb := filepath.Join(dir, "adb")
	if err := os.WriteFile(adb, []byte("#!/bin/sh\necho '      mCurrentRotation=ROTATION_90'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncase \"$1\" in\nps) echo c0ffee ;;\nexec) shift 2; exec \"$@\" ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	old := rotationAdb
	rotationAdb = adb
	defer func() { rotationAdb = old }()
	t0 := time.Now()
	r, err := DeviceRotation(context.Background(), "host1", "tchat000001")
	if err != nil || r != 1 {
		t.Fatalf("%d %v", r, err)
	}
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("a quick answer took %v", d)
	}
}
