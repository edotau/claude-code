#!/usr/bin/env bash
# Installs the harness on a machine with no checkout; --apps adds the agent CLIs, --from copies another machine's setup.
set -euo pipefail

repo="${CLAUDE_CODE_REPO:-https://github.com/edotau/claude-code}"
ref="${CLAUDE_CODE_REF:-main}"
dir="${CLAUDE_CONFIG_DIR:-${HOME}/.claude}"
bootstrap_host="${CLAUDE_CODE_BOOTSTRAP_HOST:-}"
from="${CLAUDE_CODE_BOOTSTRAP_FROM:-}"
secrets="${CLAUDE_CODE_BOOTSTRAP_SECRETS:-DATABRICKS_[A-Z]+_M2M|ANTHROPIC_API_KEY|TAVILY_API_KEY}"
apps=0
todo=()

say() { printf 'bootstrap: %s\n' "$*"; }
die() {
	printf 'bootstrap: %s\n' "$*" >&2
	exit 1
}

while [ "$#" -gt 0 ]; do
	case "$1" in
		--host)
			[ "$#" -ge 2 ] || die "--host needs a host adapter name"
			[ -n "$2" ] || die "--host needs a host adapter name"
			bootstrap_host="$2"
			shift 2
			;;
		--host=*)
			bootstrap_host="${1#--host=}"
			[ -n "${bootstrap_host}" ] || die "--host needs a host adapter name"
			shift
			;;
		--from)
			[ "$#" -ge 2 ] && [ -n "$2" ] || die "--from needs the ssh name of a machine that is already set up"
			from="$2"
			shift 2
			;;
		--from=*)
			from="${1#--from=}"
			[ -n "${from}" ] || die "--from needs the ssh name of a machine that is already set up"
			shift
			;;
		--apps)
			apps=1
			shift
			;;
		-h|--help)
			say "usage: bootstrap.sh [--apps] [--from <machine>] [--host t3|mcp]"
			say "installs the core harness; safe to re-run"
			say "  --apps   also install the agent CLIs and T3 Code that are missing"
			say "  --from   copy provider sign-ins and routing over ssh from a machine that is already set up"
			say "  --host   print the selected host's connection plan"
			say "environment: CLAUDE_CODE_REPO, CLAUDE_CODE_REF, CLAUDE_CONFIG_DIR, CLAUDE_CODE_BOOTSTRAP_HOST,"
			say "  CLAUDE_CODE_BOOTSTRAP_FROM, CLAUDE_CODE_BOOTSTRAP_SECRETS (pattern of vault names --from copies)"
			exit 0
			;;
		*) die "unknown option: $1" ;;
	esac
done
case "${bootstrap_host}" in
	""|t3|mcp) ;;
	*) die "unknown host adapter: ${bootstrap_host} (want t3 or mcp)" ;;
esac
case "${from}" in -*) die "--from: ${from} would be read as an ssh flag" ;; esac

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

have() { command -v "$1" >/dev/null 2>&1; }

# Records a step the person has to finish; the list is printed last.
later() { todo[${#todo[@]}]="$*"; }

peer() { ssh -o BatchMode=yes -o ConnectTimeout=15 -o StrictHostKeyChecking=accept-new "${from}" "$@" </dev/null; }

peer_cc() { peer "bash -lc '\"\${CLAUDE_CONFIG_DIR:-\$HOME/.claude}/bin/claude-code\" $*'"; }

# Runs an installer for a command that is missing; a failed one is left for the person and stops nothing.
install_app() {
	local cmd="$1"
	shift
	have "${cmd}" && return 0
	say "installing ${cmd}"
	"$@" </dev/null || later "install ${cmd}: $*"
}

run_url() { curl -fsSL "$1" | bash; }

install_apps() {
	if [ "$(uname -s)" = Darwin ]; then
		have brew || die "--apps needs Homebrew; install it from https://brew.sh and re-run"
		install_app node brew install node
		install_app claude brew install --cask claude-code
		install_app codex brew install --cask codex
		install_app copilot brew install --cask copilot-cli
		install_app agy brew install --cask antigravity-cli
		install_app opencode brew install opencode
		[ -n "$(t3_app)" ] || brew install --cask t3-code </dev/null || later "install T3 Code: brew install --cask t3-code"
		return 0
	fi
	install_app claude run_url https://claude.ai/install.sh
	install_app opencode run_url https://opencode.ai/install
	if have npm; then
		install_app codex npm install -g --prefix "${HOME}/.local" @openai/codex
		install_app copilot npm install -g --prefix "${HOME}/.local" @github/copilot
	else
		later "install Node and npm, then re-run with --apps for codex and copilot"
	fi
	have agy || later "install the Antigravity CLI: https://antigravity.google/product/antigravity-cli"
}

t3_app() {
	local app
	for app in /Applications/T3*.app "${HOME}"/Applications/T3*.app; do
		[ -d "${app}" ] && printf '%s\n' "${app}" && return 0
	done
	return 0
}

# Creates the vault when it is missing and seals a throwaway entry, which fails where no key can be kept.
vault_writable() {
	bin/claude-code vault init >/dev/null 2>&1 || true
	printf 'probe' | bin/claude-code vault set BOOTSTRAP_PROBE >/dev/null 2>&1 || return 1
	bin/claude-code vault rm BOOTSTRAP_PROBE >/dev/null 2>&1
}

# Copies the vault entries that match the pattern and are not here yet; a value stays in memory and on the ssh stream.
copy_secrets() {
	local here name value
	here="$(bin/claude-code vault ls secrets 2>/dev/null || true)"
	for name in $(peer_cc vault ls secrets | grep -Eo '[A-Z][A-Z0-9_]+' | grep -Ex "${secrets}" | sort -u); do
		printf '%s\n' "${here}" | grep -qw "${name}" && continue
		value="$(peer_cc vault get "${name}" --export 2>/dev/null || true)"
		value="${value#"${name}="}"
		if [ -n "${value}" ] && printf '%s' "${value}" | bin/claude-code vault set "${name}" >/dev/null; then
			say "secret: ${name}"
		else
			later "copy the secret ${name}: claude-code vault set ${name}"
		fi
	done
}

# Copies the Databricks and GitHub provider rows when this machine has none of its own.
copy_providers() {
	if bin/claude-code vault overlay --get providers 2>/dev/null | jq -e '.providers | length > 0' >/dev/null 2>&1; then
		say "providers: this machine has its own; kept"
	else
		peer_cc vault overlay --get providers |
			jq -e '{providers: (.providers | {databricks, github} | with_entries(select(.value != null)))}' |
			bin/claude-code vault overlay --set providers
	fi
	if ! bin/claude-code vault overlay --get routing 2>/dev/null | jq -e .pool >/dev/null 2>&1; then
		bin/claude-code configure routing pool=databricks fallback=pool >/dev/null && say "routing: databricks, fallback pool"
	fi
}

# Signs gh in to each account a GitHub profile names, with the peer's sign-in, and leaves the active account as it was.
copy_github() {
	local account active token login
	have gh || { later "install gh, then re-run with --from ${from}"; return 0; }
	active="$(gh api user -q .login 2>/dev/null || true)"
	for account in $(bin/claude-code vault overlay --get providers 2>/dev/null |
		jq -r '.providers.github.profiles // {} | .[].account // empty'); do
		gh auth token --user "${account}" >/dev/null 2>&1 && continue
		token="$(peer "bash -lc 'gh auth token --user ${account} 2>/dev/null'" || true)"
		[ -n "${token}" ] || token="$(peer_cc remote desktop -- gh auth token --user "${account}" 2>/dev/null | tr -d '\r\n' || true)"
		login="$(GH_TOKEN="${token}" gh api user -q .login 2>/dev/null || true)"
		if [ -z "${token}" ] || [ "${login}" != "${account}" ]; then
			later "sign in to GitHub as ${account}: gh auth login"
			continue
		fi
		printf '%s\n' "${token}" | gh auth login -h github.com -p https --with-token && say "github: ${account}"
	done
	if [ -n "${active}" ]; then gh auth switch -h github.com -u "${active}" >/dev/null 2>&1 || true; fi
}

copy_from_peer() {
	peer true || die "cannot reach ${from} over ssh with a key; run ssh-copy-id ${from} and re-run"
	peer_cc version >/dev/null || die "${from} has no working claude-code"
	if vault_writable; then
		copy_secrets
	else
		later "no keychain here holds the vault key: remove ${dir}/state/vault-v1.db, set CLAUDE_CODE_VAULT_KEY" \
			"to the output of: openssl rand -base64 32 (keep it in a secret manager), then re-run"
	fi
	copy_providers
	copy_github
}

# T3 owns its fonts file while it runs and takes everything else only while it runs, so this sets up both ways.
setup_t3() {
	local app data i
	app="$(t3_app)"
	data="${T3CODE_HOME:-${HOME}/.t3}/userdata/server-runtime.json"
	[ -n "${app}" ] || have t3 || return 0
	bin/claude-code configure t3 --apply || true
	if [ -n "${app}" ] && [ ! -e "${data}" ]; then
		open -a "${app}" || true
		i=0
		until { [ -e "${data}" ] && have t3; } || [ "${i}" -ge 60 ]; do
			sleep 1
			i=$((i + 1))
		done
		bin/claude-code configure t3 --apply || later "open T3 Code, then: claude-code configure t3 --apply"
	fi
}

list_sign_ins() {
	local agent
	for agent in $(bin/claude-code configure login --format json 2>/dev/null |
		jq -r '.. | objects | select(.agent? and .binary? and .status != "signed_in") | .agent' 2>/dev/null | sort -u); do
		later "sign in to ${agent}: claude-code configure login ${agent}"
	done
	if [ -n "${from}" ] && bin/claude-code databricks check --no-discover --no-import 2>/dev/null |
		awk 'NR > 2 && $4 != "ok" { bad = 1 } END { exit !bad }'; then
		later "sign in to Databricks as yourself: claude-code databricks login --user"
	fi
}

get_checkout() {
	if [ -e "${dir}/.git" ] || [ -L "${dir}/.git" ]; then
		git -C "${dir}" rev-parse --git-dir >/dev/null || die "existing .git entry is not a usable checkout"
		if [ -n "$(git -C "${dir}" status --porcelain --untracked-files=no)" ]; then
			say "checkout has uncommitted changes; not pulled"
		elif [ "$(git -C "${dir}" branch --show-current)" != "${ref}" ]; then
			say "checkout is not on ${ref}; installing its committed HEAD without changing branches"
		else
			git -C "${dir}" pull -q --ff-only origin "${ref}" || say "pull failed; installing the checkout as it is"
		fi
	else
		say "checking out ${repo} (${ref}) into ${dir}"
		checkout_in_place
	fi
}

# Read whole before it runs, so a command that reads stdin cannot eat the rest of a piped script.
main() {
	local item
	get_checkout
	export PATH="${dir}/bin:${HOME}/.local/bin:${HOME}/.local/go/bin:${HOME}/go/bin:${HOME}/.opencode/bin:${PATH}"
	export GOTOOLCHAIN="${GOTOOLCHAIN:-auto}"
	cd "${dir}"
	make toolchain
	make setup-env
	if [ "${apps}" = 1 ]; then
		make deps
		install_apps
	fi
	if [ "${apps}" = 1 ] || [ -n "${from}" ]; then make codesign-cert; fi
	make install REPLACE=1 DEV_TOOLS=0
	if [ -n "${from}" ]; then
		copy_from_peer
		bin/claude-code agents sync
		bin/claude-code gateway proxy --start || true
	fi
	if [ "${apps}" = 1 ] || [ -n "${from}" ]; then
		setup_t3
		list_sign_ins
	fi
	bin/claude-code doctor hooks || true
	bin/claude-code doctor mods || true
	bin/claude-code doctor agent-setup ctxstore || true
	if [ -n "${bootstrap_host}" ]; then
		bin/claude-code bootstrap --host "${bootstrap_host}" --root "${dir}" --config-dir "${dir}" --bin-dir "${dir}/bin"
	fi
	if [ "${#todo[@]}" -gt 0 ]; then
		say "left for you:"
		for item in "${todo[@]}"; do say "  - ${item}"; done
	fi
	say "done: $(bin/claude-code --version 2>/dev/null | head -n 1) in ${dir}"
}

main
