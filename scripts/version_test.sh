#!/bin/sh
# Tests for scripts/version.sh: each case builds a throwaway git repo in a temp dir with a copy of
# the script in its scripts/ (the script numbers the checkout it sits in).
# Run: scripts/version_test.sh  (prints one line per failure and a total; exit 1 on any failure)
set -eu
script="$(cd "$(dirname "$0")" && pwd)/version.sh"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/version-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT INT TERM
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_CEILING_DIRECTORIES="$tmp"
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.invalid GIT_AUTHOR_DATE='2026-01-01T00:00:00Z'
export GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.invalid GIT_COMMITTER_DATE='2026-01-01T00:00:00Z'
unset SB_VERSION
runs=0 fails=0

# a repo whose first commit holds scripts/version.sh and a tracked file
repo() {
  cd "$tmp" && git init -q -b main "$1" && cd "$1"
  mkdir scripts && cp "$script" scripts/ && echo a > file && git add . && git commit -q -m "Initial commit"
}
c() { git commit -q --allow-empty -m "$1"; }
sha7() { git rev-parse HEAD | cut -c1-7; }
# expect NAME WANT [VAR=value...]: the script's output in this checkout
expect() {
  name=$1 want=$2; shift 2; runs=$((runs + 1))
  got=$(env "$@" sh scripts/version.sh 2>/dev/null) || { rc=$?; fails=$((fails + 1)); echo "FAIL $name: exit $rc"; return 0; }
  if [ "$got" != "$want" ]; then fails=$((fails + 1)); echo "FAIL $name: got '$got', want '$want'"; fi
}
# expect_fail NAME [VAR=value...]: exit 1 with a message on stderr, nothing on stdout
expect_fail() {
  name=$1; shift; runs=$((runs + 1)); rc=0
  out=$(env "$@" sh scripts/version.sh 2>"$tmp/err") || rc=$?
  if [ "$rc" != 1 ] || [ -n "$out" ] || [ ! -s "$tmp/err" ]; then fails=$((fails + 1)); echo "FAIL $name: exit $rc, stdout '$out'"; fi
}

# --- releases
repo release; git tag v0.2.0
expect "at a release tag" 0.2.0
echo untracked > new-file
expect "an untracked file makes it dirty" "0.2.1-dev.0+g$(sha7).dirty"
rm new-file
echo ignored > .gitignore-me && printf '.gitignore-me\n.gitignore\n' > .gitignore
expect "ignored files don't" 0.2.0
rm .gitignore .gitignore-me
echo b > file
expect "at the tag with a change: dev .dirty" "0.2.1-dev.0+g$(sha7).dirty"
git checkout -q file

# --- dev builds
c "fix: a"; c "fix: b"; c "feat: c"
expect "3 commits after the tag" "0.2.1-dev.3+g$(sha7)"
s=$(sha7); runs=$((runs + 1)); [ ${#s} -eq 7 ] || { fails=$((fails + 1)); echo "FAIL sha isn't 7 characters"; }
echo c > file
expect "dirty dev build" "0.2.1-dev.3+g$(sha7).dirty"
git checkout -q file
repo post1; git tag v1.4.9; c "fix: a"
expect "patch is raised, not minor" "1.4.10-dev.1+g$(sha7)"
repo merges; git tag v0.2.0; git checkout -q -b topic; c "feat: x"
git checkout -q main; c "docs: y"; git merge -q --no-ff -m "Merge branch 'topic'" topic
expect "a merge counts every commit since the tag" "0.2.1-dev.3+g$(sha7)"

# --- release candidates
repo rc; git tag v0.1.0; c "feat: a"; git tag v0.2.0-rc.1
expect "at an rc tag" 0.2.0-rc.1
echo b > file
expect "at an rc tag with a change" "0.2.0-rc.1.dev.0+g$(sha7).dirty"
git checkout -q file
c "fix: b"; c "fix: c"
expect "after an rc: sorts between rc.1 and rc.2" "0.2.0-rc.1.dev.2+g$(sha7)"
git tag v0.2.0-rc.2; git tag v0.2.0
expect "an rc and the final tag on one commit" 0.2.0
c "fix: d"
expect "after a final tag that shares its commit with an rc" "0.2.1-dev.1+g$(sha7)"
repo rc-annotated; git tag v0.1.0; c "feat: a"; git tag -a -m rc v0.3.0-rc.1; git tag -a -m final v0.3.0
expect "annotated rc and final tags on one commit" 0.3.0
# describe prefers an annotated tag: the final (lightweight, as a GitHub release makes it) must still win
repo rc-mixed; git tag v0.1.0; c "feat: a"; git tag -a -m rc v0.4.0-rc.1; git tag v0.4.0
expect "annotated rc, lightweight final on one commit" 0.4.0

# --- SB_VERSION
repo override; git tag v0.2.0
expect "SB_VERSION release" 0.3.0 SB_VERSION=0.3.0
expect "SB_VERSION dev" "0.2.1-dev.5+g1e276b0.dirty" SB_VERSION=0.2.1-dev.5+g1e276b0.dirty
expect "SB_VERSION rc" 1.0.0-rc.2 SB_VERSION=1.0.0-rc.2
expect_fail "SB_VERSION old r form" SB_VERSION=0.1.0.r57.g1e276b0
expect_fail "SB_VERSION with a v" SB_VERSION=v0.2.0
expect_fail "SB_VERSION two parts" SB_VERSION=0.2
expect_fail "SB_VERSION leading zero" SB_VERSION=0.02.0
expect_fail "SB_VERSION of two lines" "SB_VERSION=0.2.0
0.2.0; rm -rf /"
expect_fail "SB_VERSION with a good second line" "SB_VERSION=garbage
0.2.0"
expect_fail "SB_VERSION upper case" SB_VERSION=0.2.0-RC.1
expect_fail "SB_VERSION pre-release leading zero" SB_VERSION=0.2.0-rc.01
expect "empty SB_VERSION is unset" 0.2.0 SB_VERSION=

# --- no silent fallback
repo untagged; c "fix: a"
expect_fail "no tags"
repo badtag; git tag v1.2; c "fix: a"
expect_fail "a tag that isn't X.Y.Z"
repo badtag-meta; git tag v1.2.0+build; c "fix: a"
expect_fail "a tag with build metadata"
repo leadzero; git tag v1.08.0; c "fix: a"
expect_fail "a tag with a leading zero"
repo shallow-src; git tag v0.2.0; c "fix: a"; c "fix: b"
git clone -q --depth 1 "file://$tmp/shallow-src" "$tmp/shallow" && cd "$tmp/shallow"
expect_fail "shallow clone"
mkdir -p "$tmp/nogit/scripts" && cp "$script" "$tmp/nogit/scripts/" && cd "$tmp/nogit"
expect_fail "no git history (a tarball)"
expect "a tarball with SB_VERSION" 0.2.0 SB_VERSION=0.2.0
repo outer; mkdir -p inner/scripts && cp "$script" inner/scripts/ && cd inner
expect_fail "a folder inside another checkout"

echo "version_test.sh: $((runs - fails))/$runs passed"
[ "$fails" -eq 0 ]
