#!/bin/bash
# A real check of mesh interface listeners (-listen-iface), without root and without touching
# this computer's network: it runs in a private user, network and mount namespace (unshare
# -rnm) with a WireGuard mesh to a peer namespace, a Docker-like bridge with a "container"
# namespace on it, a LAN neighbour on the underlay, and unsafe interfaces. It checks the
# refusals at start, who can connect (IPv4 and IPv6), the Host and Origin checks, the
# install command and whoami; FULL=1 also turns the interface unsafe, safe and re-creates it
# (about 95 s more). Needs ip, wg, unshare, nsenter, curl, ss and the wireguard module.
#   scripts/mesh-smoke.sh            (builds swbctl and a fake docker into a temp dir)
set -u
if [ "${1:-}" != --inside ]; then
  ROOT="$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)"
  S="$(mktemp -d)"; trap 'rm -rf "$S"' EXIT
  mkdir -p "$S/fakebin"
  # an unstamped "dev" build on purpose: it lives in this temporary directory only, and "dev"
  # matches any build (core.SameBuild), so the test machines it starts are let in
  (cd "$ROOT" && go build -o "$S/swbctl" ./cmd/swbctl && go test -c -o "$S/fakebin/docker" ./internal/core) || exit 1
  QUICK=$([ -n "${FULL:-}" ] || echo 1) unshare -rnm --propagation private bash "$0" --inside "$S" "$S/swbctl" "$ROOT" | tee "$S/out"
  fails=0
  expect() { grep -qF -- "$1" "$S/out" || { echo "FAILED: expected \"$1\""; fails=$((fails + 1)); }; }
  [ "$(grep -c -- '-> exit 1:' "$S/out")" = 12 ] || { echo "FAILED: not every unsafe start was refused"; fails=$((fails + 1)); }
  for l in "peer 10.8.0.2 -> mesh IP: 200" "outside wg0's prefix, via the tunnel): 000" "[fd00:8::1] (IPv6): 200" "(outside, IPv6): 000" \
           "(weak host model): 000" "container on docker0 -> mesh IP: 000" "(rebinding): 421" "box.tail1.ts.net: 421" \
           "X-Forwarded-Host mesh IP: 421" "Origin: null: 403" "Origin: https://evil.example: 403" "SB_PLAIN_OK=1 sh -s --" \
           "mesh up, agent dial: reached http://10.8.0.1:17790 (plain http through wgp)" "mesh up, installer: fetched" "mesh up, install command fetch: fetched" \
           "upper-case scheme, installer: The server must be https" \
           "mesh down, LAN on the same range, agent dial: the route to 10.8.0.1 goes through u1, not a mesh" \
           "mesh back up, agent dial: reached"; do
    expect "$l"
  done
  for m in busybox fails "name:-n" "name:a[b" "name:wg+"; do
    expect "mesh up, ip $m, installer: The route to 10.8.0.1 doesn't go through a mesh interface"
    expect "mesh up, ip $m, install command fetch: refused"
  done
  for c in "LAN on the same range" "full-tunnel VPN (def1 routes)" "VPN with a default route in its table" "VPN routing a public prefix" "VPN with a public address" "through vp+n" "through docker9" "through ll0"; do
    expect "mesh down, $c, installer: The route to 10.8.0.1 doesn't go through a mesh interface"
    expect "mesh down, $c, install command fetch: refused"
    grep -F "mesh down, $c, agent dial:" "$S/out" | grep -qF "not a mesh this computer can trust" || { echo "FAILED: agent dial, $c"; fails=$((fails + 1)); }
  done
  if [ -n "${FULL:-}" ]; then
    for l in "after a default route via wg0: 000" "route removed: 200" "wg0 re-created (new index): 200"; do expect "$l"; done
  fi
  if [ "$fails" = 0 ]; then echo "mesh smoke: all passed"; else echo "mesh smoke: $fails failed"; exit 1; fi
  exit 0
fi
S=$2 BIN=$3 ROOT=$4 PORT=17790
mount -t sysfs sysfs /sys || { echo "can't mount sysfs"; exit 1; }
ip link set lo up
spawn_ns() { unshare -n sleep 600 >/dev/null 2>&1 & echo $!; }
PEER=$(spawn_ns); CONT=$(spawn_ns); sleep 0.3
inpeer() { nsenter -t "$PEER" -n "$@"; }
incont() { nsenter -t "$CONT" -n "$@"; }
inpeer ip link set lo up; incont ip link set lo up
# underlay between server and peer
ip link add u0 type veth peer name u1 netns "$PEER"
ip addr add 198.18.0.1/30 dev u0; ip link set u0 up
inpeer ip addr add 198.18.0.2/30 dev u1; inpeer ip link set u1 up
# WireGuard mesh: server 10.8.0.1/24, peer 10.8.0.2/24 (+ 10.9.0.5, outside the server's prefix)
K1=$(wg genkey); K2=$(wg genkey); P1=$(echo "$K1" | wg pubkey); P2=$(echo "$K2" | wg pubkey)
ip link add wg0 type wireguard
wg set wg0 private-key <(echo "$K1") listen-port 51820 peer "$P2" allowed-ips 10.8.0.2/32,10.9.0.0/24,fd00:8::2/128,fd00:9::/64 endpoint 198.18.0.2:51821
ip addr add 10.8.0.1/24 dev wg0; ip -6 addr add fd00:8::1/64 dev wg0 nodad; ip link set wg0 up; ip route add 10.9.0.0/24 dev wg0; ip -6 route add fd00:9::/64 dev wg0
inpeer ip link add wgp type wireguard
inpeer wg set wgp private-key <(echo "$K2") listen-port 51821 peer "$P1" allowed-ips 10.8.0.0/24,fd00:8::/64 endpoint 198.18.0.1:51820
inpeer ip -6 addr add fd00:8::2/64 dev wgp nodad; inpeer ip -6 addr add fd00:9::5/128 dev wgp nodad
inpeer ip addr add 10.8.0.2/24 dev wgp; inpeer ip addr add 10.9.0.5/32 dev wgp; inpeer ip link set wgp up
# a Docker-like bridge with a container on it, its default route to the host
ip link add docker0 type bridge; ip addr add 172.17.0.1/16 dev docker0; ip link set docker0 up
ip link add vethc type veth peer name eth0 netns "$CONT"; ip link set vethc master docker0; ip link set vethc up
incont ip addr add 172.17.0.2/16 dev eth0; incont ip link set eth0 up; incont ip route add default via 172.17.0.1
# unsafe meshes: a public address; the default route in its own table (wg-quick); a dummy
ip link add pub0 type wireguard; ip addr add 10.20.0.1/24 dev pub0; ip addr add 203.0.113.7/24 dev pub0; ip link set pub0 up
ip link add gw0 type wireguard; ip addr add 10.66.0.2/32 dev gw0; ip link set gw0 up; ip route add default dev gw0 table 51820
ip link add dum0 type dummy; ip addr add 10.30.0.1/24 dev dum0; ip link set dum0 up
echo "== interfaces"; ip -br addr

DATA=$(mktemp -d "$S/meshdata.XXXX"); RUN=$(mktemp -d "${TMPDIR:-/tmp}/sbn.XXXX")
export PATH="$S/fakebin:$PATH" FAKE_DOCKER_STATE="$DATA/fake.json"
start() { "$BIN" serve -addr 127.0.0.1:$PORT -data "$DATA/d" -run "$RUN" "$@" >"$DATA/log" 2>&1 & SPID=$!; }
echo; echo "== refusals at start"
for argline in "-listen-iface lo" "-listen-iface docker0" "-listen-iface vethc" "-listen-iface u0" "-listen-iface pub0" "-listen-iface gw0" "-listen-iface dum0" \
            "-listen-iface wg0 -allow-cidr 172.17.0.0/16" "-listen-iface wg0 -allow-cidr 0.0.0.0/0" "-listen-iface wg0 -allow-cidr 8.8.8.0/24" \
            "-addr 0.0.0.0:$PORT" "-addr [::]:$PORT"; do
  read -ra args <<<"$argline" # (one flag line, split into its words)
  "$BIN" serve -addr 127.0.0.1:$PORT -data "$DATA/d" -run "$RUN" "${args[@]}" >"$DATA/log" 2>&1; code=$?
  # (a refusal is swbctl's "error: …" line, or a log line with its timestamp)
  echo "$argline -> exit $code: $(tail -1 "$DATA/log" | sed -E 's|^[0-9]{4}/[0-9]{2}/[0-9]{2} [0-9:]{8} ||; s|^error: ||')"
done
echo; echo "== serving on wg0"
start -listen-iface wg0 -public-url http://10.8.0.1:$PORT
for _ in $(seq 50); do curl -s -o /dev/null http://127.0.0.1:$PORT/api/v1/health && break; sleep 0.2; done
sleep 0.5
grep -E "listening" "$DATA/log" | cut -c21-
ss -ltnH "sport = :$PORT" | awk '{print "socket:", $4, $5, $6}'
code() { "$@" -s -o /dev/null -w '%{http_code}' --max-time 5 2>/dev/null; echo " (exit $?)"; }
echo "peer 10.8.0.2 -> mesh IP: $(code inpeer curl http://10.8.0.1:$PORT/api/v1/health)"
echo "peer from 10.9.0.5 (outside wg0's prefix, via the tunnel): $(code inpeer curl --interface 10.9.0.5 http://10.8.0.1:$PORT/api/v1/health)"
echo "peer fd00:8::2 -> [fd00:8::1] (IPv6): $(code inpeer curl -g "http://[fd00:8::1]:$PORT/api/v1/health")"
echo "peer from fd00:9::5 (outside, IPv6): $(code inpeer curl -g --interface fd00:9::5 "http://[fd00:8::1]:$PORT/api/v1/health")"
echo "peer, Host: [fd00:8::1]:$PORT: $(code inpeer curl -g -H "Host: [fd00:8::1]:$PORT" "http://[fd00:8::1]:$PORT/api/v1/health")"
inpeer ip route add 10.8.0.1/32 via 198.18.0.1 dev u1
echo "LAN neighbour (underlay, not the tunnel) -> mesh IP (weak host model): $(code inpeer curl http://10.8.0.1:$PORT/api/v1/health)"
inpeer ip route del 10.8.0.1/32 via 198.18.0.1 dev u1
echo "container on docker0 -> mesh IP: $(code incont curl http://10.8.0.1:$PORT/api/v1/health)"
echo "container on docker0 -> 172.17.0.1: $(code incont curl http://172.17.0.1:$PORT/api/v1/health)"
echo "peer over the underlay -> 198.18.0.1: $(code inpeer curl http://198.18.0.1:$PORT/api/v1/health)"
echo "this host -> mesh IP (comes in on lo): $(code curl http://10.8.0.1:$PORT/api/v1/health)"
echo "peer, Host: evil.example (rebinding): $(code inpeer curl -H 'Host: evil.example' http://10.8.0.1:$PORT/api/v1/health)"
echo "peer, Host: box.tail1.ts.net: $(code inpeer curl -H 'Host: box.tail1.ts.net' http://10.8.0.1:$PORT/api/v1/health)"
echo "peer, Host: evil + X-Forwarded-Host mesh IP: $(code inpeer curl -H 'Host: evil.example' -H "X-Forwarded-Host: 10.8.0.1:$PORT" -H 'X-Forwarded-For: 10.8.0.2' http://10.8.0.1:$PORT/api/v1/health)"
echo "peer POST Origin: null: $(code inpeer curl -X POST -H 'Origin: null' -d '{"name":"x"}' http://10.8.0.1:$PORT/api/v1/projects)"
echo "peer POST Origin: https://evil.example: $(code inpeer curl -X POST -H 'Origin: https://evil.example' -d '{"name":"x"}' http://10.8.0.1:$PORT/api/v1/projects)"
echo "peer POST Origin: http://10.8.0.1:$PORT: $(code inpeer curl -X POST -H "Origin: http://10.8.0.1:$PORT" -d '{"name":"p1"}' http://10.8.0.1:$PORT/api/v1/projects)"
echo "peer POST, no Origin (an app): $(code inpeer curl -X POST -d '{"name":"p2"}' http://10.8.0.1:$PORT/api/v1/projects)"
INSTALL="$(inpeer curl -s -X POST -d '{"name":"m1"}' http://10.8.0.1:$PORT/api/v1/machines | python3 -c 'import json,sys; print(json.load(sys.stdin)["install"])')"
echo "install command: $INSTALL"
# A machine (the peer namespace, with its own sysfs) reaching the server over plain http: the
# agent's dial, the installer (up to its first download) and the install command, all with a
# dead http_proxy set (it must not be used). Then the mesh goes down while the LAN, or a
# full-tunnel VPN (OpenVPN-style def1 routes, a default route, a route to public space, a
# public address) carries the same range: every one refuses.
# shellcheck disable=SC2016 # (the installer's own line, literally)
sed -n '/^case "\$(uname -s)/q;p' "$ROOT/internal/api/assets/install-machine.sh" > "$S/inst_head.sh"
# shellcheck disable=SC2016 # (a line the cut installer runs)
echo 'fetch -fsS "$SERVER/api/v1/health" >/dev/null && echo fetched || echo refused' >> "$S/inst_head.sh"
printf '%s\n' "$INSTALL" | sed 's/ | SB_PLAIN_OK=1 sh -s -- .*/ >\/dev\/null \&\& echo fetched || echo refused/' > "$S/fetch.sh"
# shellcheck disable=SC2016 # (sh -c's own "$@")
asmachine() { nsenter -t "$PEER" -n unshare -m --propagation private sh -c 'mount -t sysfs sysfs /sys && "$@"' sh env http_proxy=http://127.0.0.1:9 HTTP_PROXY=http://127.0.0.1:9 "$@"; }
machine_checks() {
  echo "$1, agent dial: $(asmachine SB_SERVER=http://10.8.0.1:$PORT SB_PLAIN_OK=1 "$BIN" machine check 2>&1 | tail -1)"
  echo "$1, installer: $(asmachine SB_PLAIN_OK=1 SB_TOKEN=sbm_x sh "$S/inst_head.sh" http://10.8.0.1:$PORT 2>&1 | tail -1)"
  echo "$1, install command fetch: $(asmachine sh "$S/fetch.sh" 2>/dev/null | tail -1)"
}
machine_checks "mesh up"
echo "upper-case scheme, installer: $(asmachine SB_PLAIN_OK=1 SB_TOKEN=sbm_x sh "$S/inst_head.sh" HTTP://10.8.0.1:$PORT 2>&1 | tail -1)"
inpeer ip link set wgp down
inpeer ip route add 10.8.0.0/24 via 198.18.0.1 dev u1
machine_checks "mesh down, LAN on the same range"
inpeer ip route del 10.8.0.0/24 via 198.18.0.1 dev u1
# a VPN device (WireGuard, no peers) that carries the mesh's range and something public
inpeer ip link add vpn0 type wireguard
inpeer ip addr add 10.8.0.5/24 dev vpn0
inpeer ip link set vpn0 up
inpeer ip route add 0.0.0.0/1 dev vpn0; inpeer ip route add 128.0.0.0/1 dev vpn0
machine_checks "mesh down, full-tunnel VPN (def1 routes)"
inpeer ip route del 0.0.0.0/1 dev vpn0; inpeer ip route del 128.0.0.0/1 dev vpn0
inpeer ip route add default dev vpn0 table 51821
machine_checks "mesh down, VPN with a default route in its table"
inpeer ip route del default dev vpn0 table 51821
inpeer ip route add 8.8.8.0/24 dev vpn0
machine_checks "mesh down, VPN routing a public prefix"
inpeer ip route del 8.8.8.0/24 dev vpn0
inpeer ip addr add 203.0.113.9/24 dev vpn0
machine_checks "mesh down, VPN with a public address"
inpeer ip link del vpn0
# Interfaces the shell check must refuse like the server's: a name that's a regex (vp+n, with
# a default route in its table), a container name (docker9), only a link-local address (ll0)
for dev in vp+n docker9 ll0; do
  inpeer ip link add "$dev" type wireguard
  if [ "$dev" = ll0 ]; then inpeer ip -6 addr add fe80::5/64 dev ll0 nodad; else inpeer ip addr add 10.8.0.5/24 dev "$dev"; fi
  inpeer ip link set "$dev" up
  [ "$dev" = ll0 ] && inpeer ip route add 10.8.0.0/24 dev ll0
  [ "$dev" = vp+n ] && inpeer ip route add default dev vp+n table 51821
  machine_checks "mesh down, through $dev"
  inpeer ip link del "$dev"
done
inpeer ip link set wgp up
# busybox's ip hides multipath nexthops (a route line without a device) or fails: refused
mkdir -p "$S/fakeip"
cat > "$S/fakeip/ip" <<'IPEOF'
#!/bin/sh
case "$FAKE_IP/$*" in
  busybox/"-o route show table all") /usr/bin/ip -o route show table all; echo "default proto static metric 100" ;;
  fails/"-o route show table all") exit 1 ;;
  name:*/"route get "*) printf '%s dev %s src 10.8.0.2\n' "$3" "${FAKE_IP#name:}" ;;
  *) exec /usr/bin/ip "$@" ;;
esac
IPEOF
chmod +x "$S/fakeip/ip"
for mode in busybox fails "name:-n" "name:a[b" "name:wg+"; do
  echo "mesh up, ip $mode, installer: $(asmachine PATH="$S/fakeip:$PATH" FAKE_IP="$mode" SB_PLAIN_OK=1 SB_TOKEN=sbm_x sh "$S/inst_head.sh" http://10.8.0.1:$PORT 2>&1 | tail -1)"
  echo "mesh up, ip $mode, install command fetch: $(asmachine PATH="$S/fakeip:$PATH" FAKE_IP="$mode" sh "$S/fetch.sh" 2>/dev/null | tail -1)"
done
inpeer ip -6 addr add fd00:8::2/64 dev wgp nodad 2>/dev/null
echo "mesh back up, agent dial: $(asmachine SB_SERVER=http://10.8.0.1:$PORT SB_PLAIN_OK=1 "$BIN" machine check 2>&1 | tail -1)"
echo "whoami network: $(inpeer curl -s http://10.8.0.1:$PORT/api/v1/whoami | sed -n 's/.*"network":\({.*}\),"restartable.*/\1/p')"
grep "refused a connection" "$DATA/log" | cut -c21-
if [ "${QUICK:-}" = "" ]; then
  echo; echo "== the interface turns unsafe (default route in its own table), then safe, then is re-created"
  ip route add default dev wg0 table 51821
  sleep 31
  echo "after a default route via wg0: $(code inpeer curl http://10.8.0.1:$PORT/api/v1/health)"
  inpeer curl -s http://127.0.0.1:1 >/dev/null 2>&1
  curl -s http://127.0.0.1:$PORT/api/v1/whoami | grep -o '"error":"[^"]*"'
  ip route del default dev wg0 table 51821
  sleep 30
  echo "route removed: $(code inpeer curl http://10.8.0.1:$PORT/api/v1/health)"
  ip link del wg0
  ip link add wg0 type wireguard
  wg set wg0 private-key <(echo "$K1") listen-port 51820 peer "$P2" allowed-ips 10.8.0.2/32,10.9.0.0/24 endpoint 198.18.0.2:51821
  ip addr add 10.8.0.1/24 dev wg0; ip link set wg0 up
  sleep 30
  echo "wg0 re-created (new index): $(code inpeer curl http://10.8.0.1:$PORT/api/v1/health)"
  grep -E "closed|listening on http://10" "$DATA/log" | cut -c21-
fi
kill $SPID; wait $SPID 2>/dev/null
kill "$PEER" "$CONT"
echo "loopback still served throughout: $(grep -c 'switchboard listening' "$DATA/log") start"
