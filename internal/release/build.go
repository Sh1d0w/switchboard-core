package release

import "strings"

// IsDevBuild says whether v, a build's version (core.Build), is a development build by its
// shape: "dev" (built without a version), or SemVer whose pre-release has a "dev" identifier, as
// scripts/version.sh makes them (0.2.1-dev.5+g1a2b3c4[.dirty], 0.2.0-rc.1.dev.3+g1a2b3c4).
//
// Only such a build is permissive: a development server takes an unsigned update, a development
// machine takes its control plane's binary without a signature. Everything else needs a signed
// release: a release (0.2.0, 0.2.0-rc.1), and also any stamp of another shape (0.2.0+local,
// 0.2.0-rc.r5, 0.2.0-DEV, a build from before the split, anything unparsable). A stamp that
// isn't recognised is never taken for a development build.
func IsDevBuild(v string) bool {
	if v == "dev" {
		return true
	}
	if v != strings.TrimSpace(v) || strings.HasPrefix(v, "v") {
		return false
	}
	p, ok := parse(v)
	if !ok || p.legacy >= 0 {
		return false
	}
	for _, id := range p.pre {
		if id == "dev" {
			return true
		}
	}
	return false
}

// UpdateMode is how a build takes updates, for the startup log: "development build: takes
// unsigned updates" or "release build: takes only signed releases".
func UpdateMode(build string) string {
	if IsDevBuild(build) {
		return "a development build (" + build + "): it takes unsigned updates and binaries"
	}
	return "build " + build + ": it takes only signed releases"
}
