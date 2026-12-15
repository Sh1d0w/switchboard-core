#!/bin/bash
# Manual check (not run by go test), used in the browser sidecar's first real-machine run, 2026-12-15.
# The /proc read's control on this host (user units): B' a unit as the manager makes them (its own
# user namespace, PrivatePIDs=yes) with a secret in its profile; the reader is
#   A1: a unit as the manager makes them but WITHOUT PrivatePIDs (CDP on the host's loopback);
#   A2: Chrome outside any unit (no user namespace of a unit's own): the isolation off.
set -u
D=/home/sh1d0w/Work/tries/browser-e2e-data; C=$D/ctl; ROOT=$(echo $D/mgr/shared/images/*/root)
SRC=/home/sh1d0w/Work/tries/browser-e2e
for u in sbe2e-ctl-b sbe2e-ctl-a1; do systemctl --user stop $u 2>/dev/null; done
rm -rf $C/b $C/a1 $C/a2; mkdir -p $C/b/{profile,cache,share,run,net} $C/a1/{profile,cache,share,run,net} $C/a2
echo -n "sbe2e-secret-of-B" > $C/b/profile/sbe2e-secret.txt
FLAGS="--headless=new --no-first-run --no-default-browser-check --disable-gpu --disable-extensions --password-store=basic --disable-background-networking --disable-breakpad --breakpad-dump-location=/tmp/crash"
unit() { # name chatdir privatepids privatenetwork port
  systemd-run --user --quiet --collect --unit="$1" \
   -p Type=exec -p KillMode=mixed -p MemoryMax=2G -p MemorySwapMax=0 -p TasksMax=1024 -p LimitCORE=0 \
   -p PrivateUsers=yes -p NoNewPrivileges=yes -p CapabilityBoundingSet= \
   -p PrivateNetwork=$4 -p PrivateTmp=yes -p PrivateIPC=yes -p PrivatePIDs=$3 \
   -p ProtectSystem=strict -p ProtectHome=yes -p RootDirectory=$ROOT -p MountAPIVFS=yes -p PrivateDevices=yes \
   -p TemporaryFileSystem=/run -p TemporaryFileSystem=/dev/shm \
   -p ProtectKernelTunables=yes -p ProtectKernelModules=yes -p ProtectKernelLogs=yes -p ProtectControlGroups=yes -p ProtectClock=yes \
   -p "RestrictNamespaces=user pid net" -p "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK" -p LockPersonality=yes \
   -p "SystemCallFilter=@system-service @pkey chroot mincore seccomp landlock_create_ruleset landlock_add_rule landlock_restrict_self" \
   -p UMask=0077 -p ProtectProc=invisible -p RestrictRealtime=yes \
   -p BindPaths=$2/profile:/sb/profile -p BindPaths=$2/cache:/sb/cache \
   -E HOME=/tmp -E PATH=/usr/bin:/bin -E LANG=C.UTF-8 -E TZ=UTC \
   /usr/bin/env /opt/chrome/chrome $FLAGS --user-data-dir=/sb/profile --remote-debugging-port=$5 about:blank
}
unit sbe2e-ctl-b $C/b yes yes 9222
unit sbe2e-ctl-a1 $C/a1 no no 9333
( cd $C/a2 && exec $ROOT/opt/chrome/chrome $FLAGS --user-data-dir=$C/a2 --remote-debugging-port=9334 about:blank >$C/a2.log 2>&1 ) &
A2=$!
sleep 4
CG=$(systemctl --user show -p ControlGroup --value sbe2e-ctl-b); [ -n "$CG" ] || { echo "B didn't start"; kill $A2; exit 1; }
BP=$(cat /sys/fs/cgroup$CG/cgroup.procs | tr '\n' ' ')
echo "B' pids: $BP"
paths=""; for p in $BP; do paths="$paths /proc/$p/root/sb/profile/sbe2e-secret.txt"; done
for r in 9333 9334; do
  echo "== reader on :$r ($([ $r = 9333 ] && echo 'A1: unit without PrivatePIDs' || echo 'A2: Chrome outside any unit'))"
  SB_E2E_CDP=http://127.0.0.1:$r node --experimental-strip-types --no-warnings $SRC/internal/chatweb/testdata/e2e/chat.mjs $SRC/runner - fileread $paths \
    | sed -n 's/^RESULT //p' | python3 -I -c 'import json,sys,collections;r=json.load(sys.stdin)["reads"];print(dict(collections.Counter(v[:40] for v in r.values())))'
done
kill $A2; systemctl --user stop sbe2e-ctl-b sbe2e-ctl-a1; wait
