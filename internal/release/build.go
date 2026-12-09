package release

import "strings"

// IsDevBuild says whether v, a build's version (core.Build), is a development build by its
// shape: "dev" (built without a version), or SemVer whose pre-release has a "dev" identifier, as
// scripts/version.sh makes them (0.2.1-dev.5+g1a2b3c4[.dirty], 0.2.0-rc.1.dev.3+g1a2b3c4).
//
// Only such a build can be permissive: a development server takes an unsigned update when its
// owner opted in (TakesUnsigned), a development machine takes its control plane's binary without
// a signature. Everything else needs a signed release: a release (0.2.0, 0.2.0-rc.1), and also
// any stamp of another shape (0.2.0+local, 0.2.0-rc.r5, 0.2.0-DEV, a build from before the split,
// anything unparsable). A stamp that isn't recognised is never taken for a development build.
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

// TakesUnsigned says whether a server of this build installs an update without a release
// signature: only a development build (IsDevBuild) whose owner opted in, `swbctl serve
// -allow-unsigned-updates` (the Makefile's `make start` passes it). A release build never does,
// flag or not; nor does a development build without the flag.
func TakesUnsigned(build string, optIn bool) bool {
	return optIn && IsDevBuild(build)
}

// UpdateMode is how a server of this build takes updates, for its startup log (optIn: started
// with -allow-unsigned-updates).
func UpdateMode(build string, optIn bool) string {
	switch {
	case TakesUnsigned(build, optIn):
		return "a development build (" + build + ") started with -allow-unsigned-updates: it installs any upload, unsigned too, from any caller"
	case IsDevBuild(build):
		return "a development build (" + build + "): it installs only signed releases (-allow-unsigned-updates lets it take builds of your own)"
	}
	return "build " + build + ": it installs only signed releases"
}

// FollowMode is how a machine of this build takes its control plane's binary, for its startup
// log (CheckFollow).
func FollowMode(build string) string {
	if IsDevBuild(build) {
		return "a development build (" + build + "): it takes its control plane's build, signed or not"
	}
	return "build " + build + ": it takes only a signed release, never older than itself"
}
