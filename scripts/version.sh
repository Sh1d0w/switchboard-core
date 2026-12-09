#!/bin/sh
# This build's version (SemVer), the one every binary is stamped with (core.Build):
#   a clean checkout of a release tag       1.0.0            (1.0.0-rc.1 at an rc tag)
#   anything else, after a release          1.0.1-dev.<n>+g<sha>[.dirty]
#   anything else, after a release candidate 1.0.0-rc.1.dev.<n>+g<sha>[.dirty]
# <n> counts the commits since the nearest tag, so a dev build sorts after that tag and before the
# next release (1.0.0-rc.1 < 1.0.0-rc.1.dev.3 < 1.0.0-rc.2 < 1.0.0 < 1.0.1-dev.1). That order
# matters: setup-host's `swbctl version --compare` keeps a newer install, and the app's update
# offer compares too. <sha> is always 7 characters (not --short, which grows with the clone), so
# every full clone of a commit prints the same version.
#
# No silent fallback: without git, history or a tag it fails. Where there is none (a tarball, a
# distro build), set SB_VERSION to the version computed where the history is; it must be SemVer.
set -eu
semver='^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-(0|[1-9][0-9]*|[0-9]*[a-z-][0-9a-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[a-z-][0-9a-z-]*))*)?(\+[0-9a-z-]+(\.[0-9a-z-]+)*)?$'
fail() {
  echo "scripts/version.sh: $1" >&2
  echo "  (or set SB_VERSION=<version> to build without git history)" >&2
  exit 1
}
if [ -n "${SB_VERSION:-}" ]; then
  # everything that orders builds (setup-host's version --compare, the app's update offer) parses it.
  # The whole value must match: grep matches line by line, so a value of several lines is refused
  # first (one good line would otherwise carry the rest into the build).
  nl='
'
  case $SB_VERSION in *"$nl"*) SB_VERSION=multi-line ;; esac
  printf '%s\n' "$SB_VERSION" | grep -Eq "$semver" || {
    echo "scripts/version.sh: SB_VERSION=$SB_VERSION isn't SemVer (expected like 1.0.0 or 1.0.1-dev.5+g1e276b0)" >&2
    exit 1
  }
  echo "$SB_VERSION"
  exit 0
fi
cd "$(dirname "$0")/.."
command -v git >/dev/null 2>&1 || fail "git is not installed; it numbers the build from the history"
git rev-parse --git-dir >/dev/null 2>&1 || fail "git can't read this checkout (not a clone? owned by another user: git config --global --add safe.directory $(pwd))"
[ "$(git rev-parse --show-toplevel)" = "$(pwd -P)" ] || fail "$(pwd) is not a git checkout of its own (it sits inside $(git rev-parse --show-toplevel))"
[ "$(git rev-parse --is-shallow-repository)" = false ] || fail "this is a shallow clone, so the commit count would be wrong: run git fetch --unshallow"
# .dirty: anything not committed, untracked files too (an untracked .go file is built in);
# ignored files (bin/, dist/) don't count. (Before 1.0.0 untracked files didn't count.)
dirty=
[ -z "$(git status --porcelain)" ] || dirty=.dirty

# The nearest tag; a final tag on the same commit as an rc wins (rc.1 promoted to 1.0.0).
tag=$(git describe --tags --abbrev=0 --match 'v[0-9]*' HEAD 2>/dev/null) ||
  fail "no release tag vX.Y.Z in this history (tags not fetched? run git fetch --tags)"
for t in $(git tag --points-at "$(git rev-parse "$tag^{commit}")" -l 'v[0-9]*'); do
  case $t in *-*) ;; *) tag=$t ;; esac
done
base=${tag#v}
case $base in *+*) fail "the tag $tag has build metadata (+...)" ;; esac
echo "$base" | grep -Eq "$semver" || fail "the tag $tag isn't vMAJOR.MINOR.PATCH[-pre]"
n=$(git rev-list --count "$tag..HEAD")
sha=$(git rev-parse HEAD | cut -c1-7)
if [ "$n" = 0 ] && [ -z "$dirty" ]; then
  v=$base                                                  # the release itself
else
  case $base in
    *-*) v="$base.dev.$n+g$sha$dirty" ;;                   # after an rc: 1.0.0-rc.1.dev.3
    *) v="${base%.*}.$((${base##*.} + 1))-dev.$n+g$sha$dirty" ;;  # after a release: the next patch
  esac
fi
echo "$v" | grep -Eq "$semver" || fail "worked out '$v', which isn't SemVer (a bad tag?)"
echo "$v"
