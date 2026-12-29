#!/usr/bin/env bash
# Can this arm64 Debian machine (a VM on a Mac, say) run the small VMs of Docker for agents?
# Boots Debian's own kernel under KVM with the QEMU arguments of qemuArgs
# (internal/chatvm/launch_linux.go) adapted to arm64, and checks its disks, the shared folder
# (virtiofs), vsock and the balloon. The last line is RESULT: PASS or RESULT: FAIL.
#
#   bash arm64-kvm-smoke.sh        as your own user: it uses sudo where it needs to
#
# Installs qemu-system-arm, virtiofsd and uidmap and loads vhost_vsock; these stay (Docker for
# agents needs them). The VM and its files are removed.
#
# Exit codes: 0 pass; 1 no usable KVM, or the VM or a part of it failed; 2 stopped before that.
set -uo pipefail

BOOT_TIMEOUT=180
MEM_MB=1024
PATH="$PATH:/usr/sbin:/sbin"

say() { printf '\n== %s\n' "$*"; }
result() { # <exit code> <text>
  printf '\nRESULT: %s\n' "$2"
  exit "$1"
}
untested() { result 2 "FAIL (KVM was not tested): $*"; }

# --- The VM: runs as the user, in the devices' group (boot_vm, through "--boot" below) ---

stop() { echo "$*" >&2; exit 2; }

# shellcheck disable=SC2317,SC2329 # (boot_vm's trap calls it)
cleanup() {
  trap - EXIT
  trap '' INT TERM HUP
  local p
  for p in ${QEMU_PID:-} ${VFS_PID:-} ${VSOCK_PID:-}; do kill "$p" 2>/dev/null; done
  for p in ${QEMU_PID:-} ${VFS_PID:-} ${VSOCK_PID:-}; do wait "$p" 2>/dev/null; done
  rm -rf "$W"
  if [ -e "$W" ]; then echo "couldn't remove $W" >&2; else echo "cleaned up: VM stopped, temporary files removed"; fi
}

# first_subid <file>: the first of the user's 65535 or more subordinate ids (as subID, capability.go)
first_subid() { awk -F: -v u="$(id -un)" '$1 == u && $2 > 0 && $3 >= 65535 { print $2; exit }' "$1" 2>/dev/null; }

make_guest() {
  mkdir -p "$W/initramfs" "$W/root"/{dev,proc,sys,run,tmp,work,usr/bin,usr/sbin,usr/lib} "$W/work" || return 1
  # the modules and the kind of initrd of images/vm/Dockerfile
  printf '%s\n' virtio_mmio virtio_pci virtio_blk virtiofs vmw_vsock_virtio_transport virtio_balloon ext4 >"$W/initramfs/modules"
  printf '%s\n' MODULES=list BUSYBOX=auto COMPRESS=zstd RESUME=none >"$W/initramfs/initramfs.conf"
  TMPDIR="$W" mkinitramfs -d "$W/initramfs" -o "$W/initrd.img" "$KVER" || return 1

  # the root disk: this machine's perl (Debian always has it) and an init written in it
  ln -s usr/bin "$W/root/bin" && ln -s usr/sbin "$W/root/sbin" && ln -s usr/lib "$W/root/lib" || return 1
  cp -L /usr/bin/perl "$W/root/usr/bin/perl" || return 1
  local lib
  for lib in $(ldd /usr/bin/perl | grep -o '/[^ ]*'); do
    cp -L --parents "$lib" "$W/root" || return 1
  done
  # (perl without its modules: no glob, and system calls by their arm64 numbers)
  cat >"$W/root/usr/sbin/init" <<'EOF' || return 1
#!/usr/bin/perl
$| = 1;
sub slurp { open my $f, "<", $_[0] or return ""; local $/; my $s = <$f>; $s =~ s/[\0\s]+\z//; $s }
sub put { open my $f, "+<", $_[0] or return 0; syswrite($f, $_[1]) && close $f }
sub create { open my $f, ">", $_[0] or return 0; print $f "from the guest\n"; close $f }
sub check { print "SBTEST $_[0] ", $_[1] ? "ok" : "failed ($!)", "\n" }

put("/proc/sys/kernel/printk", "1"); # no kernel messages between the results
my ($up) = split " ", slurp("/proc/uptime");
print "SBTEST booted ", slurp("/proc/sys/kernel/osrelease"), " in ${up}s, CPUs ", slurp("/sys/devices/system/cpu/online"), "\n";

my %disk;
opendir my $d, "/sys/block";
/^vd/ and $disk{slurp("/sys/block/$_/serial")} = "/dev/$_" for readdir $d;
check("root-disk", $disk{sbroot});
check("seed-disk", slurp($disk{sbseed}) eq "from the host");
check("data-disk", put($disk{sbdata}, "from the guest\n" . "\0" x 497));

my ($src, $dir, $type) = ("work", "/work", "virtiofs");
check("virtiofs-mount", syscall(40, $src, $dir, $type, 0, 0) == 0);
check("virtiofs-read", slurp("/work/hello") eq "from the host");
check("virtiofs-write", create("/work/by-root") && create("/work/by-1000"));
chown 1000, 1000, "/work/by-1000"; # (the host checks both owners)

my ($port) = slurp("/proc/cmdline") =~ /sbtest\.port=(\d+)/;
alarm 20;
my $s;
check("vsock", socket($s, 40, 1, 0) && connect($s, pack("S S L L x4", 40, 0, $port, 2)) && syswrite($s, "from the guest\n") && close $s);
alarm 0;

opendir $d, "/sys/bus/virtio/drivers/virtio_balloon";
check("balloon", scalar grep /^virtio\d/, readdir $d);
print "SBTEST end\n";
syscall(81); # sync
syscall(142, 0xfee1dead, 672274793, 0x4321fedc, 0); # power off
EOF
  chmod 0755 "$W/root/usr/sbin/init" || return 1
  mkfs.ext4 -q -L sbroot -d "$W/root" "$W/root.img" 64M || return 1
  truncate -s 64M "$W/data.raw" && echo "from the host" >"$W/seed.img" && truncate -s 1M "$W/seed.img" || return 1
  echo "from the host" >"$W/work/hello"
}

start_virtiofsd() {
  local subuid subgid args
  args=(--shared-dir "$W/work" --socket-path "$W/fs.sock" --cache auto --log-level warn --sandbox namespace)
  subuid=$(first_subid /etc/subuid) subgid=$(first_subid /etc/subgid)
  if [ -n "$subuid" ] && [ -n "$subgid" ]; then
    args+=(--uid-map ":0:$(id -u):1:" --uid-map ":1:$subuid:65535:" --gid-map ":0:$(id -g):1:" --gid-map ":1:$subgid:65535:")
    OWNER_1000=$((subuid + 999)):$((subgid + 999))
  else
    echo "note: $(id -un) has no subordinate ids (/etc/subuid, /etc/subgid): file owners aren't tested"
  fi
  /usr/libexec/virtiofsd "${args[@]}" >"$W/virtiofsd.log" 2>&1 &
  VFS_PID=$!
  for _ in {1..200}; do
    [ -S "$W/fs.sock" ] && return 0
    kill -0 "$VFS_PID" 2>/dev/null || return 1
    sleep 0.025
  done
  return 1
}

boot_vm() {
  local d rc started port="" got="" out c problems=()
  KVER=$(uname -r) OWNER_1000=""
  W=$(mktemp -d /var/tmp/sb-kvm-smoke.XXXXXX) || stop "can't make a temporary folder"
  trap cleanup EXIT
  trap 'exit 130' INT TERM HUP

  for d in /dev/kvm /dev/vhost-vsock; do
    if ! { : <>"$d"; } 2>"$W/open.log"; then
      echo "can't open $d: $(cat "$W/open.log")"
      return 1
    fi
  done
  echo "opened /dev/kvm and /dev/vhost-vsock as $(id -un)"

  make_guest >"$W/make.log" 2>&1 || { tail -n 20 "$W/make.log"; stop "couldn't build the test VM's disks"; }
  if ! start_virtiofsd; then
    cat "$W/virtiofsd.log"
    echo "virtiofsd didn't start"
    return 1
  fi

  # the host's end of vsock: prints its port, then what the guest sends
  exec 3< <(exec perl -e '$| = 1; socket(S, 40, 1, 0) && bind(S, pack("S S L L x4", 40, 0, 0xffffffff, 0xffffffff)) && listen(S, 1) or die "vsock: $!\n";
    print +(unpack "S S L L", getsockname S)[2], "\n"; accept(C, S) && print scalar <C>')
  VSOCK_PID=$!
  read -r port <&3 || { echo "can't listen on vsock"; return 1; }

  # qemuArgs, but: the machine, the console, a raw data disk, and "earlycon" in place of
  # "quiet" (a boot that hangs shows where)
  started=$SECONDS
  TMPDIR="$W" timeout -k 5 "$BOOT_TIMEOUT" qemu-system-aarch64 \
    -M virt,gic-version=max,its=off \
    -enable-kvm -cpu host -smp 2 -m "$MEM_MB" \
    -nodefaults -no-user-config -nographic -display none \
    -object "memory-backend-memfd,id=mem,size=${MEM_MB}M,share=on" -numa node,memdev=mem \
    -kernel "/boot/vmlinuz-$KVER" -initrd "$W/initrd.img" \
    -append "console=ttyAMA0 root=LABEL=sbroot rw rootfstype=ext4 noresume earlycon systemd.show_status=0 panic=-1 sbtest.port=$port" \
    -chardev stdio,id=con,signal=off -serial chardev:con \
    -drive "id=root,file=$W/root.img,format=raw,if=none,snapshot=on" \
    -device virtio-blk-device,drive=root,serial=sbroot \
    -blockdev '{"driver":"raw","node-name":"data","discard":"unmap","file":{"driver":"file","filename":"'"$W"'/data.raw"}}' \
    -device virtio-blk-device,drive=data,serial=sbdata \
    -drive "id=seed,file=$W/seed.img,format=raw,if=none,readonly=on" \
    -device virtio-blk-device,drive=seed,serial=sbseed \
    -chardev "socket,id=fs,path=$W/fs.sock" \
    -device vhost-user-fs-device,chardev=fs,tag=work \
    -device "vhost-vsock-device,guest-cid=$((0x40000000 + RANDOM * 32768 + RANDOM))" \
    -device virtio-balloon-device,free-page-reporting=on \
    -sandbox on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny \
    -no-reboot </dev/null >"$W/console.log" 2>"$W/qemu.log" &
  QEMU_PID=$!
  wait "$QEMU_PID"
  rc=$?
  QEMU_PID=""

  out=$(tr -d '\r' <"$W/console.log" | grep -a '^SBTEST ')
  [ -z "$out" ] || printf '%s\n' "$out"
  case $rc in
    0) ;;
    124) problems+=("the VM was still running after $BOOT_TIMEOUT s") ;;
    137) problems+=("QEMU was killed after $((SECONDS - started)) s (out of memory, or it hung past $BOOT_TIMEOUT s)") ;;
    *) problems+=("QEMU ended with exit code $rc") ;;
  esac
  if ! grep -q '^SBTEST booted ' <<<"$out"; then
    problems+=("the VM didn't boot")
  else
    for c in root-disk seed-disk data-disk virtiofs-mount virtiofs-read virtiofs-write vsock balloon; do
      grep -qx "SBTEST $c ok" <<<"$out" || problems+=("$c failed in the VM")
    done
    [ "$(head -n 1 "$W/data.raw" | tr -d '\0')" = "from the guest" ] || problems+=("the VM's write isn't on the data disk")
    [ "$(stat -c %u:%g "$W/work/by-root" 2>&1)" = "$(id -u):$(id -g)" ] || problems+=("a file of the VM's root isn't $(id -un)'s")
    [ -z "$OWNER_1000" ] || [ "$(stat -c %u:%g "$W/work/by-1000" 2>&1)" = "$OWNER_1000" ] || problems+=("a file of the VM's user 1000 isn't $OWNER_1000's")
    read -r -t 5 got <&3
    [ "$got" = "from the guest" ] || problems+=("nothing arrived over vsock")
  fi
  [ ${#problems[@]} -gt 0 ] || return 0

  printf -- '--- the console, last lines\n'
  tail -n 60 "$W/console.log" | tr -d '\r'
  printf -- '--- QEMU\n'
  cat "$W/qemu.log"
  printf -- '--- virtiofsd\n'
  cat "$W/virtiofsd.log"
  printf -- '---\n'
  printf 'problem: %s\n' "${problems[@]}"
  return 1
}

if [ "${1:-}" = --boot ]; then
  boot_vm
  exit
fi

# --- 1. What the kernel says ---

[ $# -eq 0 ] || untested "usage: bash arm64-kvm-smoke.sh"
[ "$(uname -s) $(uname -m)" = "Linux aarch64" ] || untested "run it inside the arm64 Linux VM, not on $(uname -s) $(uname -m)"
[ "$(id -u)" != 0 ] || untested "run it as your own user, not root: it uses sudo where it needs to"
command -v sudo >/dev/null || untested "sudo isn't installed"
[ -f "$0" ] || untested "save the script to a file and run that"
sudo -v || untested "sudo doesn't work for $(id -un)"

say "This machine"
uname -srvm
grep -E '^PRETTY_NAME=' /etc/os-release
echo "virtualisation: $(systemd-detect-virt 2>/dev/null), CPUs: $(nproc)"
free -m

say "KVM"
ls -l /dev/kvm 2>&1
echo "/proc/misc: $(grep -w kvm /proc/misc || echo 'no kvm line')"
ls -ld /sys/class/misc/kvm 2>&1
echo "kernel log (sudo):"
sudo dmesg | grep -iE 'kvm|started at EL|\bhyp\b' || echo "no kvm lines"
[ -c /dev/kvm ] || result 1 "FAIL: no /dev/kvm (nested virtualisation is missing or off). Nothing was installed."

# --- 2. What the VMs need ---

say "Packages and vhost_vsock"
command -v apt-get >/dev/null || untested "this needs Debian (apt-get)"
sudo apt-get update -qq || echo "apt-get update failed: trying with the package lists there are"
echo "installing qemu-system-arm, virtiofsd and uidmap"
if ! out=$(sudo env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends qemu-system-arm virtiofsd uidmap 2>&1); then
  tail -n 20 <<<"$out"
  untested "the packages couldn't be installed"
fi
qemu-system-aarch64 --version | head -n 1
/usr/libexec/virtiofsd --version
sudo modprobe vhost_vsock || untested "vhost_vsock couldn't be loaded (after a kernel update, restart the VM first)"
ls -l /dev/vhost-vsock
for c in mkinitramfs mkfs.ext4 setpriv; do command -v "$c" >/dev/null || untested "$c is missing"; done
[ -r "/boot/vmlinuz-$(uname -r)" ] || untested "can't read /boot/vmlinuz-$(uname -r)"

# --- 3. The boot ---

say "Test VM (up to $BOOT_TIMEOUT s)"
# (the devices' group for this run only: the user's own groups stay as they are)
groups=$({ id -G | tr ' ' '\n'; stat -c %g /dev/kvm /dev/vhost-vsock | grep -vx 0; } | sort -un | paste -sd,)
sudo setpriv --reuid "$(id -u)" --regid "$(id -g)" --groups "$groups" --inh-caps=-all bash "$(realpath -- "$0")" --boot
rc=$?
case $rc in
  0) result 0 "PASS: a VM with disks, shared folder and vsock ran under KVM" ;;
  2) untested "see above" ;;
  130) untested "interrupted" ;;
esac
echo "kernel log (sudo):"
sudo dmesg | grep -iE 'kvm|vhost|out of memory|oom-kill' | tail -n 10
result 1 "FAIL: the test VM didn't work, the reason is above"
