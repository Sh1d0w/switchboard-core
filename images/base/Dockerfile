# Switchboard base image: every project image is built FROM this.
# The runner is NOT baked in; it is mounted read-only from the Switchboard checkout.
# It's built once, on the control plane; machines pull it from there (imageshare.go).
#
# Pinned by digest, so a rebuild starts from the same Node and Debian. To move on, change the
# tag and the digest together (docker buildx imagetools inspect node:<tag>), to a release at
# least 7 days old.
#
# Its build cache is Switchboard's to clean (Tidy, the hourly prune), found by the steps' marks:
# every stage is named sbbase-… and starts with the SHELL below (as in images/vm; a test checks).
ARG NODE=node:24.22.3-trixie-slim@sha256:4d00acb4bcc42c454c4eb801526f7ad7f772ea3bd4fd168c5cc2e384abcbb9d4

# OpenCode, the agent harness, from its GitHub release (2.x isn't published to npm: npm's
# opencode-ai stops at 1.19.6), in a stage of its own: only its binary is kept. On x64 it's
# the baseline build, which runs on every x64 CPU: the image is built on one computer and run
# on others. Pinned to a release at least 7 days old, each CPU's archive checked against the
# release's SHA256SUMS. (The slim image has no curl: Node's fetch downloads it.) To move on,
# change OPENCODE and both sums together.
FROM ${NODE} AS sbbase-opencode
SHELL ["/usr/bin/env", "SBBASE_IMAGE=1", "/bin/sh", "-c"]
ARG OPENCODE=2.6.7
RUN case "$(uname -m)" in \
      x86_64) v=x64-baseline sum=528ca8f31e1260ac12e3a1898227637fec5254fd0286f0b56dbe740b8ba87217 ;; \
      aarch64) v=arm64 sum=0dfa90d9c80b232d017b6d14432306e47ed491eb9e99efdf2a8c2b4e261ee184 ;; \
      *) echo "unsupported CPU: $(uname -m)" >&2; exit 1 ;; esac \
 && NODE_USE_ENV_PROXY=1 node -e 'fetch(process.argv[1]).then(r => { if (!r.ok) throw new Error("HTTP " + r.status); return r.arrayBuffer() }).then(b => require("fs").writeFileSync("/tmp/opencode.tgz", Buffer.from(b)))' \
      "https://github.com/anomalyco/opencode/releases/download/v${OPENCODE}/opencode-linux-$v.tar.gz" \
 && echo "$sum  /tmp/opencode.tgz" | sha256sum -c - \
 && mkdir -p /out && tar -xzf /tmp/opencode.tgz -C /out opencode && chmod 0755 /out/opencode && rm /tmp/opencode.tgz \
 && /out/opencode --version

# Speech to text for switchboard_video (runner/video/speech.ts: transcripts, captions, cutting by
# what is said, the listen-back check): whisper.cpp built from its release's source, in a stage
# of its own (only the program is kept: about 3 MB, linked to the C++ and OpenMP libraries the
# image has with g++), and three model files beside it: large-v3-turbo q5_0 (574 MB, the
# default), small q5_1 (190 MB, for long English speech and the listen-back) and Silero's voice
# activity model (0.9 MB). All MIT. Not tuned to the computer it's built on: built for every x64
# CPU with AVX2 (2013 on), arm64 for ARMv8, as the image runs on other computers. The source is
# checked against its tarball's SHA-256 (the tag v1.8.2 is commit 4979e04f5dca), the models
# against theirs at a fixed revision of their repositories. To move on, change the version, the
# revisions and the sums together.
FROM ${NODE} AS sbbase-whisper
SHELL ["/usr/bin/env", "SBBASE_IMAGE=1", "/bin/sh", "-c"]
ARG WHISPER=1.8.2
ARG WHISPER_SHA256=bcee25589bb8052d9e155369f6759a05729a2022d2a8085c1aa4345108523077
RUN apt-get --error-on=any update \
 && apt-get install -y --no-install-recommends ca-certificates curl cmake g++ make \
 && rm -rf /var/lib/apt/lists/*
RUN curl -fsSL -o /tmp/whisper.tgz "https://github.com/ggml-org/whisper.cpp/archive/refs/tags/v${WHISPER}.tar.gz" \
 && echo "${WHISPER_SHA256}  /tmp/whisper.tgz" | sha256sum -c - \
 && mkdir /src && tar -xzf /tmp/whisper.tgz -C /src --strip-components=1 && rm /tmp/whisper.tgz \
 && case "$(uname -m)" in \
      x86_64) cpu="-DGGML_AVX=ON -DGGML_AVX2=ON -DGGML_FMA=ON -DGGML_F16C=ON" ;; \
      aarch64) cpu="" ;; \
      *) echo "unsupported CPU: $(uname -m)" >&2; exit 1 ;; esac \
 && cmake -S /src -B /build -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF -DGGML_NATIVE=OFF $cpu \
      -DWHISPER_BUILD_TESTS=OFF -DWHISPER_BUILD_SERVER=OFF -DWHISPER_SDL2=OFF -DWHISPER_CURL=OFF \
 && cmake --build /build --target whisper-cli -j "$(nproc)" \
 && mkdir -p /out && install -m 0755 -s /build/bin/whisper-cli /out/whisper-cli \
 && /out/whisper-cli --help >/dev/null 2>&1
FROM ${NODE} AS sbbase-speech-models
SHELL ["/usr/bin/env", "SBBASE_IMAGE=1", "/bin/sh", "-c"]
ARG MODELS_REV=5359861c739e955e79d9a303bcbc70fb988958b1
ARG VAD_REV=9ffd54a1e1ee413ddf265af9913beaf518d1639b
RUN apt-get --error-on=any update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/*
RUN mkdir -p /out \
 && curl -fsSL -o /out/ggml-large-v3-turbo-q5_0.bin "https://huggingface.co/ggerganov/whisper.cpp/resolve/${MODELS_REV}/ggml-large-v3-turbo-q5_0.bin" \
 && curl -fsSL -o /out/ggml-small-q5_1.bin "https://huggingface.co/ggerganov/whisper.cpp/resolve/${MODELS_REV}/ggml-small-q5_1.bin" \
 && curl -fsSL -o /out/ggml-silero-v5.1.2.bin "https://huggingface.co/ggml-org/whisper-vad/resolve/${VAD_REV}/ggml-silero-v5.1.2.bin" \
 && printf '%s\n' \
      "394221709cd5ad1f40c46e6031ca61bce88931e6e088c188294c6d5a55ffa7e2  /out/ggml-large-v3-turbo-q5_0.bin" \
      "ae85e4a935d7a567bd102fe55afc16bb595bdb618e11b2fc7591bc08120411bb  /out/ggml-small-q5_1.bin" \
      "29940d98d42b91fbd05ce489f3ecf7c72f0a42f027e4875919a28fb4c04ea2cf  /out/ggml-silero-v5.1.2.bin" \
    | sha256sum -c - \
 && chmod 0644 /out/*.bin

# GitHub CLI (gh), the agents' pull-request tool, from its GitHub release: only the binary is
# kept, like the opencode stage above. The pin is the newest stable release as of 2026-12-21
# (user decision, waiving the 7-day rule above); to move on, change GH and both sums together.
FROM ${NODE} AS sbbase-gh
SHELL ["/usr/bin/env", "SBBASE_IMAGE=1", "/bin/sh", "-c"]
ARG GH=2.108.0
ARG GH_SHA256_AMD64=09e70fd99387e52be0194131aafbac111d3404970ccc0a936f77654bba5f691e
ARG GH_SHA256_ARM64=46bb1b078dc84ce817b6a14dc1eeb3e1d7c7e6c16f61a84b73ed8a2f4466df02
RUN case "$(uname -m)" in \
      x86_64) a=amd64 sum="$GH_SHA256_AMD64" ;; \
      aarch64) a=arm64 sum="$GH_SHA256_ARM64" ;; \
      *) echo "unsupported CPU: $(uname -m)" >&2; exit 1 ;; esac \
 && NODE_USE_ENV_PROXY=1 node -e 'fetch(process.argv[1]).then(r => { if (!r.ok) throw new Error("HTTP " + r.status); return r.arrayBuffer() }).then(b => require("fs").writeFileSync("/tmp/gh.tgz", Buffer.from(b)))' \
      "https://github.com/cli/cli/releases/download/v${GH}/gh_${GH}_linux_${a}.tar.gz" \
 && echo "$sum  /tmp/gh.tgz" | sha256sum -c - \
 && mkdir -p /out /tmp/gh \
 && tar -xzf /tmp/gh.tgz -C /tmp/gh --strip-components=2 "gh_${GH}_linux_${a}/bin/gh" \
 && install -m 0755 /tmp/gh/gh /out/gh \
 && rm -rf /tmp/gh.tgz /tmp/gh \
 && /out/gh --version

# The Grok Build SDK (runner/grokbridge.ts: chats on the user's Grok plan), from npm, in a stage of
# its own: its ES modules and the three packages they need (its CPU-specific ones are for tools no
# chat uses). xAI's terms cover it, not a free licence: each server downloads it for itself. Each
# archive is checked against its SHA-256. To move on, take a release at least 7 days old and change
# its version and sum together (npm view @cursor/sdk@<version> dependencies peerDependencies).
FROM ${NODE} AS sbbase-grok
SHELL ["/usr/bin/env", "SBBASE_IMAGE=1", "/bin/sh", "-c"]
RUN printf '%s\n' \
      "@cursor/sdk 1.7.0 b40a25c18372e3e4564797aa428b177285df61779ce28ee4938ce34aa6817bb6" \
      "@statsig/js-client 3.31.0 21d69db8b144ea65fd283aaac108398046a32885e10b65358e66aac290e42ec7" \
      "@statsig/client-core 3.31.0 7b598abbc7b16ab5f519da5b2747fa503e888b83c2d04a4eb2ae3efae7adba76" \
      "zod 4.6.7 84efd155bed93270286e793fc951be270b536cbd5b0eeb111f0fa3967201d698" \
 | while read -r name version sum; do \
      NODE_USE_ENV_PROXY=1 node -e 'fetch(process.argv[1]).then(r => { if (!r.ok) throw new Error("HTTP " + r.status); return r.arrayBuffer() }).then(b => require("fs").writeFileSync("/tmp/p.tgz", Buffer.from(b)))' \
        "https://registry.npmjs.org/$name/-/${name##*/}-$version.tgz" \
      && echo "$sum  /tmp/p.tgz" | sha256sum -c - \
      && mkdir -p "/out/node_modules/$name" \
      && tar -xzf /tmp/p.tgz -C "/out/node_modules/$name" --strip-components=1 --no-same-owner || exit 1; \
    done
RUN rm -rf /out/node_modules/@cursor/sdk/dist/cjs /out/node_modules/@cursor/sdk/dist/bundled \
 && chmod -R a+rX /out && node -e 'import("/out/node_modules/@cursor/sdk/dist/esm/index.js").then(m => { if (!m.Agent || !m.JsonlLocalAgentStore) throw new Error("not the SDK this image expects") })'

# Switchboard's renderer (runner/render.ts: switchboard_graphic, switchboard_motion, sbdoc's HTML
# to PDF): Chrome for Testing's chrome-headless-shell, the version of agents' browser (one pin:
# switchboard-core: internal/chatweb/browser.lock, whose sums these are; a test keeps them equal), in a
# stage of its own: only its folder is kept, off PATH (/usr/lib/switchboard/render). Agents' browser
# is the chat's, beside its container: this one only draws Switchboard's own pages, offline. To
# move on, change the lock and these three together (Google publishes no sums: the lock's are ours,
# its MD5s Google's).
FROM ${NODE} AS sbbase-render
SHELL ["/usr/bin/env", "SBBASE_IMAGE=1", "/bin/sh", "-c"]
ARG RENDER_CHROME=159.0.8154.112
ARG RENDER_SHA256_AMD64=698e182d4e1144476a76e1453057a7cd8b4a5532270ff8813942df620b02a802
ARG RENDER_SHA256_ARM64=c9133d3f2ab193c266b6b5611e65d30813c8168896e15d00440df4030757bd00
RUN case "$(uname -m)" in \
      x86_64) p=linux64 sum="$RENDER_SHA256_AMD64" ;; \
      aarch64) p=linux-arm64 sum="$RENDER_SHA256_ARM64" ;; \
      *) echo "unsupported CPU: $(uname -m)" >&2; exit 1 ;; esac \
 && apt-get --error-on=any update && apt-get install -y --no-install-recommends unzip && rm -rf /var/lib/apt/lists/* \
 && NODE_USE_ENV_PROXY=1 node -e 'fetch(process.argv[1]).then(r => { if (!r.ok) throw new Error("HTTP " + r.status); return r.arrayBuffer() }).then(b => require("fs").writeFileSync("/tmp/render.zip", Buffer.from(b)))' \
      "https://storage.googleapis.com/chrome-for-testing-public/${RENDER_CHROME}/$p/chrome-headless-shell-$p.zip" \
 && echo "$sum  /tmp/render.zip" | sha256sum -c - \
 && unzip -q /tmp/render.zip -d /tmp/render && mkdir -p /out && mv "/tmp/render/chrome-headless-shell-$p" /out/render \
 && rm -rf /tmp/render /tmp/render.zip

FROM ${NODE} AS sbbase-image
SHELL ["/usr/bin/env", "SBBASE_IMAGE=1", "/bin/sh", "-c"]
LABEL org.opencontainers.image.title="switchboard-base" \
      org.opencontainers.image.description="The image every Switchboard chat starts from" \
      org.opencontainers.image.base.name="docker.io/library/node:24.22.3-trixie-slim"

# Two layers, the big and rarely changed one first (media, X for recordings, what the renderer
# needs), then the everyday tools: a pull fetches them side by side, and a change to the tools
# leaves the big one as it was built. With them, what drives and inspects any app on a virtual
# screen (switchboard_record): xdotool (clicks, scrolls, typing, keys, windows), xwininfo/xprop,
# xsetroot, a window manager (a Qt app takes no keys until a window manager activates its
# window; this one fills the screen with it, without a title bar), and the Liberation fonts web
# pages expect (Arial, Times, Courier metrics). The libraries after the fonts are the renderer's
# (the render stage above; spike S6: what it lacks on node's image, by ldd), GTK 3 is kept for
# apps with windows that need it at run time (an Electron app; it came with Debian's Chromium,
# 32 MB), and the URW faces
# (Nimbus Sans, URW Gothic, P052, C059: motion's themes name them) are named, not left to come
# with ImageMagick's Ghostscript.
RUN apt-get --error-on=any update \
 && apt-get install -y --no-install-recommends \
      ffmpeg imagemagick scrot xvfb xauth x11-apps dbus-x11 fonts-dejavu fonts-urw-base35 \
      libasound2t64 libatk-bridge2.0-0t64 libatk1.0-0t64 libatspi2.0-0t64 libdbus-1-3 libexpat1 libgbm1 libglib2.0-0t64 \
      libnspr4 libnss3 libx11-6 libxcb1 libxcomposite1 libxdamage1 libxext6 libxfixes3 libxkbcommon0 libxrandr2 libgtk-3-0t64 \
 && rm -rf /var/lib/apt/lists/*
RUN apt-get --error-on=any update \
 && apt-get install -y --no-install-recommends \
      git ca-certificates curl ripgrep procps less jq unzip xz-utils python3 make g++ iproute2 net-tools \
      xdotool x11-utils x11-xserver-utils matchbox-window-manager fonts-liberation \
 && rm -rf /var/lib/apt/lists/*
# (Sora's and Courier Prime's files give wrong weights, which fontconfig takes as they are: every
# Sora under Regular but ExtraBold, so 400, 700 and 800 all get ExtraBold with bold made up on top;
# every Courier Prime file Light, its Bold and Italic too. Set as their styles and names say, for
# the renderer and anything else that asks fontconfig.)
COPY <<'EOF' /etc/fonts/conf.d/60-switchboard-weights.conf
<?xml version="1.0"?>
<!DOCTYPE fontconfig SYSTEM "urn:fontconfig:fonts.dtd">
<fontconfig>
  <match target="scan"><test name="family" compare="eq"><string>Sora</string></test><test qual="first" name="style" compare="eq"><string>Thin</string></test><edit name="weight" mode="assign"><const>thin</const></edit></match>
  <match target="scan"><test name="family" compare="eq"><string>Sora</string></test><test qual="first" name="style" compare="eq"><string>ExtraLight</string></test><edit name="weight" mode="assign"><const>extralight</const></edit></match>
  <match target="scan"><test name="family" compare="eq"><string>Sora</string></test><test qual="first" name="style" compare="eq"><string>Light</string></test><edit name="weight" mode="assign"><const>light</const></edit></match>
  <match target="scan"><test name="family" compare="eq"><string>Sora</string></test><test qual="first" name="style" compare="eq"><string>Regular</string></test><edit name="weight" mode="assign"><const>regular</const></edit></match>
  <match target="scan"><test name="family" compare="eq"><string>Sora</string></test><test qual="first" name="style" compare="eq"><string>Medium</string></test><edit name="weight" mode="assign"><const>medium</const></edit></match>
  <match target="scan"><test name="family" compare="eq"><string>Sora</string></test><test qual="first" name="style" compare="eq"><string>SemiBold</string></test><edit name="weight" mode="assign"><const>semibold</const></edit></match>
  <match target="scan"><test name="family" compare="eq"><string>Sora</string></test><test qual="first" name="style" compare="eq"><string>Bold</string></test><edit name="weight" mode="assign"><const>bold</const></edit></match>
  <match target="scan"><test name="family" compare="eq"><string>Sora</string></test><test qual="first" name="style" compare="eq"><string>ExtraBold</string></test><edit name="weight" mode="assign"><const>extrabold</const></edit></match>
  <match target="scan"><test name="file" compare="contains"><string>/courier-prime/Courier Prime</string></test><test name="file" compare="not_contains"><string>Code</string></test><test name="file" compare="not_contains"><string>Bold</string></test><test name="file" compare="not_contains"><string>Italic</string></test><edit name="weight" mode="assign"><const>regular</const></edit><edit name="slant" mode="assign"><const>roman</const></edit><edit name="style" mode="assign"><string>Regular</string></edit></match>
  <match target="scan"><test name="file" compare="contains"><string>/courier-prime/Courier Prime</string></test><test name="file" compare="not_contains"><string>Code</string></test><test name="file" compare="not_contains"><string>Bold</string></test><test name="file" compare="contains"><string>Italic</string></test><edit name="weight" mode="assign"><const>regular</const></edit><edit name="slant" mode="assign"><const>italic</const></edit><edit name="style" mode="assign"><string>Italic</string></edit></match>
  <match target="scan"><test name="file" compare="contains"><string>/courier-prime/Courier Prime</string></test><test name="file" compare="not_contains"><string>Code</string></test><test name="file" compare="contains"><string>Bold</string></test><test name="file" compare="not_contains"><string>Italic</string></test><edit name="weight" mode="assign"><const>bold</const></edit><edit name="slant" mode="assign"><const>roman</const></edit><edit name="style" mode="assign"><string>Bold</string></edit></match>
  <match target="scan"><test name="file" compare="contains"><string>/courier-prime/Courier Prime</string></test><test name="file" compare="not_contains"><string>Code</string></test><test name="file" compare="contains"><string>Bold</string></test><test name="file" compare="contains"><string>Italic</string></test><edit name="weight" mode="assign"><const>bold</const></edit><edit name="slant" mode="assign"><const>italic</const></edit><edit name="style" mode="assign"><string>Bold Italic</string></edit></match>
</fontconfig>
EOF
# Fonts for what agents design and render (motion videos, HTML pages, canvases, screenshots), in
# a layer of their own: Inter (UI and titles), Montserrat, Lato, Open Sans, Manrope and Sora
# (geometric and humanist sans), Bebas Neue and League Spartan (display), Comfortaa (rounded),
# JetBrains Mono and Courier Prime (code, typewriter), and colour emoji. About 85 MB.
RUN apt-get --error-on=any update \
 && apt-get install -y --no-install-recommends \
      fonts-inter fonts-montserrat fonts-lato fonts-open-sans fonts-manrope fonts-sora fonts-bebas-neue \
      fonts-league-spartan fonts-comfortaa fonts-jetbrains-mono fonts-courier-prime fonts-noto-color-emoji \
 && fc-cache -f \
 && rm -rf /var/lib/apt/lists/*
# Documents (the `documents` skill and runner/bin/sbdoc: PDF, Word and PowerPoint files read,
# changed, made, and drawn page by page before they're sent), in a layer of their own, after the
# others: LibreOffice without its UI, Writer and Impress only (it lays out .docx/.pptx/.odt/.odp
# and converts them; no Calc, Base or Java), poppler-utils (pdftotext, pdftoppm, pdfinfo,
# pdfimages), qpdf (merge, split, rotate, decrypt, repair), python-docx, pypdf and lxml from
# Debian for scripted edits, what python-pptx (below) needs from Debian (Pillow, XlsxWriter,
# typing_extensions), and Carlito and Caladea, metric-compatible with Calibri and Cambria
# (Office's default fonts): without them a document's lines and pages break elsewhere than in
# Office. This layer is 396 MB unpacked (docker history on GitHub's runner).
RUN apt-get --error-on=any update \
 && apt-get install -y --no-install-recommends \
      libreoffice-writer-nogui libreoffice-impress-nogui poppler-utils qpdf \
      python3-docx python3-pypdf python3-lxml python3-pil python3-xlsxwriter python3-typing-extensions \
      fonts-crosextra-carlito fonts-crosextra-caladea \
 && soffice --version \
 && rm -rf /var/lib/apt/lists/*
# python-pptx (scripted edits of a deck beyond sbdoc's: a picture, a table, a chart's data, a
# text box, notes). Debian doesn't package it, so it's the one Python package here that comes
# from PyPI: its wheel (pure Python), one exact release at least 7 days old, checked against
# its SHA-256 (PyPI's, for python_pptx-<version>-py3-none-any.whl) and unpacked into
# /usr/local's dist-packages, which Debian's python3 reads beside its own packages and apt never
# writes. No pip (the image has none, and it would resolve and download the dependencies too):
# a wheel is a zip (compiled here: an agent's uid can't write the .pyc files later). Everything it imports is Debian's, from the layer above; the last line fails
# the build if one of them is missing. To move on, change PPTX and its sum together.
ARG PPTX=1.0.2
ARG PPTX_SHA256=160838e0b8565a8b1f67947675886e9fea18aa5e795db7ae531606d68e785cba
RUN NODE_USE_ENV_PROXY=1 node -e 'fetch(process.argv[1]).then(r => { if (!r.ok) throw new Error("HTTP " + r.status); return r.arrayBuffer() }).then(b => require("fs").writeFileSync("/tmp/pptx.whl", Buffer.from(b)))' \
      "https://files.pythonhosted.org/packages/py3/p/python-pptx/python_pptx-${PPTX}-py3-none-any.whl" \
 && echo "${PPTX_SHA256}  /tmp/pptx.whl" | sha256sum -c - \
 && site="$(python3 -c 'import site; print(site.getsitepackages()[0])')" \
 && case "$site" in /usr/local/lib/python3*/dist-packages) ;; *) echo "unexpected site dir: $site" >&2; exit 1 ;; esac \
 && mkdir -p "$site" && python3 -m zipfile -e /tmp/pptx.whl "$site" && rm /tmp/pptx.whl \
 && python3 -m compileall -q "$site/pptx" \
 && python3 -I -c 'import pptx, pptx.chart.data, pptx.util, PIL, xlsxwriter, lxml, docx, pypdf; print("python-pptx", pptx.__version__)'

COPY --from=sbbase-opencode /out/opencode /usr/local/bin/opencode

# Speech to text (the whisper stage above): the models in a layer of their own (765 MB, rarely
# changed), then the program; the last line fails the build if it doesn't start here.
COPY --from=sbbase-speech-models /out/ /opt/whisper/models/
COPY --from=sbbase-whisper /out/whisper-cli /usr/local/bin/whisper-cli
RUN whisper-cli --help 2>&1 | grep -q -- '--vad-model' && ls -l /opt/whisper/models

COPY --from=sbbase-gh /out/gh /usr/local/bin/gh

# The renderer (the render stage), off PATH; the last line fails the build if a library it needs
# is missing or it doesn't start.
COPY --from=sbbase-render /out/render /usr/lib/switchboard/render
COPY --from=sbbase-grok /out /usr/lib/switchboard/grok
RUN ! ldd /usr/lib/switchboard/render/chrome-headless-shell | grep 'not found' \
 && /usr/lib/switchboard/render/chrome-headless-shell --version

# apt in a chat: an agent that runs as root (uid 0: a machine whose server runs as root) has no
# capabilities, so apt can neither drop to its _apt user for downloads (setgroups) nor write the
# folder that user owns. Root does both. (Agents found this out again and again, and worked around it.)
RUN printf '%s\n' 'APT::Sandbox::User "root";' > /etc/apt/apt.conf.d/00switchboard \
 && chown root:root /var/cache/apt/archives/partial

# Agents run as the host user's uid with HOME=/home/sb (bind-mounted per chat).
# (opencode --version leaves /tmp/opencode root-owned, which agents can't write in: it goes,
# and the runner's scratch check covers images that still carry one)
RUN mkdir -p /home/sb /sb && chmod 1777 /home/sb \
 && git config --system safe.directory '*' \
 && git config --system init.defaultBranch main \
 && opencode --version \
 && rm -rf /tmp/opencode

# NODE_USE_ENV_PROXY: node's fetch ignores HTTP(S)_PROXY without it, so a download in a chat
# behind the egress proxy dies with EAI_AGAIN (the build stages' fetches carry the knob inline).
ENV NODE_USE_ENV_PROXY=1 \
    OPENCODE_DISABLE_AUTOUPDATE=1 \
    OPENCODE_DISABLE_MODELS_FETCH=1 \
    NPM_CONFIG_UPDATE_NOTIFIER=false

# (The regression check: the build fails if the models-fetch switch above is ever dropped.)
RUN test "$OPENCODE_DISABLE_MODELS_FETCH" = "1"

WORKDIR /work

# (the mark is this file's: a project's own build steps run under the usual shell)
SHELL ["/bin/sh", "-c"]
