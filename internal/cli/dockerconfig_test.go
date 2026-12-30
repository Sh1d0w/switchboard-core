package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// swbctl docker-config live-restore: the settings with live-restore on, the rest kept in order;
// none is an empty object; settings that aren't JSON are an error and nothing is printed.
func TestDockerConfigLiveRestore(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "daemon.json")
	os.WriteFile(p, []byte(`{"log-driver": "local", "data-root": "/srv/d", "live-restore": false}`), 0o644)
	code, out, errs := runMain(t, "docker-config", "live-restore", p)
	if code != 0 || out != "{\n  \"log-driver\": \"local\",\n  \"data-root\": \"/srv/d\",\n  \"live-restore\": true\n}\n" {
		t.Fatalf("%d %q %q", code, out, errs)
	}
	code, out, _ = runMain(t, "docker-config", "live-restore", filepath.Join(dir, "none.json"))
	if code != 0 || out != "{\n  \"live-restore\": true\n}\n" {
		t.Fatalf("none: %d %q", code, out)
	}
	os.WriteFile(p, []byte(`{"live-restore": true}`), 0o644)
	code, out, errs = runMain(t, "docker-config", "dns", p)
	if code != 0 || out != "{\n  \"live-restore\": true,\n  \"dns\": [\n    \"8.8.8.8\",\n    \"8.8.4.4\"\n  ]\n}\n" {
		t.Fatalf("dns: %d %q %q", code, out, errs)
	}
	os.WriteFile(p, []byte(`{"log-driver": "local",, }`), 0o644)
	code, out, errs = runMain(t, "docker-config", "live-restore", p)
	if code == 0 || out != "" || !strings.Contains(errs, "isn't readable") {
		t.Fatalf("not JSON: %d %q %q", code, out, errs)
	}
}
