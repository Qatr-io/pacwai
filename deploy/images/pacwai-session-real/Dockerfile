# syntax=docker/dockerfile:1
# pacwai-session — REAL interactive session workspace image (approach A, S10a/B1).
#
# Build from the official openvscode-server release tarball rather than the
# discontinued gitpod Docker image. Both the server's bundled Node and the
# Node used by npm/OpenCode are replaced with the same patched Node release.
# All mutable VS Code/OpenCode state is redirected to /workspace by the
# entrypoint; the installation under /home/.openvscode-server stays read-only
# in the hardened pacwai pod.
#
# Build: docker build -t pacwai-session:s10a deploy/images/pacwai-session-real
FROM buildpack-deps:22.04-curl@sha256:7ffb201b4d17c94f131d020656f5d1fba684a9f9eb3f63d92ebc7ff173d9ea91

ARG OPENVSCODE_VERSION=1.109.5
ARG OPENVSCODE_SHA256=b433bf4f0227321a7014d8460d10a8f958adc0f45aa79bd889e84e65e8f88363
ARG NODE_VERSION=22.23.4
ARG NODE_SHA256=b8492284c76a54baf58d61668dd0e41ee0fc98adabf9503d30f05d08f55b4406
ARG OPENCODE_VERSION=2.6.6

LABEL org.opencontainers.image.version="${OPENVSCODE_VERSION}" \
      pacwai.opencode.version="${OPENCODE_VERSION}"

RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates git libatomic1 \
    && rm -rf /var/lib/apt/lists/*

# Official release asset, pinned by the digest published in the GitHub release.
RUN curl -fsSL "https://github.com/gitpod-io/openvscode-server/releases/download/openvscode-server-v${OPENVSCODE_VERSION}/openvscode-server-v${OPENVSCODE_VERSION}-linux-x64.tar.gz" \
      -o /tmp/openvscode-server.tar.gz \
    && echo "${OPENVSCODE_SHA256}  /tmp/openvscode-server.tar.gz" | sha256sum -c - \
    && mkdir -p /tmp/openvscode-unpack \
    && tar -xzf /tmp/openvscode-server.tar.gz -C /tmp/openvscode-unpack \
    && mv /tmp/openvscode-unpack/openvscode-server-v${OPENVSCODE_VERSION}-linux-x64 /home/.openvscode-server \
    && cp /home/.openvscode-server/bin/remote-cli/openvscode-server /home/.openvscode-server/bin/remote-cli/code \
    && rm -rf /tmp/openvscode-server.tar.gz /tmp/openvscode-unpack

# Node is used both by npm/OpenCode and by openvscode-server's own launcher.
# Verify the official tarball before installing it, then replace the runtime
# bundled in the VS Code release so both execution paths get the security fix.
RUN curl -fsSL "https://nodejs.org/dist/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-x64.tar.gz" \
      -o /tmp/node.tar.gz \
    && echo "${NODE_SHA256}  /tmp/node.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/node.tar.gz -C /usr/local --strip-components=1 \
    && rm /tmp/node.tar.gz \
    && node -v && npm -v \
    && cp /usr/local/bin/node /home/.openvscode-server/node \
    && /home/.openvscode-server/node -v

# OpenCode CLI, pinned to the version verified by the S10a kind test. Keep
# npm's HOME/cache in a temporary build directory so its postinstall cannot
# leave root-owned state in the user's workspace.
RUN mkdir -p /tmp/pacwai-npm-home \
    && HOME=/tmp/pacwai-npm-home npm_config_cache=/tmp/pacwai-npm-home/.npm \
       npm install -g --foreground-scripts "@opencode/cli@${OPENCODE_VERSION}" \
    && rm -rf /tmp/pacwai-npm-home \
    && command -v opencode \
    && opencode --version

# Create the unprivileged user expected by the upstream release. The pacwai
# pod may override this UID with its own non-root UID/FSGroup.
RUN groupadd --gid 1000 openvscode-server \
    && useradd --uid 1000 --gid 1000 -m -s /bin/bash openvscode-server \
    && mkdir -p /workspace \
    && chown openvscode-server:openvscode-server /workspace

# The pacwai pod supplies a writable /workspace volume. This entrypoint keeps
# all mutable VS Code/OpenCode state there, while the installation remains
# read-only. It also works standalone because /workspace exists in the image.
COPY entrypoint.sh /usr/local/bin/pacwai-session-entrypoint
RUN chmod 0755 /usr/local/bin/pacwai-session-entrypoint

ENV LANG=C.UTF-8 \
    LC_ALL=C.UTF-8 \
    HOME=/workspace \
    SHELL=/bin/bash \
    EDITOR=code \
    VISUAL=code \
    GIT_EDITOR="code --wait" \
    OPENVSCODE_SERVER_ROOT=/home/.openvscode-server

EXPOSE 3000
USER openvscode-server
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/pacwai-session-entrypoint"]
