package osutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	for _, body := range []string{"one", "two, longer"} {
		if err := WriteFile(p, strings.NewReader(body), 0o640); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		fi, _ := os.Stat(p)
		if err != nil || string(b) != body || fi.Mode().Perm() != 0o640 {
			t.Fatalf("%q %v %v", b, err, fi.Mode())
		}
	}
	// the mode is set, whatever the umask; nothing is left beside it
	if err := WriteFile(p, strings.NewReader("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o755 {
		t.Errorf("mode %v", fi.Mode())
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Errorf("left behind: %v", ents)
	}
	// a directory that doesn't exist: an error, nothing written
	if err := WriteFile(filepath.Join(dir, "no", "f"), strings.NewReader("x"), 0o600); err == nil {
		t.Error("wrote into a missing directory")
	}
}

func TestXDGDir(t *testing.T) {
	env := map[string]string{"XDG_DATA_HOME": "/srv/data", "XDG_CACHE_HOME": "relative/cache", "XDG_CONFIG_HOME": ""}
	get := func(k string) string { return env[k] }
	for _, c := range []struct{ name, want string }{
		{"XDG_DATA_HOME", "/srv/data"},
		{"XDG_CACHE_HOME", "/home/u/.cache"}, // relative: ignored (the spec)
		{"XDG_CONFIG_HOME", "/home/u/.cache"},
		{"XDG_RUNTIME_DIR", "/home/u/.cache"},
	} {
		if got := XDGDir(get, c.name, "/home/u/.cache"); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"user@host":       "user@host",
		"/a/b-c_d.e":      "/a/b-c_d.e",
		"https://x:7777/": "https://x:7777/",
		"":                "''",
		"~/x":             "'~/x'",
		"a b":             "'a b'",
		"it's":            `'it'\''s'`,
		"$(rm -rf /)":     "'$(rm -rf /)'",
	} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %s, want %s", in, got, want)
		}
	}
	// what sh makes of it is the original, every time
	for _, in := range []string{"a b", "it's", "$(x) `y` \\z \"q\" *", "~/x", "plain", "ünï", "\n"} {
		out, err := exec.Command("sh", "-c", "printf %s "+ShellQuote(in)).Output()
		if err != nil || string(out) != in {
			t.Errorf("sh read %q as %q (%v)", in, out, err)
		}
	}
}
