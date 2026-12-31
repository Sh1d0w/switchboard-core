package core

import (
	"context"
	"io"
	"os"
	"os/exec"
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

// A hung adb in the chat's container ends by itself after the bound (a killed docker exec would
// leave it there): the stand-in docker runs the command as the container would.
func TestDeviceRotationHungAdb(t *testing.T) {
	dir := t.TempDir()
	pidf, bound := filepath.Join(dir, "adb.pid"), filepath.Join(dir, "bound")
	rotationTools(t, dir, "echo $$ > "+pidf+"\nexec /bin/sleep 600\n",
		// (the bound's sleep: over as soon as the adb hangs)
		"echo $1 > "+bound+"\nuntil [ -s "+pidf+" ]; do /bin/sleep 0.01; done\n")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := DeviceRotation(ctx, "host1", "tchat000001"); err == nil {
		t.Fatal("a hung adb answered")
	}
	if ctx.Err() != nil {
		t.Fatal("the question didn't end itself")
	}
	if b, _ := os.ReadFile(bound); strings.TrimSpace(string(b)) != strconv.Itoa(int(chatdev.RotationBound/time.Second)) {
		t.Fatalf("it ends itself after %q s", b)
	}
	b, err := os.ReadFile(pidf)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if pid <= 0 || syscall.Kill(pid, 0) == nil { // (its shell waited for it: gone when the question returns)
		t.Fatalf("the hung adb (%d) is still there", pid)
	}
}

// A quick answer comes back at once: the 4 s bound's sleep doesn't hold the question (docker
// exec waits for every holder of its output; measured, a sleep left holding it made each
// question 2 s long and held the chat's own adb back). Here that sleep never ends by itself.
func TestDeviceRotationQuickAnswer(t *testing.T) {
	dir := t.TempDir()
	never := filepath.Join(dir, "never")
	if err := syscall.Mkfifo(never, 0o600); err != nil {
		t.Fatal(err)
	}
	rotationTools(t, dir, "echo '      mCurrentRotation=ROTATION_90'\n", "read x < "+never+"\n")
	if r, err := DeviceRotation(context.Background(), "host1", "tchat000001"); err != nil || r != 1 {
		t.Fatalf("%d %v", r, err)
	}
	// its output ends with it: nothing it leaves behind holds it open
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cmd := exec.Command(rotationCmd()[0], rotationCmd()[1:]...)
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	r.SetReadDeadline(time.Now().Add(20 * time.Second))
	if b, err := io.ReadAll(r); err != nil || !strings.Contains(string(b), "ROTATION_90") {
		t.Fatalf("%q %v", b, err)
	}
}

// rotationTools puts stand-ins first on the PATH: a docker whose exec runs the command here,
// the chat's adb, and the sleep the question's bound counts with.
func rotationTools(t *testing.T, dir, adb, sleep string) {
	t.Helper()
	for name, script := range map[string]string{
		"docker": "case \"$1\" in\nps) echo c0ffee ;;\nexec) shift 2; exec \"$@\" ;;\nesac\n",
		"adb":    adb,
		"sleep":  sleep,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	old := rotationAdb
	rotationAdb = filepath.Join(dir, "adb")
	t.Cleanup(func() { rotationAdb = old })
}
