#!/bin/bash
# Manual check (not run by go test), used in the browser sidecar's first real-machine run, 2026-12-15.
# The start gate refuses when another unit's processes are in sight: B' (a plain Chrome unit of
# the same user, no namespace of its own) runs, and a real launcher starts with own_pids=false
# on systemd 255 (no PrivatePIDs): its /proc check must fail and Chrome must not stay up.
set -u
M=/var/lib/sbe2e/mgr; C=/var/lib/sbe2e/gneg; ROOT=$(echo $M/shared/images/*/root)
systemctl stop sbe2e-gneg-b sbe2e-gneg-a 2>/dev/null
rm -rf $C; mkdir -p $C/{b,a}/{profile,cache,share,run,net}; chmod 711 $C; chown -R sbchat:sbchat $C/b $C/a; chown root:root $C/a/net; chmod 755 $C/a/net
echo '{"mode":"system","own_pids":false,"pids_unit":false,"chrome":"159.0.8154.112","width":1280,"height":800,"start_s":60}' > $C/spec.json
COMMON=(-p Type=exec -p KillMode=mixed -p MemoryMax=2G -p MemorySwapMax=0 -p User=sbchat -p Group=sbchat -p NoNewPrivileges=yes -p CapabilityBoundingSet=
  -p PrivateNetwork=yes -p PrivateTmp=yes -p PrivateIPC=yes -p ProtectSystem=strict -p ProtectHome=yes -p RootDirectory=$ROOT -p MountAPIVFS=yes -p PrivateDevices=yes
  -p TemporaryFileSystem=/run -p TemporaryFileSystem=/dev/shm -p ProtectKernelTunables=yes -p ProtectKernelModules=yes -p ProtectKernelLogs=yes -p ProtectControlGroups=yes
  -p "RestrictNamespaces=user pid net" -p "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK"
  -p "SystemCallFilter=@system-service @pkey chroot mincore seccomp landlock_create_ruleset landlock_add_rule landlock_restrict_self"
  -p UMask=0077 -p ProtectProc=invisible -p AppArmorProfile=switchboard-browser -p "Environment=HOME=/tmp PATH=/usr/bin:/bin LANG=C.UTF-8 TZ=UTC")
systemd-run --quiet --collect --unit=sbe2e-gneg-b "${COMMON[@]}" -p BindPaths=$C/b/profile:/sb/profile -p BindPaths=$C/b/cache:/sb/cache \
  -- /usr/bin/env /opt/chrome/chrome --headless=new --disable-gpu --no-first-run --disable-breakpad --breakpad-dump-location=/tmp/crash --user-data-dir=/sb/profile about:blank
sleep 3
systemd-run --quiet --collect --unit=sbe2e-gneg-a "${COMMON[@]}" -p BindPaths=$C/a/profile:/sb/profile -p BindPaths=$C/a/cache:/sb/cache -p BindPaths=$C/a/share:/sb/browser \
  -p BindPaths=$C/a/run:/sb/run -p BindReadOnlyPaths=$C/a/net:/sb/net -p BindReadOnlyPaths=$C/spec.json:/sb/spec.json -p BindReadOnlyPaths=/opt/e2e/swbctl:/sb/swbctl \
  -- /usr/bin/env /sb/swbctl browser launch /sb/spec.json
sleep 6
echo "launcher A: $(systemctl is-active sbe2e-gneg-a)"; echo "state: $(cat $C/a/run/state.json)"
journalctl -u sbe2e-gneg-a --no-pager -n 3 | cut -c1-300
systemctl stop sbe2e-gneg-b sbe2e-gneg-a 2>/dev/null; true
