#!/bin/sh
# Tests for scripts/next-version.sh: each case builds a throwaway git repo in a temp dir.
# Run: scripts/next-version_test.sh  (prints one line per failure and a total; exit 1 on any failure)
set -eu
script="$(cd "$(dirname "$0")" && pwd)/next-version.sh"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/next-version-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT INT TERM
# isolated from the user's git config (signing, hooks, default branch) and from the clock
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_CEILING_DIRECTORIES="$tmp"
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.invalid GIT_AUTHOR_DATE='2026-01-01T00:00:00Z'
export GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.invalid GIT_COMMITTER_DATE='2026-01-01T00:00:00Z'
runs=0 fails=0

repo() { cd "$tmp" && git init -q -b main "$1" && cd "$1"; }  # a new repo, and cd into it
c() { if [ $# -ge 2 ]; then git commit -q --allow-empty -m "$1" -m "$2"; else git commit -q --allow-empty -m "$1"; fi; }
# Two commits as core's import makes them: GitHub's "Initial commit", the tree, the baseline tag.
imported() { repo "$1"; c "Initial commit"; c "chore: import the server and CLI from Sh1d0w/switchboard"; git tag v0.1.0; }

# expect NAME VERSION BUMP [ARGS...]: the script's version= and bump= lines
expect() {
  name=$1 want_v=$2 want_b=$3; shift 3; runs=$((runs + 1))
  out=$(sh "$script" "$@" 2>/dev/null) || { rc=$?; fails=$((fails + 1)); echo "FAIL $name: exit $rc"; return 0; }
  v=$(echo "$out" | sed -n 's/^version=//p') b=$(echo "$out" | sed -n 's/^bump=//p')
  if [ "$v" != "$want_v" ] || [ "$b" != "$want_b" ]; then
    fails=$((fails + 1)); echo "FAIL $name: got version=$v bump=$b, want version=$want_v bump=$want_b"
  fi
}
# expect_line NAME LINE [ARGS...]: one exact line of the output (previous=, tag=)
expect_line() {
  name=$1 want=$2; shift 2; runs=$((runs + 1))
  sh "$script" "$@" 2>/dev/null | grep -qx "$want" || { fails=$((fails + 1)); echo "FAIL $name: no line '$want'"; }
}
# expect_exit NAME CODE [ARGS...]
expect_exit() {
  name=$1 want=$2; shift 2; runs=$((runs + 1)); got=0
  sh "$script" "$@" >/dev/null 2>&1 || got=$?
  [ "$got" = "$want" ] || { fails=$((fails + 1)); echo "FAIL $name: exit $got, want $want"; }
}
# expect_notes NAME PATTERN...: each pattern (grep -E) found in the notes, in that order
expect_notes() {
  name=$1; shift; runs=$((runs + 1))
  sh "$script" --notes "$tmp/notes.md" >/dev/null 2>&1
  rest=$(cat "$tmp/notes.md")
  for p in "$@"; do
    line=$(printf '%s\n' "$rest" | grep -nE -- "$p" | head -n 1 | cut -d: -f1) || true
    [ -n "$line" ] || { fails=$((fails + 1)); echo "FAIL $name: '$p' not in order in:"; cat "$tmp/notes.md"; return 0; }
    rest=$(printf '%s\n' "$rest" | sed "1,${line}d")
  done
}

# --- no tags at all: the baseline is 0.1.0 and every commit counts
repo untagged; c "Initial commit"
expect "untagged, a commit without prefix" 0.1.1 patch
expect_line "untagged has no previous tag" "previous="
c "feat: first feature"
expect "untagged, feat" 0.2.0 minor
repo untagged-chore; c "chore: tooling"; c "docs: readme"
expect "untagged, only chore and docs" "" none

# --- core's import: "Initial commit" + the import commit, tagged v0.1.0
imported import-empty
expect "import, nothing after the tag" "" none
expect_line "import, previous is the baseline" "previous=v0.1.0"
expect_line "nothing to release has an empty tag" "tag="
imported import-fix; c "fix(api): a bug"
expect "import, then fix" 0.1.1 patch
expect "import, fix, --bump minor (the first release)" 0.2.0 minor --bump minor
imported import-feat; c "fix: a"; c "feat(cli): one binary"
expect "import, then feat" 0.2.0 minor
expect_line "import, then feat: tag" "tag=v0.2.0"
imported import-bang; c "refactor(core)!: rename switchboardd to swbctl"
expect "import, then breaking (!) before 1.0" 0.2.0 minor

# --- every type
for t in docs test style chore ci "chore(release)" "ci(lint)"; do
  imported "none-$t"; c "$t: something"
  expect "only $t" "" none
done
for t in fix perf refactor "perf(db)" desktop core build; do
  imported "patch-$t"; c "$t: something"
  expect "$t is a patch" 0.1.1 patch
done
imported patch-noprefix; c "Update README.md"
expect "no prefix is a patch" 0.1.1 patch
imported patch-mixed; c "docs: a"; c "desktop: b"; c "test: c"
expect "docs + desktop: + test" 0.1.1 patch
imported footer; c "fix: change the token format" "BREAKING CHANGE: old tokens stop working"
expect "BREAKING CHANGE footer before 1.0" 0.2.0 minor
imported footer-mid; c "fix: x" "it says BREAKING CHANGE: in the middle, not at a line start"
expect "BREAKING CHANGE not at a line start" 0.1.1 patch

# --- from 1.0
repo post1; c "feat: launch"; git tag v1.2.3
c "fix: a"; expect "1.x fix" 1.2.4 patch
c "feat: b"; expect "1.x feat" 1.3.0 minor
c "feat(api)!: c"; expect "1.x breaking (!)" 2.0.0 major
repo post1-footer; c "x"; git tag v1.0.0; c "perf: y" "BREAKING-CHANGE: z"
expect "1.x BREAKING-CHANGE footer" 2.0.0 major

# --- merge commits: the merge's own subject doesn't count, the commits it brings do
imported merge-feat; git checkout -q -b topic; c "feat: from a branch"
git checkout -q main; c "docs: on main"; git merge -q --no-ff -m "Merge branch 'topic'" topic
expect "merge brings a feat" 0.2.0 minor
expect_notes "merge subject not in the notes" '^## Features$' 'feat: from a branch'
runs=$((runs + 1)); ! grep -q Merge "$tmp/notes.md" || { fails=$((fails + 1)); echo "FAIL merge subject listed in the notes"; }
imported merge-docs; git checkout -q -b topic; c "docs: only docs"
git checkout -q main; c "test: on main"; git merge -q --no-ff -m "Merge pull request #7 from x/topic" topic
expect "merge of docs only" "" none

# --- --bump overrides
imported bump; c "fix: a"
expect "--bump auto" 0.1.1 patch --bump auto
expect "--bump minor over a fix" 0.2.0 minor --bump minor
expect "--bump major before 1.0 is 1.0.0" 1.0.0 major --bump major
imported bump-docs; c "docs: a"
expect "--bump patch with only docs" 0.1.1 patch --bump patch
imported bump-empty
expect "--bump minor with no commits" "" none --bump minor
expect_exit "--bump nonsense" 2 --bump huge
expect_exit "unknown argument" 2 --frobnicate

# --- pre-releases: X.Y.Z-rc.N, counted from the last final tag
imported rc; c "feat: a"
expect "first rc" 0.2.0-rc.1 minor --prerelease
git tag v0.2.0-rc.1
expect "the same commit again" "" none --prerelease
expect "a final release from the rc's commit" 0.2.0 minor
c "fix: b"
expect "second rc (rc tags aren't the base)" 0.2.0-rc.2 minor --prerelease
expect_line "rc's previous is the final tag" "previous=v0.1.0" --prerelease
git tag v0.2.0
expect "after the final tag" "" none
expect "after the final tag, --prerelease" "" none --prerelease

# --- notes
imported notes; c "fix: f1"; c "refactor(cli): r1"; c "feat: n1"; c "docs: d1"; c "feat!: b1"; c "core: u1"; c "perf: p1"
expect_notes "groups in order" '^## Breaking$' '^- feat!: b1 \([0-9a-f]+\)$' '^## Features$' '^- feat: n1 ' '^## Fixes$' '^- fix: f1 ' '^- perf: p1 ' '^## Other$' '^- refactor\(cli\): r1 ' '^- core: u1 '
runs=$((runs + 1)); ! grep -q 'docs: d1' "$tmp/notes.md" || { fails=$((fails + 1)); echo "FAIL docs listed in the notes"; }
# a release body on GitHub: "@name" would notify that user, "#123" link an issue (review S9)
imported notes-mentions; c "fix(cli): thanks @bob for #12"; c "feat: C# and a@b"
expect_notes "mentions and issue numbers escaped" '^## Features$' '^- feat: C#&#8203; and a@&#8203;b \(' '^## Fixes$' '^- fix\(cli\): thanks @&#8203;bob for #&#8203;12 \('
runs=$((runs + 1)); ! grep -Eq '@[a-z]|(^|[^&#])#[0-9]' "$tmp/notes.md" || { fails=$((fails + 1)); echo "FAIL a raw @ or # left in the notes:"; cat "$tmp/notes.md"; }
imported notes-empty; echo stale > "$tmp/notes.md"
sh "$script" --notes "$tmp/notes.md" >/dev/null 2>&1
runs=$((runs + 1)); [ ! -s "$tmp/notes.md" ] || { fails=$((fails + 1)); echo "FAIL nothing to release leaves old notes"; }

# --- refusals
repo badtag; c "x"; git tag v1.2; c "fix: y"
expect_exit "a v tag that isn't X.Y.Z" 1
imported shallow-src; c "fix: a"; c "fix: b"
git clone -q --depth 1 "file://$tmp/shallow-src" "$tmp/shallow" && cd "$tmp/shallow"
expect_exit "shallow clone" 1
cd "$tmp"; expect_exit "not a git checkout" 1

echo "next-version_test.sh: $((runs - fails))/$runs passed"
[ "$fails" -eq 0 ]
