package core

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// On this computer's Docker: a build's records matched by description go, by Docker's filter
// where its buildx has one and by listing and ids where it hasn't (both ways tried here), and
// another build's records stay. (Its own steps only, named by a token: other work's cache on
// the same Docker is never touched.)
func TestPruneBuildCacheOnDocker(t *testing.T) {
	needDocker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, listed := range []bool{false, true} {
		tok := fmt.Sprintf("sbprune%d", time.Now().UnixNano())
		build := func(lines ...string) {
			t.Helper()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM busybox:1.37\n"+strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, "docker", "build", "-q", dir)
			cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("build: %v: %s", err, out)
			}
			img := strings.TrimSpace(string(out))
			t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", img).Run() })
		}
		build("RUN echo "+tok+"-a > /a", "RUN echo "+tok+"-b > /b")
		build("RUN echo other-" + tok + " > /c")
		has := func(s string) bool {
			t.Helper()
			out, err := docker(ctx, "buildx", "du", "--verbose")
			if err != nil {
				t.Skipf("skipped: no buildx here (%v)", err)
			}
			return strings.Contains(out, s)
		}
		if !has(tok+"-a") || !has(tok+"-b") {
			t.Fatalf("listed %v: the build's records aren't listed", listed)
		}
		var err error
		if listed {
			_, err = pruneListed(ctx, tok+"-[ab]", 0, time.Now())
		} else {
			_, err = pruneMatching(ctx, tok+"-[ab]", 0)
		}
		if err != nil {
			t.Fatalf("listed %v: %v", listed, err)
		}
		if has(tok+"-a") || has(tok+"-b") {
			t.Fatalf("listed %v: the matching records are still there", listed)
		}
		if !has("other-" + tok) {
			t.Fatalf("listed %v: another build's record went too", listed)
		}
		// (a day: nothing this new goes)
		if _, err := pruneMatching(ctx, "other-"+tok, buildCacheAge); err != nil || !has("other-"+tok) {
			t.Fatalf("listed %v: a day's age: %v", listed, err)
		}
		_, _ = pruneListed(ctx, "other-"+tok, 0, time.Now())
	}
}

// The VM image's marks (images/vm: RUN under `env SBVM_IMAGE=1`, stages named sbvm-…) are in
// the descriptions this Docker's buildx lists, so switchboardBuildSteps finds its records, by
// the filter or the listing. (Only this test's records are pruned: the pattern is narrowed to
// its token.)
func TestVMImageMarksOnDocker(t *testing.T) {
	needDocker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tok := fmt.Sprintf("sbmark%d", time.Now().UnixNano())
	dir := t.TempDir()
	df := "FROM busybox:1.37 AS sbvm-pack\nSHELL [\"/bin/env\", \"SBVM_IMAGE=1\", \"/bin/sh\", \"-c\"]\nRUN echo " + tok + " > /out\n" +
		"FROM scratch AS sbvm-out\nCOPY --from=sbvm-pack /out /" + tok + "\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "docker", "build", "-q", "--output", "type=local,dest="+filepath.Join(dir, "out"), dir)
	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	out, err := docker(ctx, "buildx", "du", "--verbose")
	if err != nil {
		t.Skipf("skipped: no buildx here (%v)", err)
	}
	re := regexp.MustCompile(switchboardBuildSteps)
	var mine []string
	for _, r := range parseBuildxDU(out) {
		if strings.Contains(r.Description, tok) {
			mine = append(mine, r.Description)
			if !re.MatchString(r.Description) {
				t.Errorf("not Switchboard's by its marks: %q", r.Description)
			}
		}
	}
	if len(mine) < 2 {
		t.Fatalf("the build's records: %q", mine)
	}
	t.Logf("described as %q", mine)
	if _, err := pruneMatching(ctx, "(SBVM_IMAGE=1|sbvm-out).*"+tok, 0); err != nil {
		t.Fatal(err)
	}
	if out, _ := docker(ctx, "buildx", "du", "--verbose"); strings.Contains(out, tok) {
		t.Fatal("its records are still there")
	}
}
