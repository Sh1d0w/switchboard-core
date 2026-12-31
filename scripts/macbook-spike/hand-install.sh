#!/usr/bin/env bash
# Joins an arm64 Linux computer or VM to a Switchboard server as a machine, by hand
# (docs/site/how-to/arm-machines.md): one that runs a development build (--binary), or is older than
# scripts/add-machine.sh, which every other server's install command uses. It installs to the same places, so removing
# the machine in the app uninstalls it too. Run it again to repair it; it follows server updates
# by itself, except those of a server that runs a development build (--binary).
#
#   bash hand-install.sh [--dry-run] [--binary FILE] https://<server>.<tailnet>.ts.net
#
#   --dry-run      check this computer and the server, download and verify swbctl, then stop:
#                  nothing is installed and the token isn't asked for or sent
#   --binary FILE  a swbctl for linux/arm64 built from the server's own commit (make dist
#                  ARCH=arm64), for a server that runs a development build
#
# It asks for the machine token (Settings > Machines > Add a machine > Install it by hand), or
# reads it from SB_TOKEN.
set -Eeuo pipefail

RELEASES=https://github.com/Sh1d0w/switchboard-core/releases/download
SETUP=https://raw.githubusercontent.com/Sh1d0w/switchboard-core/main/internal/setup/setup-host.sh

say() { printf '\n== %s\n' "$*"; }
die() { printf '\nhand-install: %s\n' "$*" >&2; exit 1; }
trap 'printf "\nhand-install: stopped by an error at line %s: %s\n" "$LINENO" "$BASH_COMMAND" >&2' ERR
usage() { die "usage: bash hand-install.sh [--dry-run] [--binary FILE] https://<server>.<tailnet>.ts.net"; }

DRY="" BINARY="" SERVER=""
while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY=1 ;;
    --binary) [ $# -ge 2 ] || usage; BINARY="$2"; shift ;;
    -*) usage ;;
    *) [ -z "$SERVER" ] || usage; SERVER="$1" ;;
  esac
  shift
done
[ -n "$SERVER" ] || usage
SERVER="${SERVER%/}"
# (http to this computer only: a server reached over an SSH tunnel)
[[ "$SERVER" =~ ^https://[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$|^http://(127\.0\.0\.1|localhost)(:[0-9]{1,5})?$ ]] ||
  die "not a server address this may use: $SERVER (https://<server>.<tailnet>.ts.net)"
[ -z "$BINARY" ] || [ -f "$BINARY" ] || die "no such file: $BINARY"
TOKEN="${SB_TOKEN:-}"
unset SB_TOKEN # (from here the token is in no child's environment)

say "This computer"
[ "$(uname -s)" = Linux ] || die "run this inside the Linux VM, not on $(uname -s)"
case "$(uname -m)" in
  aarch64|arm64) ;;
  *) die "this is $(uname -m): only arm64 needs this script; use Settings > Machines > Add a machine" ;;
esac
[ "$(id -u)" != 0 ] || die "run it as your own user, not root: it uses sudo where it needs to"
command -v systemctl >/dev/null || die "systemd is needed"
ME="$(id -un)"
# (another user's, which su without the dash keeps: "Operation not permitted")
if [ "$(stat -c %u "${XDG_RUNTIME_DIR:-/nonexistent}" 2>/dev/null)" != "$(id -u)" ]; then
  XDG_RUNTIME_DIR="/run/user/$(id -u)"
  export XDG_RUNTIME_DIR
  unset DBUS_SESSION_BUS_ADDRESS
fi
BIN="$HOME/.local/bin"
CONF="${XDG_CONFIG_HOME:-$HOME/.config}/switchboard-machine"
UNIT="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/switchboard-machine.service"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
# A new computer's automatic updates hold apt's locks for minutes. apt waits for dpkg's when told
# to (Docker's and Tailscale's installers inherit this file), never for its package lists'.
echo 'DPkg::Lock::Timeout "600";' >"$TMP/apt.conf"
apt_ready() {
  local n=0
  while [[ $'\n'"$(systemctl is-active apt-daily.service apt-daily-upgrade.service 2>/dev/null || true)" == *$'\n'activating* ]] && [ "$n" -lt 300 ]; do
    [ "$n" != 0 ] || echo "Waiting for this computer's automatic updates to finish"
    n=$((n + 1)); sleep 3
  done
}
with_apt() { apt_ready; sudo env DEBIAN_FRONTEND=noninteractive APT_CONFIG="$TMP/apt.conf" "$@"; }
echo "Linux $(uname -m), user $ME"

# The token first, so the rest runs unattended but for Tailscale's sign-in. The kept one is the
# token file's, never the env file's: the machine rotates it there.
token_ok() { [[ "$1" =~ ^sbm_[0-9a-f]{64}$ ]]; }
ask_token() {
  { : >/dev/tty; } 2>/dev/null || die "no terminal to ask for the machine token on: set SB_TOKEN"
  printf 'Machine token (not shown as you paste it): ' >/dev/tty
  IFS= read -rs TOKEN </dev/tty
  echo >/dev/tty
}
# It was shown only once, so it is kept until the machine has it (swbctl setup machine --here
# reads the same file): a run that stops doesn't lose it.
keep_token() {
  TOKEN="${TOKEN//[[:space:]]/}" # (picked up in the copy)
  token_ok "$TOKEN" || die "that isn't a machine token (sbm_ and 64 hex digits): copy the whole of it"
  mkdir -p "$CONF"
  chmod 700 "$CONF"
  [ "$TOKEN" = "$KEPT" ] || (umask 077; printf '%s\n%s\n' "$SERVER" "$TOKEN" >"$CONF/token.setup")
}
if [ -z "$DRY" ]; then
  KEPT=""
  if [ -f "$CONF/token" ] && grep -qxF "SB_SERVER=$SERVER" "$CONF/env" 2>/dev/null; then
    KEPT="$(tr -d '[:space:]' <"$CONF/token")"
    token_ok "$KEPT" || KEPT=""
  fi
  if [ -z "$TOKEN" ] && [ "$(head -n 1 "$CONF/token.setup" 2>/dev/null)" = "$SERVER" ]; then
    TOKEN="$(sed -n 2p "$CONF/token.setup")"
    echo "Going on with the token given before"
  elif [ -z "$TOKEN" ] && [ -n "$KEPT" ]; then
    TOKEN="$KEPT"
    echo "Keeping this machine's token (set SB_TOKEN to give it another)"
  elif [ -z "$TOKEN" ]; then ask_token
  fi
  keep_token
  sudo -n true 2>/dev/null || sudo -v || die "$ME can't use sudo"
fi

say "git and curl"
if command -v git >/dev/null && command -v curl >/dev/null; then echo "There"
elif [ -n "$DRY" ]; then
  command -v curl >/dev/null || die "a dry run needs curl"
  echo "Would install git"
else
  with_apt apt-get update -qq
  with_apt apt-get install -y -qq git curl ca-certificates
fi

# As setup-host.sh's machine/tailscale: sign in, then wait out device approval and Tailnet Lock,
# since nothing on the tailnet answers before them.
ts_state() { tailscale status --peers=false --json 2>/dev/null | tr -d ' \n' | sed -n 's/.*"BackendState":"\([A-Za-z]*\)".*/\1/p'; }
ts_locked() {
  local j
  j="$(tailscale lock status --json 2>/dev/null | tr -d ' \n')" || return 1
  [[ "$j" == *'"Enabled":true'* && "$j" == *'"NodeKeySigned":false'* ]]
}
say "Tailscale"
if [[ "$SERVER" == http://* ]]; then echo "Not needed: the server is on this computer's own 127.0.0.1"
elif [ -n "$DRY" ]; then echo "Would move DNS to systemd-resolved if dhcpcd overwrites it, install Tailscale if missing, sign in, and wait for approval (now: $(ts_state || true))"
else
  # setup-host.sh's own DNS step, from GitHub like this script: the server's name may not resolve
  # until it ran.
  if curl -fsSL --retry 3 "$SETUP" -o "$TMP/setup-host.sh"; then
    sudo sh "$TMP/setup-host.sh" dns </dev/null | sed -n 's/^@step dns [a-z]* /DNS: /p' ||
      echo "The DNS was left as it is"
  else
    echo "Couldn't download the DNS check: going on without it"
  fi
  if ! command -v tailscale >/dev/null; then
    curl -fsSL --retry 3 https://tailscale.com/install.sh -o "$TMP/tailscale.sh"
    with_apt sh "$TMP/tailscale.sh"
  fi
  sudo systemctl enable --now tailscaled
  if [ "$(ts_state || true)" != Running ]; then
    echo "Open the link below and sign this VM in (then approve it, if your tailnet asks an admin to)."
    sudo tailscale up --timeout=30m || die "not signed in to the tailnet: run this again"
  fi
  LOCKED="" # (looked at a few times: the lock's state may still be arriving)
  for _ in 1 2 3; do
    ! ts_locked || { LOCKED=1; break; }
    sleep 2
  done
  if [ -n "$LOCKED" ]; then
    echo "Tailnet Lock is on. On a signing device, run the command below; this waits up to 30 minutes."
    tailscale lock status || true
    n=0
    while ts_locked; do
      n=$((n + 1)); [ "$n" -lt 600 ] || die "not signed within 30 minutes: sign it, then run this again"
      sleep 3
    done
  fi
  echo "On the tailnet: $(tailscale ip -4 | head -1)"
fi

say "The server"
HEALTH="" n=0
until HEALTH="$(curl -fsS --max-time 10 "$SERVER/api/v1/health" 2>"$TMP/curl.err")"; do
  n=$((n + 1)); [ "$n" -lt 6 ] || die "$SERVER doesn't answer: $(tail -1 "$TMP/curl.err")"
  sleep 5
done
VERSION="$(printf '%s' "$HEALTH" | tr -d ' \n' | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')"
[ -n "$VERSION" ] || die "$SERVER isn't a Switchboard server (no version in /api/v1/health)"
echo "$SERVER runs swbctl $VERSION"
if [ -z "$DRY" ]; then
  while :; do
    # Any route behind the token's check would do; this one changes nothing. 404: no signature there.
    CODE="$(printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" |
      curl -sS --max-time 30 -K - -o /dev/null -w '%{http_code}' "$SERVER/machine/v1/binary.sig")" || CODE=""
    case "$CODE" in
      200|404) echo "It knows this machine's token"; break ;;
      401|403)
        rm -f "$CONF/token.setup"
        echo "The server refuses this token (HTTP $CODE): is the machine still in Settings > Machines? If so, rotate its token there; if not, add it again. Then give the new one here."
        ask_token
        keep_token ;;
      *) die "couldn't check the token: the server's answer was ${CODE:-cut off}. Run this again" ;;
    esac
  done
fi

# The server only has its own CPU's binary, so arm64's comes from the same release on GitHub.
say "swbctl for arm64"
SIG=""
if [ -n "$BINARY" ]; then
  NEW="$TMP/swbctl"
  install -m 755 "$BINARY" "$NEW"
  GOT="$("$NEW" version)" || die "$BINARY doesn't run here (is it linux/arm64?)"
  echo "Using $BINARY, unverified: swbctl $GOT"
else
  [[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9a-z.-]+)?$ && ! "$VERSION" =~ [.-]dev([.-]|$) ]] ||
    die "the server runs $VERSION, which isn't a release: build swbctl from its commit (make dist ARCH=arm64) and pass --binary"
  mkdir "$TMP/release"
  for f in manifest.json manifest.json.sig swbctl-linux-arm64; do
    curl -fsSL --retry 3 "$RELEASES/v$VERSION/$f" -o "$TMP/release/$f" || die "couldn't download $f of release $VERSION"
  done
  # As install-machine.sh: the manifest's hash and size before the download runs at all, then its
  # signature, by the release keys built into it.
  WANT="$(tr -d ' \t\r\n' <"$TMP/release/manifest.json" |
    sed -n 's/.*"swbctl-linux-arm64":{"sha256":"\([0-9a-f]\{64\}\)","size":\([0-9]\{1,\}\)}.*/\1 \2/p')"
  HAVE="$(sha256sum "$TMP/release/swbctl-linux-arm64" | cut -d' ' -f1) $(stat -c %s "$TMP/release/swbctl-linux-arm64")"
  [ -n "$WANT" ] && [ "$HAVE" = "$WANT" ] || die "the downloaded swbctl isn't the one release $VERSION's manifest names"
  chmod 755 "$TMP/release/swbctl-linux-arm64"
  XDG_CACHE_HOME="$TMP/cache" "$TMP/release/swbctl-linux-arm64" release fetch --version "$VERSION" --arch arm64 --from "$TMP/release" >/dev/null ||
    die "release $VERSION's signature doesn't verify"
  NEW="$TMP/cache/switchboard/releases/$VERSION/linux-arm64/swbctl"
  SIG="$TMP/cache/switchboard/releases/$VERSION/swbctl.sig"
  echo "Release $("$NEW" version), its signature verified"
fi

if [ -n "$DRY" ]; then
  say "Dry run: nothing was installed. A real run would now"
  cat <<EOF
- install or update Docker CE as the system daemon (sudo swbctl docker-config update)
- add $ME to the docker group
- put swbctl in $BIN, the token in $CONF (only $ME can read it)
- write $UNIT, start it, and keep it running after logout
- wait until the server takes the machine
EOF
  exit 0
fi

# setup-host.sh's own Docker step: swbctl carries it, and that part doesn't refuse arm64.
say "Docker CE"
with_apt "$NEW" docker-config update
[[ " $(id -nG "$ME") " == *" docker "* ]] || sudo usermod -aG docker "$ME"
SG="$(command -v sg)" || die "sg is missing (sudo apt-get install login)"
sg docker -c "docker info" >/dev/null || die "Docker doesn't answer (sudo systemctl status docker)"

say "The machine service"
mkdir -p "$BIN" "$CONF" "$(dirname "$UNIT")"
chmod 700 "$CONF"
"$NEW" install-self "$BIN/swbctl" ${SIG:+--sig "$SIG"}
# A kept token stays as it is: the running machine may have rotated it since it was read above.
if [ "$TOKEN" != "$KEPT" ]; then
  rm -f "$CONF/token.rotating" # (a rotation of the token before)
  (
    umask 077
    printf 'SB_SERVER=%s\nSB_TOKEN=%s\nSB_TOKEN_FILE=%s/token\n' "$SERVER" "$TOKEN" "$CONF" >"$CONF/env"
    printf '%s\n' "$TOKEN" >"$CONF/token"
  )
fi
# Always through sg: the user's systemd may have started before the docker group was theirs, and
# with lingering on it keeps running without it until the VM restarts.
cat >"$UNIT" <<EOF
[Unit]
Description=Switchboard machine (runs chats for $SERVER)
After=network-online.target

[Service]
EnvironmentFile=$CONF/env
ExecStart=$SG docker -c 'exec $BIN/swbctl machine serve'
Restart=always
RestartSec=5
# 3: removed from the pool
RestartPreventExitStatus=3

[Install]
WantedBy=default.target
EOF
rm -f "$CONF/token.setup"
sudo loginctl enable-linger "$ME"
# (lingering starts the user's systemd, but doesn't wait for it)
sudo systemctl start "user@$(id -u).service"
systemctl --user show-environment >/dev/null || die "$ME's own systemd doesn't answer: restart this machine, then run this again"
systemctl --user daemon-reload
systemctl --user enable switchboard-machine
SINCE="@$(date +%s)"
systemctl --user restart switchboard-machine

# (by its fields: root's --user-unit looks only at root's own units)
log() { sudo journalctl _SYSTEMD_USER_UNIT=switchboard-machine.service "_UID=$(id -u)" --since "$SINCE" --no-pager -o cat 2>/dev/null; }
n=0
until log | grep -F "connected to $SERVER as"; do
  if log | grep -F "runs a different Switchboard"; then
    die "the server refuses this swbctl's version: run this again (was the server just updated?), or pass --binary built from its commit"
  fi
  n=$((n + 1))
  [ "$n" -lt 30 ] || { log | tail -15 >&2; die "the server didn't take the machine within a minute (its log is above; more: sudo journalctl _SYSTEMD_USER_UNIT=switchboard-machine.service)"; }
  sleep 2
done

# Last, as in setup-host.sh: tailscaled may restart on it.
if [[ "$SERVER" == https://* ]]; then
  sudo tailscale set --auto-update || echo "Tailscale's auto-update couldn't be turned on: update it by hand (sudo tailscale update)"
fi

say "Docker for agents"
[ -f "$TMP/setup-host.sh" ] || curl -fsSL --retry 3 "$SETUP" -o "$TMP/setup-host.sh" || true
if [ -f "$TMP/setup-host.sh" ]; then
  sudo -v || true # (it asks for no password itself)
  sh "$TMP/setup-host.sh" kvm </dev/null | sed -n 's/^@step kvm [a-z]* //p' || true
else
  echo "Couldn't download its setup. To set it up: sudo $BIN/swbctl machine setup --kvm --user $ME"
fi

say "Done: the machine is online in Settings > Machines"
if [[ "$SERVER" == https://*.ts.net* ]]; then
  HOST="${SERVER#https://}"
  echo "Tailscale to the server (\"via DERP\" is relayed, \"via <address>\" is direct):"
  tailscale ping -c 5 "${HOST%%:*}" || true
fi
