#!/usr/bin/env bash
# Entrypoint for the claude-code image (both targets). It prepares the harness config dir, configures rootless
# podman when the image is the nested-podman target, then execs the command (claude-code -h when none is given).
set -euo pipefail

config_dir="${CLAUDE_CONFIG_DIR:-${HOME}/.claude}"
mkdir -p "${config_dir}/bin"

configure_nested_podman() {
  local conf="${XDG_CONFIG_HOME:-${HOME}/.config}/containers"
  mkdir -p "${conf}"

  if [ ! -f "${conf}/registries.conf" ]; then
    cat >"${conf}/registries.conf" <<'EOF'
unqualified-search-registries = ["docker.io"]
short-name-mode = "permissive"
EOF
  fi

  # No systemd inside: cgroupfs and file events; the host namespaces of this container for nested runs.
  if [ ! -f "${conf}/containers.conf" ]; then
    cat >"${conf}/containers.conf" <<'EOF'
[containers]
netns = "host"
userns = "host"
ipcns = "host"
utsns = "host"
cgroupns = "host"
cgroups = "disabled"
log_driver = "k8s-file"
[engine]
cgroup_manager = "cgroupfs"
events_logger = "file"
runtime = "crun"
EOF
  fi

  if [ ! -f "${conf}/storage.conf" ]; then
    local graphroot="${NESTED_GRAPHROOT:-/tmp/graphroot}"
    if [ -c /dev/fuse ] && [ -x /usr/bin/fuse-overlayfs ]; then
      printf '[storage]\ndriver = "overlay"\ngraphroot = "%s"\n[storage.options.overlay]\nmount_program = "/usr/bin/fuse-overlayfs"\n' \
        "${graphroot}" >"${conf}/storage.conf"
    else
      printf '[storage]\ndriver = "vfs"\ngraphroot = "%s"\n' "${graphroot}" >"${conf}/storage.conf"
    fi
  fi

  # Sub-IDs must fit inside the uid range the outer runtime mapped in (often only 0-65535 when it is rootless).
  local start=$(($(id -u) + 1))
  local count=$((65536 - start))
  if ((count <= 0)); then
    start=100000
    count=65536
  fi
  local entry
  entry="$(id -un):${SUBID_START:-${start}}:${SUBID_COUNT:-${count}}"
  if [ -w /etc/subuid ] && [ -w /etc/subgid ]; then
    printf '%s\n' "${entry}" >/etc/subuid
    printf '%s\n' "${entry}" >/etc/subgid
  else
    echo "entrypoint: /etc/subuid or /etc/subgid is not writable; nested podman may fail" >&2
  fi
}

if [ "${CLAUDE_CODE_NESTED_PODMAN:-0}" = 1 ] && command -v podman >/dev/null 2>&1; then
  configure_nested_podman
fi

[ $# -gt 0 ] || set -- claude-code -h
exec "$@"
