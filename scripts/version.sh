#!/bin/sh
# This build's version, the same for the app, the control plane, machines and the package:
# <VERSION>.r<commits>.g<commit>, with .dirty for uncommitted changes. A higher r is newer.
# The commit is always its first 7 characters (not `--short`, which grows with the clone's
# objects), so every full clone of a commit prints the same version.
#
# Without git history it fails rather than guess: set SB_VERSION to the version computed where
# the history is (a tarball, a distro build) and it is printed as is.
set -eu
if [ -n "${SB_VERSION:-}" ]; then
  # it needs its .r<commits> part, as the Android build does: everything that compares builds
  # (machines, setup-host, the app's update offer) reads the number after r
  case ".$SB_VERSION." in
    *.r[0-9]*.*) ;;
    *) echo "scripts/version.sh: SB_VERSION=$SB_VERSION has no .r<commits> part (expected like 0.1.0.r57.g1e276b0)" >&2; exit 1 ;;
  esac
  echo "$SB_VERSION"
  exit 0
fi
cd "$(dirname "$0")/.."
fail() {
  echo "scripts/version.sh: $1" >&2
  echo "  (or set SB_VERSION=<version> to build without git history)" >&2
  exit 1
}
v="$(cat VERSION)"
command -v git >/dev/null 2>&1 || fail "git is not installed; it numbers the build from the history"
git rev-parse --git-dir >/dev/null 2>&1 || fail "git can't read this checkout (not a clone? owned by another user: git config --global --add safe.directory $(pwd))"
[ "$(git rev-parse --show-toplevel)" = "$(pwd -P)" ] || fail "$(pwd) is not a git checkout of its own (it sits inside $(git rev-parse --show-toplevel))"
[ "$(git rev-parse --is-shallow-repository)" = false ] || fail "this is a shallow clone, so the commit count would be wrong: run git fetch --unshallow"
n="$(git rev-list --count HEAD)"
sha="$(git rev-parse HEAD | cut -c1-7)"
v="$v.r$n.g$sha"
[ -z "$(git status --porcelain --untracked-files=no)" ] || v="$v.dirty"
echo "$v"
