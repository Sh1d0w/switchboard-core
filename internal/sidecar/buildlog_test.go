package sidecar

import (
	"strings"
	"testing"
)

func TestBuildLogLeadsWithTheCause(t *testing.T) {
	const aptDNS = "E: Failed to fetch http://deb.debian.org/debian/dists/trixie/InRelease  Temporary failure resolving 'deb.debian.org'"
	for _, c := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"apt, its second error dropped", []string{"#7 7.429   Temporary failure resolving 'deb.debian.org'", "#7 7.437 " + aptDNS, "#7 7.437 E: Some index files failed to download.", "x", "y"}, aptDNS + "|x|y"},
		{"behind apt's progress", []string{"#9 1.2 Building dependency tree... E: Unable to locate package curl\r", "x", "y"}, "E: Unable to locate package curl|x|y"},
		{"curl", []string{"#8 0.4 curl: (6) Could not resolve host: github.com", "x", "y"}, "curl: (6) Could not resolve host: github.com|x|y"},
		{"none", []string{"#1 DONE 0.0s", "#2 0.1 NOTE: fine", "x", "y"}, "x|y"},
		{"short", []string{"x"}, "x"},
	} {
		b := BuildLog{Keep: 2}
		for _, l := range c.lines {
			b.Add(l)
		}
		if got := b.Join("|"); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if s := (&BuildLog{Keep: 2}).Join("|"); strings.TrimSpace(s) != "" {
		t.Errorf("empty: %q", s)
	}
}
