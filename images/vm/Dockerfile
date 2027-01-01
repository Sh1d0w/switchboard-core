# The guest of Docker for agents: the small virtual machine each chat's Docker runs in
# (internal/chatvm). Built by each machine from this folder, once per change of it
# (chatvm.ImageID), with `docker build --output`: the result is a kernel, its initrd and a
# read-only ext4 root, packed as one sparse tar (a 2 GB root holds about 0.6 GB).
#
# No network device: the guest reaches the world only through the host's egress proxy over
# vsock (sb-guest, which is swbctl itself, handed in on a seed disk at each boot).
#
# Pinned by digest, as the base image is. Docker is the static release from
# download.docker.com (Debian's docker.io doesn't honour the containerd image store's registry
# mirrors for every registry), with Compose and Buildx from their GitHub releases, each CPU's
# file checked against its SHA-256: the daemon runs in the guest; the command and its plugins
# go to the chats (client/, mounted at /sb/docker). To move on, change a version and both of
# its sums together, to a release at least 7 days old.
#
# The target "sbvm-engine" is the compose tier's instead (machines without KVM whose owner turned it
# on): Docker's daemon and RootlessKit, from Docker's static rootless extras of the same
# release (each CPU's sum checked), with the same client; no kernel, no root disk.
# The target "sbvm-helper" is a Mac's helper (internal/machine/macagent), the container its machine
# agent runs in, and what its chats' engines and browsers run in: no Docker daemon of its own.
ARG DEBIAN=debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
#
# Its build cache is Switchboard's to clean (Storage's build cache, the hourly prune): Docker
# describes each record by its step, so every stage is named sbvm-… (a COPY is "[sbvm-rootfs
# 6/9] COPY …") and every RUN runs under `env SBVM_IMAGE=1` ("… exec /usr/bin/env
# SBVM_IMAGE=1 /bin/sh -c …"), the marks internal/core's switchboardBuildSteps matches.
ARG DOCKER=29.10.2
#
# --error-on=any: without it apt-get update succeeds when the mirror can't be reached, and the
# install then fails with "Unable to locate package".

FROM ${DEBIAN} AS sbvm-docker
SHELL ["/usr/bin/env", "SBVM_IMAGE=1", "/bin/sh", "-c"]
ARG DOCKER COMPOSE=5.8.1 BUILDX=0.39.1
RUN apt-get --error-on=any update && apt-get install -y --no-install-recommends curl ca-certificates && rm -rf /var/lib/apt/lists/*
RUN set -e; case "$(uname -m)" in \
      x86_64) d=x86_64 ds=6813af07af22b513006ef8c5a06ce9de8e19342274fdd300999ebd11ef5501d9 \
              c=x86_64 cs=cf2713394ca63900da5d00e0be12045634cea93a504e1ab2f2ae24eed7f2d359 \
              b=amd64 bs=903090816da68f8bc1a2ff5346dd163a5adacfce4548d003c75df42cd47a9bf4 ;; \
      aarch64) d=aarch64 ds=99b00c61e432feedd1c723fb95c9d8b639e7d46948d527346764f467611d205f \
               c=aarch64 cs=e169103deb35aa6633a78eca0a2a0658275d573dd689a33c839c71badfa00cce \
               b=arm64 bs=05c88e0f9152825e609a1cdb391faf14d5f94d23d071eaecb87bae69d98da8b8 ;; \
      *) echo "unsupported CPU: $(uname -m)" >&2; exit 1 ;; esac; \
    curl -fsSLo /tmp/docker.tgz "https://download.docker.com/linux/static/stable/$d/docker-${DOCKER}.tgz"; \
    echo "$ds  /tmp/docker.tgz" | sha256sum -c -; \
    curl -fsSLo /tmp/compose "https://github.com/docker/compose/releases/download/v${COMPOSE}/docker-compose-linux-$c"; \
    echo "$cs  /tmp/compose" | sha256sum -c -; \
    curl -fsSLo /tmp/buildx "https://github.com/docker/buildx/releases/download/v${BUILDX}/buildx-v${BUILDX}.linux-$b"; \
    echo "$bs  /tmp/buildx" | sha256sum -c -; \
    mkdir -p /out /client/plugins; \
    tar -xzf /tmp/docker.tgz -C /out --strip-components=1 \
      docker/dockerd docker/containerd docker/containerd-shim-runc-v2 docker/runc docker/docker-init docker/docker-proxy docker/ctr; \
    tar -xzf /tmp/docker.tgz -C /client --strip-components=1 docker/docker; \
    install -m 0755 /tmp/compose /client/plugins/docker-compose; \
    install -m 0755 /tmp/buildx /client/plugins/docker-buildx; \
    rm /tmp/docker.tgz /tmp/compose /tmp/buildx

FROM sbvm-docker AS sbvm-engine-pack
SHELL ["/usr/bin/env", "SBVM_IMAGE=1", "/bin/sh", "-c"]
ARG DOCKER
RUN set -e; case "$(uname -m)" in \
      x86_64) r=x86_64 rs=6d5c1ca19b94d47a7fe07af0156fb1a228728880d2a45baaa013afa39bf2d200 ;; \
      aarch64) r=aarch64 rs=9cdadfde2a77c27308ed06d0b610e9ddaf8b21449cb38f99f674020de91fc932 ;; \
      *) echo "unsupported CPU: $(uname -m)" >&2; exit 1 ;; esac; \
    curl -fsSLo /tmp/extras.tgz "https://download.docker.com/linux/static/stable/$r/docker-rootless-extras-${DOCKER}.tgz"; \
    echo "$rs  /tmp/extras.tgz" | sha256sum -c -; \
    mkdir -p /img/engine /pack; cp /out/* /img/engine/; cp -r /client /img/client; \
    tar -xzf /tmp/extras.tgz -C /img/engine --strip-components=1 docker-rootless-extras/rootlesskit; \
    chmod 0755 /img/engine/*; tar -cf /pack/guest.tar -C /img engine client; rm /tmp/extras.tgz

FROM scratch AS sbvm-engine
COPY --from=sbvm-engine-pack /pack/guest.tar /guest.tar

FROM ${DEBIAN} AS sbvm-helper
SHELL ["/usr/bin/env", "SBVM_IMAGE=1", "/bin/sh", "-c"]
# (the chats' user has the same ids in every build: the volumes outlive the image. newuidmap with
# its one capability, not setuid root: as root it needs CAP_SYS_ADMIN, which an engine hasn't)
RUN apt-get --error-on=any update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      ca-certificates git iproute2 iptables libcap2-bin uidmap \
 && chmod u-s /usr/bin/newuidmap /usr/bin/newgidmap \
 && setcap cap_setuid=ep /usr/bin/newuidmap && setcap cap_setgid=ep /usr/bin/newgidmap \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --system --gid 900 sb-chat \
 && useradd --system --uid 900 --gid 900 --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin sb-chat \
 && echo sb-chat:100000:65536 | tee /etc/subuid > /etc/subgid
COPY --from=sbvm-docker /client/docker /usr/local/bin/docker
COPY --from=sbvm-docker /client/plugins/docker-buildx /usr/local/libexec/docker/cli-plugins/docker-buildx
COPY swbctl /usr/local/bin/swbctl
ENTRYPOINT ["/usr/local/bin/swbctl"]

FROM ${DEBIAN} AS sbvm-rootfs
SHELL ["/usr/bin/env", "SBVM_IMAGE=1", "/bin/sh", "-c"]
RUN mkdir -p /etc/initramfs-tools/conf.d \
 && printf '%s\n' virtio_mmio virtio_pci virtio_blk virtiofs vmw_vsock_virtio_transport virtio_balloon ext4 > /etc/initramfs-tools/modules \
 && echo RESUME=none > /etc/initramfs-tools/conf.d/resume
RUN apt-get --error-on=any update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      "linux-image-$(dpkg --print-architecture)" initramfs-tools systemd systemd-sysv udev kmod \
      iptables ca-certificates e2fsprogs iproute2 procps \
 && rm -rf /var/lib/apt/lists/* /var/cache/apt/*
COPY --from=sbvm-docker /out/ /usr/local/bin/
COPY containerd.service docker.service sb-guest.service /etc/systemd/system/
COPY sb-guest-start /usr/local/sbin/sb-guest-start
COPY daemon.json /etc/docker/daemon.json
COPY hosts.toml /etc/docker/certs.d/_default/hosts.toml
RUN chmod 0755 /usr/local/sbin/sb-guest-start \
 && systemctl mask getty@tty1.service console-getty.service serial-getty@ttyS0.service serial-getty@ttyAMA0.service systemd-timesyncd.service \
      apt-daily.timer apt-daily-upgrade.timer e2scrub_all.timer fstrim.timer systemd-networkd-wait-online.service \
 && systemctl enable sb-guest.service \
 && echo sbvm > /etc/hostname && mkdir -p /work /var/lib/docker /var/lib/containerd \
 && groupadd -r docker

FROM ${DEBIAN} AS sbvm-pack
SHELL ["/usr/bin/env", "SBVM_IMAGE=1", "/bin/sh", "-c"]
RUN apt-get --error-on=any update && apt-get install -y --no-install-recommends e2fsprogs tar && rm -rf /var/lib/apt/lists/*
COPY --from=sbvm-rootfs / /rootfs
COPY --from=sbvm-docker /client /img/client
RUN mkdir -p /out /img && cp -L /rootfs/vmlinuz /img/vmlinuz && cp -L /rootfs/initrd.img /img/initrd.img \
 && rm -rf /rootfs/boot/* /rootfs/vmlinuz* /rootfs/initrd.img* /rootfs/.dockerenv \
 && mkfs.ext4 -q -L sbroot -U 0b5b0a5e-0000-4000-8000-000000000001 \
      -E hash_seed=0b5b0a5e-0000-4000-8000-000000000002,root_owner=0:0 -d /rootfs /img/root.img 2G \
 && tar -S -cf /out/guest.tar -C /img vmlinuz initrd.img root.img client

FROM scratch AS sbvm-out
COPY --from=sbvm-pack /out/guest.tar /guest.tar
