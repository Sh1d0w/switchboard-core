#!/bin/sh
# Adds this computer to a Switchboard control plane's pool of machines: installs swbctl and
# the machine service (`swbctl machine serve`, a user unit) that runs chats in Docker for it.
#   curl -fsSL <server>/machine/install.sh | sh -s -- <server>
set -eu
SERVER="${1:?usage: sh install.sh <server-url>}"
SERVER="${SERVER%/}"
case "$SERVER" in *"
"*|-*) echo "That isn't a server address." >&2; exit 1 ;; esac # (the checks below go line by line)
# https, or http to this computer or a Tailscale/Headscale address (100.64.0.0/10, encrypted
# by WireGuard); with SB_PLAIN_OK=1 (the server's command adds it when its address is a mesh
# listener's) also http to a private or unique-local IP address on the mesh. Never to a name.
PLAIN=""
if [ "${SB_PLAIN_OK:-}" = 1 ] && printf '%s' "$SERVER" | grep -Eq '^http://(10\.[0-9]{1,3}|172\.(1[6-9]|2[0-9]|3[01])|192\.168)\.[0-9]{1,3}\.[0-9]{1,3}(:[0-9]+)?$|^http://\[f[cd][0-9a-f]{0,2}:[0-9a-f:]*\](:[0-9]+)?$'; then
  PLAIN=1
elif ! printf '%s' "$SERVER" | grep -Eq '^https://[^/]+$|^http://(127\.0\.0\.1|localhost|\[::1\]|\[fd7a:115c:a1e0:[0-9a-f:]*\]|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.[0-9]{1,3}\.[0-9]{1,3})(:[0-9]+)?$'; then
  echo "The server must be https, or http to its mesh address, not $SERVER: the token would travel in the clear." >&2; exit 1
fi
# Plain http to a mesh address goes only out of a mesh interface, with curl bound to it. sbmesh
# applies the server's own interface check (internal/listen/check.go): a WireGuard or tun/tap
# device, not hardware, a bridge or a bridge port, with no address and no route (any table)
# outside the private, CGNAT and unique-local ranges, and no nexthop-object routes on the
# computer. (The same line is in setup-host.sh and the server's install command.) while the mesh
# is down, or when a LAN uses the same range, whoever answers for that address would get the
# token and could serve the machine's binary. The machine checks this again before every
# connection. Loopback (an SSH tunnel) needs no check.
sbmesh() { d=$(ip route get "$1" 2>/dev/null | sed -n 's/.* dev \([^ ]*\).*/\1/p;q'); case "$d" in ""|[!A-Za-z0-9]*|*[!A-Za-z0-9_.-]*|docker*|br-*|veth*|virbr*|cni*|podman*|flannel*|cali*|kube*|vnet*|lxc*|lxd*) return 1 ;; esac; s=/sys/class/net/$d; e=$(printf '%s' "$d" | sed 's/[.]/\\./g'); r='10\.[0-9.]+(/([89]|[12][0-9]|3[0-2]))?|172\.(1[6-9]|2[0-9]|3[01])\.[0-9.]+(/(1[2-9]|2[0-9]|3[0-2]))?|192\.168\.[0-9.]+(/(1[6-9]|2[0-9]|3[0-2]))?|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.[0-9.]+(/(1[0-9]|2[0-9]|3[0-2]))?|169\.254\.[0-9.]+(/(1[6-9]|2[0-9]|3[0-2]))?|2(2[4-9]|3[0-9])\.[0-9.]+(/([4-9]|[12][0-9]|3[0-2]))?|f[cd][0-9a-f]*:[0-9a-f:]*(/([7-9]|[1-9][0-9]|1[01][0-9]|12[0-8]))?|fe[89ab][0-9a-f]*:[0-9a-f:]*(/(1[0-9]|[2-9][0-9]|1[01][0-9]|12[0-8]))?|ff[0-9a-f]*:[0-9a-f:]*(/([89]|[1-9][0-9]|1[01][0-9]|12[0-8]))?'; a='(10\.|172\.(1[6-9]|2[0-9]|3[01])\.|192\.168\.|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.|169\.254\.)[0-9.]+|(f[cd]|fe[89ab])[0-9a-f]*:[0-9a-f:]*'; [ -d "$s" ] && [ ! -e "$s/device" ] && [ ! -e "$s/bridge" ] && [ ! -e "$s/brport" ] && { [ -e "$s/tun_flags" ] || grep -qx DEVTYPE=wireguard "$s/uevent" 2>/dev/null; } || return 1; t=$({ ip -o route show table all && ip -o -6 route show table all; } 2>/dev/null) || return 1; u=$(printf '%s\n' "$t" | grep -vE '^(local|broadcast|multicast|anycast|unreachable|prohibit|blackhole|throw|nat) '); printf '%s\n' "$u" | grep -qE " dev $e( |\$)" || return 1; printf '%s\n' "$t" | grep -q nhid && return 1; printf '%s\n' "$u" | grep -qv ' dev ' && return 1; printf '%s\n' "$u" | grep -E " dev $e( |\$)" | grep -qvE "^($r)( |\$)" && return 1; m=$(ip -o addr show dev "$d" 2>/dev/null | sed -n 's/.* inet6* \([^/ ]*\).*/\1/p'); printf '%s\n' "$m" | grep -qvE "^($a)\$" && return 1; printf '%s\n' "$m" | grep -qvE '^(169\.254\.|fe[89ab])' || return 1; printf '%s\n' "$d"; }
VIA="" MESH=""
case "$SERVER" in
  http://127.0.0.1*|http://localhost*|http://\[::1\]*|https://*) ;;
  http://*)
    MESH=1
    IP="$(printf '%s' "$SERVER" | sed -E 's#^http://(\[([^]]+)\]|([^:/]+)).*#\2\3#')"
    VIA="$(sbmesh "$IP")" && [ -n "$VIA" ] || { echo "The route to $IP doesn't go through a mesh interface (WireGuard, Tailscale, ZeroTier…): is the mesh up on this computer? Not sending the token over the LAN." >&2; exit 1; }
    echo "Reaching $SERVER through $VIA."
    ;;
  *) echo "That isn't a server address: $SERVER" >&2; exit 1 ;;
esac
# plain http to a mesh address: never through a proxy, and bound to the mesh interface by name
# (chosen by the address, never by VIA alone: an empty one refuses)
fetch() {
  if [ -n "$MESH" ]; then
    [ -n "$VIA" ] || { echo "No mesh interface to reach $SERVER through." >&2; return 1; }
    curl --noproxy '*' --interface 'if!'"$VIA" "$@"
  else curl "$@"; fi
}

# ARCH names this CPU's release asset (swbctl-linux-<arch>, checked below). Pool machines are
# x86-64 for now (as setup-host.sh; docs/site/how-to/add-machines.md).
case "$(uname -s)/$(uname -m)" in
  Linux/x86_64) ARCH=amd64 ;;
  Linux/aarch64|Linux/arm64) ARCH=arm64 ;;
  *) echo "Switchboard machines are Linux x86-64 for now (this is $(uname -s)/$(uname -m))." >&2; exit 1 ;;
esac
[ "$ARCH" = amd64 ] || { echo "Switchboard machines are Linux x86-64 for now (this is $(uname -s)/$(uname -m))." >&2; exit 1; }
command -v docker >/dev/null 2>&1 || { echo "Docker is required: https://docs.docker.com/engine/install/" >&2; exit 1; }
docker info >/dev/null 2>&1 || { echo "$(id -un) can't use Docker: add it to the docker group (then log in again)." >&2; exit 1; }
command -v systemctl >/dev/null 2>&1 || { echo "systemd is required to run the machine as a service." >&2; exit 1; }

TOKEN="${SB_TOKEN:-}"
if [ -z "$TOKEN" ]; then
  printf "Machine token (from Switchboard: Settings > Machines > Add machine): " >/dev/tty
  stty -echo </dev/tty; read -r TOKEN </dev/tty; stty echo </dev/tty; echo >/dev/tty
fi
case "$TOKEN" in sbm_*) ;; *) echo "That isn't a machine token (they start with sbm_)." >&2; exit 1 ;; esac

BIN="$HOME/.local/bin"
CONF="${XDG_CONFIG_HOME:-$HOME/.config}/switchboard-machine"
UNIT="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/switchboard-machine.service"
mkdir -p "$BIN" "$CONF" "$(dirname "$UNIT")"
chmod 700 "$CONF"
echo "Downloading swbctl from $SERVER …"
NEW="$(mktemp "$BIN/.swbctl.XXXXXX")"
SIG="$(mktemp "$BIN/.swbctl.sig.XXXXXX")"
trap 'rm -f "$NEW" "$SIG"' EXIT
# (the token goes to curl on its stdin, as a config line: never on a command line)
auth() { printf 'header = "Authorization: Bearer %s"\n' "$TOKEN"; }
auth | fetch -fsSL -K - "$SERVER/machine/v1/binary" -o "$NEW"
# its release's manifest and signature (swbctl.sig), when the control plane has them (404: none)
CODE="$(auth | fetch -sSL -K - -w '%{http_code}' "$SERVER/machine/v1/binary.sig" -o "$SIG")" || CODE=000
case "$CODE" in
  200|404) ;;
  *) echo "Couldn't ask $SERVER for the binary's signature (HTTP $CODE): not installed." >&2; exit 1 ;;
esac
# Integrity: the download must be the signed manifest's swbctl-linux-$ARCH (SHA-256 and size)
# before it is run at all. The signature itself is checked below by the downloaded swbctl
# (its release keys are built in), so this first install trusts the channel it came over (https
# or the mesh); every later update is checked by the installed swbctl.
if [ "$CODE" = 200 ]; then
  WANT="$(tr -d ' \t\r\n' < "$SIG" | sed -n 's/.*"manifest":"\([A-Za-z0-9+/=]*\)".*/\1/p' | base64 -d 2>/dev/null | tr -d ' \t\r\n' |
    sed -n 's/.*"swbctl-linux-'"$ARCH"'":{"sha256":"\([0-9a-f]\{64\}\)","size":\([0-9]\{1,\}\)}.*/\1 \2/p')" || WANT=""
  [ -n "$WANT" ] || { echo "The signature $SERVER serves has no swbctl-linux-$ARCH in its manifest: not installed." >&2; exit 1; }
  if command -v sha256sum >/dev/null 2>&1; then SUM="$(sha256sum "$NEW" | cut -d' ' -f1)"; else SUM="$(shasum -a 256 "$NEW" | cut -d' ' -f1)"; fi
  if [ "$SUM $(wc -c < "$NEW" | tr -d ' ')" != "$WANT" ]; then
    echo "The swbctl downloaded from $SERVER isn't the one its signed manifest names (SHA-256 or size differs): not installed." >&2; exit 1
  fi
fi
chmod 755 "$NEW"
V="$("$NEW" version)" || { echo "The swbctl downloaded from $SERVER doesn't run here." >&2; exit 1; }
if [ "$CODE" = 200 ]; then
  # authenticity, by the downloaded swbctl's own release keys, before it replaces anything
  "$NEW" release verify --update-sig "$SIG" "$NEW" >/dev/null || { echo "swbctl $V doesn't verify against its release's signature: not installed." >&2; exit 1; }
else
  # no signature: fine for a development build ("dev", or a "dev" pre-release identifier)
  PRE=""
  case "$V" in *-*) PRE="${V#*-}"; PRE="${PRE%%+*}" ;; esac
  case "$V/.$PRE." in
    dev/*|*.dev.*) echo "Installing swbctl $V, an unsigned development build from $SERVER (there is no release signature to check it against)." >&2 ;;
    *) echo "Warning: $SERVER serves no release signature for swbctl $V, so this download wasn't checked, and this machine will refuse the control plane's updates until it does: put its release's swbctl.sig beside the control plane's binary (docs: Update the server and app, \"By hand\")." >&2 ;;
  esac
fi
mv "$NEW" "$BIN/swbctl"
if [ "$CODE" = 200 ]; then chmod 644 "$SIG"; mv "$SIG" "$BIN/swbctl.sig"; else rm -f "$BIN/swbctl.sig"; fi
( umask 077; printf 'SB_SERVER=%s\nSB_TOKEN=%s\nSB_TOKEN_FILE=%s/token\n' "$SERVER" "$TOKEN" "$CONF" > "$CONF/env"; [ -z "$PLAIN" ] || echo SB_PLAIN_OK=1 >> "$CONF/env"; printf '%s\n' "$TOKEN" > "$CONF/token" )
# just added to the docker group (SB_SG is sg's path): run through sg until the next login
RUN="$BIN/swbctl machine serve"
[ -z "${SB_SG:-}" ] || RUN="$SB_SG docker -c 'exec $BIN/swbctl machine serve'"
cat > "$UNIT" <<UNITEOF
[Unit]
Description=Switchboard machine (runs chats for $SERVER)
After=network-online.target

[Service]
EnvironmentFile=$CONF/env
ExecStart=$RUN
Restart=always
RestartSec=5
# 3: removed from the pool
RestartPreventExitStatus=3

[Install]
WantedBy=default.target
UNITEOF
systemctl --user daemon-reload
systemctl --user enable --now switchboard-machine
loginctl enable-linger "$(id -un)" 2>/dev/null || echo "Tip: 'sudo loginctl enable-linger $(id -un)' keeps it running while you're logged out."
echo "Done: this machine shows up in Switchboard's Settings > Machines within a few seconds."
echo "Remove it there: it finishes its running work, then uninstalls itself (Docker and the network stay)."
echo "If the server is gone: $BIN/swbctl machine uninstall"
