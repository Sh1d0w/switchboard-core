#!/bin/sh
# Tests for scripts/bump-claude-code: each case runs a copy of the script in a temp dir, beside a
# lock of its own, against a fake npm registry (no network).
# Run: scripts/bump-claude-code_test.sh  (prints one line per failure and a total; exit 1 on any failure)
set -eu
script="$(cd "$(dirname "$0")" && pwd)/bump-claude-code"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/bump-claude-code-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT INT TERM
mkdir -p "$tmp/scripts" "$tmp/internal/claudecode"
cp "$script" "$tmp/scripts/"
lock="$tmp/internal/claudecode/claude-code.lock"
runs=0 fails=0

# runs the script with urlopen answering as npm does: npm.py STABLE ARG
cat > "$tmp/npm.py" <<'EOF'
import base64, hashlib, io, json, os, runpy, sys, urllib.parse, urllib.request

stable, sys.argv = sys.argv[1], ["bump-claude-code", *sys.argv[2:]]
REGISTRY = "https://registry.npmjs.org/"
VERSIONS = ["2.1.99", "2.1.352", "2.1.354", "2.1.358", "2.2.0", "2.2.0-beta.1"]


def urlopen(url, timeout=None):
    path = urllib.parse.unquote(url[len(REGISTRY):])
    if path == "@anthropic-ai/claude-code":
        body = {"dist-tags": {"stable": stable, "latest": "2.1.358"}, "versions": {v: {} for v in VERSIONS}}
        return io.BytesIO(json.dumps(body).encode())
    if path.endswith(".tgz"):
        return io.BytesIO(path.encode())
    pkg, version = path.rsplit("/", 1)
    tarball = f"{pkg}/-/{pkg.split('/')[1]}-{version}.tgz"
    sha = base64.b64encode(hashlib.sha512(tarball.encode()).digest()).decode()
    return io.BytesIO(json.dumps({"dist": {"tarball": REGISTRY + tarball, "integrity": "sha512-" + sha}}).encode())


urllib.request.urlopen = urlopen
runpy.run_path(os.path.join(os.path.dirname(os.path.abspath(__file__)), "scripts", "bump-claude-code"), run_name="__main__")
EOF

fail() { fails=$((fails + 1)); echo "FAIL $1"; }
# bump PIN STABLE ARG: runs the script from a lock at PIN; its output in $out, its exit in $rc
bump() {
  runs=$((runs + 1)) rc=0
  printf '{"version": "%s", "archives": {"amd64": "as it was"}}\n' "$1" > "$lock"
  cp "$lock" "$tmp/before"
  out=$(python3 "$tmp/npm.py" "$2" "$3" 2>&1) || rc=$?
}
# stays NAME PIN STABLE ARG: exit 0, says why, the lock untouched
stays() {
  bump "$2" "$3" "$4"
  if [ "$rc" != 0 ] || ! cmp -s "$lock" "$tmp/before"; then fail "$1: exit $rc, lock $(cat "$lock"): $out"; return 0; fi
  case "$out" in *"already at or ahead of $4"*) ;; *) fail "$1: said '$out'" ;; esac
}
# moves NAME PIN STABLE ARG WANT: exit 0, the lock at WANT with both archives
moves() {
  bump "$2" "$3" "$4"
  python3 - "$lock" "$5" "$rc" <<'EOF' || fail "$1: exit $rc, lock $(cat "$lock"): $out"
import json, sys
lock, want = json.load(open(sys.argv[1])), sys.argv[2]
ok = sys.argv[3] == "0" and lock["version"] == want and sorted(lock["archives"]) == ["amd64", "arm64"]
sys.exit(not (ok and all(a["url"].endswith(f"-{want}.tgz") and a["size"] and len(a["sha256"]) == 64 for a in lock["archives"].values())))
EOF
}
# refuses NAME PIN STABLE ARG SAYS: exit 1 with SAYS in its message, the lock untouched
refuses() {
  bump "$2" "$3" "$4"
  if [ "$rc" != 1 ] || ! cmp -s "$lock" "$tmp/before"; then fail "$1: exit $rc, lock $(cat "$lock"): $out"; return 0; fi
  case "$out" in *"$5"*) ;; *) fail "$1: said '$out'" ;; esac
}

stays "stable behind the pin" 2.1.354 2.1.352 stable
stays "stable is the pin" 2.1.354 2.1.354 stable
stays "an older version by number" 2.1.354 2.1.352 2.1.352
stays "the pin itself by number" 2.1.354 2.1.352 2.1.354
stays "compared as numbers, not text" 2.1.354 2.1.99 stable
moves "stable ahead of the pin" 2.1.352 2.1.354 stable 2.1.354
moves "a newer version by number" 2.1.354 2.1.352 2.1.358 2.1.358
moves "latest" 2.1.354 2.1.352 latest 2.1.358
moves "ahead as a number, behind as text" 2.1.99 2.1.352 stable 2.1.352
moves "a new minor" 2.1.354 2.2.0 stable 2.2.0
refuses "a version npm doesn't have" 2.1.354 2.1.352 9.9.9 "no Claude Code 9.9.9 on npm"
refuses "a pre-release" 2.1.354 2.1.352 2.2.0-beta.1 "npm: the version"
refuses "a pin that isn't a.b.c" 2.1.354-beta 2.1.358 stable "claude-code.lock: the version"

echo "bump-claude-code_test.sh: $((runs - fails))/$runs passed"
[ "$fails" -eq 0 ]
