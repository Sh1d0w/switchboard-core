#!/bin/sh
# Sets up a computer for Switchboard, from nothing: what's missing (git, Docker, Docker
# access, the network, staying up after logout), then either
#   setup-host.sh server [network]    the control plane (swbctl next to this script, run as
#                                     `swbctl serve`), reachable on that network only; a
#                                     swbctl.sig next to it (its release's manifest and
#                                     signature) goes beside it, for its machines to follow it
#   setup-host.sh machine [network]   a machine in a control plane's pool (the server's address
#                                     and the machine token come on stdin; no token: the one
#                                     this computer keeps for that server)
#   setup-host.sh docker              only this computer's Docker (the Docker step, then stop):
#                                     `swbctl docker-config update`, as root
#   setup-host.sh dns                 only this computer's DNS (dns_for_tailscale, then stop)
#   setup-host.sh kvm                 only what Docker for agents needs on a machine that is set
#                                     up (docker_for_agents, then stop), as the machine's user
# The network (default tailscale; never a LAN or the internet: the server speaks plain HTTP):
#   tailscale                         Tailscale (installed and signed in if needed); tailscale serve
#   headscale <https://login.server>  the same with your Headscale server; serve's HTTPS when it
#                                     has certificates, else a listener on tailscale0
#   mesh <interface> [<cidr>]         a mesh you set up (WireGuard, NetBird, ZeroTier, Nebula): a
#                                     listener on its interface (cidr: the peers' network, for
#                                     an interface with a /32 address)
#   local                             this computer only (reach it over an SSH tunnel)
#   none                              (machine) the network is there already: only check the server
#
# `swbctl setup` (and the desktop app through it) runs it over SSH and shows its progress; it
# can also be run by hand. The first line of stdin may carry the sudo password (swbctl asks
# for it only if sudo needs one); by hand, sudo asks for itself. Progress lines start with @:
#   @step <id> <run|ok|skip|fail> <text>    @auth <url>    @need sudo|token    @result <k>=<v>
# It exits 10 when it needs the sudo password (none given, or a wrong one), 11 when the server
# refuses the machine token, 1 on failure. A run that was stopped is continued by the next one.
set -eu

# --move-docker-anyway (anywhere among the arguments): the move to Docker CE, or an update
# that restarts Docker, goes ahead though containers that aren't Switchboard's run (Docker's
# restart stops them)
MOVE_ANYWAY="" OA=""
for a in "$@"; do
  shift
  if [ "$a" = --move-docker-anyway ]; then MOVE_ANYWAY=1; else set -- "$@" "$a"; fi
done
MODE="${1:-}"
NET="${2:-tailscale}" NETARG="${3:-}" NETCIDR="${4:-}"
HERE="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
ME="$(id -un)"
# (systemctl --user over ssh has none, and su without the dash keeps another user's: "Operation
# not permitted")
if [ "$(stat -c %u "${XDG_RUNTIME_DIR:-/nonexistent}" 2>/dev/null)" != "$(id -u)" ]; then
  XDG_RUNTIME_DIR="/run/user/$(id -u)"
  export XDG_RUNTIME_DIR
  unset DBUS_SESSION_BUS_ADDRESS
fi
ETC="${SB_TEST_ETC:-/etc}" # (the tests' own /etc)
RUND="${SB_TEST_ETC:+$SB_TEST_ETC/../run}" && RUND="${RUND:-/run}"
VARLIB="${SB_TEST_ETC:+$SB_TEST_ETC/../var-lib}" && VARLIB="${VARLIB:-/var/lib}"
LOCKS="${SB_TEST_ETC:+$SB_TEST_ETC/../locks}" && LOCKS="${LOCKS:-/proc/locks}"
DEVKVM="${SB_TEST_ETC:+$SB_TEST_ETC/../dev-kvm}" && DEVKVM="${DEVKVM:-/dev/kvm}"
TMP="" # (made below, once its cleanup is in place)
# this run's process id (its process group under setsid): a stopped `swbctl setup` ends it
# with a second connection (setup.StopCommand). swbctl's command wrote it already, before this
# script's first line (setup.RunCommand); this is for a run by hand.
echo $$ > "$HERE/run.pid" 2>/dev/null || true
trap '[ -z "$TMP" ] || rm -rf "$TMP"; rm -f "$HERE/run.pid"' EXIT
# stopped (TERM, INT, HUP): what this run started goes too (its process group, when this run
# leads one: under setsid, as swbctl runs it), then the cleanup above (sh skips EXIT on a
# signal). The signal is ignored here first, so only the children take it.
stopped() {
  trap '' TERM INT HUP
  [ "$(cut -d' ' -f5 "/proc/$$/stat" 2>/dev/null)" = "$$" ] && kill -TERM 0 2>/dev/null || :
  exit "$1"
}
trap 'stopped 143' TERM; trap 'stopped 130' INT; trap 'stopped 129' HUP
# downloads: private to this run. In the folder that goes at the end where there is one: a run
# killed while sudo's child still works (it takes no signal from here) can't clean up itself.
case "$HERE" in */.cache/switchboard-setup) TMP="$(mktemp -d "$HERE/tmp.XXXXXX")" ;; *) TMP="$(mktemp -d)" ;; esac
CUR=os # the step under way
step() { CUR="$1"; printf '@step %s %s %s\n' "$1" "$2" "$3"; }
fail() { step "$1" fail "$2"; exit 1; }

# The app sends the sudo password (maybe empty) and, for a machine, the server, the token and
# whether the server allows plain http to its mesh address (1, or nothing).
SUDO_PASS=""
if [ ! -t 0 ]; then
  IFS= read -r SUDO_PASS || true
  if [ "$MODE" = machine ]; then IFS= read -r SERVER || true; IFS= read -r TOKEN || true; IFS= read -r PLAIN_OK || true; fi
fi
[ "$MODE" = machine ] && [ -t 0 ] && { printf 'Server address: '; read -r SERVER; printf 'Machine token: '; stty -echo; read -r TOKEN; stty echo; echo; }

as_root() {
  if [ "$(id -u)" = 0 ]; then "$@"
  elif ! command -v sudo >/dev/null 2>&1; then
    fail "$CUR" "sudo isn't installed. Run this, sign in again and set up again: su -c 'apt-get install -y sudo && /usr/sbin/usermod -aG sudo $ME' (your system's own package manager and group, wheel say, if it isn't a Debian)"
  elif sudo -n true 2>/dev/null; then sudo "$@"
  elif [ -n "$SUDO_PASS" ]; then printf '%s\n' "$SUDO_PASS" | sudo -S -p '' "$@"
  elif [ -t 0 ]; then sudo "$@"
  else echo "@need sudo"; exit 10
  fi
}

# check_sudo: the password given, before anything relies on it
check_sudo() {
  if [ -z "$SUDO_PASS" ] || [ "$(id -u)" = 0 ] || ! command -v sudo >/dev/null 2>&1 || sudo -n true 2>/dev/null; then return 0; fi
  printf '%s\n' "$SUDO_PASS" | LC_ALL=C sudo -S -p '' true 2>"$TMP/sudo.err" && return 0
  if grep -Eq 'not in the sudoers|may not run sudo|not allowed to' "$TMP/sudo.err"; then
    G=sudo; grep -q '^sudo:' /etc/group || G=wheel
    fail os "$ME may not use sudo. Run this, sign in again and set up again: su -c '/usr/sbin/usermod -aG $G $ME'"
  fi
  echo "@need sudo"; exit 10
}

# The network's arguments are checked before anything runs: they end up in commands and in
# the service's command line. A new kind of mesh is one more row in valid_net (and the app's
# list), no server change.
valid_net() {
  case "$NET$NETARG$NETCIDR" in *"
"*) return 1 ;; esac # (grep checks line by line)
  case "$MODE/$NET" in
    server/tailscale|machine/tailscale|server/local|machine/none|docker/tailscale|dns/tailscale|kvm/tailscale) [ -z "$NETARG" ] ;;
    server/headscale|machine/headscale) printf '%s' "$NETARG" | grep -Eq '^https://[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?/?$' ;;
    server/mesh) printf '%s' "$NETARG" | grep -Eq '^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$' &&
      { [ -z "$NETCIDR" ] || printf '%s' "$NETCIDR" | grep -Eq '^[0-9a-fA-F.:]+/[0-9]{1,3}$'; } ;;
    *) false ;;
  esac
}
# which mesh an interface is (only a label for Settings), by its usual name
mesh_kind() {
  case "$1" in
    wt*) echo netbird ;; wg*) echo wireguard ;; zt*) echo zerotier ;; nebula*) echo nebula ;;
    tailscale*) echo headscale ;; *) echo mesh ;;
  esac
}
LOGIN="${NETARG%/}" # headscale: the login server; its sign-in links are the only ones passed on
LOGIN_HOST="$(printf '%s' "$LOGIN" | sed -n 's|^https://\([^/:]*\).*|\1|p')"
uses_tailscale() { [ "$NET" = tailscale ] || [ "$NET" = headscale ]; }

# runs a command that may need the user to approve something in a browser (Tailscale, or the
# Headscale server): the link is passed on, and it's waited for (10 minutes at most). Only a
# link to login.tailscale.com, or to the Headscale server given, is ever passed on.
auth_url() { # the first sign-in link in a file
  if [ "$NET" = headscale ]; then
    grep -Eo 'https://[^ ]+' "$1" | while IFS= read -r u; do
      case "$u" in "$LOGIN"/*) printf '%s\n' "$u"; break ;; esac
    done
  else
    grep -Eo 'https://login\.tailscale\.com/[^ ]+' "$1" | head -1
  fi
}
with_approval() {
  out="$TMP/approval.out"
  : >"$out" # (there before the first look: the command may not have opened it yet, and grep would say so on stderr)
  "$@" >"$out" 2>&1 &
  pid=$! sent="" n=0 held=""
  while kill -0 "$pid" 2>/dev/null && [ $n -lt 600 ]; do
    url="$(auth_url "$out" || true)"
    if [ -n "$url" ] && [ -z "$sent" ]; then echo "@auth $url"; sent=1; fi
    # signed in, now waiting for an admin's approval: "tailscale up" would wait for it too,
    # but the setup's own wait (longer, and saying so) takes over; the sign-in stays
    if needs_approval; then held=1; break; fi
    sleep 1; n=$((n + 1))
  done
  kill "$pid" 2>/dev/null || true
  # (wait's 2>/dev/null: reaping a job the kill signalled makes some shells (dash) print its
  # status — "Terminated" — on stderr, noise for whoever captures the setup's output)
  if wait "$pid" 2>/dev/null || [ -n "$held" ]; then return 0; else return 1; fi
}

# Tailscale's states after signing in. lock_state: "locked" (Tailnet Lock is on and this
# computer isn't signed yet), "free", or "unknown" (no answer: a Tailscale without the
# command, or its daemon restarting). Its JSON is read on one line.
lock_json() { tailscale lock status --json 2>/dev/null | tr -d '\n'; }
lock_state() {
  j="$(lock_json)"
  if [ -z "$j" ]; then echo unknown
  elif printf '%s' "$j" | grep -Eq '"Enabled": *true' && printf '%s' "$j" | grep -Eq '"NodeKeySigned": *false'; then echo locked
  else echo free; fi
}
# locked_now: whether to wait for a signature, asked right after signing in: "free" is
# looked at twice, 2 s apart (the lock's state may still be arriving); no answer three
# times is a Tailscale without Tailnet Lock (Headscale's answers "free")
locked_now() {
  n=0
  while :; do
    s="$(lock_state)"; n=$((n + 1))
    case "$s" in
      locked) return 0 ;;
      free) [ "$n" -ge 2 ] && return 1 ;;
      *) [ "$n" -ge 3 ] && return 1 ;;
    esac
    sleep 2
  done
}
# still_locked: while waiting for the signature, no answer counts as still locked
still_locked() { [ "$(lock_state)" != free ]; }
needs_approval() { tailscale status --peers=false --json 2>/dev/null | tr -d '\n' | grep -Eq '"BackendState": *"NeedsMachineAuth"'; }
# sign_command: what a signing device runs for this one ("nodekey:… tlpub:…"): the top-level
# keys only, before the signature's and the peers' own; only well-formed keys are passed on
sign_command() {
  j="$(lock_json | sed -e 's/"NodeKeySignature".*//' -e 's/"TrustedKeys".*//' -e 's/"VisiblePeers".*//' -e 's/"FilteredPeers".*//')"
  nk="$(printf '%s' "$j" | grep -Eo '"NodeKey": *"nodekey:[0-9a-f]{64}"' | head -1 | grep -Eo 'nodekey:[0-9a-f]{64}' || true)"
  tl="$(printf '%s' "$j" | grep -Eo '"PublicKey": *"tlpub:[0-9a-f]{64}"' | head -1 | grep -Eo 'tlpub:[0-9a-f]{64}' || true)"
  if [ -n "$nk" ]; then printf '%s%s\n' "$nk" "${tl:+ $tl}"; fi
}
# wait_until TRIES CHECK: waits while CHECK holds, looking at most TRIES times, 3 s apart
# (600: 30 minutes); fails if it still holds
wait_until() { w=0; while "$2"; do w=$((w + 1)); [ "$w" -ge "$1" ] && return 1; sleep 3; done; }

# tailscale_auto_update: turn on Tailscale's own auto-update — tailscaled installs updates
# and restarts itself, so the computer stays current with no SSH session, and nothing of
# Switchboard's depends on the restart surviving (a machine agent reconnects on its own;
# chats keep running through it). Best effort, never fatal: the plain call, then passwordless
# sudo, then the password the setup already has; where it can't be enabled (an install method
# without it, no permission) it says so and moves on — the tailnet console's default, or a
# manual `tailscale update`, covers that computer. It never stops for a sudo password here.
tailscale_auto_update() {
  TS_OUT="$(tailscale set --auto-update 2>&1)" && TS_OK=1 || TS_OK=""
  if [ -z "$TS_OK" ] && [ "$(id -u)" != 0 ]; then # (it may need to be root)
    if sudo -n true 2>/dev/null; then
      TS_OUT="$(sudo -n tailscale set --auto-update 2>&1)" && TS_OK=1
    elif [ -n "$SUDO_PASS" ]; then
      TS_OUT="$(printf '%s\n' "$SUDO_PASS" | sudo -S -p '' tailscale set --auto-update 2>&1)" && TS_OK=1
    fi
  fi
  if [ -n "$TS_OK" ]; then
    step tailscale-autoupdate ok "On: tailscaled keeps itself up to date"
  else
    step tailscale-autoupdate skip "Not here ($(printf '%s' "$TS_OUT" | tail -1)): update it from the tailnet console, or by hand: sudo tailscale update --yes"
  fi
}

# apt on a new computer: its automatic updates hold the locks for minutes. apt waits for dpkg's
# only when told to (APT_CONFIG: Docker's and Tailscale's installers inherit it), and never for
# its package lists', so apt_ready waits first. The locks are looked up in /proc/locks: a
# container's apt-get has the same name but not the same lock.
apt_busy() {
  for f in "$VARLIB/apt/lists/lock" "$VARLIB/dpkg/lock-frontend" "$VARLIB/dpkg/lock"; do
    i="$(stat -c %i "$f" 2>/dev/null)" && grep -Eq "POSIX .*:$i " "$LOCKS" 2>/dev/null && return 0
  done
  systemctl is-active apt-daily.service apt-daily-upgrade.service 2>/dev/null | grep -q '^activating'
}
apt_ready() {
  command -v apt-get >/dev/null 2>&1 || return 0
  a=0
  while apt_busy && [ "$a" -lt 300 ]; do # (15 minutes at most)
    [ "$a" != 0 ] || step "$CUR" run "Waiting for this computer's automatic updates to finish"
    a=$((a + 1)); sleep 3
  done
  # (a run stopped in the middle of an install: nothing installs until this is done)
  if [ -n "$(ls "$VARLIB/dpkg/updates" 2>/dev/null)" ] || [ -n "$(dpkg --audit 2>/dev/null)" ]; then
    as_root env DEBIAN_FRONTEND=noninteractive dpkg --configure -a >/dev/null 2>&1 || true
  fi
}
apt_get() { apt_ready; as_root env DEBIAN_FRONTEND=noninteractive APT_CONFIG="$TMP/apt.conf" apt-get "$@"; }
printf 'DPkg::Lock::Timeout "300";\n' >"$TMP/apt.conf"
# with_apt LOG COMMAND…: as root; once more when apt was locked after all (automatic updates that
# started meanwhile)
with_apt() {
  L="$1"; shift
  t=0
  while apt_ready; do
    as_root env APT_CONFIG="$TMP/apt.conf" "$@" >"$L" 2>&1 && return 0
    t=$((t + 1))
    [ "$t" -lt 5 ] && grep -Eq 'Could not get lock|Unable to (acquire|lock)|is held by process' "$L" || return 1
  done
}

pkg_install() { # git, curl…
  if command -v apt-get >/dev/null; then apt_get update -qq && apt_get install -y -qq "$@"
  elif command -v dnf >/dev/null; then as_root dnf install -y -q "$@"
  elif command -v pacman >/dev/null; then as_root pacman -S --noconfirm --needed "$@"
  else return 1; fi
}

# sbmesh <ip>: the interface the route to ip goes out of, when it passes the server's own
# interface check (internal/listen/check.go): WireGuard or tun/tap, not hardware, a bridge or a
# bridge port, no address and no route (any table) outside the private, CGNAT and unique-local
# ranges, no nexthop-object routes. (The same line as the machine installer's.)
sbmesh() { r='10(\.[0-9.]+)?(/([89]|[12][0-9]|3[0-2]))?|172\.(1[6-9]|2[0-9]|3[01])(\.[0-9.]+)?(/(1[2-9]|2[0-9]|3[0-2]))?|192\.168(\.[0-9.]+)?(/(1[6-9]|2[0-9]|3[0-2]))?|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])(\.[0-9.]+)?(/(1[0-9]|2[0-9]|3[0-2]))?|169\.254(\.[0-9.]+)?(/(1[6-9]|2[0-9]|3[0-2]))?|2(2[4-9]|3[0-9])(\.[0-9.]+)?(/([4-9]|[12][0-9]|3[0-2]))?|f[cd][0-9a-f]*:[0-9a-f:]*(/([7-9]|[1-9][0-9]|1[01][0-9]|12[0-8]))?|fe[89ab][0-9a-f]*:[0-9a-f:]*(/(1[0-9]|[2-9][0-9]|1[01][0-9]|12[0-8]))?|ff[0-9a-f]*:[0-9a-f:]*(/([89]|[1-9][0-9]|1[01][0-9]|12[0-8]))?'; a='(10\.|172\.(1[6-9]|2[0-9]|3[01])\.|192\.168\.|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.|169\.254\.)[0-9.]+|(f[cd]|fe[89ab])[0-9a-f]*:[0-9a-f:]*'; if [ "$(uname -s)" = Darwin ]; then f=; case "$1" in *:*) f=-inet6 ;; esac; d=$(route -n get $f "$1" 2>/dev/null | sed -n 's/^ *interface: *//p'); case "$d" in utun[0-9]*) ;; *) return 1 ;; esac; t=$(netstat -rn 2>/dev/null | awk -v d="$d" '$4 == d && $3 !~ /I/ { sub(/%[^\/]*/, "", $1); print $1 }'); [ -n "$t" ] || return 1; printf '%s\n' "$t" | grep -qvE "^($r)\$" && return 1; m=$(ifconfig "$d" 2>/dev/null | sed -n 's/^[[:space:]]*inet6* \([^ %]*\).*/\1/p'); else d=$(ip route get "$1" 2>/dev/null | sed -n 's/.* dev \([^ ]*\).*/\1/p;q'); case "$d" in ""|[!A-Za-z0-9]*|*[!A-Za-z0-9_.-]*|docker*|br-*|veth*|virbr*|cni*|podman*|flannel*|cali*|kube*|vnet*|lxc*|lxd*) return 1 ;; esac; s=/sys/class/net/$d; e=$(printf '%s' "$d" | sed 's/[.]/\\./g'); [ -d "$s" ] && [ ! -e "$s/device" ] && [ ! -e "$s/bridge" ] && [ ! -e "$s/brport" ] && { [ -e "$s/tun_flags" ] || grep -qx DEVTYPE=wireguard "$s/uevent" 2>/dev/null; } || return 1; t=$({ ip -o route show table all && ip -o -6 route show table all; } 2>/dev/null) || return 1; u=$(printf '%s\n' "$t" | grep -vE '^(local|broadcast|multicast|anycast|unreachable|prohibit|blackhole|throw|nat) '); printf '%s\n' "$u" | grep -qE " dev $e( |\$)" || return 1; printf '%s\n' "$t" | grep -q nhid && return 1; printf '%s\n' "$u" | grep -qv ' dev ' && return 1; printf '%s\n' "$u" | grep -E " dev $e( |\$)" | grep -qvE "^($r)( |\$)" && return 1; m=$(ip -o addr show dev "$d" 2>/dev/null | sed -n 's/.* inet6* \([^/ ]*\).*/\1/p'); fi; printf '%s\n' "$m" | grep -qvE "^($a)\$" && return 1; printf '%s\n' "$m" | grep -qvE '^(169\.254\.|fe[89ab])' || return 1; printf '%s\n' "$d"; }

# dns_conflict: dhcpcd and tailscaled both write /etc/resolv.conf here (a Debian with ifupdown
# and no DNS manager). tailscaled gives up after a few rounds, and the tailnet's names are gone.
dns_conflict() {
  command -v apt-get >/dev/null 2>&1 && command -v systemd-run >/dev/null 2>&1 && pgrep -x dhcpcd >/dev/null 2>&1 || return 1
  [ ! -L "$ETC/resolv.conf" ] && ! command -v resolvconf >/dev/null 2>&1 || return 1
  ! systemctl is-active --quiet systemd-resolved && ! systemctl is-active --quiet NetworkManager || return 1
  ! tailscale debug prefs 2>/dev/null | grep -Eq '"CorpDNS": *false' # (told to leave DNS alone)
}
# The move to systemd-resolved, which both work with. It runs as a unit of its own: tailscaled
# stops meanwhile, which can end the SSH session this setup came in on.
dns_script() {
  cat <<'EOF'
ETC="$1" RUN="$2"
R="$ETC/resolv.conf" OLD="$ETC/resolv.conf.before-switchboard" FAILED="$ETC/resolv.conf.switchboard-failed"
export DEBIAN_FRONTEND=noninteractive
said() { printf '%s\n' "$1" >"$RUN/switchboard-dns.result"; }
resolves() { getent ahosts deb.debian.org >/dev/null 2>&1; }
ts_running() { tailscale status --peers=false --json 2>/dev/null | tr -d ' \n' | grep -q '"BackendState":"Running"'; }
apt() { apt-get -o DPkg::Lock::Timeout=60 "$@" >/dev/null 2>&1; } # (unattended upgrades may hold the lock)
said "it was interrupted"
rm -f "$0"
apt update -qq
apt install -y -qq --download-only systemd-resolved || { said "systemd-resolved couldn't be downloaded"; exit 1; }
DID="" TS="" TS_UP="" SAVED="" MOVING=""
undo() {
  systemctl stop systemd-resolved 2>/dev/null
  dpkg --configure -a >/dev/null 2>&1 # (stopped in the middle of the install)
  # (removed: its resolvconf would keep dhcpcd from writing the file)
  apt remove -y -qq systemd-resolved
  [ -z "$SAVED" ] || { rm -f "$R"; cp "$OLD" "$R"; }
  : >"$FAILED"
}
# (its time is up: systemd-run's RuntimeMaxSec)
timed_out() {
  trap '' TERM
  [ -z "$MOVING" ] || undo
  [ -z "$TS" ] || systemctl start tailscaled
  said "it took too long, so it was left as it was"
  exit 1
}
trap timed_out TERM
resolves && DID=1
if systemctl is-active --quiet tailscaled; then
  TS=1
  ts_running && TS_UP=1
  # (stopped first: running, it would replace the link below and keep writing the file)
  systemctl stop tailscaled
fi
MOVING=1
move() {
  cp "$R" "$OLD" && SAVED=1 && apt install -y -qq systemd-resolved &&
    ln -sf ../run/systemd/resolve/stub-resolv.conf "$R" || return 1
  # (dbus read its policy before the package's user existed: without this, no lookup works)
  systemctl reload dbus
  systemctl enable systemd-resolved >/dev/null 2>&1
  systemctl restart systemd-resolved || return 1
  # dhcpcd hands over the router's DNS servers at its next lease: now
  for i in $({ ip -o route show default; ip -o -6 route show default; } 2>/dev/null | sed -n 's/.* dev \([^ ]*\).*/\1/p' | sort -u); do
    dhcpcd -n "$i" >/dev/null 2>&1
  done
  end=$(($(date +%s) + 20))
  until resolvectl dns 2>/dev/null | grep -Eq '^(Link [^:]*|Global): *[0-9a-fA-F]' && { [ -z "$DID" ] || resolves; }; do
    [ "$(date +%s)" -lt "$end" ] || return 1
    sleep 1
  done
}
OK=1
move || { OK=""; undo; }
MOVING=""
if [ -n "$TS" ]; then
  systemctl start tailscaled
  n=0
  while [ -n "$TS_UP" ] && ! ts_running && [ "$n" -lt 30 ]; do n=$((n + 1)); sleep 1; done
fi
[ -n "$OK" ] || { said "systemd-resolved got no working DNS server, so it was put back as it was"; exit 1; }
rm -f "$FAILED"
TEXT="DNS goes through systemd-resolved now"
# Docker looks for systemd-resolved only when it starts. Restarted only when that stops no
# container for certain: a docker that doesn't answer is left alone.
if systemctl is-active --quiet docker; then
  LR="$(docker info --format '{{.LiveRestoreEnabled}}' 2>/dev/null)" || LR=""
  if [ "$LR" = true ] || { [ "$LR" = false ] && C="$(docker ps -q 2>/dev/null)" && [ -z "$C" ]; }; then
    systemctl restart docker || TEXT="$TEXT; Docker didn't start again (sudo systemctl status docker)"
  else TEXT="$TEXT; restart Docker when its containers may stop, so new ones use it too"; fi
fi
said "$TEXT"
EOF
}
# dhcpcd_hook: systemd-resolved keeps one list of DNS servers per interface, and dhcpcd hands over
# one per protocol (eth0.dhcp, eth0.ra): a router advert without DNS servers, minutes later,
# would drop the ones DHCP gave. dhcpcd's hook merges them.
has_dhcpcd_hook() { grep -q sb_resolvconf "$ETC/dhcpcd.enter-hook" 2>/dev/null; }
dhcpcd_hook() {
  has_dhcpcd_hook && return 0
  cat >"$TMP/dhcpcd-hook" <<'EOF'
# Switchboard: systemd-resolved's resolvconf takes one list of DNS servers per interface, and
# dhcpcd has one per protocol (eth0.dhcp, eth0.ra): merged here, or the last would replace the rest
case "$(readlink -f "$(command -v resolvconf 2>/dev/null)" 2>/dev/null)" in */resolvectl)
  sb_resolvconf() {
    case "$1" in -a|-d) ;; *) resolvconf "$@"; return ;; esac
    sb_d="${SB_RESOLVCONF_DIR:-/run/switchboard-resolvconf}" sb_i="${2%.*}"
    mkdir -p "$sb_d"
    if [ "$1" = -a ]; then cat >"$sb_d/$2"; else rm -f "$sb_d/$2"; fi
    set -- "$sb_d/$sb_i".*
    if [ -e "$1" ]; then cat "$@" | resolvconf -a "$sb_i"; else resolvconf -d "$sb_i"; fi
  }
  resolvconf=sb_resolvconf ;;
esac
EOF
  # shellcheck disable=SC2016 # (expanded by root's sh)
  as_root sh -c '[ -e "$2" ] || { : >"$2" && chmod 644 "$2"; }; cat "$1" >>"$2"' sh "$TMP/dhcpcd-hook" "$ETC/dhcpcd.enter-hook"
}
# dhcpcd_repair: a move from before the hook, whose DNS may be gone already
dhcpcd_repair() {
  pgrep -x dhcpcd >/dev/null 2>&1 && systemctl is-active --quiet systemd-resolved && ! has_dhcpcd_hook || return 0
  as_root true
  dhcpcd_hook || return 0
  for i in $(ip -o route show default 2>/dev/null | sed -n 's/.* dev \([^ ]*\).*/\1/p' | sort -u); do as_root dhcpcd -n "$i" >/dev/null 2>&1 || true; done
  n=0
  until getent ahosts deb.debian.org >/dev/null 2>&1 || [ "$n" -ge 20 ]; do n=$((n + 1)); sleep 1; done
  DNS_TEXT="DNS servers from DHCP and router adverts are kept together now"
}
# dns_for_tailscale STEP: that move, where it's needed. DNS_TEXT is what came of it ("" when
# there was nothing to do); it fails when the DNS was left as it was. A move that failed once is
# tried again only by `setup-host.sh dns`: each try stops Tailscale.
dns_for_tailscale() {
  DNS_TEXT="" n=0
  while systemctl is-active --quiet switchboard-dns && [ "$n" -lt 800 ]; do n=$((n + 1)); sleep 1; done # (an earlier run's)
  dns_conflict || { dhcpcd_repair; return 0; }
  if [ "$1" != dns ] && [ -e "$ETC/resolv.conf.switchboard-failed" ]; then
    DNS_TEXT="DNS left as it is, moving it to systemd-resolved failed before (to try again: setup-host.sh dns)"
    return 1
  fi
  as_root true || { DNS_TEXT="DNS left as it is: sudo refused"; return 1; }
  step "$1" run "Moving DNS to systemd-resolved: dhcpcd and Tailscale overwrite each other's settings. If the connection drops, wait a minute and set up again"
  apt_ready
  dns_script >"$TMP/dns.sh"
  dhcpcd_hook || true
  as_root rm -f "$RUND/switchboard-dns.result"
  if as_root install -m 700 "$TMP/dns.sh" "$RUND/switchboard-dns.sh" &&
    as_root systemd-run --quiet --collect --wait --unit=switchboard-dns -p RuntimeMaxSec=600 -p TimeoutStopSec=180 sh "$RUND/switchboard-dns.sh" "$ETC" "$RUND" >/dev/null 2>&1; then
    DNS_TEXT="$(cat "$RUND/switchboard-dns.result")"
  else
    DNS_TEXT="DNS left as it is, names on the tailnet may stop working: $(cat "$RUND/switchboard-dns.result" 2>/dev/null || echo "systemd-run failed")"
    return 1
  fi
}

# dk: docker as this user, or as root while the user can't use it yet
dk() { if docker info >/dev/null 2>&1; then docker "$@"; else as_root docker "$@"; fi; }

# user_systemd: this user's own systemd answers (lingering starts it, but doesn't wait for it)
user_systemd() {
  systemctl --user show-environment >/dev/null 2>&1 || {
    as_root systemctl start "user@$(id -u).service" >/dev/null 2>&1 || true
    systemctl --user show-environment >/dev/null 2>&1 || return 1
  }
  user_bus
}
# can_root: as_root works without asking (the whole setup may ask, `kvm` alone has nobody to)
can_root() { [ "$MODE" != kvm ] || [ "$(id -u)" = 0 ] || [ -n "$SUDO_PASS" ] || sudo -n true 2>/dev/null; }
# user_bus: and its message bus, which starting the chats' VMs needs. A new Debian may have none,
# and one installed since (Docker brings it) isn't running yet.
user_bus() {
  if [ "$(id -u)" = 0 ] || [ -e "$XDG_RUNTIME_DIR/bus" ]; then return 0; fi
  if command -v apt-get >/dev/null 2>&1 && ! dpkg-query -W -f='${Status}\n' dbus-user-session 2>/dev/null | grep -q 'ok installed' && can_root; then
    as_root true # (asks for the password here, not into /dev/null)
    apt_get install -y -qq dbus-user-session >/dev/null 2>&1 || true
  fi
  systemctl --user daemon-reload >/dev/null 2>&1 || true
  systemctl --user start dbus.socket >/dev/null 2>&1 || true
}

# ---- Docker for agents: a VM per chat, where this computer has KVM ----
SBCTL="$HOME/.local/bin/swbctl"
# vm_check: "ready", "fix <why>" or "none <why>" (swbctl machine setup --kvm --check), asked as
# a service of the user's own systemd: with the groups the machine's service has, not this
# shell's
vm_check() {
  if [ "$(id -u)" = 0 ]; then VC="$("$SBCTL" machine setup --kvm --check 2>/dev/null)" || VC=""
  else VC="$(systemd-run --user --quiet --collect --pipe --wait "$SBCTL" machine setup --kvm --check 2>/dev/null </dev/null)" || VC=""; fi
  case "$VC" in ready|"fix "*|"none "*) return 0 ;; esac
  # (a swbctl from before --check)
  if [ -e "$DEVKVM" ]; then VC="fix this swbctl can't check it"; else VC="none no KVM: no /dev/kvm"; fi
}
# docker_for_agents never fails the setup: the machine is in the pool without it
docker_for_agents() {
  step kvm run "Docker for agents"
  vm_check
  case "$VC" in
    ready) step kvm ok "Ready"; echo "@result docker=ready"; return ;;
    "none "*) step kvm skip "Not here: ${VC#none }"; echo "@result docker=none"; return ;;
  esac
  AGAIN="sudo $SBCTL machine setup --kvm"
  [ "$(id -u)" = 0 ] || AGAIN="$AGAIN --user $ME"
  if ! can_root; then
    step kvm skip "Not ready (${VC#fix }). Run on that computer: $AGAIN"; echo "@result docker=none"; return
  fi
  as_root true
  step kvm run "Installing what Docker for agents needs"
  if [ "$(id -u)" = 0 ]; then set -- ; else set -- --user "$ME"; fi
  if ! with_apt "$TMP/kvm.log" "$SBCTL" machine setup --kvm "$@"; then
    step kvm skip "Not ready: $(tail -1 "$TMP/kvm.log" | sed 's/^error: //' | cut -c1-300)"; echo "@result docker=none"; return
  fi
  vm_check
  case "$VC" in
    ready)
      # (the service looks again only every 10 minutes)
      rm -f "$XDG_RUNTIME_DIR/sbm/online"
      systemctl --user restart switchboard-machine >/dev/null 2>&1 || true
      n=0
      until [ -e "$XDG_RUNTIME_DIR/sbm/online" ] || [ "$n" -ge 120 ] || systemctl --user is-failed --quiet switchboard-machine; do n=$((n + 1)); sleep 1; done
      if [ -e "$XDG_RUNTIME_DIR/sbm/online" ]; then step kvm ok "Ready"; echo "@result docker=ready"
      else step kvm skip "Installed, but the machine isn't back online yet"; echo "@result docker=offline"; fi ;;
    *) step kvm skip "Installed, and it counts once this computer restarts (${VC#* })"; echo "@result docker=restart" ;;
  esac
}

# ---- this computer ----
step os run "Checking the system"
valid_net || fail os "Unknown network for $MODE: $NET $NETARG (see the top of setup-host.sh)."
[ "$(uname -s)" = Linux ] || fail os "Switchboard needs Linux (this is $(uname -s))."
command -v systemctl >/dev/null || fail os "Switchboard runs as a systemd service; this system has no systemd."
case "$(uname -m)" in x86_64|aarch64|arm64) ;; *) fail os "Unsupported processor: $(uname -m)." ;; esac
# a server from before the single binary (switchboardd.service) would hold port 7777 and leave
# the new unit restarting: it is moved over by hand (stop it, keep its data), not here; said
# before anything is installed. Kept for the migration from pre-1.0 builds.
if [ "$MODE" = server ] && { systemctl --user is-active --quiet switchboardd 2>/dev/null || systemctl --user is-enabled --quiet switchboardd 2>/dev/null; }; then fail os "An older Switchboard server (switchboardd.service) is set up here: stop it first (systemctl --user disable --now switchboardd), then run this again. Its data stays."; fi
check_sudo
step os ok "Linux, $(uname -m)"
if [ "$MODE" = kvm ]; then
  [ -x "$SBCTL" ] || fail os "$ME has no machine set up here ($SBCTL is missing)."
  user_systemd || fail os "$ME's own systemd doesn't answer: $(systemctl --user show-environment 2>&1 | tail -1)"
  docker_for_agents
  exit 0
fi
if [ "$MODE" = dns ]; then
  dns_for_tailscale dns || fail dns "$DNS_TEXT"
  if [ -n "$DNS_TEXT" ]; then step dns ok "$DNS_TEXT"; else step dns skip "Nothing to change"; fi
  exit 0
fi

step git run "git"
if command -v git >/dev/null && command -v curl >/dev/null; then step git skip "git and curl are there"
else as_root true; apt_ready; pkg_install git curl ca-certificates >/dev/null 2>&1 || fail git "Couldn't install git and curl (no apt, dnf or pacman?)."; step git ok "Installed git and curl"; fi

# ---- Docker ----
# Docker CE, from Docker's own repository (its script, get.docker.com, sets the repository up
# and installs docker-ce, docker-ce-cli, containerd.io and the buildx and compose plugins); on
# Arch, Arch's package (get.docker.com has no Arch branch), kept up to date by pacman. A
# distribution's own Docker (docker.io, moby-engine…) is replaced by Docker CE, and Docker CE
# is updated, only while no chat runs: that restarts Docker. Images, volumes and containers
# stay (/var/lib/docker). Then live-restore is turned on: chats keep running while Docker
# restarts or updates (switchboard-core: docs/site/how-to/add-machines.md, "Docker").
DJ="$ETC/docker/daemon.json"
CE_PKGS="docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin"
# what a distribution's Docker comes as (Docker's own uninstall lists): removed before Docker CE
DISTRO_PKGS="docker.io docker-doc docker-compose docker-compose-v2 docker-buildx podman-docker containerd runc moby-engine moby-cli moby-buildx moby-compose moby-containerd moby-runc docker docker-client docker-client-latest docker-common docker-latest docker-latest-logrotate docker-logrotate docker-engine"
# docker_source: none, ce, distro <package>, arch, snap or other (a static install, Docker
# Desktop…: left as it is)
docker_source() {
  command -v docker >/dev/null 2>&1 || { echo none; return; }
  if command -v snap >/dev/null 2>&1 && snap list docker >/dev/null 2>&1; then echo snap; return; fi
  if command -v pacman >/dev/null 2>&1 && pacman -Qq docker >/dev/null 2>&1; then echo arch; return; fi
  if command -v dpkg-query >/dev/null 2>&1; then
    dpkg-query -W -f='${Status}\n' docker-ce 2>/dev/null | grep -q 'ok installed' && { echo ce; return; }
    for p in docker.io moby-engine docker-engine; do
      dpkg-query -W -f='${Status}\n' "$p" 2>/dev/null | grep -q 'ok installed' && { echo "distro $p"; return; }
    done
    # (Docker CE's install stopped half way: its client without its daemon)
    dpkg-query -W -f='${Status}\n' docker-ce-cli 2>/dev/null | grep -q 'ok installed' && { echo none; return; }
  fi
  if command -v rpm >/dev/null 2>&1; then
    rpm -q docker-ce >/dev/null 2>&1 && { echo ce; return; }
    # (only where dnf can remove it and Docker's script install: an rpm system without dnf
    # (zypper…) keeps its Docker as it is: other)
    if command -v dnf >/dev/null 2>&1; then
      for p in moby-engine docker docker-engine; do rpm -q "$p" >/dev/null 2>&1 && { echo "distro $p"; return; }; done
    fi
  fi
  echo other
}
# installed_of LIST: the packages of LIST installed here
installed_of() {
  for p in $1; do
    if command -v dpkg-query >/dev/null 2>&1; then dpkg-query -W -f='${Status}\n' "$p" 2>/dev/null | grep -q 'ok installed' && printf '%s ' "$p"
    elif command -v rpm >/dev/null 2>&1; then rpm -q "$p" >/dev/null 2>&1 && printf '%s ' "$p"; fi
  done
  return 0
}
# chats_running: how many of Switchboard's chat containers run on this Docker; chats_are N:
# "1 chat is" / "N chats are"
chats_running() { dk ps -q --filter label=switchboard.thread 2>/dev/null | grep -c . || true; }
chats_are() { if [ "$1" = 1 ]; then echo "1 chat is"; else echo "$1 chats are"; fi; }
# others_running: the names of the running containers that aren't Switchboard's (no
# switchboard=1 label: the user's own, which Docker's restart would stop), comma-separated,
# the first 10 and how many more ("" when none)
others_running() {
  dk ps --format '{{.Label "switchboard"}} {{.Names}}' 2>/dev/null | awk '$1 != "1" {n++; if (n <= 10) l = l (l == "" ? "" : ", ") $NF} END {if (n > 10) l = l " and " (n - 10) " more"; print l}'
}
# others_names: every running container that isn't Switchboard's, one name a line (what a
# restart that goes ahead is checked against afterwards: others_running names the first 10)
others_names() { dk ps --format '{{.Label "switchboard"}} {{.Names}}' 2>/dev/null | awk '$1 != "1" {print $NF}'; }
# others_gone NAMES: which of NAMES (others_names, before a restart) no longer run, as
# others_running says them (live-restore can keep containers through a restart; the step says
# which it didn't)
others_gone() {
  dk ps --format '{{.Names}}' >"$TMP/running-now" 2>/dev/null || :
  printf '%s\n' "$1" | awk -v f="$TMP/running-now" 'BEGIN {while ((getline x < f) > 0) now[x] = 1} $0 != "" && !($0 in now) {n++; if (n <= 10) l = l (l == "" ? "" : ", ") $0} END {if (n > 10) l = l " and " (n - 10) " more"; print l}'
}
# said_gone: after a restart that went ahead though containers that aren't Switchboard's ran
# (OA: their names before it), the step says which of them it stopped, or that none
said_gone() {
  [ -n "$OA" ] || return 0
  G="$(others_gone "$OA")"
  if [ -n "$G" ]; then DOCKER_TEXT="$DOCKER_TEXT; stopped by the restart: $G"; else DOCKER_TEXT="$DOCKER_TEXT; containers that aren't Switchboard's kept running"; fi
}
# held_for TEXT: the step's words when containers that aren't Switchboard's (O) hold a restart
# of Docker back
held_for() { WAITS=1 DOCKER_TEXT="$1 restarts Docker, which can stop containers that aren't Switchboard's: $O. Stop them and set up again, or set up again with --move-docker-anyway (the restart may stop them)"; }
docker_version() { dk version --format '{{.Server.Version}}' 2>/dev/null || dk --version 2>/dev/null | sed -n 's/^Docker version \([^,]*\).*/\1/p'; }
# ce_missing: the packages of CE_PKGS not installed (a plugin an older install lacks)
ce_missing() {
  for p in $CE_PKGS; do case " $(installed_of "$p") " in *" $p "*) ;; *) printf ' %s' "$p" ;; esac; done
  return 0
}
# ce_update: Docker CE's newer version in its repository ("" when none)
ce_update() {
  if command -v apt-get >/dev/null 2>&1; then
    apt_get update -qq >&2 || true
    apt-cache policy docker-ce 2>/dev/null | awk '/Installed:/{i=$2} /Candidate:/{c=$2} END{if (c != "" && c != "(none)" && c != i) print c}' | sed 's/^[0-9]*://; s/[-~].*//'
  elif command -v dnf >/dev/null 2>&1; then
    as_root dnf -q check-update docker-ce 2>/dev/null | awk '$1 ~ /^docker-ce\./{print $2}' | sed 's/^[0-9]*://; s/-.*//'
  fi
}
ce_install() { # PACKAGES: installs or updates them from Docker's repository
  if command -v apt-get >/dev/null 2>&1; then apt_get install -y -qq "$@"
  else as_root dnf install -y -q "$@" && as_root dnf upgrade -y -q "$@"; fi
}
# ctd_same_line: Docker's containerd.io stays on its release line (2.4.x) through the update
# (apt; elsewhere unknown, so no): a new line can change the shims running containers use
ctd_same_line() {
  command -v apt-get >/dev/null 2>&1 || return 1
  P="$(apt-cache policy containerd.io 2>/dev/null | awk '/Installed:/{i=$2} /Candidate:/{c=$2} END{print i " " c}' | sed 's/[0-9]*://g')"
  I="${P%% *}" C="${P#* }"
  if [ -z "$I" ] || [ "$I" = "(none)" ]; then return 1; fi
  if [ -z "$C" ] || [ "$C" = "(none)" ] || [ "$C" = "$I" ]; then return 0; fi
  [ "$(echo "$I" | cut -d. -f1-2)" = "$(echo "$C" | cut -d. -f1-2)" ]
}
# docker_restart: the new Docker's daemon running (with chats running only for a patch update
# with live-restore on: they keep running)
docker_restart() {
  as_root systemctl daemon-reload >/dev/null 2>&1 || true
  as_root systemctl enable containerd.service docker.service >/dev/null 2>&1 || true
  as_root systemctl restart containerd.service >/dev/null 2>&1 || true # (Docker's containerd.io: its own shims)
  dockerd_restart
}
dockerd_restart() {
  as_root systemctl restart docker.service >/dev/null 2>&1 || fail docker "Docker didn't start again (sudo systemctl status docker)."
  docker_answers || fail docker "Docker doesn't answer after its restart (sudo systemctl status docker)."
}
docker_answers() {
  n=0
  until dk info >/dev/null 2>&1; do n=$((n + 1)); [ $n -lt 30 ] || return 1; sleep 1; done
}
# Docker's script (its repository, then Docker CE), in two parts: fetched before anything on
# this computer changes, run after
fetch_docker() {
  if ! curl -fsSL --retry 3 https://get.docker.com -o "$TMP/get-docker.sh" || ! [ -s "$TMP/get-docker.sh" ]; then
    fail docker "Couldn't download Docker's installer (https://get.docker.com): nothing was changed."
  fi
  # (and Docker's repository answers: the packages come from there)
  curl -fsSL --retry 3 -o /dev/null https://download.docker.com/linux/ || fail docker "Docker's repository (https://download.docker.com) doesn't answer: nothing was changed."
}
run_docker() { with_apt "$TMP/get-docker.log" sh "$TMP/get-docker.sh"; }
get_docker() {
  fetch_docker
  run_docker || fail docker "Docker's installer failed: $(tail -1 "$TMP/get-docker.log") (see: curl -fsSL https://get.docker.com | sudo sh)."
}
# distro_back RM: the distribution's Docker again (the move to Docker CE failed half way), so
# this computer isn't left without a Docker
distro_back() {
  # shellcheck disable=SC2086 # ($1: package names, split on purpose)
  if command -v apt-get >/dev/null 2>&1; then apt_get install -y -qq $1 >/dev/null 2>&1 || true
  else as_root dnf install -y -q $1 >/dev/null 2>&1 || true; fi
  as_root systemctl start containerd.service docker.service >/dev/null 2>&1 || as_root systemctl start docker.service >/dev/null 2>&1 || true
  # (said as it went: BACK is the failure line's last sentence)
  if dk info >/dev/null 2>&1; then BACK="The distribution's Docker ($1) runs again."
  else BACK="The distribution's Docker ($1) couldn't be started again: this computer has no working Docker until it is installed (sudo systemctl status docker)."; fi
}
# ce_failed LOG NEW: Docker CE's update didn't install (a held package, a lock, a broken
# repository). A Docker that still answers is left as it is, and said; one that doesn't fails
# the step.
ce_failed() {
  dk info >/dev/null 2>&1 || fail docker "Couldn't update Docker CE: $(tail -1 "$1") (and Docker doesn't answer now: sudo systemctl status docker)."
  WAITS=1 DOCKER_TEXT="Docker $(docker_version): the update to $2 couldn't be installed ($(tail -1 "$1" | cut -c1-200)); Docker was left as it is"
}

step docker run "Docker"
SRC="$(docker_source)" DOCKER_TEXT="" WAITS="" CHANGED=""
# (root first, out of the command substitutions below: asking for the password ends this run)
case "$SRC" in
  none|ce|distro*) as_root true; apt_ready ;;
  *) docker info >/dev/null 2>&1 || as_root true ;;
esac
case "$SRC" in
  none)
    if command -v pacman >/dev/null; then
      pkg_install docker docker-buildx docker-compose >/dev/null 2>&1 || pkg_install docker >/dev/null 2>&1 || fail docker "Couldn't install Docker (see: sudo pacman -S docker)."
    else
      get_docker
    fi
    as_root systemctl enable --now docker >/dev/null 2>&1 || true
    CHANGED=1 DOCKER_TEXT="Installed Docker $(docker_version)" ;;
  "distro "*)
    N="$(chats_running)" O="$(others_running)" OA="$(others_names)"
    if [ "$N" -gt 0 ]; then
      WAITS=1 DOCKER_TEXT="Docker $(docker_version) is the distribution's (${SRC#distro }): $(chats_are "$N") running: the move to Docker CE waits until they stop (Set up again then)"
    elif [ -n "$O" ] && [ -z "$MOVE_ANYWAY" ]; then
      held_for "Docker $(docker_version) is the distribution's (${SRC#distro }): the move to Docker CE"
    else
      RM="$(installed_of "$DISTRO_PKGS")"
      RM="${RM% }"
      fetch_docker # (before the old one goes: no installer, no move)
      # stopped first: removing the packages can leave their dockerd and containerd running,
      # over Docker CE's files (measured on Debian 13: the old daemon kept serving, without
      # its docker-proxy, and the old containerd refused Docker CE's shim)
      as_root systemctl stop docker.socket docker.service containerd.service >/dev/null 2>&1 || true
      # (removed, not purged: /var/lib/docker, its images and volumes, stays for Docker CE)
      # shellcheck disable=SC2086 # (RM: package names, split on purpose)
      if command -v apt-get >/dev/null 2>&1; then apt_get remove -y -qq $RM >/dev/null 2>&1
      else as_root dnf remove -y -q $RM >/dev/null 2>&1; fi || { distro_back "$RM"; fail docker "Couldn't remove the distribution's Docker. $BACK"; }
      # (Docker CE didn't install: the distribution's Docker comes back, rather than none)
      run_docker || { distro_back "$RM"; fail docker "Docker's installer failed: $(tail -1 "$TMP/get-docker.log" | cut -c1-200). $BACK"; }
      docker_restart
      CHANGED=1 DOCKER_TEXT="Moved to Docker CE $(docker_version) (from ${SRC#distro }; images and volumes kept)"
      said_gone
    fi ;;
  ce)
    NEW="$(ce_update)" CE_MISSING="$(ce_missing)"
    if [ -n "$NEW" ]; then
      N="$(chats_running)" V="$(docker_version)" O="$(others_running)" OA="$(others_names)"
      # a patch release (29.10.0 → 29.10.2), containerd.io on its release line, with
      # live-restore on, keeps the chats running through it (measured: the same process, its
      # ports, exec and logs; Docker supports live-restore across patch releases only), so it
      # doesn't wait for them
      KEEPS="" # (the restart keeps containers running)
      if { [ "$N" -gt 0 ] || [ -n "$O" ]; } && [ "${V%.*}" = "${NEW%.*}" ] && [ "$(dk info --format '{{.LiveRestoreEnabled}}' 2>/dev/null)" = true ] && ctd_same_line; then KEEPS=1; fi
      if [ -n "$KEEPS" ]; then
        # shellcheck disable=SC2086 # (package names)
        if ce_install $CE_PKGS >"$TMP/ce.log" 2>&1; then
          docker_restart
          if [ "$N" -gt 0 ]; then CHANGED=1 DOCKER_TEXT="Updated Docker CE to $(docker_version) ($(chats_are "$N") running on: live-restore)"
          else CHANGED=1 DOCKER_TEXT="Updated Docker CE to $(docker_version) (containers running on: live-restore)"; fi
        else ce_failed "$TMP/ce.log" "$NEW"; fi
      elif [ "$N" -gt 0 ]; then
        WAITS=1 DOCKER_TEXT="Docker $(docker_version): $(chats_are "$N") running: the update to $NEW waits until they stop (Set up again then)"
        # shellcheck disable=SC2086 # (package names)
        [ -z "$CE_MISSING" ] || { ce_install $CE_MISSING >/dev/null 2>&1 && DOCKER_TEXT="$DOCKER_TEXT; added$CE_MISSING"; }
      elif [ -n "$O" ] && [ -z "$MOVE_ANYWAY" ]; then
        held_for "Docker $V: the update to $NEW"
        # shellcheck disable=SC2086 # (package names)
        [ -z "$CE_MISSING" ] || { ce_install $CE_MISSING >/dev/null 2>&1 && DOCKER_TEXT="$DOCKER_TEXT; added$CE_MISSING"; }
      else
        # shellcheck disable=SC2086 # (package names)
        if ce_install $CE_PKGS >"$TMP/ce.log" 2>&1; then
          docker_restart
          CHANGED=1 DOCKER_TEXT="Updated Docker CE to $(docker_version)"
          said_gone # (--move-docker-anyway: which of the containers that aren't Switchboard's it stopped)
        else ce_failed "$TMP/ce.log" "$NEW"; fi
      fi
    elif [ -n "$CE_MISSING" ]; then
      # shellcheck disable=SC2086 # (package names)
      ce_install $CE_MISSING >"$TMP/ce.log" 2>&1 || fail docker "Couldn't install$CE_MISSING: $(tail -1 "$TMP/ce.log")."
      CHANGED=1 DOCKER_TEXT="Docker CE $(docker_version), added$CE_MISSING"
    fi ;;
esac
# not_ours: why Docker's settings here aren't the setup's to change ("" when they are)
not_ours() {
  if dk info --format '{{.SecurityOptions}}' 2>/dev/null | grep -q rootless; then echo "rootless Docker (its own ~/.config/docker/daemon.json)"
  elif [ "$SRC" = snap ]; then echo "Docker from a snap (its own settings)"
  elif [ "$SRC" = other ] && ! as_root test -e "$DJ" && ! systemctl cat docker >/dev/null 2>&1; then echo "this Docker isn't the system's service"; fi
}
# merge_daemon KEY: sets KEY in $DJ, its other settings kept (swbctl docker-config KEY).
# 1: WHY says why it was left alone; 2: no swbctl here (yet) that can.
merge_daemon() {
  WHY="" merged=""
  as_root cat "$DJ" >"$TMP/daemon.in" 2>/dev/null || { WHY="$DJ can't be read"; return 1; }
  for b in ${SB_SWBCTL:+"$SB_SWBCTL"} "$HERE/swbctl" "$HOME/.local/bin/swbctl"; do
    [ -x "$b" ] || continue
    if "$b" docker-config "$1" "$TMP/daemon.in" >"$TMP/daemon.json" 2>"$TMP/daemon.err"; then merged=1; break; fi
    grep -q "isn't readable" "$TMP/daemon.err" && { WHY="$DJ was left alone, it isn't valid JSON ($(tail -1 "$TMP/daemon.err" | sed 's/^error: //')): fix it, then Set up again"; return 1; }
  done
  [ -n "$merged" ] || return 2
  ! cmp -s "$TMP/daemon.in" "$TMP/daemon.json" || return 0
  # (Docker's own check of the new file, where this dockerd has one (23.0 on): a file
  # Docker wouldn't start with is never put in place)
  if command -v dockerd >/dev/null 2>&1 && dockerd --help 2>&1 | grep -q -- '--validate' &&
    ! as_root dockerd --validate --config-file "$TMP/daemon.json" >"$TMP/daemon.err" 2>&1; then
    WHY="$DJ was left alone, Docker doesn't accept it with $1 added ($(tail -1 "$TMP/daemon.err" | cut -c1-200))"; return 1
  fi
  # (dns comes after live-restore: the file from before both is the one to keep)
  if [ "$1" != dns ] || ! as_root test -e "$DJ.before-switchboard"; then as_root cp -p "$DJ" "$DJ.before-switchboard" 2>/dev/null || true; fi
  # (written into the file that is there: its owner and mode stay (one kept private for a
  # proxy's password stays private), and a link is followed, not replaced)
  as_root cp "$TMP/daemon.json" "$DJ" || { WHY="couldn't write $DJ"; return 1; }
}
# live-restore: chats keep running while Docker restarts. Not in swarm mode (Docker refuses
# both), not for rootless Docker or a snap (their own settings, which this leaves alone).
# daemon.json's other settings stay as they are (swbctl docker-config); one that isn't JSON is
# left alone and said. LR: what to say; LR_LATER: no swbctl here yet to merge with (a machine
# set up for the first time): done again once the machine's swbctl is installed.
live_restore() {
  LR="" LR_LATER=""
  docker info >/dev/null 2>&1 || as_root true
  [ "$(dk info --format '{{.LiveRestoreEnabled}}' 2>/dev/null)" = true ] && { LR="live-restore on"; return 0; }
  case "$(dk info --format '{{.Swarm.LocalNodeState}}' 2>/dev/null)" in
    active|pending) LR="live-restore off: this Docker is in swarm mode, which can't have it"; return 0 ;;
  esac
  W="$(not_ours)"
  [ -z "$W" ] || { LR="live-restore left to you: $W"; return 0; }
  # (set on dockerd's command line too, Docker refuses to start: "specified both as a flag
  # and in the configuration file")
  if pgrep -a -x dockerd 2>/dev/null | grep -q -- '--live-restore'; then LR="live-restore left to you: it is set on dockerd's command line (its service), which a setting in $DJ would clash with"; return 0; fi
  if as_root test -s "$DJ"; then
    rc=0
    merge_daemon live-restore || rc=$?
    case "$rc" in 1) LR="live-restore off: $WHY"; return 0 ;; 2) LR_LATER=1; return 0 ;; esac
  else
    printf '{\n  "live-restore": true\n}\n' >"$TMP/daemon.json"
    if ! { as_root mkdir -p "$ETC/docker" && as_root install -m 644 "$TMP/daemon.json" "$DJ"; }; then LR="live-restore off: couldn't write $DJ"; return 0; fi
  fi
  # (a reload: running containers are untouched; live-restore is one of the settings a reload takes)
  as_root systemctl reload docker >/dev/null 2>&1 || as_root pkill -HUP -x dockerd >/dev/null 2>&1 || true
  n=0
  while [ "$(dk info --format '{{.LiveRestoreEnabled}}' 2>/dev/null)" != true ]; do
    n=$((n + 1)); [ $n -ge 10 ] && { LR="live-restore set in $DJ, but Docker didn't take it on reload (sudo journalctl -u docker): it will at Docker's next restart"; return 0; }
    sleep 1
  done
  LR="live-restore on" CHANGED=1
}
# builds_lack_dns: `docker build` here gets only DNS servers its steps can't reach. It takes the
# computer's list as it is, a router's link-local fe80::… included, which works on the
# computer's own link only; `docker run` drops those and falls back to 8.8.8.8.
builds_lack_dns() {
  servers() { awk '$1 == "nameserver" {sub(/%.*/, "", $2); print $2}' "$1" 2>/dev/null; }
  L="$(servers "$ETC/resolv.conf")"
  [ "$L" != 127.0.0.53 ] || L="$(servers "$RUND/systemd/resolve/resolv.conf")" # (as Docker does)
  L="$(printf '%s\n' "$L" | grep -vE '^(127\.|::1$|$)')" || return 1 # (none: Docker uses 8.8.8.8)
  ! printf '%s\n' "$L" | grep -q '[.]' || return 1
  # (IPv6 only: its containers have none unless Docker's default network was given it)
  [ "$(dk network inspect bridge --format '{{.EnableIPv6}}' 2>/dev/null)" != true ] || ! printf '%s\n' "$L" | grep -qviE '^fe[89ab]'
}
# docker_dns: there, Docker gets the servers `docker run` uses anyway. DD: what to say; DD_LATER:
# no swbctl here yet. Docker takes the setting only when it starts, so nothing is written until
# that restart can go ahead: a later run would find it set and never restart.
docker_dns() {
  DD="" DD_LATER=""
  builds_lack_dns || return 0
  : >"$TMP/dns.in"
  ! as_root test -s "$DJ" || as_root cat "$DJ" >"$TMP/dns.in" 2>/dev/null || true
  # (set already; an empty list is none)
  ! tr -d ' \t\r\n' <"$TMP/dns.in" | grep -q '"dns":\["' && ! pgrep -a -x dockerd 2>/dev/null | grep -q -- ' --dns[ =]' || return 0
  LACK="image builds can't resolve names here"
  W="$(not_ours)"
  [ -n "$W" ] || systemctl cat docker >/dev/null 2>&1 || W="this Docker isn't the system's service" # (nothing to restart)
  [ -z "$W" ] || { DD="$LACK, Docker's DNS is left to you: $W"; return 0; }
  [ -z "$LR_LATER" ] || { DD_LATER=1; return 0; } # (live-restore first: it decides whether the restart stops anything)
  GONE="" O="$(others_running)" OA="$(others_names)"
  if [ "$(dk info --format '{{.LiveRestoreEnabled}}' 2>/dev/null)" != true ]; then
    C="$(dk ps -q 2>/dev/null)" || { DD="$LACK: Docker didn't say what runs, so it wasn't restarted"; return 0; }
    N="$(chats_running)"
    if [ "$N" -gt 0 ]; then
      WAITS=1 DD="$LACK until Docker gets a DNS server, which restarts it: $(chats_are "$N") running, so that waits until they stop (Set up again then)"
      return 0
    elif [ -n "$C" ] && [ -z "$MOVE_ANYWAY" ]; then
      WAITS=1 DD="$LACK until Docker gets a DNS server, which restarts it and can stop containers${O:+: $O}. Stop them and set up again, or set up again with --move-docker-anyway (the restart may stop them)"
      return 0
    fi
  fi
  if ! as_root test -s "$DJ"; then
    { as_root mkdir -p "$ETC/docker" && echo '{}' >"$TMP/daemon.json" && as_root install -m 644 "$TMP/daemon.json" "$DJ"; } || { DD="$LACK: couldn't write $DJ"; return 0; }
  fi
  rc=0
  merge_daemon dns || rc=$?
  case "$rc" in 1) DD="$LACK: $WHY"; return 0 ;; 2) DD_LATER=1; return 0 ;; esac
  step docker run "Restarting Docker with a DNS server for image builds"
  if ! as_root systemctl restart docker.service >/dev/null 2>&1 || ! docker_answers; then
    as_root cp "$TMP/daemon.in" "$DJ"
    as_root systemctl reset-failed docker.service >/dev/null 2>&1 || true
    dockerd_restart
    DD="$LACK: Docker didn't start with a DNS server set, so $DJ was put back as it was"
    return 0
  fi
  [ -z "$OA" ] || GONE="$(others_gone "$OA")"
  DD="image builds use 8.8.8.8 and 8.8.4.4 for DNS (they can't reach this network's own server)${GONE:+; stopped by the restart: $GONE}" CHANGED=1
}
# docker_said: the docker step's line, whatever it was so far
docker_said() {
  T="$DOCKER_TEXT${LR:+; $LR}${DD:+; $DD}"
  if [ -n "$CHANGED" ] && [ -z "$WAITS" ]; then step docker ok "$T"; else step docker skip "$T"; fi
}
live_restore
DD="" DD_LATER=""
[ "$MODE" != docker ] || docker_dns # (the others: once the network step is done with this computer's DNS)
if [ -z "$DOCKER_TEXT" ]; then
  DOCKER_TEXT="Docker $(docker_version)"
  [ "$SRC" != ce ] || DOCKER_TEXT="$DOCKER_TEXT (Docker CE, up to date)"
fi
docker_said
if [ "$MODE" = docker ]; then exit 0; fi # (swbctl docker-config update: the Docker step only)

# Joining the docker group takes effect at the next login. Until then the services run
# under sg docker, so nothing has to restart the user's session.
step docker-access run "Docker access for $ME"
SG=""
if docker info >/dev/null 2>&1; then step docker-access skip "$ME can use Docker"
else
  if ! id -nG "$ME" | tr ' ' '\n' | grep -qx docker; then
    as_root usermod -aG docker "$ME" || fail docker-access "Couldn't add $ME to the docker group."
  fi
  as_root systemctl start docker >/dev/null 2>&1 || true
  sg docker -c "docker info" >/dev/null 2>&1 || fail docker-access "Docker doesn't answer (sudo systemctl status docker)."
  SG="$(command -v sg)"
  step docker-access ok "$ME can use Docker"
fi

# the network step's id stays "tailscale" (the app's checklist row), whatever the network
NAME=""
if uses_tailscale; then
  WHAT=Tailscale; [ "$NET" = headscale ] && WHAT="Headscale ($LOGIN_HOST)"
  step tailscale run "$WHAT"
  dns_for_tailscale tailscale || true # (before the sign-in, and before anything needs a tailnet name)
  if ! command -v tailscale >/dev/null; then
    curl -fsSL --retry 3 https://tailscale.com/install.sh -o "$TMP/ts-install.sh" || fail tailscale "Couldn't download Tailscale's installer."
    with_apt "$TMP/ts-install.log" sh "$TMP/ts-install.sh" || fail tailscale "Tailscale's installer failed: $(tail -1 "$TMP/ts-install.log" | cut -c1-200)"
  fi
  # (an install that was stopped before it started it)
  systemctl is-active --quiet tailscaled || as_root systemctl enable --now tailscaled >/dev/null 2>&1 || true
  if ! tailscale status >/dev/null 2>&1; then
    as_root true # (asks for the password here, not inside the wait below)
    if [ "$NET" = headscale ]; then
      step tailscale run "Sign this computer into $LOGIN_HOST (a browser tab opens)"
      with_approval as_root tailscale up --login-server "$LOGIN" || fail tailscale "It wasn't added to $LOGIN_HOST in time; try again (or approve it there: headscale nodes register)."
    else
      step tailscale run "Sign this computer into your tailnet (a browser tab opens)"
      with_approval as_root tailscale up || fail tailscale "It wasn't added to the tailnet in time; try again."
    fi
  fi
  # Signed in isn't on the tailnet yet: device approval holds a new device until an admin
  # approves it (with_approval stops there), and Tailnet Lock until one of the tailnet's
  # signing devices signs it ("tailscale up" returns: the node runs, held back by its peers).
  # Until then nothing on the tailnet answers, so this waits.
  if needs_approval; then
    WHERE="Tailscale's admin console (Machines)"; [ "$NET" = headscale ] && WHERE="$LOGIN_HOST (headscale nodes register)"
    step tailscale run "Waiting for an admin to approve this computer in $WHERE"
    wait_until 600 needs_approval || fail tailscale "This computer wasn't approved within 30 minutes: approve it in $WHERE, then try again."
  fi
  if locked_now; then
    sign="$(sign_command)"
    step tailscale run "Tailnet Lock is on: waiting for one of your signing devices to sign this computer"
    [ -n "$sign" ] && echo "@sign $sign"
    wait_until 600 still_locked || fail tailscale "This computer wasn't signed within 30 minutes. On a signing device run: tailscale lock sign ${sign:-<its node key>} (Tailscale's admin console gives the command too: Machines, this computer, Sign machine), then try again."
  fi
  NAME="$(tailscale status --peers=false --json 2>/dev/null | sed -n 's/.*"DNSName": *"\([^"]*\)\.".*/\1/p' | head -1)"
  step tailscale ok "On the $( [ "$NET" = headscale ] && echo "Headscale network" || echo tailnet) as ${NAME:-this computer}${DNS_TEXT:+. $DNS_TEXT}"
elif [ "$NET" = mesh ]; then
  step tailscale run "The mesh ($NETARG)"
  # ZeroTier's interfaces are taps (as a VM's are), accepted only for a private network: on a
  # public one anyone may join, and every member could use the server
  TAP=""
  case "$NETARG" in zt*)
    command -v zerotier-cli >/dev/null || fail tailscale "zerotier-cli isn't installed, so $NETARG can't be checked."
    # (its JSON, by device: the text listing's columns can be shifted by a network's name)
    ZJ="$(as_root zerotier-cli -j listnetworks 2>/dev/null)" || ZJ=""
    if command -v jq >/dev/null; then
      ZT="$(printf '%s' "$ZJ" | jq -r --arg d "$NETARG" '[.[] | select(.portDeviceName == $d) | .type] | if length == 1 then .[0] else "unknown" end' 2>/dev/null)"
    elif command -v python3 >/dev/null; then
      ZT="$(printf '%s' "$ZJ" | python3 -I -c 'import json,sys; n=[x.get("type") for x in json.load(sys.stdin) if x.get("portDeviceName")==sys.argv[1]]; print(n[0] if len(n)==1 else "unknown")' "$NETARG" 2>/dev/null)"
    else
      fail tailscale "Can't read ZeroTier's network list without jq or python3: install one, then try again."
    fi
    [ "$ZT" = PRIVATE ] || fail tailscale "$NETARG isn't on a private ZeroTier network (it's ${ZT:-unknown}): anyone could join a public one and use the server."
    TAP="-allow-tap" ;;
  esac
  # the server itself says whether it may listen there, and where
  [ -x "$HERE/swbctl" ] || fail tailscale "swbctl isn't next to this script."
  CHECK="$("$HERE/swbctl" network check -listen-iface "$NETARG" ${NETCIDR:+-allow-cidr "$NETCIDR"} $TAP 2>&1)" || fail tailscale "$(printf '%s' "$CHECK" | tail -1 | sed 's/^error: //')"
  MESHURL="$(printf '%s\n' "$CHECK" | sed -n 's/^url=//p' | head -1)"
  SOURCES="$(printf '%s\n' "$CHECK" | sed -n 's/^sources=//p' | head -1)"
  [ -n "$MESHURL" ] || fail tailscale "$NETARG has no address yet: bring the mesh up first."
  step tailscale ok "$NETARG ($(mesh_kind "$NETARG")): open to every device in $SOURCES. These must all be your own devices."
else
  DNS_TEXT=""
  # (a Tailscale or Headscale network the computer was already on)
  if [ "$NET" = none ] && command -v tailscale >/dev/null && tailscale status >/dev/null 2>&1; then
    step tailscale run "The network"
    dns_for_tailscale tailscale || true
  fi
  step tailscale skip "$( [ "$NET" = local ] && echo "This computer only: reach it over an SSH tunnel" || echo "On your network already")${DNS_TEXT:+. $DNS_TEXT}"
fi

docker_dns
[ -z "$DD" ] || docker_said

step linger run "Staying up after logout"
LINGER=""
loginctl show-user "$ME" -p Linger 2>/dev/null | grep -q yes || { as_root loginctl enable-linger "$ME" || fail linger "Couldn't turn on lingering for $ME."; LINGER=1; }
user_systemd || fail linger "$ME's own systemd doesn't answer: $(systemctl --user show-environment 2>&1 | tail -1)"
if [ -n "$LINGER" ]; then step linger ok "On"; else step linger skip "Already on"; fi
# (a new login has the docker group, but the user's systemd keeps the groups it started with, and
# with lingering it runs on)
if [ -z "$SG" ] && [ "$(id -u)" != 0 ] && command -v sg >/dev/null &&
  ! systemd-run --user --quiet --collect --pipe --wait docker info >/dev/null 2>&1 </dev/null && sg docker -c "docker info" >/dev/null 2>&1 </dev/null; then
  SG="$(command -v sg)"
fi

# chat_limits: all chats' work together gets a memory ceiling below this computer's (as root,
# without asking for a password just for this; the app shows the command where it's missing)
chat_limits() {
  if [ "$(id -u)" != 0 ]; then
    command -v sudo >/dev/null 2>&1 || return 0
    [ -n "$SUDO_PASS" ] || sudo -n true 2>/dev/null || return 0
  fi
  W="$(as_root "$HOME/.local/bin/swbctl" machine setup --limits 2>&1)" ||
    echo "The memory ceiling for chats wasn't set: $(printf '%s\n' "$W" | tail -1 | cut -c1-300)"
}

# ---- the control plane ----
if [ "$MODE" = server ]; then
  # FLAGS: how the server is reached (tailscale keeps today's flags exactly); SERVE: publish
  # it with tailscale serve
  SERVE=""
  case "$NET" in
    tailscale)
      [ -n "$NAME" ] || fail tailscale "This computer has no tailnet name (MagicDNS off?)."
      URL="https://$NAME" FLAGS="-public-url $URL" SERVE=1 ;;
    headscale)
      # serve's HTTPS needs certificates, which a Headscale server may not give: then a
      # listener on tailscale0 instead (WireGuard encrypts it)
      if [ -n "$NAME" ] && tailscale status --json 2>/dev/null | tr -d ' \n' | grep -q "\"CertDomains\":\[[^]]*\"$NAME\""; then
        URL="https://$NAME" FLAGS="-public-url $URL -network headscale" SERVE=1
      else
        IP="$(tailscale ip -4 2>/dev/null | head -1)"
        printf '%s' "$IP" | grep -Eq '^100\.[0-9.]+$' || fail tailscale "This computer has no Headscale address (tailscale ip -4)."
        URL="http://$IP:7777"
        FLAGS="-listen-iface tailscale0 -allow-cidr 100.64.0.0/10 -allow-cidr fd7a:115c:a1e0::/48 -public-url $URL -network headscale"
        # shellcheck disable=SC2086 # (FLAGS: several flags, split on purpose; none has a space)
        CHECK="$("$HERE/swbctl" network check $FLAGS 2>&1)" || fail tailscale "$(printf '%s' "$CHECK" | tail -1 | sed 's/^error: //')"
      fi ;;
    mesh)
      URL="$MESHURL" FLAGS="-listen-iface $NETARG ${NETCIDR:+-allow-cidr $NETCIDR }${TAP:+$TAP }-public-url $URL -network $(mesh_kind "$NETARG")" ;;
    local)
      URL="http://127.0.0.1:7777" FLAGS="-network local" ;;
  esac
  step install run "Installing Switchboard"
  # Funnel would put it on the internet: refuse before installing or publishing anything
  if uses_tailscale; then
    FUNNEL="$(tailscale funnel status 2>&1)" || fail install "Couldn't check Tailscale Funnel: $FUNNEL"
    if printf '%s' "$FUNNEL" | grep -q "Funnel on"; then
      fail install "Tailscale Funnel is on here, which would put Switchboard on the internet. Turn it off first: tailscale funnel reset"
    fi
  fi
  [ -x "$HERE/swbctl" ] || fail install "swbctl isn't next to this script."
  mkdir -p "$HOME/.local/bin"
  NEW="$("$HERE/swbctl" version)" || fail install "swbctl doesn't run here."
  HAVE="$("$HOME/.local/bin/swbctl" version 2>/dev/null || echo none)"
  # a newer install is kept (older, the same, or one that can't be ordered: replaced)
  if [ "$HAVE" != none ] && [ "$("$HERE/swbctl" version --compare "$HAVE" "$NEW" 2>/dev/null)" = newer ]; then
    INSTALLED="$HAVE (newer than this swbctl's $NEW, so kept)"
  else
    # swbctl installs itself, as every update does: copied beside the installed one while hashed,
    # renamed over it, the build there before kept as swbctl.old, one update of the file at a
    # time (its lock), with its release's manifest and signature beside it, which the server
    # serves its machines (a machine that isn't a development build follows only a signed
    # release); none: a stale one goes
    SIGARG=""
    [ ! -f "$HERE/swbctl.sig" ] || SIGARG="--sig=$HERE/swbctl.sig"
    if ! OUT="$("$HERE/swbctl" install-self "$HOME/.local/bin/swbctl" ${SIGARG:+"$SIGARG"} 2>&1)"; then
      case "$OUT" in
        *'unknown command "install-self"'*) fail install "This swbctl ($NEW) is too old to install itself (swbctl install-self): use a newer one." ;;
      esac
      fail install "Couldn't install swbctl: $(printf '%s\n' "$OUT" | tail -n 1)"
    fi
    INSTALLED="$NEW"
  fi
  chat_limits
  UNIT="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/switchboard.service"
  mkdir -p "$(dirname "$UNIT")"
  RUN="%h/.local/bin/swbctl serve -addr 127.0.0.1:7777 $FLAGS"
  [ -z "$SG" ] || RUN="$SG docker -c 'exec $HOME/.local/bin/swbctl serve -addr 127.0.0.1:7777 $FLAGS'"
  cat >"$UNIT" <<EOF
[Unit]
Description=Switchboard control plane ($URL)
After=network-online.target docker.service

[Service]
ExecStart=$RUN
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
EOF
  systemctl --user daemon-reload
  systemctl --user enable switchboard >/dev/null 2>&1
  systemctl --user restart switchboard
  n=0; until curl -s -o /dev/null http://127.0.0.1:7777/api/v1/health; do
    n=$((n + 1)); [ $n -gt 50 ] && fail install "It didn't start: journalctl --user -u switchboard"; sleep 0.2
  done
  step install ok "Running $INSTALLED"

  if [ -n "$SERVE" ]; then
    step publish run "Publishing it on your $( [ "$NET" = headscale ] && echo "Headscale network" || echo tailnet)"
    if ! with_approval tailscale serve --bg 7777; then # it may need permission to, once
      as_root tailscale set --operator="$ME" >/dev/null 2>&1 || true
      with_approval tailscale serve --bg 7777 || fail publish "tailscale serve didn't work (HTTPS certificates on for the tailnet?)."
    fi
    step publish ok "$URL ($( [ "$NET" = headscale ] && echo "Headscale network" || echo tailnet) only)"
  elif [ "$NET" = local ]; then
    step publish skip "This computer only (127.0.0.1:7777): connect through an SSH tunnel"
  else
    n=0; until curl -s -o /dev/null "$URL/api/v1/health"; do # (from here, it comes in on lo)
      n=$((n + 1)); [ $n -gt 50 ] && fail publish "It doesn't answer on $URL: journalctl --user -u switchboard"; sleep 0.2
    done
    step publish ok "$URL (that mesh only)"
  fi
  echo "@result url=$URL"
  echo "@result network=$NET"
fi

# ---- a machine in the pool ----
if [ "$MODE" = machine ]; then
  # (the step id stays "agent", the app's checklist row; the text says what it is)
  step agent run "Joining your server"
  # (no token: the installer takes the one kept here for that server)
  if [ -z "${SERVER:-}" ] || { [ -z "${TOKEN:-}" ] && ! [ -f "${XDG_CONFIG_HOME:-$HOME/.config}/switchboard-machine/token" ]; }; then
    fail agent "The server's address and the machine token are needed."
  fi
  SERVER="${SERVER%/}"
  # https to a name, or http to this computer or a mesh IP address; nothing else reaches curl
  # or a shell
  case "$SERVER" in *"
"*) fail agent "That isn't a server address." ;; esac
  printf '%s' "$SERVER" | grep -Eq '^https://[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?(:[0-9]{1,5})?$|^http://(127\.0\.0\.1|localhost|\[::1\]|\[f[cd][0-9a-f]{0,2}:[0-9a-f:]*\]|(10\.[0-9]{1,3}|172\.(1[6-9]|2[0-9]|3[01])|192\.168|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7]))\.[0-9]{1,3}\.[0-9]{1,3})(:[0-9]{1,5})?$' ||
    fail agent "That isn't a server address this computer may use: $SERVER (https, or http to the server's mesh address)."
  # plain http to a mesh address: only out of a mesh interface, curl bound to it
  VIA="" MESHIP=""
  case "$SERVER" in
    http://127.0.0.1*|http://localhost*|http://\[::1\]*|https://*) ;;
    *)
      MESHIP="$(printf '%s' "$SERVER" | sed -E 's#^http://(\[([^]]+)\]|([^:/]+)).*#\2\3#')"
      [ -n "$MESHIP" ] && VIA="$(sbmesh "$MESHIP")" && [ -n "$VIA" ] || fail agent "The route to $MESHIP doesn't go through a mesh interface: join this computer to the server's mesh first (it won't send the token over a LAN)." ;;
  esac
  # (retried for a minute or so: a computer just signed or approved may wait a moment more
  # until the server's side knows it)
  RETRY="--retry 6 --retry-delay 5 --retry-connrefused --connect-timeout 10"
  # (RETRY: curl's retry flags, split on purpose)
  # shellcheck disable=SC2086
  curl $RETRY --version >/dev/null 2>&1 || RETRY="--retry 6 --retry-delay 5 --connect-timeout 10" # (curl before 7.52)
  # shellcheck disable=SC2086
  if [ -n "$MESHIP" ]; then [ -n "$VIA" ] || fail agent "No mesh interface to reach $SERVER through."; curl -fsSL $RETRY --noproxy '*' --interface 'if!'"$VIA" "$SERVER/machine/install.sh" -o "$TMP/sb-machine.sh"
  else curl -fsSL $RETRY "$SERVER/machine/install.sh" -o "$TMP/sb-machine.sh"; fi || fail agent "Couldn't reach $SERVER from here (is this computer on the same network?)."
  # the token goes to the server's installer in its environment (SB_TOKEN: how every version
  # of it reads one), never on a command line, and only for that command; plain http to the
  # server's mesh address only when the server said so (SB_PLAIN_OK)
  [ "${PLAIN_OK:-}" = 1 ] && export SB_PLAIN_OK=1
  export SB_TOKEN="$TOKEN" SB_SG="$SG" SB_INSTALLER="$TMP/sb-machine.sh" SB_SERVER_URL="$SERVER"
  rc=0
  # shellcheck disable=SC2016 # (expanded by sg's shell, from the environment above)
  if [ -n "$SG" ]; then sg docker -c 'sh "$SB_INSTALLER" "$SB_SERVER_URL"' >"$TMP/sb-machine.log" 2>&1 || rc=$?
  else sh "$TMP/sb-machine.sh" "$SERVER" >"$TMP/sb-machine.log" 2>&1 || rc=$?; fi
  unset SB_TOKEN; TOKEN=""
  case "$rc" in
    0) ;;
    4) echo "@need token"; exit 11 ;;
    *) fail agent "The machine installer from $SERVER failed: $(tail -1 "$TMP/sb-machine.log" | cut -c1-300)" ;;
  esac
  chat_limits
  # (its name there: a computer still in the pool keeps its entry, not one just added)
  NAME="$(head -c 200 "$XDG_RUNTIME_DIR/sbm/online" 2>/dev/null | tr -d '\000-\037')" || NAME=""
  step agent ok "Online${NAME:+ as $NAME}: connected to $SERVER"
fi
# Docker's settings, when there was no swbctl to merge daemon.json with (now installed)
if [ -n "${LR_LATER:-}${DD_LATER:-}" ]; then
  if [ -n "$LR_LATER" ]; then
    live_restore
    [ -n "$LR" ] || LR="live-restore left to you: no swbctl here to merge $DJ with (Set up again)"
  fi
  if [ -n "$DD_LATER" ]; then
    docker_dns
    [ -z "$DD_LATER" ] || DD="image builds can't resolve names here: this computer's swbctl can't give Docker a DNS server yet: update the server, then Set up again"
  fi
  docker_said
fi
[ "$MODE" != machine ] || docker_for_agents
# Keeping Tailscale up to date comes last: by then nothing of the setup still depends on the
# SSH session, so a tailscaled restart acting on the pref cannot break it (the docs' "don't
# update while a setup runs" is about exactly that). It runs where Tailscale is in play: a
# server set up on it, a machine set up in tailscale mode, and a machine joined in `none` mode
# (a Headscale server's machine, say) — there, wherever Tailscale is actually running on the
# computer; elsewhere no row is shown and nothing is touched. The desktop's row mirrors this
# case list, so no network shows a row that ends "Not a Tailscale network".
case "$MODE/$NET" in
  server/tailscale | server/headscale | machine/tailscale | machine/none)
    step tailscale-autoupdate run "Keeping Tailscale up to date"
    if command -v tailscale >/dev/null 2>&1 && tailscale status >/dev/null 2>&1; then
      tailscale_auto_update
    else
      step tailscale-autoupdate skip "Not a Tailscale network"
    fi
    ;;
esac
case "$HERE" in */.cache/switchboard-setup) rm -rf "$HERE" ;; esac # what the app copied
