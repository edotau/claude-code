#!/usr/bin/env bash
# Build and run the claude-code image with podman (or docker).
#
#   container/image.sh build            build TARGET from a clean copy of this checkout
#   container/image.sh run [cmd ...]    run cmd in a fresh container (default: claude-code doctor)
#   container/image.sh shell            interactive bash in a fresh container
#
# Environment:
#   TARGET     base | nested-podman                       (default base)
#   IMAGE      image tag                                   (default claude-code:<TARGET>)
#   ENGINE     podman | docker                             (default podman when found, else docker)
#   GO_JOBS    parallel Go compiles at build time          (default 2)
#   WORKSPACE  host directory mounted at /work for run and shell; unset mounts nothing
set -euo pipefail

usage() {
  echo "usage: $0 build | run [cmd ...] | shell   (TARGET=base|nested-podman)" >&2
  exit 2
}

die() {
  echo "$0: $*" >&2
  exit 1
}

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
command -v git >/dev/null 2>&1 || die "git not found (the build context is taken from git ls-files)"
root="$(git -C "${here}" rev-parse --show-toplevel 2>/dev/null)" || die "${here} is not inside a git checkout"

target="${TARGET:-base}"
case "${target}" in
  base | nested-podman) ;;
  *) die "TARGET must be base or nested-podman, not '${target}'" ;;
esac
tag="${IMAGE:-claude-code:${target}}"

engine="${ENGINE:-}"
if [ -z "${engine}" ]; then
  if command -v podman >/dev/null 2>&1; then
    engine=podman
  elif command -v docker >/dev/null 2>&1; then
    engine=docker
  else
    die "neither podman nor docker found (set ENGINE)"
  fi
fi
command -v "${engine}" >/dev/null 2>&1 || die "${engine} not found"

go_version() {
  local v
  v="$(awk '$1 == "go" { print $2; exit }' "${root}/go.mod")"
  [ -n "${v}" ] || die "no go directive in ${root}/go.mod"
  printf '%s\n' "${v}"
}

# Copy tracked and untracked-but-not-ignored files that exist: never ignored state, secrets or build output.
make_context() {
  local ctx="$1"
  git -C "${root}" ls-files -z --cached --others --exclude-standard |
    (cd "${root}" && while IFS= read -r -d '' f; do [ -e "${f}" ] && printf '%s\0' "${f}"; done) |
    tar -C "${root}" --null -T - -cf - |
    tar -C "${ctx}" -xf -
}

build() {
  local ctx
  ctx="$(mktemp -d)"
  # shellcheck disable=SC2064 # expand ctx now: the trap runs after the local is gone
  trap "rm -rf '${ctx}'" EXIT
  make_context "${ctx}"
  "${engine}" build \
    --build-arg "GO_VERSION=$(go_version)" \
    --build-arg "GO_JOBS=${GO_JOBS:-2}" \
    --target "${target}" \
    -f "${ctx}/container/Dockerfile" \
    -t "${tag}" \
    "${ctx}"
}

# Arguments shared by run and shell: removal on exit, a tty when attached, the workspace mount, and what the
# nested-podman target needs (/dev/fuse, no SELinux label, unconfined seccomp and /proc) without --privileged.
# Fills the global RUN_ARGS (no namerefs: macOS ships bash 3.2).
RUN_ARGS=()
run_args() {
  RUN_ARGS=(--rm)
  if [ -t 0 ] && [ -t 1 ]; then
    RUN_ARGS+=(-it)
  else
    RUN_ARGS+=(-i)
  fi
  if [ -n "${WORKSPACE:-}" ]; then
    [ -d "${WORKSPACE}" ] || die "WORKSPACE ${WORKSPACE} is not a directory"
    RUN_ARGS+=(-v "$(cd "${WORKSPACE}" && pwd):/work" -w /work)
  fi
  if [ "${target}" = nested-podman ]; then
    RUN_ARGS+=(--device /dev/fuse --security-opt label=disable --security-opt seccomp=unconfined)
    if [ "${engine}" = podman ]; then
      RUN_ARGS+=(--security-opt "unmask=/proc/*")
    else
      RUN_ARGS+=(--security-opt apparmor=unconfined --security-opt systempaths=unconfined)
    fi
  else
    RUN_ARGS+=(--init)
  fi
}

run() {
  [ $# -gt 0 ] || set -- claude-code doctor
  run_args
  "${engine}" run "${RUN_ARGS[@]}" "${tag}" "$@"
}

shell() {
  [ -t 0 ] || die "shell needs a terminal"
  run_args
  "${engine}" run "${RUN_ARGS[@]}" "${tag}" bash -l
}

case "${1:-}" in
  build) build ;;
  run)
    shift
    run "$@"
    ;;
  shell) shell ;;
  *) usage ;;
esac
