package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCappedLog(t *testing.T) {
	p := filepath.Join(t.TempDir(), "log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range []string{"one\n", "two\n", "three\n"} {
		if _, err := (cappedLog{f, 5}).Write([]byte(l)); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(p); string(b) != "three\n" {
		t.Errorf("the log: %q", b)
	}
}
