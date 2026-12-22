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
# after init. The plan pins one exec-visible global Git config under the
# protected workspace state, with an explicit safe.directory entry per clone
# root and never a wildcard. Keep the environment config too: pod builders that
# have not picked up the file contract still get the legacy workspace root.
pacwai_git_global_config=/workspace/.config/git/config
pacwai_safe_roots=/workspace
pacwai_write_git_config() {
  mkdir -p /workspace/.config/git
  pacwai_git_config_tmp=$(mktemp /workspace/.config/git/.config.XXXXXX)
  {
    printf '# Managed by the pacwai session entrypoint; do not edit by hand.\n'
    printf '%s\n' "$pacwai_safe_roots" | while IFS= read -r pacwai_safe_root; do
      [ -n "$pacwai_safe_root" ] || continue
      printf '[safe]\n\tdirectory = %s\n' "$pacwai_safe_root"
    done
  } > "$pacwai_git_config_tmp"
  mv -f "$pacwai_git_config_tmp" "$pacwai_git_global_config"
  unset pacwai_git_config_tmp
}
pacwai_write_git_config
export GIT_CONFIG_GLOBAL=/workspace/.config/git/config
export GIT_CONFIG_COUNT=1
export GIT_CONFIG_KEY_0=safe.directory
export GIT_CONFIG_VALUE_0=/workspace

pacwai_fail() {
  printf 'pacwai: %s: %s\n' "$1" "$2" >&2
  exit 1
}

pacwai_cleanup_temps() {
  if [ -n "${pacwai_clone_tmp:-}" ]; then
    case "$pacwai_clone_tmp" in
      /workspace/.tmp/pacwai-clone.??????) rm -rf -- "$pacwai_clone_tmp" ;;
    esac
    pacwai_clone_tmp=
  fi
  if [ -n "${pacwai_askpass:-}" ]; then
    case "$pacwai_askpass" in
      /workspace/.tmp/pacwai-askpass.??????) rm -f -- "$pacwai_askpass" ;;
    esac
    pacwai_askpass=
  fi
  if [ -n "${pacwai_manifest_records:-}" ]; then
    case "$pacwai_manifest_records" in
      /workspace/.tmp/pacwai-repos.??????) rm -f -- "$pacwai_manifest_records" ;;
    esac
    pacwai_manifest_records=
  fi
}
pacwai_clone_tmp=
pacwai_askpass=
pacwai_manifest_records=
trap pacwai_cleanup_temps EXIT
trap 'pacwai_cleanup_temps; exit 1' HUP INT TERM

pacwai_validate_hostport() {
  pacwai_hp=$1
  case "$pacwai_hp" in
    ''|*@*|*[!A-Za-z0-9.:-]*) return 1 ;;
  esac
  pacwai_hp_host=${pacwai_hp%%:*}
  pacwai_hp_port=${pacwai_hp#*:}
  [ -n "$pacwai_hp_host" ] || return 1
  if [ "$pacwai_hp_port" != "$pacwai_hp" ]; then
    case "$pacwai_hp_port" in
      ''|*[!0-9]*) return 1 ;;
    esac
  fi
  unset pacwai_hp_host pacwai_hp_port
  return 0
}

pacwai_validate_segment() {
  case "$1" in
    ''|.|..|*[!A-Za-z0-9._-]*) return 1 ;;
    *) return 0 ;;
  esac
}

pacwai_validate_repo() {
  pacwai_id=$1
  pacwai_provider=$2
  pacwai_base_url=$3
  pacwai_owner=$4
  pacwai_name=$5
  pacwai_repo_path=$6

  [ -n "$pacwai_id" ] || pacwai_fail git-manifest-invalid "repo id must be non-empty"
  case "$pacwai_provider" in
    gitea|github|gitlab) ;;
    *) pacwai_fail git-manifest-invalid "unsupported repo provider" ;;
  esac

  case "$pacwai_base_url" in
    https://*) pacwai_base_rest=${pacwai_base_url#https://} ;;
    *) pacwai_fail git-url-refused "repo base URL must use HTTPS" ;;
  esac
  case "$pacwai_base_rest" in
    ''|*@*|*' '*|*"	"*) pacwai_fail git-url-refused "repo base URL must not carry userinfo or whitespace" ;;
  esac
  pacwai_base_hostport=${pacwai_base_rest%%/*}
  pacwai_base_path=${pacwai_base_rest#"$pacwai_base_hostport"}
  pacwai_validate_hostport "$pacwai_base_hostport" || pacwai_fail git-url-refused "repo base URL has an invalid host"
  case "$pacwai_base_path" in
    ''|/) ;;
    *) pacwai_fail git-url-refused "repo base URL must not include a path" ;;
  esac

  case "$pacwai_owner" in
    ''|/*|*/|*//*) pacwai_fail git-manifest-invalid "repo owner is invalid" ;;
  esac
  pacwai_owner_remaining=$pacwai_owner
  while [ -n "$pacwai_owner_remaining" ]; do
    case "$pacwai_owner_remaining" in
      */*)
        pacwai_owner_segment=${pacwai_owner_remaining%%/*}
        pacwai_owner_remaining=${pacwai_owner_remaining#*/}
        ;;
      *)
        pacwai_owner_segment=$pacwai_owner_remaining
        pacwai_owner_remaining=
        ;;
    esac
    pacwai_validate_segment "$pacwai_owner_segment" || pacwai_fail git-manifest-invalid "repo owner segment is invalid"
  done
  case "$pacwai_name" in
    */*) pacwai_fail git-manifest-invalid "repo name must not contain a path separator" ;;
  esac
  pacwai_validate_segment "$pacwai_name" || pacwai_fail git-manifest-invalid "repo name is invalid"

  pacwai_expected_path="$pacwai_provider/$pacwai_owner/$pacwai_name"
  [ "$pacwai_repo_path" = "$pacwai_expected_path" ] ||
    pacwai_fail git-manifest-invalid "repo path does not match provider/owner/name"

  unset pacwai_base_rest pacwai_base_hostport pacwai_base_path pacwai_owner_remaining pacwai_owner_segment pacwai_expected_path
}

pacwai_validate_ref() {
  case "$1" in
    ''|-*) return 1 ;;
    *..*|*@{*) return 1 ;;
    *[!A-Za-z0-9._/-]*) return 1 ;;
    *) return 0 ;;
  esac
}

pacwai_add_safe_root() {
  case "
$pacwai_safe_roots
" in
    *"
$1
"*) return 0 ;;
  esac
  pacwai_safe_roots="$pacwai_safe_roots
$1"
  pacwai_write_git_config
}

pacwai_cleanup_clone_tmp() {
  if [ -n "${pacwai_clone_tmp:-}" ]; then
    case "$pacwai_clone_tmp" in
      /workspace/.tmp/pacwai-clone.??????) rm -rf -- "$pacwai_clone_tmp" ;;
    esac
    pacwai_clone_tmp=
  fi
}

# Parse and validate the complete manifest before the first clone. The pinned
# session image already contains Node; using it here avoids adding jq or another
# runtime dependency to the image. The manifest travels through the environment,
# never through argv, and every field must be a non-empty string without
# control characters or the record delimiter.
if [ -n "${PACWAI_WORKSPACE_REPOS:-}" ]; then
  pacwai_manifest_records=$(mktemp /workspace/.tmp/pacwai-repos.XXXXXX)
  if ! PACWAI_WORKSPACE_REPOS="$PACWAI_WORKSPACE_REPOS" node -e '
"use strict";
const required = ["id", "provider", "base_url", "owner", "name", "path"];
let repos;
try {
  repos = JSON.parse(process.env.PACWAI_WORKSPACE_REPOS || "");
} catch (_) {
  process.stderr.write("pacwai: git-manifest-invalid: PACWAI_WORKSPACE_REPOS is not valid JSON\n");
  process.exit(1);
}
if (!Array.isArray(repos)) {
  process.stderr.write("pacwai: git-manifest-invalid: PACWAI_WORKSPACE_REPOS must be a JSON array\n");
  process.exit(1);
}
for (const [index, repo] of repos.entries()) {
  if (repo === null || typeof repo !== "object" || Array.isArray(repo)) {
    process.stderr.write("pacwai: git-manifest-invalid: repo " + index + " is not an object\n");
    process.exit(1);
  }
  const keys = Object.keys(repo);
  if (keys.length !== required.length) {
    process.stderr.write("pacwai: git-manifest-invalid: repo " + index + " must have exactly the sanitized metadata fields\n");
    process.exit(1);
  }
  for (const key of keys) {
    if (!required.includes(key)) {
      process.stderr.write("pacwai: git-manifest-invalid: repo " + index + " has an unexpected field\n");
      process.exit(1);
    }
    if (typeof repo[key] !== "string" || repo[key].length === 0 || /[\x00-\x1F\x7F|]/.test(repo[key])) {
      process.stderr.write("pacwai: git-manifest-invalid: repo " + index + " field " + key + " is invalid\n");
      process.exit(1);
    }
  }
  process.stdout.write(required.map((key) => repo[key]).join("|") + "\n");
}
' > "$pacwai_manifest_records"; then
    rm -f -- "$pacwai_manifest_records"
    pacwai_manifest_records=
    pacwai_fail git-manifest-invalid "could not parse PACWAI_WORKSPACE_REPOS"
  fi

  pacwai_repo_count=0
  pacwai_seen_paths="
"
  pacwai_allowed_hosts=${PACWAI_GIT_ALLOWED_HOSTS:-}
  while IFS='|' read -r pacwai_id pacwai_provider pacwai_base_url pacwai_owner pacwai_name pacwai_repo_path; do
    pacwai_repo_count=$((pacwai_repo_count + 1))
    pacwai_validate_repo "$pacwai_id" "$pacwai_provider" "$pacwai_base_url" "$pacwai_owner" "$pacwai_name" "$pacwai_repo_path"
    case "$pacwai_seen_paths" in
      *"
$pacwai_repo_path
"*) pacwai_fail git-manifest-invalid "manifest contains duplicate repo paths" ;;
    esac
    pacwai_seen_paths="$pacwai_seen_paths$pacwai_repo_path
"
  done < "$pacwai_manifest_records"

  if [ "$pacwai_repo_count" -gt 0 ] && [ -z "$pacwai_allowed_hosts" ]; then
    pacwai_fail git-allowlist-refused "PACWAI_GIT_ALLOWED_HOSTS is empty"
  fi
  pacwai_allowed_list=
  pacwai_allowed_remaining=$pacwai_allowed_hosts
  while [ -n "$pacwai_allowed_remaining" ]; do
    case "$pacwai_allowed_remaining" in
      *,*)
        pacwai_allowed_host=${pacwai_allowed_remaining%%,*}
        pacwai_allowed_remaining=${pacwai_allowed_remaining#*,}
        ;;
      *)
        pacwai_allowed_host=$pacwai_allowed_remaining
        pacwai_allowed_remaining=
        ;;
    esac
    pacwai_allowed_host=$(printf '%s' "$pacwai_allowed_host" | tr -d '[:space:]')
    [ -n "$pacwai_allowed_host" ] || pacwai_fail git-allowlist-refused "allowlist contains an empty host"
    pacwai_validate_hostport "$pacwai_allowed_host" || pacwai_fail git-allowlist-refused "allowlist contains an invalid host"
    pacwai_allowed_list="$pacwai_allowed_list,$pacwai_allowed_host"
  done
  pacwai_allowed_list="$pacwai_allowed_list,"

  pacwai_git_ref=${PACWAI_GIT_REF:-}
  if [ -n "$pacwai_git_ref" ] && ! pacwai_validate_ref "$pacwai_git_ref"; then
    pacwai_fail git-ref-refused "PACWAI_GIT_REF is invalid"
  fi

  unset GIT_ASKPASS
  if [ -n "${PACWAI_GIT_TOKEN:-}" ]; then
    # Bind the helper to the validated allowlist: export the entrypoint's
    # normalized comma-wrapped list (,host,host,) so the helper can exact-match
    # the prompt host without re-parsing the admin setting. The allowlist is
    # non-secret; the PAT stays in the clone process environment only.
    export PACWAI_GIT_ASKPASS_ALLOWED_HOSTS=$pacwai_allowed_list
    pacwai_askpass=$(mktemp /workspace/.tmp/pacwai-askpass.XXXXXX)
    cat > "$pacwai_askpass" <<'PACWAI_ASKPASS'
#!/bin/sh
# Secretless helper: Git invokes it with the prompt; the PAT is read only from
# this clone process environment and is never embedded in the helper, URL, or
# config. The helper discloses the PAT only when the prompt URL names an exact
# host from PACWAI_GIT_ASKPASS_ALLOWED_HOSTS (the entrypoint's normalized
# comma-wrapped allowlist, ,host,host,). Any other host — a cross-host redirect
# or a prefix lookalike of an allowlisted host — receives no secret and exits
# non-zero, so authentication fails closed.
pacwai_ap_host=
case "$1" in
  *://*)
    pacwai_ap_host=${1#*://}
    pacwai_ap_host=${pacwai_ap_host%%/*}
    pacwai_ap_host=${pacwai_ap_host%%\?*}
    pacwai_ap_host=${pacwai_ap_host%%\#*}
    case "$pacwai_ap_host" in
      *\'*) pacwai_ap_host=${pacwai_ap_host%%\'*} ;;
    esac
    ;;
esac
case "$pacwai_ap_host" in
  ''|*[!A-Za-z0-9.:-]*) exit 1 ;;
esac
case "${PACWAI_GIT_ASKPASS_ALLOWED_HOSTS:-}" in
  *",$pacwai_ap_host,"*) ;;
  *) exit 1 ;;
esac
case "$1" in
  *Username*|*username*) printf '%s\n' 'pacwai' ;;
  *) printf '%s\n' "${PACWAI_GIT_TOKEN:-}" ;;
esac
PACWAI_ASKPASS
    chmod 700 "$pacwai_askpass"
    export GIT_ASKPASS=$pacwai_askpass
  fi
  export GIT_TERMINAL_PROMPT=0

  while IFS='|' read -r pacwai_id pacwai_provider pacwai_base_url pacwai_owner pacwai_name pacwai_repo_path; do
    case "$pacwai_base_url" in
      */) pacwai_base_for_url=${pacwai_base_url%/} ;;
      *) pacwai_base_for_url=$pacwai_base_url ;;
    esac
    pacwai_base_hostport=${pacwai_base_url#https://}
    pacwai_base_hostport=${pacwai_base_hostport%%/*}
    case "$pacwai_allowed_list" in
      *",$pacwai_base_hostport,"*) ;;
      *) pacwai_fail git-allowlist-refused "repo host is not allowlisted" ;;
    esac
    pacwai_clone_url="$pacwai_base_for_url/$pacwai_owner/$pacwai_name.git"
    pacwai_target=/workspace/$pacwai_repo_path

    if [ -e "$pacwai_target" ] && [ ! -d "$pacwai_target" ]; then
      pacwai_fail git-target-conflict "target exists and is not a directory"
    fi
    if [ -d "$pacwai_target" ] && [ -n "$(ls -A "$pacwai_target")" ]; then
      if ! git -C "$pacwai_target" rev-parse --git-dir >/dev/null 2>&1; then
        pacwai_fail git-target-conflict "target is not an empty directory or a Git repository"
      fi
      pacwai_origin=$(git -C "$pacwai_target" remote get-url origin 2>/dev/null) ||
        pacwai_fail git-target-conflict "repository has no readable origin"
      if [ "$pacwai_origin" != "$pacwai_clone_url" ]; then
        pacwai_fail git-target-conflict "repository origin does not match the manifest"
      fi
      if [ -n "$pacwai_git_ref" ]; then
        # Resolve the requested ref and compare it with HEAD BEFORE inspecting
        # the worktree: HEAD equality means there is no checkout to perform, so
        # a dirty worktree is preserved rather than refused. Only a ref that
        # actually needs a checkout requires a clean worktree — never with
        # force, reset, or clean.
        pacwai_head=$(git -C "$pacwai_target" rev-parse --verify HEAD 2>/dev/null) || pacwai_head=
        pacwai_refsha=$(git -C "$pacwai_target" rev-parse --verify "$pacwai_git_ref^{commit}" 2>/dev/null) || pacwai_refsha=
        if [ -z "$pacwai_head" ] || [ "$pacwai_head" != "$pacwai_refsha" ]; then
          if ! pacwai_worktree_status=$(git -C "$pacwai_target" status --porcelain 2>/dev/null); then
            pacwai_fail git-target-conflict "repository worktree status could not be read"
          fi
          if [ -n "$pacwai_worktree_status" ]; then
            pacwai_fail git-dirty-ref "ref checkout refused because the worktree is dirty"
          fi
          if ! git -C "$pacwai_target" checkout --quiet "$pacwai_git_ref"; then
            pacwai_fail git-ref-refused "could not check out the requested ref"
          fi
        fi
      fi
      pacwai_add_safe_root "$pacwai_target"
      unset pacwai_base_for_url pacwai_base_hostport pacwai_clone_url pacwai_target pacwai_origin pacwai_head pacwai_refsha pacwai_worktree_status
      continue
    fi

    # Missing or empty target: clone into a same-filesystem temp directory, then
    # rename atomically. A failure removes only this clone's known temp path.
    pacwai_target_parent=${pacwai_target%/*}
    mkdir -p "$pacwai_target_parent"
    pacwai_clone_tmp=$(mktemp -d /workspace/.tmp/pacwai-clone.XXXXXX)
    if ! git clone --quiet "$pacwai_clone_url" "$pacwai_clone_tmp"; then
      pacwai_cleanup_clone_tmp
      pacwai_fail git-clone-failed "clone failed"
    fi
    if [ -d "$pacwai_target" ]; then
      if ! rmdir "$pacwai_target"; then
        pacwai_cleanup_clone_tmp
        pacwai_fail git-target-conflict "empty target became non-empty before rename"
      fi
    fi
    if ! mv -f "$pacwai_clone_tmp" "$pacwai_target"; then
      pacwai_cleanup_clone_tmp
      pacwai_fail git-clone-failed "could not move clone into place"
    fi
    pacwai_clone_tmp=
    # A fresh clone sits on the remote's default branch. When the session
    # requests a ref, resolve it inside the renamed repository and check it
    # out only when HEAD differs — never with force or reset; an unresolvable
    # ref or a failed checkout is a typed failure.
    if [ -n "$pacwai_git_ref" ]; then
      pacwai_head=$(git -C "$pacwai_target" rev-parse --verify HEAD 2>/dev/null) || pacwai_head=
      pacwai_refsha=$(git -C "$pacwai_target" rev-parse --verify "$pacwai_git_ref^{commit}" 2>/dev/null) || pacwai_refsha=
      if [ -z "$pacwai_refsha" ]; then
        pacwai_fail git-ref-refused "requested ref does not exist in the cloned repository"
      fi
      if [ "$pacwai_head" != "$pacwai_refsha" ]; then
        if ! git -C "$pacwai_target" checkout --quiet "$pacwai_git_ref"; then
          pacwai_fail git-ref-refused "could not check out the requested ref"
        fi
      fi
    fi
    pacwai_add_safe_root "$pacwai_target"
    unset pacwai_base_for_url pacwai_base_hostport pacwai_clone_url pacwai_target_parent pacwai_target pacwai_origin pacwai_head pacwai_refsha pacwai_worktree_status
  done < "$pacwai_manifest_records"

  rm -f -- "$pacwai_manifest_records"
  pacwai_manifest_records=
  if [ -n "${pacwai_askpass:-}" ]; then
    rm -f -- "$pacwai_askpass"
    unset GIT_ASKPASS PACWAI_GIT_ASKPASS_ALLOWED_HOSTS
    pacwai_askpass=
  fi
  unset pacwai_repo_count pacwai_seen_paths pacwai_allowed_hosts pacwai_allowed_remaining pacwai_allowed_host pacwai_allowed_list pacwai_git_ref
  unset pacwai_id pacwai_provider pacwai_base_url pacwai_owner pacwai_name pacwai_repo_path pacwai_base_for_url pacwai_base_hostport pacwai_clone_url pacwai_target_parent pacwai_target pacwai_origin pacwai_head pacwai_refsha pacwai_worktree_status
fi

# S11b needs a real diff/discard baseline even though remote clone/push is
# deliberately bounded by the manifest contract above. Repo-linked sessions
# own their Git state instead: each clone is an independent managed repository,
# and an outer /workspace repository would let a nested non-repository path be
# treated as part of a Git worktree rather than an explicit unmanaged file. So
# with a manifest, no outer repository and no .git/info/exclude baseline are
# created; manifest validation and per-clone safe.directory registration do not
# depend on one. Repo-less sessions keep the historical outer baseline.
if [ -z "${PACWAI_WORKSPACE_REPOS:-}" ]; then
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
    /.config/git/ \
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
fi

exec /home/.openvscode-server/bin/openvscode-server \
  --host 0.0.0.0 \
  --port "${PACWAI_SESSION_PORT:-3000}" \
  --server-base-path "/api/v1/vscode/${PACWAI_SESSION_ID}" \
  --without-connection-token \
  --user-data-dir /workspace/.openvscode-server \
  --server-data-dir /workspace/.openvscode-server-data \
  --extensions-dir /workspace/.vscode-server/extensions \
  "$@"
