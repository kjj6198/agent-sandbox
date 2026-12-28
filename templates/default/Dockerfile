# The default sbx template: a Debian machine with the toolchains coding agents reach for.
# sbxd adds its agent as init when it turns the image into a disk, so there is no ENTRYPOINT.
ARG OP_VERSION=2.44.0
FROM docker.io/1password/op:$OP_VERSION AS op

FROM debian:trixie-slim

ARG NODE_VERSION=24.22.2
ARG GO_VERSION=1.27.2
ARG UV_VERSION=0.13.0
ARG PNPM_VERSION=12.11.2
ARG CUA_DRIVER_VERSION=0.38.0
ARG CLAUDE_CODE_VERSION=2.1.316
ARG CODEX_VERSION=0.166.0
ARG GH_VERSION=2.103.3

ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl wget git git-lfs openssh-client gnupg sudo less vim-tiny nano \
      bash-completion procps psmisc iproute2 iputils-ping dnsutils netcat-openbsd lsof htop \
      build-essential pkg-config cmake \
      python3 python3-venv python3-pip python3-dev \
      jq ripgrep fd-find tree unzip zip xz-utils zstd file rsync sqlite3 \
      ffmpeg imagemagick \
      pulseaudio pulseaudio-utils libasound2-plugins \
      chromium fonts-noto-cjk fonts-noto-color-emoji fonts-liberation fonts-dejavu-core \
      tigervnc-standalone-server openbox x11-xserver-utils xfce4-terminal thunar tint2 feh adwaita-icon-theme \
      xdotool wmctrl xclip scrot tesseract-ocr tesseract-ocr-eng tesseract-ocr-chi-tra tesseract-ocr-jpn \
      at-spi2-core python3-pyatspi dbus-x11 \
      fcitx5 fcitx5-frontend-gtk3 fcitx5-mozc fcitx5-chinese-addons fcitx5-chewing \
      locales tzdata \
    && ln -s /usr/bin/fdfind /usr/local/bin/fd \
    && sed -i -E 's/^# (en_US|ja_JP|zh_TW)\.UTF-8/\1.UTF-8/' /etc/locale.gen && locale-gen \
    && rm -rf /var/lib/apt/lists/*

RUN set -eux; cd /tmp; \
    node=node-v$NODE_VERSION-linux-x64.tar.xz; \
    curl -fsSLO https://nodejs.org/dist/v$NODE_VERSION/$node; \
    curl -fsSL https://nodejs.org/dist/v$NODE_VERSION/SHASUMS256.txt | grep " $node\$" | sha256sum -c -; \
    tar -xJf $node -C /usr/local --strip-components=1 --exclude='*.md' --exclude=LICENSE; \
    go=go$GO_VERSION.linux-amd64.tar.gz; \
    curl -fsSLO https://dl.google.com/go/$go; \
    echo "$(curl -fsSL https://dl.google.com/go/$go.sha256)  $go" | sha256sum -c -; \
    tar -xzf $go -C /usr/local; \
    uv=uv-x86_64-unknown-linux-gnu.tar.gz; \
    curl -fsSLO https://github.com/astral-sh/uv/releases/download/$UV_VERSION/$uv; \
    curl -fsSL https://github.com/astral-sh/uv/releases/download/$UV_VERSION/$uv.sha256 | sha256sum -c -; \
    tar -xzf $uv -C /usr/local/bin --strip-components=1; \
    cua=cua-driver-rs-$CUA_DRIVER_VERSION-linux-x86_64-binary.tar.gz; \
    curl -fsSLO https://github.com/trycua/cua/releases/download/cua-driver-rs-v$CUA_DRIVER_VERSION/$cua; \
    curl -fsSL https://github.com/trycua/cua/releases/download/cua-driver-rs-v$CUA_DRIVER_VERSION/checksums.txt | grep " $cua\$" | sha256sum -c -; \
    tar -xzf $cua -C /usr/local/bin cua-driver; \
    gh=gh_${GH_VERSION}_linux_amd64.tar.gz; \
    curl -fsSLO https://github.com/cli/cli/releases/download/v$GH_VERSION/$gh; \
    curl -fsSL https://github.com/cli/cli/releases/download/v$GH_VERSION/gh_${GH_VERSION}_checksums.txt | grep " $gh\$" | sha256sum -c -; \
    tar -xzf $gh -C /usr/local --strip-components=1 --wildcards '*/bin/gh'; \
    rm -f /tmp/*.tar.*; \
    npm install -g --no-audit --no-fund pnpm@$PNPM_VERSION \
      @anthropic-ai/claude-code@$CLAUDE_CODE_VERSION @openai/codex@$CODEX_VERSION; \
    rm -rf /root/.npm

COPY --from=op /usr/local/bin/op /usr/local/bin/

RUN useradd -m -u 1000 -s /bin/bash user \
    && echo 'user ALL=(ALL) NOPASSWD:ALL' >/etc/sudoers.d/user && chmod 0440 /etc/sudoers.d/user \
    && runuser -u user -- cua-driver telemetry disable

COPY profile.sh /etc/profile.d/sbx.sh
COPY asound.conf /etc/asound.conf
COPY pulse-client.conf /etc/pulse/client.conf.d/sbx.conf
COPY sbx-desktop sbx-browser sbx-windows sbx-ocr /usr/local/bin/
COPY sbx-audio/ /tmp/sbx-audio/
RUN cd /tmp/sbx-audio && rm -f *_test.go \
    && /usr/local/go/bin/go mod init sbx-audio \
    && CGO_ENABLED=0 /usr/local/go/bin/go build -trimpath -ldflags '-s -w' -o /usr/local/bin/sbx-audio . \
    && rm -rf /tmp/sbx-audio
COPY openbox-menu.xml /etc/xdg/openbox/menu.xml
COPY fcitx5-profile /etc/xdg/fcitx5/profile
COPY fcitx5-config /etc/xdg/fcitx5/config
COPY wallpaper.png tint2rc pulse.pa /usr/local/share/sbx/
COPY launchers/ /usr/local/share/sbx/launchers/
COPY chromium-policy.json /etc/chromium/policies/managed/sbx.json
COPY preinstall-1password /usr/local/share/sbx/
RUN runuser -l user -c /usr/local/share/sbx/preinstall-1password
