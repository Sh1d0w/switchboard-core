#!/bin/sh
# Adds this computer (Linux with systemd on x86-64 or arm64, or a Mac with Apple silicon) to a
# Switchboard server's machines. The command in Settings > Machines > Add a machine fetches it from
# the server's own release:
#   curl -fsSL <this file> | sh -s -- <release> [--plain-ok] [--network=tailscale] <server's address> [--move-docker-anyway]
# A new computer can't reach the server yet, so this downloads that release's swbctl from GitHub,
# checks it and hands over to `swbctl setup machine --here`, which installs what's missing, signs
# in to the network and joins (on a Mac `swbctl machine install`: Docker Desktop and the network are
# there first). Run it again to continue one that stopped, or to repair a machine.
# The token is asked for; without a terminal it comes from SB_TOKEN.
set -eu

die() { echo "add-machine: $*" >&2; exit 1; }

fetch() { # URL FILE
  if command -v curl >/dev/null 2>&1; then curl -fsSL --retry 3 "$1" -o "$2"
  else wget -q -O "$2" "$1"; fi
}

main() { # (all of it, so a download cut short runs nothing)
  VERSION="" PLAIN="" SERVER="" MOVE="" NETWORK=""
  for a in "$@"; do
    case "$a" in
      --plain-ok) PLAIN="$a" ;;
      --move-docker-anyway) MOVE="$a" ;;
      --network=tailscale|--network=none) NETWORK="$a" ;;
      -*) die "unknown option: $a" ;;
      http://?*|https://?*) SERVER="${a%/}" ;;
      *[!0-9A-Za-z.-]*) die "that isn't a server's address: $a" ;;
      [0-9]*.[0-9]*.[0-9]*) VERSION="$a" ;;
      *) die "that isn't a server's address: $a" ;;
    esac
  done
  [ -n "$SERVER" ] && [ -n "$VERSION" ] || die "copy the whole command from Settings > Machines > Add a machine"
  [ -n "${HOME:-}" ] || die "HOME isn't set: run this as the user the machine is to run as"
  case "$(uname -s)/$(uname -m)" in
    Linux/x86_64) OS=linux ARCH=amd64 ;;
    Linux/aarch64|Linux/arm64) OS=linux ARCH=arm64 ;;
    Darwin/arm64) OS=darwin ARCH=arm64 ;;
    *) die "a machine is Linux on x86-64 or arm64, or a Mac with Apple silicon, and this is $(uname -s) on $(uname -m)" ;;
  esac
  [ "$OS" = darwin ] || [ -d /run/systemd/system ] || die "a machine runs systemd, and this computer doesn't"
  ASSET="swbctl-$OS-$ARCH"
  TOKEN="${SB_TOKEN:-}"
  unset SB_TOKEN # (from here it is in no child's environment)
  if [ -z "$TOKEN" ] && ! ( : >/dev/tty ) 2>/dev/null; then
    die "there is no terminal to ask for the machine token on: give it in SB_TOKEN"
  fi

  # (not /tmp, which may be mounted noexec)
  mkdir -p "$HOME/.cache"
  TMP="$(mktemp -d "$HOME/.cache/switchboard-add.XXXXXX")"
  trap 'rm -rf "$TMP"' EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM HUP
  echo "Downloading Switchboard $VERSION for $OS-$ARCH ..."
  for f in manifest.json manifest.json.sig "$ASSET"; do
    fetch "https://github.com/Sh1d0w/switchboard-core/releases/download/v$VERSION/$f" "$TMP/$f" ||
      die "couldn't download $f of release $VERSION from GitHub: is this computer online? Run the same command again"
  done
  # As install-machine.sh: the manifest's hash and size before the download runs at all, then the
  # manifest's signature, by the release keys built into it.
  WANT="$(tr -d ' \t\r\n' <"$TMP/manifest.json" |
    sed -n 's/.*"'"$ASSET"'":{"sha256":"\([0-9a-f]\{64\}\)","size":\([0-9]\{1,\}\)}.*/\1 \2/p')"
  if command -v sha256sum >/dev/null 2>&1; then SUM="$(sha256sum "$TMP/$ASSET")"; else SUM="$(shasum -a 256 "$TMP/$ASSET")"; fi
  HAVE="${SUM%% *} $(wc -c <"$TMP/$ASSET" | tr -d ' ')"
  if [ -z "$WANT" ] || [ "$HAVE" != "$WANT" ]; then
    die "the swbctl downloaded isn't the one release $VERSION's manifest names: nothing was run"
  fi
  chmod 700 "$TMP/$ASSET"
  XDG_CACHE_HOME="$TMP/cache" "$TMP/$ASSET" release fetch --version "$VERSION" --os "$OS" --arch "$ARCH" --from "$TMP" >/dev/null ||
    die "release $VERSION's signature doesn't verify: nothing was installed"
  SWBCTL="$TMP/cache/switchboard/releases/$VERSION/$OS-$ARCH/swbctl"

  if [ "$OS" = darwin ]; then
    if [ -z "$TOKEN" ]; then
      printf 'Machine token (from Switchboard: Settings > Machines > Add machine; empty: keep this Mac'"'"'s): ' >/dev/tty
      stty -echo </dev/tty; read -r TOKEN </dev/tty; stty echo </dev/tty; echo >/dev/tty
    fi
    printf '%s\n' "$TOKEN" | "$SWBCTL" machine install --server "$SERVER" ${PLAIN:+"$PLAIN"} --token-stdin --update-sig "${SWBCTL%/*/*}/swbctl.sig" ${SB_ACCEPT_ISOLATION:+--accept-isolation}
  elif [ -n "$TOKEN" ]; then
    printf '%s\n' "$TOKEN" | "$SWBCTL" setup machine --here --server "$SERVER" ${PLAIN:+"$PLAIN"} ${NETWORK:+"$NETWORK"} ${MOVE:+"$MOVE"} --token-stdin
  else
    "$SWBCTL" setup machine --here --server "$SERVER" ${PLAIN:+"$PLAIN"} ${NETWORK:+"$NETWORK"} ${MOVE:+"$MOVE"} </dev/tty
  fi
}

main "$@"
