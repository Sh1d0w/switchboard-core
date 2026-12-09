// Package release: Switchboard's releases. The version order (`swbctl version --compare`,
// setup-host.sh's "a newer install is kept"), the signed release manifest (manifest.go,
// verify.go, keys.go), the downloads (source.go, fetch.go) and the atomic install (install.go):
// docs/RELEASING.md, docs/site/reference/versions.md.
package release

import (
	"strconv"
	"strings"
)

// Compare orders two versions: -1 when a is older than b, 0 the same, 1 newer. ok is false
// when either can't be ordered ("dev", "none", anything else unparsable).
//
// Understood: SemVer 2.0 (1.0.0, 1.0.1-dev.5+g1a2b3c4, 1.0.0-rc.1), ordered by its
// precedence (build metadata ignored); and the builds before the split, 0.1.0.r142.g1e276b0
// [.dirty], ordered by their commit count among themselves and as 0.1.0 against SemVer.
func Compare(a, b string) (cmp int, ok bool) {
	va, oka := parse(a)
	vb, okb := parse(b)
	if !oka || !okb {
		return 0, false
	}
	for i := range 3 {
		if va.core[i] != vb.core[i] {
			return sign(va.core[i] - vb.core[i]), true
		}
	}
	if va.legacy >= 0 && vb.legacy >= 0 {
		return sign(va.legacy - vb.legacy), true
	}
	// a release outranks its pre-releases
	switch {
	case len(va.pre) == 0 && len(vb.pre) == 0:
		return 0, true
	case len(va.pre) == 0:
		return 1, true
	case len(vb.pre) == 0:
		return -1, true
	}
	for i := 0; i < len(va.pre) && i < len(vb.pre); i++ {
		if c := comparePre(va.pre[i], vb.pre[i]); c != 0 {
			return c, true
		}
	}
	return sign(len(va.pre) - len(vb.pre)), true
}

type version struct {
	core   [3]int
	pre    []string
	legacy int // the r number of a 0.1.0.rN.gSHA build, -1 otherwise
}

func parse(s string) (version, bool) {
	v := version{legacy: -1}
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if s == "" {
		return v, false
	}
	parts := strings.Split(s, ".")
	// 0.1.0.r142.g1e276b0[.dirty]: only with MAJOR.MINOR.PATCH plain digits before it (so a
	// pre-release such as 0.2.0-rc.r5 is never read as one). Kept for the migration from
	// pre-1.0 builds.
	if len(parts) >= 4 && allDigits(parts[2]) && len(parts[3]) > 1 && parts[3][0] == 'r' && allDigits(parts[3][1:]) {
		n, err := strconv.Atoi(parts[3][1:])
		if err != nil {
			return v, false
		}
		v.legacy = n
		parts = parts[:3]
		s = strings.Join(parts, ".")
	}
	s, build, hasBuild := strings.Cut(s, "+")
	if hasBuild && !identifiers(build, false) {
		return v, false
	}
	core, pre, hasPre := strings.Cut(s, "-")
	nums := strings.Split(core, ".")
	if len(nums) != 3 {
		return v, false
	}
	for i, n := range nums {
		if !numeric(n) {
			return v, false
		}
		x, err := strconv.Atoi(n)
		if err != nil {
			return v, false
		}
		v.core[i] = x
	}
	if hasPre {
		if !identifiers(pre, true) {
			return v, false
		}
		v.pre = strings.Split(pre, ".")
	}
	return v, true
}

// identifiers checks a pre-release or build part: dot-separated, none empty, each of [0-9a-z-]
// (lower case only, so a version is spelt one way: 0.2.0-DEV is no version); a numeric
// pre-release identifier has no leading zero (SemVer 2.0 §9; build metadata may).
func identifiers(s string, pre bool) bool {
	for _, id := range strings.Split(s, ".") {
		if id == "" {
			return false
		}
		for _, c := range id {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c == '-') {
				return false
			}
		}
		if pre && allDigits(id) && !numeric(id) {
			return false
		}
	}
	return true
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// numeric: a SemVer number, digits without a leading zero.
func numeric(s string) bool { return allDigits(s) && (len(s) == 1 || s[0] != '0') }

// comparePre orders two pre-release identifiers (SemVer 2.0 §11): numbers by value, a number
// below a word, words in ASCII order.
func comparePre(a, b string) int {
	na, nb := allDigits(a), allDigits(b)
	switch {
	case na && nb:
		if len(a) != len(b) { // (no leading zeros: the longer is the larger, and no overflow)
			return sign(len(a) - len(b))
		}
		return strings.Compare(a, b)
	case na:
		return -1 // numeric identifiers have lower precedence
	case nb:
		return 1
	}
	return strings.Compare(a, b)
}

func sign(x int) int {
	switch {
	case x < 0:
		return -1
	case x > 0:
		return 1
	}
	return 0
}

// CompareWord is `swbctl version --compare A B`'s answer: "older", "same" or "newer" (A
// against B), or "unknown" when they can't be ordered.
func CompareWord(a, b string) string {
	c, ok := Compare(a, b)
	switch {
	case !ok:
		return "unknown"
	case c < 0:
		return "older"
	case c > 0:
		return "newer"
	}
	return "same"
}

// IsPrerelease says whether v is SemVer with a pre-release part (0.2.0-rc.1, and development
// builds such as 0.2.1-dev.5+g1a2b3c4). A release (0.2.0), a build from before the split and
// anything unparsable are not.
func IsPrerelease(v string) bool {
	p, ok := parse(v)
	return ok && p.legacy < 0 && len(p.pre) > 0
}

// IsRelease says whether v names a release: SemVer with no build metadata and no "dev"
// pre-release identifier. 1.0.0 and 1.0.0-rc.1 are; a development build (1.0.1-dev.5+g1a2b3c4,
// 1.0.0-rc.1.dev.3+g1a2b3c4, anything .dirty), "dev", a build from before the split
// (0.1.0.r976.g1e276b0) and anything unparsable are not. Only releases are downloaded, and a
// release-build server installs only signed releases (CheckUpdate).
func IsRelease(v string) bool {
	if v == "" || strings.HasPrefix(v, "v") {
		return false
	}
	for _, c := range v { // (it goes into paths and URLs: nothing else may pass)
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c == '.' || c == '-') {
			return false
		}
	}
	p, ok := parse(v)
	if !ok || p.legacy >= 0 {
		return false
	}
	for _, id := range p.pre {
		if id == "dev" {
			return false
		}
	}
	return true
}
