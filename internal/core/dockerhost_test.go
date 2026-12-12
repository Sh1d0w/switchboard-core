package core

import (
	"errors"
	"strings"
	"testing"
)

// What a machine says of its Docker: each notice something Set up again fixes.
func TestDockerNotices(t *testing.T) {
	for _, tc := range []struct {
		h     DockerHost
		prune string
		want  []string
	}{
		{DockerHost{Version: "29.1.0", Source: "ce", LiveRestore: true}, "", nil},
		{DockerHost{Version: "26.1.5", Source: "distro", Package: "docker.io", LiveRestore: true}, "", []string{"Docker 26.1.5 is the distribution's (docker.io), older than Docker CE: Set up again installs Docker CE"}},
		{DockerHost{Version: "29.1.0", Source: "ce", Latest: "29.2.1", LiveRestore: true}, "", []string{"Docker 29.1.0: an update is available (29.2.1): Set up again"}},
		{DockerHost{Version: "29.1.0", Source: "ce"}, "", []string{"Docker's live-restore is off: chats stop whenever Docker restarts or updates. Set up again turns it on"}},
		{DockerHost{Version: "29.1.0", Source: "ce", Rootless: true}, "", nil},
		{DockerHost{Version: "29.1.0", Source: "other"}, "", nil},
		{DockerHost{Version: "27.5.1", Source: "distro", Package: "docker", LiveRestore: true}, "x", []string{"Docker 27.5.1 can't clean Switchboard's build cache (x), so it keeps growing: Set up again updates Docker"}},
	} {
		got := dockerNotices(&tc.h, tc.prune)
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("%+v: %q", tc.h, got)
		}
	}
}

func TestDockerPackageSource(t *testing.T) {
	for pkg, want := range map[string]string{"docker-ce": "ce", "docker.io": "distro", "moby-engine": "distro", "docker": "distro", "": "other", "podman-docker": "other"} {
		if got := packageSource(pkg); got != want {
			t.Errorf("%q: %q", pkg, got)
		}
	}
	for _, c := range [][2]string{{"29.1.2", "29.10.0"}, {"28.5.1", "29.0.0"}, {"29.1", "29.1.1"}} {
		if !versionLess(c[0], c[1]) || versionLess(c[1], c[0]) {
			t.Errorf("%s < %s", c[0], c[1])
		}
	}
	if versionLess("29.1.0", "29.1.0") {
		t.Error("equal")
	}
}

// A Docker whose BuildKit can't filter by description: said in words, once per reading.
func TestPruneFailure(t *testing.T) {
	defer notePrune(nil)
	notePrune(errors.New("docker builder: exit status 1: ERROR: rpc error: code = Unknown desc = failed to parse prune filters [description~==(/sb/x)]: filters: parse"))
	if got := pruneFailure(); got != "its build cache can't be filtered by description" {
		t.Fatalf("%q", got)
	}
	notePrune(nil)
	if pruneFailure() != "" {
		t.Fatal("not cleared")
	}
}
