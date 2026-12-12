package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		!strings.Contains(string(b), "exec c0ffee /sb/android/bin/adb -e shell") {
		t.Errorf("docker was asked:\n%s", b)
	}
	if _, err := DeviceRotation(context.Background(), "host1", "../x"); err == nil {
		t.Error("a bad chat id was asked for")
	}
}
