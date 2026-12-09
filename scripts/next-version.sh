#!/bin/sh
# The next release's version, from the conventional commits since the last release tag.
#
#   scripts/next-version.sh [--bump auto|patch|minor|major] [--prerelease] [--notes FILE]
#
# Prints key=value lines for $GITHUB_OUTPUT:
#   version=1.1.0  tag=v1.1.0  previous=v1.0.0  bump=minor
# and, with --notes, writes the release notes (Breaking / Features / Fixes) to FILE.
# "Nothing to release" is not an error: version= and tag= are empty, bump=none, exit 0.
#
# Counted from the last *final* tag vX.Y.Z reachable from HEAD (-rc.N tags are not releases).
# No tag at all: the baseline is 0.1.0 and every commit counts. Merge commits are skipped (the
# commits they bring in are counted). Rules, docs/RELEASING.md:
#   breaking (type! or a BREAKING CHANGE: footer)  major from 1.0, minor before
#   feat                                          minor
#   fix perf refactor, and any other prefix       patch   (this log has desktop:, core:, none)
#   docs test style chore ci                      nothing to release
# --bump other than auto forces that bump, but only when there is at least one commit since the
# last release: so re-running a finished release always ends in "nothing to release".
# --prerelease makes X.Y.Z-rc.N (N = the highest existing rc of X.Y.Z + 1); a commit that
# already carries an rc of X.Y.Z is not released again.
set -eu
die() { echo "next-version.sh: $1" >&2; exit "${2:-1}"; }
bump=auto pre=false notes=/dev/null
while [ $# -gt 0 ]; do
  case "$1" in
    --bump) [ $# -ge 2 ] || die "--bump needs a value" 2; bump=$2; shift ;;
    --prerelease) pre=true ;;
    --notes) [ $# -ge 2 ] || die "--notes needs a file" 2; notes=$2; shift ;;
    *) die "unknown argument: $1 (usage: [--bump auto|patch|minor|major] [--prerelease] [--notes FILE])" 2 ;;
  esac
  shift
done
case "$bump" in auto|patch|minor|major) ;; *) die "--bump must be auto, patch, minor or major, not '$bump'" 2 ;; esac
git rev-parse --git-dir >/dev/null 2>&1 || die "not inside a git checkout"
[ "$(git rev-parse --is-shallow-repository)" = false ] || die "shallow clone: the commits since the last tag can't be counted (fetch-depth: 0)"

prev=$(git describe --tags --abbrev=0 --match 'v[0-9]*' --exclude '*-*' HEAD 2>/dev/null) || prev=
if [ -n "$prev" ]; then
  echo "$prev" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' || die "the last tag '$prev' isn't vMAJOR.MINOR.PATCH"
  base=${prev#v} range="$prev..HEAD"
else
  base=0.1.0 range=HEAD
fi
IFS=. read -r major minor patch <<EOF
$base
EOF

# One record per commit, oldest first: \036 sha \037 subject \037 body. awk prints the highest level
# (3 breaking, 2 feat, 1 patch, 0 none) and writes the notes.
: > "$notes"
level=$(git log --no-merges --reverse --format='%x1e%h%x1f%s%x1f%b' "$range" | awk -v notes="$notes" '
  BEGIN { RS = "\036"; FS = "\037"; max = -1 }
  NF >= 2 {
    sha = $1; subj = $2; type = ""; bang = 0
    if (match(subj, /^[A-Za-z]+(\([^)]*\))?!?:/)) {
      head = substr(subj, 1, RLENGTH); bang = (index(head, "!") > 0)
      type = tolower(head); sub(/[(!:].*/, "", type)
    }
    n = split($3, line, "\n")
    for (i = 1; i <= n; i++) if (line[i] ~ /^BREAKING[ -]CHANGE:/) bang = 1
    if (bang) l = 3
    else if (type == "feat") l = 2
    else if (type ~ /^(docs|test|style|chore|ci)$/) l = 0
    else l = 1
    if (l > max) max = l
    # the notes are a GitHub release body: "@name" would notify that user and "#123" link (and
    # cross-reference) an issue, so a zero-width space (an entity, invisible) follows each @ and #
    # (# first: the entity carries one)
    shown = subj; gsub(/#/, "#\\&#8203;", shown); gsub(/@/, "@\\&#8203;", shown)
    entry = "- " shown " (" sha ")"
    if (l == 3) b = b entry "\n"; else if (l == 2) f = f entry "\n"
    else if (l == 1 && type ~ /^(fix|perf)$/) x = x entry "\n"; else if (l == 1) o = o entry "\n"
  }
  END {
    sep = ""
    if (b != "") { printf "## Breaking\n\n%s", b > notes; sep = "\n" }
    if (f != "") { printf "%s## Features\n\n%s", sep, f > notes; sep = "\n" }
    if (x != "") { printf "%s## Fixes\n\n%s", sep, x > notes; sep = "\n" }
    if (o != "") { printf "%s## Other\n\n%s", sep, o > notes }
    print max
  }')

if [ "$level" -lt 0 ]; then kind=none        # no commits since the last release
elif [ "$bump" != auto ]; then kind=$bump
else case $level in 3) kind=minor; [ "$major" -lt 1 ] || kind=major ;; 2) kind=minor ;; 1) kind='patch' ;; *) kind=none ;; esac
fi
case $kind in
  major) next="$((major + 1)).0.0" ;;
  minor) next="$major.$((minor + 1)).0" ;;
  patch) next="$major.$minor.$((patch + 1))" ;;
  none) next= ;;
esac
if [ -n "$next" ] && [ "$pre" = true ]; then
  if [ -n "$(git tag --points-at HEAD -l "v$next-rc.*")" ]; then next='' kind=none
  else
    last=$(git tag -l "v$next-rc.*" | sed -n 's/^v.*-rc\.\([0-9][0-9]*\)$/\1/p' | sort -n | tail -n 1)
    next="$next-rc.$(( ${last:-0} + 1 ))"
  fi
fi
[ -n "$next" ] || echo "next-version.sh: nothing to release since ${prev:-the first commit}" >&2
printf 'version=%s\ntag=%s\nprevious=%s\nbump=%s\n' "$next" "${next:+v$next}" "$prev" "$kind"
