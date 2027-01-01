#!/bin/sh
# add-machine.sh runs what it downloads only when it is the release's, and hands the token over
# on stdin, never on a command line. GitHub is a fake curl that copies from $T/release.
# shellcheck disable=SC2015,SC2016 # (fail exits; the fakes expand their own)
set -eu
cd "$(dirname "$0")"
T="$(mktemp -d)"
trap 'rm -rf "$T"' EXIT
mkdir "$T/bin" "$T/release"
fail() { echo "add-machine_test: $*" >&2; cat "$T/out" >&2 2>/dev/null || true; exit 1; }
[ -d /run/systemd/system ] || { sed 's|/run/systemd/system|/|' add-machine.sh >"$T/add-machine.sh"; }
[ -f "$T/add-machine.sh" ] || cp add-machine.sh "$T/add-machine.sh"

cat >"$T/bin/curl" <<'SH'
#!/bin/sh
echo "$*" >>"$T/curl.log"
while [ $# -gt 0 ]; do case "$1" in -o) out="$2"; shift ;; http*) url="$1" ;; esac; shift; done
[ "${url%/*}" = https://github.com/Sh1d0w/switchboard-core/releases/download/v1.2.3 ] || exit 22
cp "$T/release/${url##*/}" "$out"
SH
printf '#!/bin/sh\ncase "$1" in -s) echo "${SYS:-Linux}" ;; -m) echo "$CPU" ;; esac\n' >"$T/bin/uname"
chmod 755 "$T"/bin/*
cat >"$T/release/swbctl-linux-arm64" <<'SH'
#!/bin/sh
echo "$*" >>"$T/ran.log"
case "$1" in
  release)
    [ ! -f "$T/bad-signature" ] || exit 1
    d="$XDG_CACHE_HOME/switchboard/releases/1.2.3/${0##*/swbctl-}"
    mkdir -p "$d" && cp "$0" "$d/swbctl" ;;
  setup|machine) cat >"$T/stdin"; env >"$T/env"; exit "${SETUP_EXIT:-0}" ;;
esac
SH
cp "$T/release/swbctl-linux-arm64" "$T/release/swbctl-linux-amd64"
echo '# amd64' >>"$T/release/swbctl-linux-amd64"
cp "$T/release/swbctl-linux-arm64" "$T/release/swbctl-darwin-arm64"
: >"$T/release/manifest.json.sig"
manifest() { # (indented, as release.yml's jq writes it)
  printf '{\n  "version": "1.2.3",\n  "assets": {\n'
  for a in linux-amd64 darwin-arm64 linux-arm64; do
    f="$T/release/swbctl-$a"
    printf '    "swbctl-%s": {\n      "sha256": "%s",\n      "size": %s\n    }%s\n' "$a" "$(sha256sum "$f" | cut -d' ' -f1)" "$(wc -c <"$f" | tr -d ' ')" "$([ $a = linux-arm64 ] || echo ,)"
  done
  printf '  }\n}\n'
}
manifest >"$T/release/manifest.json"
run() { # CPU args…
  cpu="$1"; shift
  rm -f "$T/ran.log" "$T/stdin" "$T/env"
  rc=0
  setsid -w env T="$T" CPU="$cpu" SYS="${SYS:-}" HOME="$T/home" PATH="$T/bin:$PATH" SB_TOKEN="${TOKEN-sbm_x}" SETUP_EXIT="${SETUP_EXIT:-0}" \
    sh -s -- "$@" <"$T/add-machine.sh" >"$T/out" 2>&1 || rc=$?
}
SETUP='setup machine --here --server https://box.ts.net'

run aarch64 1.2.3 https://box.ts.net/
[ "$rc" = 0 ] || fail "exit $rc"
[ "$(tail -1 "$T/ran.log")" = "$SETUP --token-stdin" ] || fail "ran: $(cat "$T/ran.log")"
[ "$(cat "$T/stdin")" = sbm_x ] || fail "the token isn't on stdin"
! grep -q sbm_x "$T/env" "$T/curl.log" "$T/ran.log" || fail "the token leaked"
[ -z "$(ls -d "$T"/home/.cache/* 2>/dev/null)" ] || fail "left its temporary folder"

run aarch64 1.2.3 --plain-ok http://10.8.0.1:7777
[ "$(tail -1 "$T/ran.log")" = "setup machine --here --server http://10.8.0.1:7777 --plain-ok --token-stdin" ] || fail "ran: $(cat "$T/ran.log")"

run aarch64 1.2.3 https://box.ts.net --move-docker-anyway
[ "$(tail -1 "$T/ran.log")" = "$SETUP --move-docker-anyway --token-stdin" ] || fail "ran: $(cat "$T/ran.log")"

run aarch64 1.2.3 --network=tailscale https://sb.example.com
[ "$(tail -1 "$T/ran.log")" = "setup machine --here --server https://sb.example.com --network=tailscale --token-stdin" ] || fail "ran: $(cat "$T/ran.log")"

run aarch64 1.2.3 --foo https://box.ts.net
[ "$rc" = 1 ] && grep -q 'unknown option: --foo' "$T/out" || fail "an unknown option: exit $rc"

SYS=Darwin run arm64 1.2.3 --plain-ok http://10.8.0.1:7777
case "$(tail -1 "$T/ran.log")" in
  "machine install --server http://10.8.0.1:7777 --plain-ok --token-stdin --update-sig "*/switchboard/releases/1.2.3/swbctl.sig) ;;
  *) fail "on a Mac, ran: $(cat "$T/ran.log" "$T/out")" ;;
esac
[ "$(cat "$T/stdin")" = sbm_x ] || fail "on a Mac, the token isn't on stdin"
SYS=Darwin run x86_64 1.2.3 https://box.ts.net
[ "$rc" = 1 ] && [ ! -f "$T/ran.log" ] || fail "a Mac with an Intel CPU: exit $rc"

SETUP_EXIT=7 run aarch64 1.2.3 https://box.ts.net
[ "$rc" = 7 ] || fail "the setup's own exit code: $rc"

TOKEN='' run aarch64 1.2.3 https://box.ts.net
[ "$rc" = 1 ] && grep -q SB_TOKEN "$T/out" && [ ! -f "$T/ran.log" ] || fail "no terminal and no token: exit $rc"

for args in "" "https://box.ts.net" "1.2.3" "1.2.3 box.ts.net" "../x https://box.ts.net"; do
  # shellcheck disable=SC2086 # (split on purpose)
  run aarch64 $args
  [ "$rc" = 1 ] && [ ! -f "$T/ran.log" ] || fail "arguments '$args': exit $rc"
done
run riscv64 1.2.3 https://box.ts.net
[ "$rc" = 1 ] && grep -q 'x86-64 or arm64' "$T/out" || fail "another CPU: exit $rc"

: >"$T/bad-signature"
run aarch64 1.2.3 https://box.ts.net
[ "$rc" = 1 ] && ! grep -q setup "$T/ran.log" || fail "a signature that doesn't verify: exit $rc"
rm "$T/bad-signature"

echo '# changed' >>"$T/release/swbctl-linux-arm64"
run aarch64 1.2.3 https://box.ts.net
[ "$rc" = 1 ] && [ ! -f "$T/ran.log" ] || fail "a changed download was run: exit $rc"
echo ok
