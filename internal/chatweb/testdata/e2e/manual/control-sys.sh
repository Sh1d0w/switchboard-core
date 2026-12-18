#!/bin/bash
# Manual check (not run by go test), used in the browser sidecar's first real-machine run, 2026-12-15.
# The /proc read's control in a root install (system units as sbchat, as the manager makes them):
# B' with PrivatePIDs=yes and a secret in its profile; readers A1 WITHOUT PrivatePIDs, A3 with it.
# EXTRA (e.g. "-p AppArmorProfile=switchboard-browser") goes on every unit.
set -u
M=/var/lib/sbe2e/mgr; C=/var/lib/sbe2e/ctl; ROOT=$(echo $M/shared/images/*/root); SRC=/opt/e2e/src
for u in sbe2e-ctl-b sbe2e-ctl-a1 sbe2e-ctl-a3; do systemctl stop $u 2>/dev/null; done
rm -rf $C; mkdir -p $C/{b,a1,a3}/{profile,cache}; chmod 711 $C
echo -n "sbe2e-secret-of-B" > $C/b/profile/sbe2e-secret.txt; chown -R sbchat:sbchat $C/b $C/a1 $C/a3; chmod 700 $C/*/profile
FLAGS="--headless=new --no-first-run --no-default-browser-check --disable-gpu --disable-extensions --password-store=basic --disable-background-networking --disable-breakpad --breakpad-dump-location=/tmp/crash"
unit() { # name chatdir privatepids privatenetwork port
  systemd-run --quiet --collect --unit="$1" ${EXTRA:-} \
   -p Type=exec -p KillMode=mixed -p MemoryMax=2G -p MemorySwapMax=0 -p TasksMax=1024 -p LimitCORE=0 \
   -p User=sbchat -p Group=sbchat -p NoNewPrivileges=yes -p CapabilityBoundingSet= \
   -p PrivateNetwork=$4 -p PrivateTmp=yes -p PrivateIPC=yes -p PrivatePIDs=$3 \
   -p ProtectSystem=strict -p ProtectHome=yes -p RootDirectory=$ROOT -p MountAPIVFS=yes -p PrivateDevices=yes \
   -p TemporaryFileSystem=/run -p TemporaryFileSystem=/dev/shm -p DevicePolicy=closed \
   -p ProtectKernelTunables=yes -p ProtectKernelModules=yes -p ProtectKernelLogs=yes -p ProtectControlGroups=yes -p ProtectClock=yes \
   -p "RestrictNamespaces=user pid net" -p "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK" -p LockPersonality=yes \
   -p "SystemCallFilter=@system-service @pkey chroot mincore seccomp landlock_create_ruleset landlock_add_rule landlock_restrict_self" \
   -p UMask=0077 -p ProtectProc=invisible -p RestrictRealtime=yes -p RemoveIPC=yes \
   -p BindPaths=$2/profile:/sb/profile -p BindPaths=$2/cache:/sb/cache \
   -p Environment="HOME=/tmp PATH=/usr/bin:/bin LANG=C.UTF-8 TZ=UTC" \
   -- /usr/bin/env /opt/chrome/chrome $FLAGS --user-data-dir=/sb/profile --remote-debugging-port=$5 about:blank
}
unit sbe2e-ctl-b $C/b yes yes 9222
unit sbe2e-ctl-a1 $C/a1 no no 9333
unit sbe2e-ctl-a3 $C/a3 yes no 9335
sleep 4
CG=$(systemctl show -p ControlGroup --value sbe2e-ctl-b); [ -n "$CG" ] || { echo "B didn't start"; exit 1; }
BP=$(cat /sys/fs/cgroup$CG/cgroup.procs | tr '\n' ' ')
echo "B' pids: $BP"
paths=""; for p in $BP; do paths="$paths /proc/$p/root/sb/profile/sbe2e-secret.txt"; done
for r in 9333 9335; do
  echo "== reader on :$r ($([ $r = 9333 ] && echo 'A1: WITHOUT PrivatePIDs' || echo 'A3: with PrivatePIDs, the shipped unit'))"
  SB_E2E_CDP=http://127.0.0.1:$r node --experimental-strip-types --no-warnings $SRC/internal/chatweb/testdata/e2e/chat.mjs $SRC/runner - fileread $paths \
    | sed -n 's/^RESULT //p' | python3 -I -c 'import json,sys,collections;r=json.load(sys.stdin)["reads"];print(dict(collections.Counter(v[:40] for v in r.values())))'
done
systemctl stop sbe2e-ctl-b sbe2e-ctl-a1 sbe2e-ctl-a3
