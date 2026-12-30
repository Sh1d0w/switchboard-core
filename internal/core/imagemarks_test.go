package core

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// imageMarks are the marks of each image Switchboard builds (images/<name>/Dockerfile): its
// stages' name prefix, and the variable its RUN steps run under.
var imageMarks = map[string]struct{ stage, env string }{
	"base":    {"sbbase-", "SBBASE_IMAGE=1"},
	"vm":      {"sbvm-", "SBVM_IMAGE=1"},
	"browser": {"sbweb-", "SBWEB_IMAGE=1"},
}

var heredoc = regexp.MustCompile(`<<-?["']?(\w+)["']?`)

// dockerfileLines are a Dockerfile's instructions, one a line: comments and here-documents'
// bodies left out, continued lines joined as Docker describes them.
func dockerfileLines(df string) []string {
	var out []string
	cur, end := "", ""
	for _, l := range strings.Split(df, "\n") {
		if end != "" {
			if strings.TrimSpace(l) == end {
				end = ""
			}
			continue
		}
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "#") || t == "" {
			continue
		}
		if head, ok := strings.CutSuffix(l, "\\"); ok {
			cur += head
			continue
		}
		cur += l
		if m := heredoc.FindStringSubmatch(cur); m != nil {
			end = m[1]
		}
		out = append(out, strings.TrimSpace(cur))
		cur = ""
	}
	return out
}

// uncoveredSteps are the steps of an image's Dockerfile whose build cache records
// switchboardBuildSteps wouldn't match as Docker describes them ("[sbvm-rootfs  6/10] COPY …",
// the number padded to its stage's count; "mount / from exec <shell> <command>"), or that have
// no mark of their own; steps is how many it read.
func uncoveredSteps(df, prefix, env string) (steps int, bad []string) {
	re := regexp.MustCompile(switchboardBuildSteps)
	type stage struct {
		name  string
		shell string
		lines []string // (what Docker counts: FROM of an image, RUN, COPY, ADD, WORKDIR)
	}
	var stages []*stage
	marked := `["/usr/bin/env", "` + env + `", "/bin/sh", "-c"]`
	for _, l := range dockerfileLines(df) {
		word, rest, _ := strings.Cut(l, " ")
		word, rest = strings.ToUpper(word), strings.TrimSpace(rest)
		if word == "FROM" {
			f := strings.Fields(rest)
			if len(f) == 0 {
				bad = append(bad, "a FROM without an image")
				continue
			}
			s := &stage{}
			if len(f) == 3 && strings.EqualFold(f[1], "AS") {
				s.name = f[2]
			}
			if !strings.HasPrefix(s.name, prefix) {
				bad = append(bad, "a stage without an "+prefix+"… name: "+l)
			}
			if f[0] != "scratch" {
				s.lines = append(s.lines, l)
			}
			stages = append(stages, s)
			continue
		}
		if word == "ARG" && len(stages) == 0 {
			continue
		}
		if len(stages) == 0 {
			bad = append(bad, "before a stage: "+l)
			continue
		}
		s := stages[len(stages)-1]
		switch word {
		case "SHELL":
			s.shell = rest
		case "RUN":
			steps++
			s.lines = append(s.lines, l)
			if s.shell != marked || strings.HasPrefix(rest, "[") { // (the exec form takes no SHELL)
				bad = append(bad, "a RUN not under SHELL "+marked+": "+l)
			} else if !re.MatchString("mount / from exec /usr/bin/env " + env + " /bin/sh -c x") {
				bad = append(bad, "not matched: "+l)
			}
		case "COPY", "ADD", "WORKDIR":
			steps++
			s.lines = append(s.lines, l)
		case "ARG", "ENV", "LABEL", "USER", "CMD", "ENTRYPOINT", "EXPOSE", "VOLUME", "STOPSIGNAL", "HEALTHCHECK": // (no record)
		default:
			bad = append(bad, "an instruction this test doesn't know: "+l)
		}
	}
	if len(stages) < 2 {
		bad = append(bad, "one stage only: Docker leaves its name out of its records")
	}
	for _, s := range stages {
		total := len(s.lines)
		for i, l := range s.lines {
			if strings.HasPrefix(l, "RUN ") || strings.HasPrefix(l, "FROM ") {
				continue
			}
			// (the stage's name and number alone: a mark, not the step's text, is what lasts)
			if d := fmt.Sprintf("[%s %*d/%d] ", s.name, len(fmt.Sprint(total)), i+1, total); !re.MatchString(d) {
				bad = append(bad, fmt.Sprintf("not matched: %s%s", d, l))
			}
		}
		for _, total := range []int{10, 99, 120} { // (a stage that grows: more padding)
			if d := fmt.Sprintf("[%s %*d/%d] ", s.name, len(fmt.Sprint(total)), 6, total); !re.MatchString(d) {
				bad = append(bad, "a padded step isn't matched: "+d)
			}
		}
	}
	return steps, bad
}

// Every step of every image Switchboard builds is found by Tidy and the hourly prune, whatever
// is added to it later: one that isn't would keep all the cache below it.
func TestImageStepsKeepTheirMarks(t *testing.T) {
	files, err := filepath.Glob("../../images/*/Dockerfile")
	if err != nil || len(files) != len(imageMarks) {
		t.Fatalf("images: %q (%v): each needs its marks in imageMarks and switchboardBuildSteps", files, err)
	}
	for _, f := range files {
		name := filepath.Base(filepath.Dir(f))
		m, ok := imageMarks[name]
		if !ok {
			t.Errorf("images/%s has no marks", name)
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		steps, bad := uncoveredSteps(string(b), m.stage, m.env)
		if steps == 0 {
			t.Errorf("images/%s: no step read", name)
		}
		for _, p := range bad {
			t.Errorf("images/%s/Dockerfile: its build cache would never be cleaned: %s", name, p)
		}
	}
}

// Projects' images are built on the base image and take its shell: the mark must not be in it,
// or a project's own steps would run, and be pruned, as Switchboard's.
func TestBaseImageEndsWithTheUsualShell(t *testing.T) {
	b, err := os.ReadFile("../../images/base/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	last := ""
	for _, l := range dockerfileLines(string(b)) {
		if strings.HasPrefix(l, "SHELL ") {
			last = l
		}
	}
	if last != `SHELL ["/bin/sh", "-c"]` {
		t.Errorf("the base image's last SHELL is %q", last)
	}
}

// uncoveredSteps does catch a step without its mark.
func TestUnmarkedImageStepIsCaught(t *testing.T) {
	b, err := os.ReadFile("../../images/base/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	m := imageMarks["base"]
	_, before := uncoveredSteps(string(b), m.stage, m.env)
	for _, add := range []string{
		"RUN echo new", // (after the SHELL that ends the file)
		"FROM ${NODE} AS sbbase-new\nRUN echo new",
		"FROM ${NODE} AS new\nCOPY a b",
		"FROM ${NODE}\nWORKDIR /work",
		"SHELL [\"/usr/bin/env\", \"SBBASE_IMAGE=1\", \"/bin/sh\", \"-c\"]\nRUN [\"/bin/true\"]",
	} {
		if _, bad := uncoveredSteps(string(b)+add+"\n", m.stage, m.env); len(bad) <= len(before) {
			t.Errorf("not caught: %q", add)
		}
	}
}

// commonBaseStep is the one step of earlier base images that isn't claimed: other projects have it.
const commonBaseStep = "mount / from exec /bin/sh -c apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/*"

// unmarkedBaseList is every step of the base images from before the marks, as Docker describes it.
func unmarkedBaseList(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("testdata/unmarked-base-steps.txt")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func isUnmarkedBaseStep(t *testing.T, desc string) bool {
	t.Helper()
	return desc != commonBaseStep && slices.Contains(unmarkedBaseList(t), desc)
}

// unmarkedBaseSteps finds what base images from before the marks left, but the common step.
func TestUnmarkedBaseStepsAreFound(t *testing.T) {
	re := regexp.MustCompile(switchboardBuildSteps)
	steps := unmarkedBaseList(t)
	if !slices.Contains(steps, commonBaseStep) {
		t.Error("the common step isn't in the list")
	}
	for _, d := range steps {
		if want := d != commonBaseStep; re.MatchString(d) != want {
			t.Errorf("matched %v, want %v: %q", !want, want, d)
		}
	}
}
