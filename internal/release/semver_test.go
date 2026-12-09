package release

import (
	"strings"
	"testing"
)

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want string
	}{
		{"0.2.0", "0.2.0", "same"},
		{"0.2.1", "0.2.0", "newer"},
		{"0.2.0", "0.10.0", "older"},
		{"0.2.0-rc.1", "0.2.0", "older"},
		{"0.2.1-dev.5+g1a2b3c4", "0.2.0", "newer"},
		{"0.2.1-dev.5+g1a2b3c4", "0.2.1", "older"},
		{"0.2.1-dev.5+g1a2b3c4", "0.2.1-dev.12+gabcdef0", "older"},
		{"0.2.0-rc.1.dev.3+g1", "0.2.0-rc.1", "newer"},
		{"0.2.0+build.1", "0.2.0+build.2", "same"},
		{"0.2.0-alpha", "0.2.0-1", "newer"},
		{"v0.2.0", "0.2.0", "same"},
		{"0.1.0.r142.g1e276b0", "0.1.0.r9.gabcdef0", "newer"},
		{"0.1.0.r142.g1e276b0.dirty", "0.2.0", "older"},
		{"0.2.0", "0.1.0.r900.g1e276b0", "newer"},
		{"dev", "0.2.0", "unknown"},
		{"none", "0.2.0", "unknown"},
		{"0.2", "0.2.0", "unknown"},
		{"01.2.3", "1.2.3", "unknown"},
	} {
		if got := CompareWord(c.a, c.b); got != c.want {
			t.Errorf("%s vs %s: %s, want %s", c.a, c.b, got, c.want)
		}
	}
}

// Strict SemVer (review L1, L2): lower case only, no leading zeros in numbers, no empty
// identifiers, build metadata checked too; the r-number form only with plain digits before it.
func TestStrictVersions(t *testing.T) {
	for _, bad := range []string{
		"0.2.0-DEV", "0.2.0-Rc.1", "0.2.0-rc.01", "0.2.0-", "0.2.0-rc..1", "0.2.0+", "0.2.0+a..b", "0.2.0+G1",
		"00.2.0", "0.2.0-rc.1+", "0.2.0-r€", "1.2.3.4",
	} {
		if _, ok := parse(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
	for _, good := range []string{"0.2.0", "0.2.0-rc.1", "0.2.0-0", "0.2.0-x-y.7", "0.2.1-dev.5+g1a2b3c4.dirty", "0.2.0+007"} {
		if _, ok := parse(good); !ok {
			t.Errorf("%q didn't parse", good)
		}
	}
	// 0.2.0-rc.r5 is a pre-release, never an r-number build
	if p, ok := parse("0.2.0-rc.r5"); !ok || p.legacy != -1 {
		t.Errorf("0.2.0-rc.r5: %+v %v", p, ok)
	}
	if p, ok := parse("0.1.0.r142.g1e276b0"); !ok || p.legacy != 142 {
		t.Errorf("legacy: %+v %v", p, ok)
	}
	if _, ok := parse("0.1.0.r+5.gabc"); ok {
		t.Error("r+5 parsed")
	}
	for _, c := range []struct{ a, b, want string }{
		{"0.2.0-alpha.-1", "0.2.0-alpha.1", "newer"}, // "-1" is a word, above any number
		{"0.2.0-rc.10", "0.2.0-rc.9", "newer"},
		{"0.2.0-rc.99999999999999999999", "0.2.0-rc.100000000000000000000", "older"}, // no overflow
		{"0.2.0-alpha", "0.2.0-alpha.1", "older"},
		{"0.2.0-beta", "0.2.0-alpha.9", "newer"},
	} {
		if got := CompareWord(c.a, c.b); got != c.want {
			t.Errorf("%s vs %s: %s, want %s", c.a, c.b, got, c.want)
		}
	}
}

// Only an explicit development shape is permissive (review M4).
func TestIsDevBuild(t *testing.T) {
	for v, want := range map[string]bool{
		"dev": true, "0.2.1-dev.5+g1a2b3c4": true, "0.2.1-dev.5+g1a2b3c4.dirty": true, "0.2.0-rc.1.dev.3+g1a2b3c4": true,
		"0.2.0": false, "0.2.0-rc.1": false, "0.2.0+local": false, "0.2.0-rc.r5": false, "0.2.0-DEV": false,
		"0.1.0.r976.g97a78e4": false, "": false, "garbage": false, " dev": false, "v0.2.1-dev.1+g1": false,
		"0.2.0-devel": false, "0.2.0-x.dev2": false,
	} {
		if IsDevBuild(v) != want {
			t.Errorf("IsDevBuild(%q) != %v", v, want)
		}
	}
}

// Review S1: only a development build whose owner opted in takes unsigned updates; a release
// build ignores the opt-in.
func TestTakesUnsigned(t *testing.T) {
	for _, c := range []struct {
		build string
		optIn bool
		want  bool
	}{
		{"dev", true, true}, {"0.2.1-dev.5+g1a2b3c4", true, true},
		{"dev", false, false}, {"0.2.1-dev.5+g1a2b3c4", false, false},
		{"0.2.0", true, false}, {"0.2.0-rc.1", true, false}, {"0.2.0+local", true, false}, {"garbage", true, false},
	} {
		if got := TakesUnsigned(c.build, c.optIn); got != c.want {
			t.Errorf("TakesUnsigned(%q, %v) = %v", c.build, c.optIn, got)
		}
	}
	if m := UpdateMode("0.2.0", true); !strings.Contains(m, "only signed releases") {
		t.Errorf("a release build's mode with the flag: %s", m)
	}
	if m := UpdateMode("dev", false); !strings.Contains(m, "only signed releases") {
		t.Errorf("a development build's mode without the flag: %s", m)
	}
	if m := UpdateMode("dev", true); !strings.Contains(m, "unsigned too") {
		t.Errorf("a development build's mode with the flag: %s", m)
	}
}

func TestIsPrerelease(t *testing.T) {
	for v, want := range map[string]bool{
		"0.2.0-rc.1": true, "0.2.1-dev.5+g1a2b3c4": true, "0.2.0-rc.1.dev.3+g1a2b3c4": true,
		"0.2.0": false, "0.2.0+local": false, "0.1.0.r976.g97a78e4": false, "dev": false, "": false, "garbage": false,
	} {
		if IsPrerelease(v) != want {
			t.Errorf("IsPrerelease(%q) != %v", v, want)
		}
	}
}
