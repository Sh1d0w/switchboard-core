package core

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// apt's own error lines, as docker build prints them, and nothing else.
func TestAptError(t *testing.T) {
	for line, want := range map[string]string{
		"#7 3.512 E: Unable to locate package qml6-module-qtquick-effects":   "E: Unable to locate package qml6-module-qtquick-effects",
		"#7 0.9 E: Package 'x' has no installation candidate\r":              "E: Package 'x' has no installation candidate",
		"#7 0.336 Reading state information...E: Unable to locate package x": "E: Unable to locate package x",
		"#7 3.512 W: Some index files failed to download":                    "",
		"#7 3.512 Setting up E: fake":                                        "",
		"E: not from a build step":                                           "",
		"#7 DONE 3.6s":                                                       "",
	} {
		if got := aptError(line); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
}

// A bootstrap whose package install fails is a failed build, even when the script goes on
// (a failing command in a && chain doesn't stop set -e); Rebuild runs the script again.
func TestBootstrapBuildFailsOnAptErrors(t *testing.T) {
	needDocker(t)
	e := newTestEngine(t)
	baseImage(t, e)
	b := e.images
	pid := fmt.Sprintf("pj_apt%d", time.Now().UnixNano()%1_000_000_000) // (its own images: a run never reuses another's)
	t.Cleanup(func() {
		out, _ := exec.Command("docker", "images", "-q", "switchboard/p-"+pid).Output()
		for _, id := range strings.Fields(string(out)) {
			_ = exec.Command("docker", "rmi", "-f", id).Run()
		}
	})
	// (no apt-get update: a package that isn't there fails the same without lists, and a mirror's bad moment can't fail the test)
	script := "apt-get install -y --no-install-recommends no-such-package-sb && rm -rf /var/lib/apt/lists/*\necho went on"
	var out strings.Builder
	_, err := b.Project(context.Background(), ImageRequest{ProjectID: pid, Bootstrap: script}, func(l string) { out.WriteString(l + "\n") })
	if err == nil || !strings.Contains(err.Error(), "Unable to locate package no-such-package-sb") || !strings.Contains(err.Error(), "&&") {
		t.Fatalf("a failed install built, or failed another way: %v\n%s", err, out.String())
	}
	// a script that handles apt's errors itself says so, and builds
	handled := "# " + aptErrorsHandled + "\napt-get install -y no-such-package-sb || echo 'falling back'"
	var said strings.Builder
	if _, err := b.Project(context.Background(), ImageRequest{ProjectID: pid, Bootstrap: handled}, func(l string) { said.WriteString(l + "\n") }); err != nil {
		t.Errorf("a script that handles apt's errors: %v\n%s", err, said.String())
	}
	// Rebuild: the script runs again (no cached layer), so what it does shows in the log
	stamp := "date +%s%N > /sb/stamp"
	run := func(force bool) (string, string) {
		t.Helper()
		var log strings.Builder
		res, err := b.Project(context.Background(), ImageRequest{ProjectID: pid, Bootstrap: stamp, Force: force}, func(l string) { log.WriteString(l + "\n") })
		if err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("docker", "run", "--rm", res.Tag, "cat", "/sb/stamp").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out)), log.String()
	}
	first, _ := run(false)
	again, log := run(true)
	if first == again {
		t.Errorf("Rebuild replayed the cached script (stamp %s both times):\n%s", first, log)
	}
}
