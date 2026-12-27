package core

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPullProbeImage(t *testing.T) {
	for name, c := range map[string]struct{ inspect, pull, want string }{
		"already here": {"exit 0", "echo pulled anyway; exit 1", ""},
		"pulled":       {"exit 1", "exit 0", ""},
		"pull fails":   {"exit 1", "echo 'auth.docker.io: unexpected EOF' >&2; exit 1", "docker pull " + dockerProbeImage + ": exit status 1: auth.docker.io: unexpected EOF"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\ncase \"$1\" in\nimage) " + c.inspect + " ;;\npull) " + c.pull + " ;;\n*) exit 64 ;;\nesac\n"
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			got := ""
			if err := pullProbeImage(); err != nil {
				got = err.Error()
			}
			if got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}
