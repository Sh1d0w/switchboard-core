#!/bin/sh
# Adds this computer (Linux with systemd, x86-64 or arm64) to a Switchboard server's machines. The
# command in Settings > Machines > Add a machine fetches it from the server's own release:
#   curl -fsSL <this file> | sh -s -- <release> [--plain-ok] [--network=tailscale] <server's address> [--move-docker-anyway]
# A new computer can't reach the server yet, so this downloads that release's swbctl from GitHub,
# checks it and hands over to `swbctl setup machine --here`, which installs what's missing, signs
# in to the network and joins. Run it again to continue one that stopped, or to repair a machine.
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
  [ "$(uname -s)" = Linux ] || die "a machine runs Linux, and this is $(uname -s): on a Mac, run this inside a Linux VM"
  case "$(uname -m)" in
    x86_64) ARCH=amd64 ;;
    aarch64|arm64) ARCH=arm64 ;;
    *) die "a machine is x86-64 or arm64, and this is $(uname -m)" ;;
  esac
  [ -d /run/systemd/system ] || die "a machine runs systemd, and this computer doesn't"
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
  echo "Downloading Switchboard $VERSION for $ARCH ..."
  for f in manifest.json manifest.json.sig "swbctl-linux-$ARCH"; do
    fetch "https://github.com/Sh1d0w/switchboard-core/releases/download/v$VERSION/$f" "$TMP/$f" ||
      die "couldn't download $f of release $VERSION from GitHub: is this computer online? Run the same command again"
  done
  # As install-machine.sh: the manifest's hash and size before the download runs at all, then the
  # manifest's signature, by the release keys built into it.
  WANT="$(tr -d ' \t\r\n' <"$TMP/manifest.json" |
    sed -n 's/.*"swbctl-linux-'"$ARCH"'":{"sha256":"\([0-9a-f]\{64\}\)","size":\([0-9]\{1,\}\)}.*/\1 \2/p')"
  HAVE="$(sha256sum "$TMP/swbctl-linux-$ARCH" | cut -d' ' -f1) $(stat -c %s "$TMP/swbctl-linux-$ARCH")"
  if [ -z "$WANT" ] || [ "$HAVE" != "$WANT" ]; then
    die "the swbctl downloaded isn't the one release $VERSION's manifest names: nothing was run"
  fi
  chmod 700 "$TMP/swbctl-linux-$ARCH"
  XDG_CACHE_HOME="$TMP/cache" "$TMP/swbctl-linux-$ARCH" release fetch --version "$VERSION" --arch "$ARCH" --from "$TMP" >/dev/null ||
    die "release $VERSION's signature doesn't verify: nothing was installed"
  SWBCTL="$TMP/cache/switchboard/releases/$VERSION/linux-$ARCH/swbctl"

  if [ -n "$TOKEN" ]; then
    printf '%s\n' "$TOKEN" | "$SWBCTL" setup machine --here --server "$SERVER" ${PLAIN:+"$PLAIN"} ${NETWORK:+"$NETWORK"} ${MOVE:+"$MOVE"} --token-stdin
  else
    "$SWBCTL" setup machine --here --server "$SERVER" ${PLAIN:+"$PLAIN"} ${NETWORK:+"$NETWORK"} ${MOVE:+"$MOVE"} </dev/tty
  fi
}

main "$@"
