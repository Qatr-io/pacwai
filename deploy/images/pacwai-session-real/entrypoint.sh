#!/bin/sh
# pacwai session entrypoint: keep all mutable state in the pod's writable
# /workspace emptyDir. The installation itself (/home/.openvscode-server) stays
# read-only; Kubernetes runs this as an unprivileged UID with FSGroup set.
set -eu

export HOME=/workspace
export XDG_CONFIG_HOME=/workspace/.config
export XDG_DATA_HOME=/workspace/.local/share
export XDG_CACHE_HOME=/workspace/.cache
export XDG_STATE_HOME=/workspace/.local/state
export TMPDIR=/workspace/.tmp

mkdir -p \
  /workspace/.config/opencode \
  /workspace/.local/share \
  /workspace/.cache \
  /workspace/.local/state \
  /workspace/.tmp \
  /workspace/.openvscode-server \
  /workspace/.openvscode-server-data \
  /workspace/.vscode-server/extensions

if [ ! -f /workspace/.config/opencode/cli.json ]; then
  printf '%s\n' '{"$schema":"https://opencode.ai/v2/cli.json"}' \
    > /workspace/.config/opencode/cli.json
fi

exec /home/.openvscode-server/bin/openvscode-server \
  --host 0.0.0.0 \
  --without-connection-token \
  --user-data-dir /workspace/.openvscode-server \
  --server-data-dir /workspace/.openvscode-server-data \
  --extensions-dir /workspace/.vscode-server/extensions \
  "$@"
