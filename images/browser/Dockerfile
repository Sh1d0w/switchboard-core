# The root folder of agents' browser (internal/chatweb): the whole filesystem of each chat's
# browser unit, read-only (RootDirectory= on a system unit, pivot_root on a non-root
# install). Built by each machine from this folder, once per change of it or of the pinned
# Chrome (chatweb.ImageID), with `docker build --output type=local`: the result is this
# folder tree. Chrome for Testing itself is not downloaded here: the machine fetches the
# pinned zip (internal/chatweb/browser.lock, checked by size and SHA-256) and unpacks it into
# the result's /opt/chrome.
#
# What it holds, as measured in the browser spikes (S2, S4; browser-spikes/RESULTS.md):
#   - the 25 libraries Chrome for Testing 159 needs that Debian's minimal system lacks (ldd:
#     none missing afterwards), fontconfig and the CA certificates;
#   - every font the chat image has (16 packages), the URW faces motion's themes use, Noto
#     (all 17 test scripts then draw with a real face), the chat image's weights file, and
#     system-ui pinned to DejaVu Sans: with these, every family the chat image ships resolved
#     to the same face at the same width as in its Chromium, and a test page was identical
#     pixel for pixel;
#   - the managed policy (62 policies, none unknown, 0 errors), in the one folder Chrome for
#     Testing reads;
#   - the mount points the unit binds the chat's folders, the launch spec and swbctl onto,
#     and a marker the launcher checks (its root is this one, not the host's).
# About 1.04 GB with Chrome (spike S2).
#
# Pinned by digest, as the VM's image is. Every RUN runs under `env SBWEB_IMAGE=1` and the
# stages are named sbweb-… (marks for the build cache's owner, as images/vm does).
ARG DEBIAN=debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

FROM ${DEBIAN} AS sbweb-root
SHELL ["/usr/bin/env", "SBWEB_IMAGE=1", "/bin/sh", "-c"]
RUN apt-get --error-on=any update \
 && apt-get install -y --no-install-recommends \
      libasound2t64 libatk-bridge2.0-0t64 libatk1.0-0t64 libatspi2.0-0t64 libcairo2 libcups2t64 libdbus-1-3 \
      libdrm2 libexpat1 libgbm1 libglib2.0-0t64 libnspr4 libnss3 libpango-1.0-0 libx11-6 libxcb1 \
      libxcomposite1 libxdamage1 libxext6 libxfixes3 libxkbcommon0 libxrandr2 libudev1 \
      ca-certificates fontconfig \
      fonts-dejavu fonts-liberation \
      fonts-inter fonts-montserrat fonts-lato fonts-open-sans fonts-manrope fonts-sora fonts-bebas-neue \
      fonts-league-spartan fonts-comfortaa fonts-jetbrains-mono fonts-courier-prime fonts-noto-color-emoji \
      fonts-crosextra-carlito fonts-crosextra-caladea \
      fonts-urw-base35 fonts-noto-core fonts-noto-cjk \
 && rm -rf /var/lib/apt/lists/* /var/cache/apt/* /usr/share/doc/* /usr/share/man/* /usr/share/locale/*
COPY 60-switchboard-weights.conf 61-switchboard-system-ui.conf /etc/fonts/conf.d/
COPY policy.json /etc/opt/chrome_for_testing/policies/managed/switchboard.json
RUN fc-cache -f \
 && mkdir -p /opt/chrome /sb/profile /sb/cache /sb/browser /sb/run /sb/net \
 && : > /sb/spec.json && : > /sb/swbctl \
 && echo switchboard-browser-root > /etc/sb-browser-root \
 && chmod 0644 /etc/opt/chrome_for_testing/policies/managed/switchboard.json /etc/fonts/conf.d/6?-switchboard-*.conf

FROM scratch AS sbweb-out
COPY --from=sbweb-root / /
