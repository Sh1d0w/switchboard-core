# The guest of Docker for agents: the small virtual machine each chat's Docker runs in
# (internal/chatvm). Built by each machine from this folder, once per change of it
# (chatvm.ImageID), with `docker build --output`: the result is a kernel, its initrd and a
# read-only ext4 root, packed as one sparse tar (a 2 GB root holds about 0.6 GB).
#
# No network device: the guest reaches the world only through the host's egress proxy over
# vsock (sb-guest, which is swbctl itself, handed in on a seed disk at each boot).
#
# Pinned by digest, as the base image is. Docker is the static release from
# download.docker.com, checked against its SHA-256 (Debian's docker.io doesn't honour the
# containerd image store's registry mirrors for every registry). To move on, change the
# version and both sums together.
ARG DEBIAN=debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

FROM ${DEBIAN} AS docker
ARG DOCKER=29.10.2
ADD --checksum=sha256:6813af07af22b513006ef8c5a06ce9de8e19342274fdd300999ebd11ef5501d9 https://download.docker.com/linux/static/stable/x86_64/docker-${DOCKER}.tgz /tmp/docker-amd64.tgz
ADD --checksum=sha256:99b00c61e432feedd1c723fb95c9d8b639e7d46948d527346764f467611d205f https://download.docker.com/linux/static/stable/aarch64/docker-${DOCKER}.tgz /tmp/docker-arm64.tgz
RUN case "$(uname -m)" in x86_64) a=amd64 ;; aarch64) a=arm64 ;; *) exit 1 ;; esac \
 && mkdir -p /out && tar -xzf /tmp/docker-$a.tgz -C /out --strip-components=1 \
      docker/dockerd docker/containerd docker/containerd-shim-runc-v2 docker/runc docker/docker-init docker/docker-proxy docker/ctr

FROM ${DEBIAN} AS rootfs
RUN mkdir -p /etc/initramfs-tools/conf.d \
 && printf '%s\n' virtio_mmio virtio_pci virtio_blk virtiofs vmw_vsock_virtio_transport virtio_balloon ext4 > /etc/initramfs-tools/modules \
 && echo RESUME=none > /etc/initramfs-tools/conf.d/resume
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      "linux-image-$(dpkg --print-architecture)" initramfs-tools systemd systemd-sysv udev kmod \
      iptables ca-certificates e2fsprogs iproute2 procps \
 && rm -rf /var/lib/apt/lists/* /var/cache/apt/*
COPY --from=docker /out/ /usr/local/bin/
COPY containerd.service docker.service sb-guest.service /etc/systemd/system/
COPY sb-guest-start /usr/local/sbin/sb-guest-start
COPY daemon.json /etc/docker/daemon.json
RUN chmod 0755 /usr/local/sbin/sb-guest-start \
 && systemctl mask getty@tty1.service console-getty.service serial-getty@ttyS0.service systemd-timesyncd.service \
      apt-daily.timer apt-daily-upgrade.timer e2scrub_all.timer fstrim.timer systemd-networkd-wait-online.service \
 && systemctl enable sb-guest.service \
 && echo sbvm > /etc/hostname && mkdir -p /work /var/lib/docker /var/lib/containerd \
 && groupadd -r docker

FROM ${DEBIAN} AS pack
RUN apt-get update && apt-get install -y --no-install-recommends e2fsprogs tar && rm -rf /var/lib/apt/lists/*
COPY --from=rootfs / /rootfs
RUN mkdir -p /out /img && cp -L /rootfs/vmlinuz /img/vmlinuz && cp -L /rootfs/initrd.img /img/initrd.img \
 && rm -rf /rootfs/boot/* /rootfs/vmlinuz* /rootfs/initrd.img* /rootfs/.dockerenv \
 && mkfs.ext4 -q -L sbroot -U 0b5b0a5e-0000-4000-8000-000000000001 \
      -E hash_seed=0b5b0a5e-0000-4000-8000-000000000002,root_owner=0:0 -d /rootfs /img/root.img 2G \
 && tar -S -cf /out/guest.tar -C /img vmlinuz initrd.img root.img

FROM scratch
COPY --from=pack /out/guest.tar /guest.tar
