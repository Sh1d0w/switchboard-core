package core

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The VM image's definition (images/vm/Dockerfile) keeps its marks: every stage is named
// sbvm-…, every RUN runs under `env SBVM_IMAGE=1` (the stage's SHELL, before its first RUN),
// and switchboardBuildSteps matches each COPY's record as Docker describes it. Docker pads the
// step's number to its stage's count ("[sbvm-rootfs  6/10] COPY …", measured on Docker 29: a
// stage of 10 steps has two spaces before a one-digit number), so a stage that grows to 10
// steps needs the pattern widened, which this test says.
func TestVMImageDefinitionKeepsItsMarks(t *testing.T) {
	b, err := os.ReadFile("../../images/vm/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(switchboardBuildSteps)
	type stage struct {
		name    string
		steps   []string // (FROM of an image, RUN, COPY, ADD, WORKDIR: what Docker counts)
		marked  bool     // (its SHELL is env SBVM_IMAGE=1)
		scratch bool
	}
	var stages []*stage
	var cur *stage
	lines := strings.Split(strings.ReplaceAll(string(b), "\\\n", " "), "\n")
	for _, l := range lines {
		l = strings.TrimSpace(l)
		word, rest, _ := strings.Cut(l, " ")
		switch word {
		case "FROM":
			f := strings.Fields(rest)
			if len(f) != 3 || f[1] != "AS" || !strings.HasPrefix(f[2], "sbvm-") {
				t.Fatalf("a stage without an sbvm-… name: %q", l)
			}
			cur = &stage{name: f[2], scratch: f[0] == "scratch"}
			if !cur.scratch {
				cur.steps = append(cur.steps, l)
			}
			stages = append(stages, cur)
		case "SHELL":
			if cur != nil && rest == `["/usr/bin/env", "SBVM_IMAGE=1", "/bin/sh", "-c"]` {
				cur.marked = true
			}
		case "RUN":
			if cur == nil || !cur.marked {
				t.Fatalf("a RUN before its stage's SHELL (env SBVM_IMAGE=1): its build cache record would have no mark: %q", l)
			}
			if d := "mount / from exec /usr/bin/env SBVM_IMAGE=1 /bin/sh -c " + rest; !re.MatchString(d) {
				t.Fatalf("not matched: %q", d)
			}
			cur.steps = append(cur.steps, l)
		case "COPY", "ADD", "WORKDIR":
			if cur == nil {
				t.Fatalf("%q before a stage", l)
			}
			cur.steps = append(cur.steps, l)
		}
	}
	if len(stages) < 2 {
		t.Fatalf("stages: %d (a build of one stage has no stage names in its records)", len(stages))
	}
	copies := 0
	for _, s := range stages {
		total := len(s.steps)
		for i, l := range s.steps {
			if !strings.HasPrefix(l, "COPY ") && !strings.HasPrefix(l, "ADD ") {
				continue
			}
			copies++
			// (as BuildKit prints it: the number padded to the count's width)
			d := fmt.Sprintf("[%s %*d/%d] %s", s.name, len(fmt.Sprint(total)), i+1, total, l)
			if !re.MatchString(d) {
				t.Errorf("the build cache record of this step isn't matched as Switchboard's (it would never be cleaned): %q", d)
			}
		}
	}
	if copies == 0 {
		t.Fatal("no COPY read from the Dockerfile")
	}
	// a stage of 10 or more steps: its one-digit numbers are padded (measured on Docker 29)
	for _, s := range stages {
		for _, total := range []int{10, 99, 120} {
			d := fmt.Sprintf("[%s %*d/%d] COPY a b", s.name, len(fmt.Sprint(total)), 6, total)
			if !re.MatchString(d) {
				t.Errorf("a padded step's record isn't matched: %q", d)
			}
		}
	}
}
