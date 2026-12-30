package core

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// Plain `apt-get update` succeeds when it can't reach the mirror, and the build goes on
// without package lists.
func TestImagesStopWhenPackageListsFail(t *testing.T) {
	files, _ := filepath.Glob("../../images/*/Dockerfile")
	if len(files) < 3 {
		t.Fatalf("Dockerfiles: %v", files)
	}
	update := regexp.MustCompile(`(?m)^[^#\n]*?\bapt(?:-get)?\b[^&|;\n]*\bupdate\b[^&|;\\\n]*`)
	strict := regexp.MustCompile(`--error-on=any\b`)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		found := update.FindAllString(string(b), -1)
		if len(found) == 0 {
			t.Errorf("%s: no apt-get update read", f)
		}
		for _, l := range found {
			if !strict.MatchString(l) {
				t.Errorf("%s: %q without --error-on=any", f, l)
			}
		}
	}
}
