#!/bin/sh
# pacwai session entrypoint: keep all mutable state in the pod's writable
# /workspace emptyDir. The installation itself (/home/.openvscode-server) stays
# read-only; Kubernetes runs this as an unprivileged UID with FSGroup set.
set -eu

if [ -z "${PACWAI_SESSION_ID:-}" ]; then
  echo "PACWAI_SESSION_ID is required for the session IDE base path" >&2
  exit 1
fi

# This image contains OpenCode only. Consume the account preference here as
# a fail-closed runtime contract rather than silently ignoring an unknown
# value. Keep this allow-list in sync with migration 0012 and the domain
# validator when another runtime is added.
case "${PACWAI_PREFERRED_AGENT:-opencode}" in
  opencode)
    export PACWAI_PREFERRED_AGENT=opencode
    ;;
  *)
    printf 'unsupported preferred agent: %s\n' "$PACWAI_PREFERRED_AGENT" >&2
    exit 1
    ;;
esac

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

# The domain sends a complete, sanitized OpenCode configuration. Write it
# atomically so a container restart can never expose a partially written file,
# and export the same content inline: OpenCode 2.6.6 gives this source priority
# over an opencode.json in the cloned repository. The JSON contains only an
# {env:...} credential placeholder, never the plaintext provider token.
if [ -n "${PACWAI_OPENCODE_CONFIG:-}" ]; then
  pacwai_opencode_config=/workspace/.config/opencode/opencode.json
  pacwai_opencode_tmp=$(mktemp /workspace/.config/opencode/.opencode.json.XXXXXX)
  printf '%s' "$PACWAI_OPENCODE_CONFIG" > "$pacwai_opencode_tmp"
  mv -f "$pacwai_opencode_tmp" "$pacwai_opencode_config"
  unset pacwai_opencode_config pacwai_opencode_tmp
  export OPENCODE_CONFIG_CONTENT="$PACWAI_OPENCODE_CONFIG"
fi

# The hardened pod runs as UID/GID 65534, while Kubernetes' emptyDir root is
# root-owned. Git's safe.directory check would otherwise reject the repository
# after init. Use Git's environment config (supported by the pinned Git) so
# this also applies to later pods/exec commands and to Git run in the IDE.
# The pod builder sets the same values; these exports keep standalone image
# use working too. No config file is written into the user's workspace.
export GIT_CONFIG_COUNT=1
export GIT_CONFIG_KEY_0=safe.directory
export GIT_CONFIG_VALUE_0=/workspace

# S11b needs a real diff/discard baseline even though remote clone/push is
# deliberately S7. Initialize only a LOCAL repository when the workspace has
# none; never fetch, clone, or push. Existing repositories are left alone.
pacwai_git_new=0
if ! git -C /workspace rev-parse --git-dir >/dev/null 2>&1; then
  git init -q /workspace
  pacwai_git_new=1
fi

# Keep the editor/agent state out of both the baseline and every later diff.
# .git/info/exclude is repository-local metadata, not a user-facing .gitignore.
pacwai_exclude=/workspace/.git/info/exclude
touch "$pacwai_exclude"
for pacwai_pattern in \
  /.openvscode-server/ \
  /.openvscode-server-data/ \
  /.vscode-server/ \
  /.config/opencode/ \
  /.local/share/opencode/ \
  /.local/state/opencode/ \
  /.cache/opencode/ \
  /.cache/Microsoft/ \
  /.tmp/
do
  grep -qxF "$pacwai_pattern" "$pacwai_exclude" || \
    printf '%s\n' "$pacwai_pattern" >> "$pacwai_exclude"
done

if [ "$pacwai_git_new" -eq 1 ]; then
  git -C /workspace config user.name "pacwai session"
  git -C /workspace config user.email "pacwai@localhost"
  git -C /workspace add -A
  git -C /workspace commit --allow-empty -q -m "pacwai session baseline"
fi
unset pacwai_git_new pacwai_exclude pacwai_pattern

exec /home/.openvscode-server/bin/openvscode-server \
  --host 0.0.0.0 \
  --port "${PACWAI_SESSION_PORT:-3000}" \
  --server-base-path "/api/v1/vscode/${PACWAI_SESSION_ID}" \
  --without-connection-token \
  --user-data-dir /workspace/.openvscode-server \
  --server-data-dir /workspace/.openvscode-server-data \
  --extensions-dir /workspace/.vscode-server/extensions \
  "$@"
