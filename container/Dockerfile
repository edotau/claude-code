# syntax=docker/dockerfile:1
# claude-code harness image. Build it with container/image.sh, which assembles a clean context (tracked and
# untracked-but-not-ignored files only) and passes GO_VERSION from go.mod.
#
# Stages:
#   toolchain      Ubuntu + git, curl, jq, tmux, make + the Go release go.mod names
#   build          compiles claude-code, .hookd and .rtkwrap with `make compile`
#   base           toolchain + the three binaries, run as an unprivileged `claude` user
#   nested-podman  base + rootless podman, so a run can start containers inside the container

ARG UBUNTU_VERSION=24.04

FROM ubuntu:${UBUNTU_VERSION} AS toolchain
ARG DEBIAN_FRONTEND=noninteractive
ARG GO_VERSION
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
       ca-certificates curl git jq tmux make gcc libc6-dev less xz-utils \
    && rm -rf /var/lib/apt/lists/*
# Go from go.dev, checked against the published SHA-256; the distro Go lags go.mod.
RUN set -eu; \
    [ -n "${GO_VERSION:-}" ] || { echo "GO_VERSION build arg is required (image.sh reads it from go.mod)" >&2; exit 1; }; \
    arch="$(dpkg --print-architecture)"; \
    case "${arch}" in amd64|arm64) ;; *) echo "unsupported architecture ${arch}" >&2; exit 1 ;; esac; \
    tarball="go${GO_VERSION}.linux-${arch}.tar.gz"; \
    curl -fsSLo "/tmp/${tarball}" "https://dl.google.com/go/${tarball}"; \
    echo "$(curl -fsSL "https://dl.google.com/go/${tarball}.sha256")  /tmp/${tarball}" | sha256sum -c -; \
    tar -C /usr/local -xzf "/tmp/${tarball}"; \
    rm -f "/tmp/${tarball}"; \
    /usr/local/go/bin/go version
ENV PATH=/usr/local/go/bin:${PATH}

FROM toolchain AS build
# GO_JOBS caps parallel compiles so a small podman machine (2 GiB) does not run out of memory.
ARG GO_JOBS=2
ENV GOFLAGS=-p=${GO_JOBS} \
    GOPATH=/go \
    GOTOOLCHAIN=local \
    CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN make compile && make install INSTALL_DIR=/out DEV_TOOLS=0 \
    && test -x /out/claude-code

FROM toolchain AS base
# Ubuntu ships a uid-1000 `ubuntu` user; replace it so the harness user owns uid 1000.
RUN (userdel -r ubuntu 2>/dev/null || true) && useradd -m -u 1000 -s /bin/bash claude
# The harness config dir is the user's ~/.claude, set explicitly so every vendor path and the harness agree.
# Binaries live in its bin/ (where .hookd and .rtkwrap are expected), which is first on PATH.
ENV HOME=/home/claude \
    CLAUDE_CONFIG_DIR=/home/claude/.claude \
    GOTOOLCHAIN=local
ENV PATH=${CLAUDE_CONFIG_DIR}/bin:/home/claude/go/bin:${PATH}
COPY --from=build --chown=claude:claude /out/ /home/claude/.claude/bin/
COPY --chmod=0755 container/entrypoint.sh /usr/local/bin/claude-code-entrypoint
USER claude
WORKDIR /home/claude
ENTRYPOINT ["/usr/local/bin/claude-code-entrypoint"]
CMD ["claude-code", "-h"]

FROM base AS nested-podman
USER root
ARG DEBIAN_FRONTEND=noninteractive
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
       podman uidmap fuse-overlayfs slirp4netns passt catatonit libcap2-bin \
    && rm -rf /var/lib/apt/lists/* \
    && chmod 0755 /usr/bin/newuidmap /usr/bin/newgidmap \
    && setcap cap_setuid+ep /usr/bin/newuidmap \
    && setcap cap_setgid+ep /usr/bin/newgidmap \
    && touch /etc/subuid /etc/subgid \
    && chown claude /etc/subuid /etc/subgid
ENV BUILDAH_ISOLATION=chroot \
    CLAUDE_CODE_NESTED_PODMAN=1
USER claude
# catatonit reaps zombies; the entrypoint configures rootless podman before it execs the command.
ENTRYPOINT ["/usr/bin/catatonit", "--", "/usr/local/bin/claude-code-entrypoint"]
CMD ["claude-code", "-h"]
