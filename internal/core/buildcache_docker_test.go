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

// The images' marks (RUN under `env SBVM_IMAGE=1`, stages named sbvm-…; the base image's
// SBBASE_IMAGE=1, sbbase-…) are in the descriptions this Docker's buildx lists, so
// switchboardBuildSteps finds their records, by the filter or the listing. (Only this test's
// records are pruned: the pattern is narrowed to its token.)
func TestImageMarksOnDocker(t *testing.T) {
	needDocker(t)
	// Docker's filter parser takes the whole pattern (narrowed to a token nothing has: other test
	// processes build the images it matches on this Docker)
	t.Run("pattern", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if n, err := pruneMatching(ctx, switchboardBuildSteps+fmt.Sprintf("sbnone%d", time.Now().UnixNano()), 100*365*24*time.Hour); err != nil || n != 0 {
			t.Fatalf("freed %d: %v", n, err)
		}
	})
	t.Run("vm", func(t *testing.T) {
		testImageMarks(t, "(SBVM_IMAGE=1|sbvm-out).*", func(tok string) string {
			return "FROM busybox:1.37 AS sbvm-pack\nSHELL [\"/bin/env\", \"SBVM_IMAGE=1\", \"/bin/sh\", \"-c\"]\nRUN echo " + tok + " > /out\n" +
				"FROM scratch AS sbvm-out\nCOPY --from=sbvm-pack /out /" + tok + "\n"
		})
	})
	// (as the base image ends: a RUN, then a WORKDIR, which holds all of the stage's cache; of
	// two stages, as Docker leaves a single one's name out)
	t.Run("base", func(t *testing.T) {
		testImageMarks(t, "(SBBASE_IMAGE=1|sbbase-image).*", func(tok string) string {
			shell := "SHELL [\"/bin/env\", \"SBBASE_IMAGE=1\", \"/bin/sh\", \"-c\"]\n"
			return "FROM busybox:1.37 AS sbbase-gh\n" + shell + "RUN echo " + tok + " > /out\n" +
				"FROM busybox:1.37 AS sbbase-image\n" + shell + "COPY --from=sbbase-gh /out /" + tok + "-gh\nRUN test " + tok + " = " + tok + "\nWORKDIR /" + tok + "\nSHELL [\"/bin/sh\", \"-c\"]\n"
		})
	})
}

func testImageMarks(t *testing.T, own string, dockerfile func(tok string) string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tok := fmt.Sprintf("sbmark%d", time.Now().UnixNano())
	dir := t.TempDir()
	df := dockerfile(tok)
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
	if _, err := pruneMatching(ctx, own+tok, 0); err != nil {
		t.Fatal(err)
	}
	if out, _ := docker(ctx, "buildx", "du", "--verbose"); strings.Contains(out, tok) {
		t.Fatal("its records are still there")
	}
}

// On this computer's Docker: a build step's own text is printed in the listing as it is (a RUN
// with a here-document: measured on buildx 0.13 and 0.39), so it can read as a record of its
// own, here one whose "id" is a part of another build's record's id. Docker's id filter
// matches its value anywhere in an id, so a prune by that part would take the other record:
// it stays. (Only this test's records are matched: the pattern is its token.)
func TestForgedListingOnDocker(t *testing.T) {
	needDocker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tok := fmt.Sprintf("sbforge%d", time.Now().UnixNano())
	build := func(body string) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM busybox:1.37\n"+body+"\n"), 0o644); err != nil {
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
	list := func() []cacheRecord {
		t.Helper()
		out, err := docker(ctx, "buildx", "du", "--verbose")
		if err != nil {
			t.Skipf("skipped: no buildx here (%v)", err)
		}
		return parseBuildxDU(out)
	}
	other := func() string {
		for _, r := range list() {
			if strings.Contains(r.Description, "other-"+tok) {
				return r.ID
			}
		}
		return ""
	}
	build("RUN echo other-" + tok + " > /c")
	victim := other()
	if !cacheID.MatchString(victim) {
		t.Fatalf("the other build's record: %q", victim)
	}
	t.Cleanup(func() { _, _ = pruneListed(context.Background(), "other-"+tok, 0, time.Now()) })
	part := victim[5:17] // (never a whole id; long enough that a prune by it takes no third record)
	build("RUN <<EOF\necho forged-" + tok + "\ntrue <<X\nType:\tregular\n\nID:\t\t" + part + "\nDescription:\tforged-" + tok + "\nLast used:\t5 months ago\nX\nEOF")
	forged := false
	for _, r := range list() {
		forged = forged || r.ID == part
	}
	if !forged {
		t.Skip("skipped: this Docker's listing doesn't print a step's lines as they are")
	}
	for _, age := range []time.Duration{time.Hour, 0} {
		if _, err := pruneListed(ctx, "forged-"+tok, age, time.Now()); err != nil {
			t.Fatal(err)
		}
		if other() != victim {
			t.Fatalf("age %v: a prune steered by a build step's text took another build's record", age)
		}
	}
}
