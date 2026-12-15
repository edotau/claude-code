#!/usr/bin/env bash
# Installs the harness on a machine with no checkout; safe to re-run (fast-forwards and reinstalls).
set -euo pipefail

repo="${CLAUDE_CODE_REPO:-https://github.com/edotau/claude-code}"
ref="${CLAUDE_CODE_REF:-main}"
dir="${CLAUDE_CONFIG_DIR:-${HOME}/.claude}"

say() { printf 'bootstrap: %s\n' "$*"; }
die() {
	printf 'bootstrap: %s\n' "$*" >&2
	exit 1
}

for tool in git make curl; do
	command -v "${tool}" >/dev/null 2>&1 || die "${tool} not found; install it and re-run"
done

# Checks out in place, moving aside any tracked file that already exists; never overwrites.
checkout_in_place() {
	mkdir -p "${dir}"
	git -C "${dir}" init -q -b "${ref}"
	git -C "${dir}" remote add origin "${repo}"
	git -C "${dir}" fetch -q --depth 1 origin "+refs/heads/${ref}:refs/remotes/origin/${ref}"
	local aside moved=0 path
	aside="${dir}/state/backups/bootstrap/$(date -u +%Y%m%dT%H%M%SZ)"
	while IFS= read -r -d '' path; do
		[ -e "${dir}/${path}" ] || [ -L "${dir}/${path}" ] || continue
		mkdir -p "${aside}/$(dirname "${path}")"
		mv "${dir}/${path}" "${aside}/${path}"
		moved=$((moved + 1))
	done < <(git -C "${dir}" ls-tree -r -z --name-only "origin/${ref}")
	[ "${moved}" -eq 0 ] || say "moved ${moved} existing file(s) aside to ${aside}"
	git -C "${dir}" checkout -q -B "${ref}" "origin/${ref}"
}

if [ -d "${dir}/.git" ]; then
	if [ -n "$(git -C "${dir}" status --porcelain --untracked-files=no)" ]; then
		say "checkout has uncommitted changes; not pulled"
	else
		git -C "${dir}" pull -q --ff-only origin "${ref}" || say "pull failed; installing the checkout as it is"
	fi
else
	say "checking out ${repo} (${ref}) into ${dir}"
	checkout_in_place
fi

export PATH="${dir}/bin:${HOME}/.local/bin:${HOME}/.local/go/bin:${HOME}/go/bin:${PATH}"
export GOTOOLCHAIN="${GOTOOLCHAIN:-auto}"
cd "${dir}"
make toolchain
make setup-env
make install REPLACE=1 DEV_TOOLS=0
bin/claude-code doctor hooks || true
bin/claude-code doctor mods || true
say "done: $(bin/claude-code --version 2>/dev/null | head -n 1) in ${dir}"
