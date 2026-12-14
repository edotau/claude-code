# =============================================================================
# ENVIRONMENT
# =============================================================================
SHELL           := /bin/bash
.SHELLFLAGS     := -euo pipefail -c
MAKEFLAGS       += --no-print-directory

C_EMPTY :=
C_SP    := $(C_EMPTY) $(C_EMPTY)
ifdef NO_COLOR
C_OK   := OK$(C_SP)
C_NOTE := note:$(C_SP)
else
C_OK   := \033[1;32mOK\033[0m$(C_SP)
C_NOTE := \033[33mnote:\033[0m$(C_SP)
endif

# A `go` on PATH wins; else ~/.local/go at go.mod's version. GOPATH/bin goes last so a stale tool there never shadows.
GO_LOCAL_ROOT   ?= $(HOME)/.local/go
GO              ?= $(shell command -v go 2>/dev/null || echo $(GO_LOCAL_ROOT)/bin/go)
GO_VERSION      := $(shell awk '/^go /{print $$2; exit}' go.mod)
export PATH     := $(HOME)/.local/bin:$(PATH):$(GO_LOCAL_ROOT)/bin:$(HOME)/go/bin

BINARY          := claude-code
BIN             := bin/$(BINARY)
LINT_BIN        := bin/.lint/$(BINARY)# working-tree build for gates; never the live binary
HOOK_BIN         = $(dir $(BIN)).hookd
HOOK_BIN_MAX     = 28311552# 27 MiB: SQLite in the hook; an import that pulls heavy code in fails the build
RTKWRAP_BIN      = $(dir $(BIN)).rtkwrap
SRC             ?= .# tree compile builds: the working tree, or for install its own HEAD_SRC.<pid>
HEAD_SRC         = $(CONFIG_DIR)/state/cache/install/src# prefix of one install run's clean checkout of committed HEAD
PKGS            := ./...

# Before cutover the build installs into its own checkout and reads its own state, never the live harness.
INSTALL_DIR     ?= $(CURDIR)/bin
CONFIG_DIR      ?= $(CURDIR)
RUN              = CLAUDE_CONFIG_DIR="$(CONFIG_DIR)" $(BIN)

# Pinned tool versions: `@latest` could change between runs. DEV_TOOLS=0 makes install skip the Go dev tools.
DEV_TOOLS       ?= 1
DEV_TOOLS_ON    := $(findstring $(DEV_TOOLS),1)
FORCE_ON        := $(filter 1,$(FORCE))
REPLACE_ON      := $(if $(filter 1 true yes,$(REPLACE)),--replace,)
GOVULN_VERSION  ?= v1.8.0
RTK_VERSION     ?= 1.1.0
TS_VERSION      ?= 7.0.2
TS_LOCAL_PREFIX ?= $(HOME)/.local
RG_VERSION      ?= 14.1.1
JQ_VERSION      ?= 1.7.1
GH_VERSION      ?= 2.63.2
RCLONE_VERSION  ?= 1.68.2
RESTIC_VERSION  ?= 0.17.3
TOOLS           ?= rg jq gh rclone restic

# Shell snippets shared by recipes.
SHA256       = sha256() { if command -v sha256sum >/dev/null; then sha256sum "$$1"; else shasum -a 256 "$$1"; fi | cut -d' ' -f1; };
CHECK_WHAT   = case "$(WHAT)" in go|md|settings|all) ;; *) echo "WHAT must be go|md|settings|all"; exit 1 ;; esac

# =============================================================================
# HELP
# =============================================================================
.DEFAULT_GOAL := help

# Groups are the banner titles in file order (HELP last); targets keep file order; rows wrap at 80 columns.
define HELP_TEXT
{ printf "\n\033[1mclaude-code\033[0m\n"; \
printf "\033[2mUsage:\033[0m make <target> [VAR=value]\n"; \
awk 'BEGIN{FS=":"} \
	function tc(s,  n,w,i,o){n=split(tolower(s),w," "); for(i=1;i<=n;i++) o=o (i>1?" ":"") toupper(substr(w[i],1,1)) substr(w[i],2); return o} \
	/^# =+$$/{if(r==NR-2 && p ~ /^# /){sec=tc(substr(p,3)); if(!(sec in o)) o[sec]=(sec=="Help"?999:++n)} r=NR; next} \
	{p=$$0} \
	/^[a-zA-Z0-9_.%\/-]+:[^=]/{t=$$1; if(t ~ /^[._]/) next; \
		if(!match($$0,/##[ \t]*/)) next; d=substr($$0,RSTART+RLENGTH); \
		if(t in seen) next; seen[t]=1; \
		printf "%d\t%06d\t%s\t%s\t%s\n", o[sec], NR, sec, t, d}' $(MAKEFILE_LIST) \
	| sort -t "$$(printf '\t')" -k1,1n -k2,2n \
	| awk -F"\t" '{if($$3!=cur){cur=$$3; printf "\n\033[1m%s\033[0m\n", $$3} \
		n=split($$5,w," "); line=""; lab=sprintf("  \033[36m%-16s\033[0m ",$$4); \
		for(i=1;i<=n;i++){ if(line!="" && 19+length(line)+1+length(w[i])>80){ \
			print lab line; lab=sprintf("%19s",""); line=w[i]} \
			else line=(line==""?w[i]:line" "w[i]) } \
		print lab line}'; \
printf "\n\033[2mTip:\033[0m make list prints every target, one per line.\n\n"; }
endef

.PHONY: help list help-check
help:  ## Show this help
	@$(HELP_TEXT)

list:  ## Every target, one per line (scripts, completion)
	@awk -F: '/^[a-zA-Z0-9_.%\/-]+:[^=]/ && $$1 !~ /^[._]/ {print $$1}' $(MAKEFILE_LIST) | sort -u

# No $(MAKE) in this recipe, so `make -n` never starts the pipeline.
help-check:  # (lint-help) help rows fit 80 columns and continuations align
	@set -o pipefail; out="$$($(HELP_TEXT) | sed 's/\x1b\[[0-9;]*m//g' | awk \
			'length>80 && substr($$0,20) ~ / / {print "over 80: " $$0} /^   / && !/^                   [^ ]/ {print "misaligned continuation: " $$0}')" || { echo "make help failed"; exit 1; }; \
		if [ -n "$$out" ]; then echo "help rows break the wrap rule:"; echo "$$out"; exit 1; fi

# =============================================================================
# BUILD & INSTALL
# =============================================================================
# macOS: a stable signing identity keeps the LaunchAgents' binary "the same" across rebuilds, so Background Items
# stops notifying on every install; without the cert (`make codesign-cert`) the linker's ad-hoc signature stays.
CODESIGN_ID     ?= claude-code-local
sign = { [ "$$(uname)" != Darwin ] || ! security find-identity -p codesigning 2>/dev/null | grep -q '"$(CODESIGN_ID)"' || \
	codesign -f -s "$(CODESIGN_ID)" -i "$(2)" "$(1)" 2>/dev/null || echo -e "$(C_NOTE)codesign $(1) failed; kept ad-hoc"; }

.PHONY: compile generate build install codesign-cert clean tools-sync rtk
# The version is the VCS stamp go embeds, so these flags and `claude-code install` yield the same bytes.
# Build all three temps concurrently; publish only after every build succeeds.
compile:  ## Build the bin/ binaries; no install
	@mkdir -p $(dir $(BIN))
	@tmp=".new.$$$$"; \
	trap 'rm -f "$(BIN)$$tmp" "$(HOOK_BIN)$$tmp" "$(RTKWRAP_BIN)$$tmp"' EXIT; \
	ldflags="-s -w"; pids=(); \
	$(GO) build -C "$(SRC)" -trimpath -ldflags="$$ldflags" -o "$(abspath $(BIN))$$tmp" ./cmd/claude-code & pids+=($$!); \
	$(GO) build -C "$(SRC)" -trimpath -ldflags="$$ldflags" -o "$(abspath $(HOOK_BIN))$$tmp" ./cmd/hookd & pids+=($$!); \
	$(GO) build -C "$(SRC)" -trimpath -ldflags="$$ldflags" -o "$(abspath $(RTKWRAP_BIN))$$tmp" ./cmd/rtkwrap & pids+=($$!); \
	rc=0; for pid in "$${pids[@]}"; do wait "$$pid" || rc=$$?; done; [ "$$rc" = 0 ] || exit "$$rc"; \
	size=$$(wc -c < "$(HOOK_BIN)$$tmp" | tr -d ' '); \
	[ "$$size" -le $(HOOK_BIN_MAX) ] || { \
	  echo "compile: $(HOOK_BIN) is $$size bytes, over HOOK_BIN_MAX=$(HOOK_BIN_MAX): an import pulled heavy code into it" >&2; exit 1; }; \
	$(call sign,$(BIN)$$tmp,$(BINARY)); \
	$(call sign,$(HOOK_BIN)$$tmp,hookd); \
	$(call sign,$(RTKWRAP_BIN)$$tmp,rtkwrap); \
	mv -f "$(HOOK_BIN)$$tmp" "$(HOOK_BIN)"; \
	mv -f "$(BIN)$$tmp" "$(BIN)"; \
	mv -f "$(RTKWRAP_BIN)$$tmp" "$(RTKWRAP_BIN)"

# Committed files that are rendered from the tree; run this after a change that moves packages or prompts.
generate: BIN := $(LINT_BIN)
generate: compile  ## Regenerate layers.md and prompt templates; rebuild the instruction index
	$(RUN) graph readme --write
	$(RUN) index build >/dev/null
	$(RUN) index templates --write
	@echo -e "$(C_OK)generated files refreshed; review git diff"

build: install  # (dev) install + format + audit; SKIP_AUDIT=1 skips the audit
	@$(MAKE) --no-print-directory format
	@$(if $(SKIP_AUDIT),echo -e "$(C_NOTE)audit skipped (SKIP_AUDIT)")
	@$(if $(SKIP_AUDIT),,$(MAKE) audit)

# install ships committed code only (owner, 2026-12-13): it builds a shared clone checked out at HEAD, so uncommitted
# edits in a checkout several sessions share neither reach the live binaries nor fail the build. Each run has its
# own clone (two installs never swap files under each other) and removes it; the clone keeps go's VCS stamp and adds
# no worktree. A tree without git is built as it is. `make compile` builds the working tree.
# Optional steps after `claude-code install` only warn: install itself has already succeeded.
install:  ## Build committed HEAD, install, seed settings if absent (INSTALL_DIR, CONFIG_DIR); FORCE=1 wipes and reinstalls all, settings too (backup kept)
	@src=.; if head="$$(git rev-parse --verify -q HEAD)"; then src="$(HEAD_SRC).$$$$"; \
		trap 'rm -rf "$(HEAD_SRC).$$$$"' EXIT; \
		git clone -q --shared --no-checkout . "$$src"; git -C "$$src" checkout -q --detach "$$head"; \
		[ -z "$$(git status --porcelain --untracked-files=no)" ] || \
			echo -e "$(C_NOTE)install builds committed HEAD $${head:0:12}; uncommitted changes are left out"; fi; \
	$(MAKE) --no-print-directory $(if $(FORCE_ON),clean) compile rtk SRC="$$src"
	@$(RUN) install --skip-build $(if $(FORCE_ON),--force) $(REPLACE_ON) --root "$(CURDIR)" --bin-dir "$(INSTALL_DIR)" --config-dir "$(CONFIG_DIR)"
	@$(if $(DEV_TOOLS_ON),install_dev_tool() { \
		local tool="$$1" pkg="$$2" version="$$3" installed; \
		if [ -z "$(FORCE_ON)" ] && installed="$$(command -v "$$tool")" && $(GO) version -m "$$installed" 2>/dev/null | \
			awk -v module="$${pkg%/cmd/*}" -v version="$$version" \
			'$$1 == "mod" && $$2 == module && $$3 == version { found=1 } END { exit !found }'; then return 0; fi; \
		$(GO) install "$$pkg@$$version"; \
	}; \
		install_dev_tool govulncheck golang.org/x/vuln/cmd/govulncheck $(GOVULN_VERSION) || \
		echo -e "$(C_NOTE)a dev tool failed to install (install itself succeeded)")
	@$(if $(DEV_TOOLS_ON),$(MAKE) --no-print-directory tools-sync)
	@$(RUN) gateway proxy --autostart || echo -e "$(C_NOTE)proxy LaunchAgent not installed (install itself succeeded)"
	@st="$$($(RUN) gateway proxy --status 2>&1)" || :; case "$$st" in *"not running"*) ;; *) \
		out="$$($(RUN) gateway proxy --restart --if-changed 2>&1)" || :; case "$$out" in \
		*unchanged*) ;; *restarted*) echo "$$out" ;; \
		*) echo "$$out"; echo -e "$(C_NOTE)proxy not replaced now (install itself succeeded)" ;; esac ;; esac

codesign-cert:  ## macOS: create the self-signed CODESIGN_ID cert in the login keychain (once per Mac)
	@if [ "$$(uname)" != Darwin ]; then echo -e "$(C_NOTE)codesign-cert is macOS-only; nothing to do"; exit 0; fi; \
	if security find-identity -p codesigning | grep -q '"$(CODESIGN_ID)"'; then echo -e "$(C_OK)$(CODESIGN_ID) exists"; exit 0; fi; \
	d="$$(mktemp -d)"; trap 'rm -rf "$$d"' EXIT; pw="$$(openssl rand -hex 16)"; \
	printf '[req]\ndistinguished_name=dn\nprompt=no\n[dn]\nCN=%s\n[ext]\nbasicConstraints=critical,CA:false\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=critical,codeSigning\n' \
		"$(CODESIGN_ID)" > "$$d/c.cnf"; \
	openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -config "$$d/c.cnf" -extensions ext \
		-keyout "$$d/k.pem" -out "$$d/c.pem" 2>/dev/null; \
	openssl pkcs12 -export -legacy -inkey "$$d/k.pem" -in "$$d/c.pem" -out "$$d/id.p12" -passout "pass:$$pw"; \
	security import "$$d/id.p12" -k "$$HOME/Library/Keychains/login.keychain-db" -P "$$pw" -T /usr/bin/codesign >/dev/null; \
	echo -e "$(C_OK)$(CODESIGN_ID) created; the next make install signs with it"

clean:  ## Remove bin/claude-code, bin/.hookd and bin/.rtkwrap
	@rm -f "$(BIN)" "$(HOOK_BIN)" "$(RTKWRAP_BIN)" "$(LINT_BIN)" "$(dir $(LINT_BIN)).hookd" "$(dir $(LINT_BIN)).rtkwrap"
	@echo -e "$(C_OK)cleaned: $(BIN) $(HOOK_BIN) $(RTKWRAP_BIN) $(LINT_BIN)"

# A stale PATH copy (e.g. ~/.local/bin) fails typecheck after a toolchain bump; never copy over a shim (mise).
tools-sync:  ## Refresh stale PATH copies of the pinned tools from GOBIN
	@gobin="$$($(GO) env GOBIN)"; [ -n "$$gobin" ] || gobin="$$($(GO) env GOPATH)/bin"; \
	login="$$PATH"; while [ "$${login%:$(HOME)/go/bin}" != "$$login" ]; do login="$${login%:$(HOME)/go/bin}"; done; \
	for t in govulncheck; do \
		found="$$(PATH="$$login" command -v "$$t" 2>/dev/null)" || { \
			[ -x "$$gobin/$$t" ] && [ -d "$(HOME)/.local/bin" ] && cp -f "$$gobin/$$t" "$(HOME)/.local/bin/$$t" && \
			echo -e "$(C_OK)tools-sync: $$t was off the login PATH; copied to ~/.local/bin"; continue; }; \
		{ [ -x "$$gobin/$$t" ] && [ "$$found" != "$$gobin/$$t" ]; } || continue; \
		[ "$$(basename "$$(realpath "$$found")")" = "$$t" ] || continue; \
		cmp -s "$$found" "$$gobin/$$t" && continue; \
		cp -f "$$gobin/$$t" "$$found" && echo -e "$(C_OK)tools-sync: refreshed stale $$found from $$gobin/$$t"; \
	done

rtk:  # (install) pinned rtk release in bin/, checked against its checksums.txt; warns, never fails
	@if [ -z "$(FORCE_ON)" ] && bin/rtk --version 2>/dev/null | grep -qF ' $(RTK_VERSION)'; then exit 0; fi; \
	case "$$(uname -s)-$$(uname -m)" in \
		Linux-x86_64) a=x86_64-unknown-linux-musl;; Linux-aarch64|Linux-arm64) a=aarch64-unknown-linux-gnu;; \
		Darwin-x86_64) a=x86_64-apple-darwin;; Darwin-arm64) a=aarch64-apple-darwin;; \
		*) echo -e "$(C_NOTE)rtk skipped: unsupported platform $$(uname -s)-$$(uname -m)"; exit 0;; esac; \
	$(SHA256) u=https://github.com/rtk-ai/rtk/releases/download/v$(RTK_VERSION); t=$$(mktemp -d); \
	if curl -fsSL -o $$t/rtk.tgz $$u/rtk-$$a.tar.gz && curl -fsSL -o $$t/checksums.txt $$u/checksums.txt \
		&& [ "$$(sha256 $$t/rtk.tgz)" = "$$(grep -F "rtk-$$a.tar.gz" $$t/checksums.txt | cut -d' ' -f1)" ] \
		&& tar -xzf $$t/rtk.tgz -C $$t rtk && mkdir -p bin && install -m 0755 $$t/rtk bin/rtk; then \
		echo -e "$(C_OK)rtk $(RTK_VERSION) installed (checksum verified)"; \
	else echo -e "$(C_NOTE)rtk $(RTK_VERSION) skipped: download or checksum failed"; fi; rm -rf $$t

# =============================================================================
# SETUP
# =============================================================================
.PHONY: bootstrap deps toolchain setup-env setup-vscode setup-codex setup-databricks desktop-dedupe desktop-wrapper
bootstrap:  ## Full setup: toolchain, deps, PATH, install, sync, themes, vscode, codex, proxy, doctor
	@$(MAKE) --no-print-directory toolchain
	@$(MAKE) --no-print-directory deps
	@$(MAKE) --no-print-directory setup-env
	@$(MAKE) --no-print-directory codesign-cert
	@$(MAKE) --no-print-directory install REPLACE=1
	@$(RUN) configure theme --apply
	@$(MAKE) --no-print-directory setup-vscode
	@$(MAKE) --no-print-directory setup-codex
	@$(RUN) gateway proxy --start || echo -e "$(C_NOTE)proxy did not start (run: claude-code gateway proxy --start)"
	@$(RUN) doctor
	@$(RUN) configure models --check || echo -e "$(C_NOTE)models check incomplete (sign in to providers, then re-run)"

deps:  ## Best-attempt install of host CLIs (rg, jq, gh, rclone, restic); DRY_RUN=1
	@set -u; os="$$(uname -s)"; arch="$$(uname -m)"; \
	find_tool() { \
		command -v "$$1" 2>/dev/null && return 0; \
		for d in "$$HOME/.claude/bin" "$$HOME/.local/bin" /opt/homebrew/bin /home/linuxbrew/.linuxbrew/bin /usr/local/bin /snap/bin /usr/bin /bin; do \
			[ -x "$$d/$$1" ] && { echo "$$d/$$1"; return 0; }; \
		done; return 1; \
	}; \
	pkg_name() { \
		case "$$1:$$2" in \
			*:rg) echo ripgrep;; pacman:gh) echo github-cli;; *:fusermount3) echo fuse3;; *) echo "$$2";; \
		esac; \
	}; \
	detect_pm() { \
		if [ "$$os" = Darwin ]; then \
			for pm in brew port; do find_tool "$$pm" >/dev/null && { echo "$$pm"; return 0; }; done; \
		else \
			for pm in apt-get dnf pacman zypper apk brew; do find_tool "$$pm" >/dev/null && { echo "$$pm"; return 0; }; done; \
		fi; echo ""; \
	}; \
	hint_cmd() { \
		local pm="$$1" p="$$(pkg_name "$$1" "$$2")"; \
		case "$$pm" in \
			brew) echo "brew install $$p";; port) echo "sudo port install $$p";; \
			apt-get) echo "sudo apt-get install -y $$p";; dnf) echo "sudo dnf install -y $$p";; \
			pacman) echo "sudo pacman -S --noconfirm $$p";; zypper) echo "sudo zypper install -y $$p";; \
			apk) echo "apk add $$p";; *) echo "install $$p manually";; \
		esac; \
	}; \
	brew_bin="$$(find_tool brew 2>/dev/null || true)"; brew_ok=0; \
	if [ -n "$$brew_bin" ] && [ "$$(id -u)" != 0 ]; then \
		bp="$$("$$brew_bin" --prefix 2>/dev/null || true)"; [ -n "$$bp" ] && [ -w "$$bp" ] && brew_ok=1; \
	fi; \
	pm="$$(detect_pm)"; root_ok=0; \
	if [ "$$(id -u)" = 0 ] || sudo -n true 2>/dev/null; then root_ok=1; fi; \
	run_native() { \
		local t="$$1" p="$$(pkg_name "$$pm" "$$1")" pre=(); \
		[ "$$(id -u)" = 0 ] || pre=(sudo -n); \
		case "$$pm" in \
			apt-get) DEBIAN_FRONTEND=noninteractive "$${pre[@]}" apt-get install -y "$$p" >/dev/null 2>&1 ;; \
			dnf) "$${pre[@]}" dnf install -y "$$p" >/dev/null 2>&1 ;; \
			pacman) "$${pre[@]}" pacman -S --noconfirm "$$p" >/dev/null 2>&1 ;; \
			zypper) "$${pre[@]}" zypper install -y "$$p" >/dev/null 2>&1 ;; \
			apk) "$${pre[@]}" apk add "$$p" >/dev/null 2>&1 ;; \
			*) return 1 ;; \
		esac; \
	}; \
	install_local() { \
		local t="$$1" d="$$(mktemp -d)" goarch="" url="" rc=1; \
		mkdir -p "$$HOME/.local/bin"; \
		case "$$arch" in x86_64) goarch=amd64;; aarch64|arm64) goarch=arm64;; *) rm -rf "$$d"; return 1;; esac; \
		case "$$t:$$os:$$arch" in \
			rg:Linux:x86_64) url="https://github.com/BurntSushi/ripgrep/releases/download/$(RG_VERSION)/ripgrep-$(RG_VERSION)-x86_64-unknown-linux-musl.tar.gz" ;; \
			rg:Linux:aarch64|rg:Linux:arm64) url="https://github.com/BurntSushi/ripgrep/releases/download/$(RG_VERSION)/ripgrep-$(RG_VERSION)-aarch64-unknown-linux-gnu.tar.gz" ;; \
			rg:Darwin:arm64) url="https://github.com/BurntSushi/ripgrep/releases/download/$(RG_VERSION)/ripgrep-$(RG_VERSION)-aarch64-apple-darwin.tar.gz" ;; \
			rg:Darwin:x86_64) url="https://github.com/BurntSushi/ripgrep/releases/download/$(RG_VERSION)/ripgrep-$(RG_VERSION)-x86_64-apple-darwin.tar.gz" ;; \
			jq:Linux:*) url="https://github.com/jqlang/jq/releases/download/jq-$(JQ_VERSION)/jq-linux-$$goarch" ;; \
			jq:Darwin:*) url="https://github.com/jqlang/jq/releases/download/jq-$(JQ_VERSION)/jq-macos-$$goarch" ;; \
			gh:Linux:*) url="https://github.com/cli/cli/releases/download/v$(GH_VERSION)/gh_$(GH_VERSION)_linux_$${goarch}.tar.gz" ;; \
			gh:Darwin:*) url="https://github.com/cli/cli/releases/download/v$(GH_VERSION)/gh_$(GH_VERSION)_macOS_$${goarch}.zip" ;; \
			rclone:Linux:*) url="https://github.com/rclone/rclone/releases/download/v$(RCLONE_VERSION)/rclone-v$(RCLONE_VERSION)-linux-$${goarch}.zip" ;; \
			rclone:Darwin:*) url="https://github.com/rclone/rclone/releases/download/v$(RCLONE_VERSION)/rclone-v$(RCLONE_VERSION)-osx-$${goarch}.zip" ;; \
			restic:Linux:*) url="https://github.com/restic/restic/releases/download/v$(RESTIC_VERSION)/restic_$(RESTIC_VERSION)_linux_$${goarch}.bz2" ;; \
			restic:Darwin:*) url="https://github.com/restic/restic/releases/download/v$(RESTIC_VERSION)/restic_$(RESTIC_VERSION)_darwin_$${goarch}.bz2" ;; \
		esac; \
		if [ -n "$$url" ] && command -v curl >/dev/null 2>&1; then \
			case "$$url" in \
				*.tar.gz) curl -fsSL -o "$$d/a.tgz" "$$url" && tar -xzf "$$d/a.tgz" -C "$$d" && f="$$(find "$$d" -type f -name "$$t" | head -n 1)" && [ -n "$$f" ] && install -m 0755 "$$f" "$$HOME/.local/bin/$$t" && rc=0 ;; \
				*.zip) command -v unzip >/dev/null 2>&1 && curl -fsSL -o "$$d/a.zip" "$$url" && unzip -q "$$d/a.zip" -d "$$d" && f="$$(find "$$d" -type f -name "$$t" | head -n 1)" && [ -n "$$f" ] && install -m 0755 "$$f" "$$HOME/.local/bin/$$t" && rc=0 ;; \
				*.bz2) command -v bunzip2 >/dev/null 2>&1 && curl -fsSL -o "$$d/a.bz2" "$$url" && bunzip2 -c "$$d/a.bz2" > "$$d/$$t" && install -m 0755 "$$d/$$t" "$$HOME/.local/bin/$$t" && rc=0 ;; \
				*) curl -fsSL -o "$$d/$$t" "$$url" && install -m 0755 "$$d/$$t" "$$HOME/.local/bin/$$t" && rc=0 ;; \
			esac; \
		fi; \
		rm -rf "$$d"; return "$$rc"; \
	}; \
	list="$(TOOLS)"; [ "$$os" != Linux ] || list="$$list fusermount3"; \
	for t in $$list; do \
		if p="$$(find_tool "$$t" 2>/dev/null)"; then echo -e "$(C_OK)$$t found ($$p)"; continue; fi; \
		if [ "$$t" = fusermount3 ] && p="$$(find_tool fusermount 2>/dev/null)"; then echo -e "$(C_OK)fusermount found ($$p)"; continue; fi; \
		if [ -n "$(DRY_RUN)" ]; then \
			if [ "$$t" != fusermount3 ] && [ "$$brew_ok" = 1 ]; then echo "would install $$t via brew ($$(pkg_name brew "$$t"))"; \
			elif [ "$$root_ok" = 1 ] && [ -n "$$pm" ] && [ "$$pm" != brew ]; then echo "would install $$t via $$pm ($$(pkg_name "$$pm" "$$t"))"; \
			elif [ "$$t" != fusermount3 ]; then echo "would install $$t into ~/.local/bin (GitHub release)"; \
			else echo -e "$(C_NOTE)$$t requires privilege; run: $$(hint_cmd "$$pm" "$$t")"; fi; \
			continue; \
		fi; \
		if [ "$$t" != fusermount3 ] && [ "$$brew_ok" = 1 ] && HOMEBREW_NO_AUTO_UPDATE=1 "$$brew_bin" install "$$(pkg_name brew "$$t")" >/dev/null 2>&1; then \
			echo -e "$(C_OK)$$t installed via brew"; \
		elif [ "$$root_ok" = 1 ] && [ -n "$$pm" ] && [ "$$pm" != brew ] && run_native "$$t"; then \
			echo -e "$(C_OK)$$t installed via $$pm"; \
		elif [ "$$t" != fusermount3 ] && install_local "$$t"; then \
			echo -e "$(C_OK)$$t installed -> ~/.local/bin/$$t"; \
		else \
			echo -e "$(C_NOTE)$$t unresolved; run: $$(hint_cmd "$$pm" "$$t")"; \
		fi; \
	done

setup-vscode:  ## Stage per-profile databricks-models tabs and link into existing VS Code extensions dirs
	@if [ -x "$(CURDIR)/bin/claude-code" ]; then \
		"$(CURDIR)/bin/claude-code" configure vscode --apply; \
	else \
		echo -e "$(C_NOTE)vscode skipped: build bin/claude-code first (make install), then run claude-code configure vscode --apply"; \
	fi

setup-databricks:  ## Pin routing and all 5 agents to Databricks only
	@$(RUN) configure databricks --only

setup-codex:  ## Install the Codex app-server daemon package if missing and ensure it is running
	@if ! command -v codex >/dev/null 2>&1; then echo -e "$(C_NOTE)codex skipped: codex not on PATH"; exit 0; fi; \
	codex_home="$${CODEX_HOME:-$$HOME/.codex}"; \
	if [ ! -x "$$codex_home/packages/app-server-daemon/current/bin/codex" ]; then \
		echo "installing Codex app-server daemon..."; \
		curl -fsSL https://chatgpt.com/codex/install.sh | CODEX_INSTALL_DAEMON_ONLY=1 CODEX_NON_INTERACTIVE=1 sh -s || \
			{ echo -e "$(C_NOTE)codex daemon install failed (bootstrap continues)"; exit 0; }; \
	fi; \
	if codex app-server daemon version >/dev/null 2>&1; then \
		echo -e "$(C_OK)codex daemon running"; \
	elif codex app-server daemon start >/dev/null 2>&1; then \
		echo -e "$(C_OK)codex daemon started"; \
	else \
		echo -e "$(C_NOTE)codex daemon did not start (run: codex app-server daemon start)"; \
	fi

toolchain:  ## Install go.mod's Go and pinned tsc to ~/.local if missing or older
	@ver_ge() { awk -v a="$$1" -v b="$$2" 'BEGIN{na=split(a,pa,"."); nb=split(b,pb,"."); n=(na>nb?na:nb); for(i=1;i<=n;i++){va=pa[i]+0; vb=pb[i]+0; if(va!=vb) exit(va<vb?1:0)} exit 0}'; }; \
	if command -v go >/dev/null 2>&1; then \
		cur="$$(go version | awk '{sub(/^go/,"",$$3); print $$3}')"; \
		if ver_ge "$$cur" "$(GO_VERSION)"; then echo -e "$(C_OK)go found: $$(go version) ($$(command -v go))"; \
		else echo -e "$(C_NOTE)go $$cur < go.mod $(GO_VERSION) ($$(command -v go)); upgrade Go or remove $(GO_LOCAL_ROOT) and re-run"; fi; \
	else \
	os=$$(uname -s | tr '[:upper:]' '[:lower:]'); arch=$$(uname -m); \
	case "$$arch" in x86_64) arch=amd64;; aarch64|arm64) arch=arm64;; esac; \
	command -v curl >/dev/null 2>&1 || { echo "toolchain: curl not found; install curl and re-run" >&2; exit 1; }; \
	[ ! -e "$(GO_LOCAL_ROOT)" ] || { echo "toolchain: $(GO_LOCAL_ROOT) exists but has no go on PATH; remove it and re-run" >&2; exit 1; }; \
	tgz="go$(GO_VERSION).$$os-$$arch.tar.gz"; url="https://dl.google.com/go/$$tgz"; tmp=$$(mktemp -d) || { echo "toolchain: mktemp failed" >&2; exit 1; }; \
	fail() { echo "toolchain: $$1" >&2; rm -rf "$$tmp"; exit 1; }; $(SHA256) \
	echo "downloading $$url"; \
	curl -fsSL -o "$$tmp/$$tgz" "$$url" || fail "download failed: $$url"; \
	curl -fsSL -o "$$tmp/$$tgz.sha256" "$$url.sha256" || fail "checksum download failed: $$url.sha256"; \
	[ "$$(sha256 "$$tmp/$$tgz")" = "$$(cat "$$tmp/$$tgz.sha256")" ] || fail "sha256 mismatch for $$tgz"; \
	tar -C "$$tmp" -xzf "$$tmp/$$tgz" || fail "extract failed: $$tgz"; \
	mkdir -p "$(dir $(GO_LOCAL_ROOT))" || fail "cannot create $(dir $(GO_LOCAL_ROOT))"; \
	mv "$$tmp/go" "$(GO_LOCAL_ROOT)" || fail "cannot move go to $(GO_LOCAL_ROOT)"; \
	rm -rf "$$tmp"; \
	"$(GO_LOCAL_ROOT)/bin/go" version >/dev/null 2>&1 || { echo "toolchain: $(GO_LOCAL_ROOT)/bin/go does not run" >&2; exit 1; }; \
	echo -e "$(C_OK)installed $$($(GO_LOCAL_ROOT)/bin/go version) -> $(GO_LOCAL_ROOT)"; \
	echo -e "$(C_NOTE)add it to your shell: make setup-env"; fi; \
	if command -v tsc >/dev/null 2>&1; then \
		tcur="$$(tsc --version 2>/dev/null | awk '{print $$NF}')"; \
		if ver_ge "$$tcur" "$(TS_VERSION)"; then echo -e "$(C_OK)tsc found: $$(tsc --version) ($$(command -v tsc))"; \
		elif command -v npm >/dev/null 2>&1 && [ "$$(command -v tsc)" = "$(TS_LOCAL_PREFIX)/bin/tsc" ]; then \
			npm install --global --prefix "$(TS_LOCAL_PREFIX)" --no-fund --no-audit "typescript@$(TS_VERSION)" && \
			echo -e "$(C_OK)upgraded $$($(TS_LOCAL_PREFIX)/bin/tsc --version) -> $(TS_LOCAL_PREFIX)/bin/tsc"; \
		else echo -e "$(C_NOTE)tsc $$tcur < $(TS_VERSION) ($$(command -v tsc)); run npm i -g typescript@$(TS_VERSION)"; fi; \
	elif ! command -v npm >/dev/null 2>&1; then echo -e "$(C_NOTE)tsc skipped: npm not found (it ships as an npm package)"; \
	else npm install --global --prefix "$(TS_LOCAL_PREFIX)" --no-fund --no-audit "typescript@$(TS_VERSION)" && \
	echo -e "$(C_OK)installed $$($(TS_LOCAL_PREFIX)/bin/tsc --version) -> $(TS_LOCAL_PREFIX)/bin/tsc"; fi

setup-env:  ## Write the PATH line to the shell rc (top of .bashrc so non-interactive ssh sees it); DRY_RUN=1 prints it
	@d="$(CURDIR)"; [ "$$d" = "$$HOME/.claude" ] && d='$$HOME/.claude'; \
	line="export PATH=\"$$d/bin:\$$HOME/.local/bin:\$$HOME/.local/go/bin:\$$HOME/go/bin:\$$PATH\""; \
	echo "$$line"; \
	if [ -z "$(DRY_RUN)" ]; then \
		rc="$$HOME/.bashrc"; case "$${SHELL:-}" in */zsh) rc="$$HOME/.zshrc";; esac; \
		if [ "$$rc" = "$$HOME/.bashrc" ] && [ -f "$$rc" ]; then \
			if head -n 15 "$$rc" | grep -qF "$$line" 2>/dev/null; then \
				echo -e "$(C_NOTE)already present at top of $$rc"; \
			else \
				tmp="$$(mktemp)"; \
				printf '# claude-code: %s/bin, ~/.local/bin, ~/.local/go/bin, ~/go/bin on PATH\n%s\n' "$$d" "$$line" > "$$tmp"; \
				grep -vxF "$$line" "$$rc" >> "$$tmp" || true; \
				mv "$$tmp" "$$rc"; \
				echo -e "$(C_OK)prepended to $$rc (above non-interactive return)"; \
			fi; \
		elif grep -qxF "$$line" "$$rc" 2>/dev/null; then \
			echo -e "$(C_NOTE)already present in $$rc"; \
		else \
			printf '\n# claude-code: %s/bin, ~/.local/bin, ~/.local/go/bin, ~/go/bin on PATH\n%s\n' "$$d" "$$line" >> "$$rc"; \
			echo -e "$(C_OK)appended to $$rc"; \
		fi; \
	fi

# A mounted share's own ~/Applications shows in Launchpad as a second handler; removing it there drops that Mac's copy.
desktop-dedupe:  ## Remove Claude Code URL Handler copies on mounted /Volumes shares; DRY_RUN=1 lists them
	@found=0; for app in /Volumes/*/Applications/"Claude Code URL Handler.app"; do \
		[ -d "$$app" ] || continue; found=1; \
		if [ -n "$(DRY_RUN)" ]; then echo "would remove $$app"; \
		else rm -rf "$$app" && echo -e "$(C_OK)removed $$app"; fi; \
	done; [ $$found = 1 ] || echo -e "$(C_NOTE)no URL handler copies on mounted shares"

# Desktop reads processWrapper from managed settings only, and runs `<wrapper> <its bundled claude> <args>`.
desktop-wrapper:  ## macOS: managed processWrapper sends Desktop Code sessions through bin/claude (sudo); DRY_RUN=1 prints it
	@[ "$$(uname)" = Darwin ] || { echo "desktop-wrapper: macOS only"; exit 1; }; \
	d="/Library/Application Support/ClaudeCode"; f="$$d/managed-settings.json"; \
	json='{"processWrapper": "$(CURDIR)/bin/claude"}'; \
	if [ -n "$(DRY_RUN)" ]; then echo "would write $$f: $$json"; exit 0; fi; \
	if [ -f "$$f" ] && [ "$$(cat "$$f")" != "$$json" ]; then \
		echo "$$f holds other settings; add $$json to it by hand"; exit 1; fi; \
	sudo mkdir -p "$$d" && printf '%s\n' "$$json" | sudo tee "$$f" >/dev/null && \
	echo -e "$(C_OK)wrote $$f; quit and reopen Claude Desktop"

# =============================================================================
# QUALITY
# =============================================================================
# One lint per kind (`make lint-<kind>`); WHAT narrows to one language, SKIP=a,b drops kinds.
LINT_WHAT  := go quality shell help docs settings
WHAT       ?= all
SKIP       ?=
C_COMMA    := ,
LINT_KINDS := $(filter-out $(subst $(C_COMMA), ,$(SKIP)),$(or $(if $(filter go,$(WHAT)),go quality),$(if $(filter md,$(WHAT)),docs),$(filter $(WHAT),settings),$(LINT_WHAT)))
FMT_WHAT   := go settings memory docs index graph skills
FMT_KINDS  := $(filter-out $(subst $(C_COMMA), ,$(SKIP)),$(if $(filter all,$(WHAT)),$(FMT_WHAT),$(if $(filter md,$(WHAT)),docs,$(subst $(C_COMMA), ,$(WHAT)))))
LINT_PRE   := $(if $(AUDIT_INNER),,compile)

.PHONY: format lint vet test test-regression test-mods bench docs
format: BIN := $(LINT_BIN)
format: compile  ## Refresh go, settings, memory, docs, index, graph, skills (no gate)
	@for kind in $(FMT_KINDS); do case "$$kind" in \
	go) $(GO) fmt $(PKGS) >/dev/null && gofmt -w cmd internal || echo -e "$(C_NOTE)format go skipped" ;; \
	settings) [ ! -f "$(CONFIG_DIR)/settings.json" ] || $(RUN) configure fmt || echo -e "$(C_NOTE)format settings skipped" ;; \
	memory) $(RUN) memory reindex || echo -e "$(C_NOTE)format memory skipped" ;; \
	docs) $(RUN) graph readme --write || echo -e "$(C_NOTE)format docs skipped" ;; \
	index) $(RUN) index build >/dev/null && echo "index: rebuilt" || echo -e "$(C_NOTE)format index skipped" ;; \
	graph) $(RUN) graph sync || echo -e "$(C_NOTE)format graph skipped" ;; \
	skills) $(RUN) agents sync || echo -e "$(C_NOTE)format skills skipped" ;; \
	*) echo -e "$(C_NOTE)unknown format kind '$$kind' (use $(FMT_WHAT))" ;; \
	esac; done
	@echo -e "$(C_OK)format applied; make lint shows what is left"

lint:  ## Check only, never writes: go, quality, shell, help, plans
	@$(CHECK_WHAT)
	@$(if $(SKIP),echo -e "$(C_NOTE)lint skipping: $(SKIP)")
	@$(MAKE) --no-print-directory -k $(addprefix lint-,$(LINT_KINDS)) CHECK=1
	@echo -e "$(C_OK)lint passed"

lint-%: BIN := $(LINT_BIN)
lint-%: $(LINT_PRE)  # (lint, format) one kind of $(LINT_WHAT); CHECK=1 reports, else fixes
	@case "$*" in \
	go) if [ "$(CHECK)" = 1 ]; then u="$$(gofmt -l cmd internal)"; \
			[ -z "$$u" ] || { echo "gofmt: needs formatting:"; echo "$$u"; exit 1; }; \
			$(GO) vet $(PKGS); \
			cross=linux; [ "$$(uname -s)" = Linux ] && cross=darwin; \
			CGO_ENABLED=0 GOOS="$$cross" $(GO) vet $(PKGS); \
		else gofmt -w cmd internal; fi ;; \
	quality) $(RUN) graph check --exit-code ;; \
	shell) for f in $$(git ls-files '*.sh'); do bash -n "$$f"; done ;; \
	help) ;; \
	docs) if [ "$(CHECK)" = 1 ]; then $(RUN) plan lint; fi ;; \
	settings) if [ "$(CHECK)" = 1 ] || [ ! -f "$(CONFIG_DIR)/settings.json" ]; then :; else $(RUN) configure fmt; fi ;; \
	*) printf "Unknown lint '%s' (use %s)\n" "$*" "$(subst $(C_SP),|,$(LINT_WHAT))"; exit 1 ;; \
	esac
	@$(if $(filter help,$*),$(MAKE) --no-print-directory help-check)

vet:  ## Run go vet across all packages
	@$(GO) vet $(PKGS)

TEST_FLAGS ?= -race -count=1

test:  ## Run Go tests with -race across all packages (PKGS=... TEST_FLAGS=...)
	@$(GO) test $(TEST_FLAGS) $(PKGS)

REGRESSION_FLAGS ?= -tags=regression -race -count=1 -run 'Test.*Regression'

# Manual-only regression suites gated behind //go:build regression (PKGS=... REGRESSION_FLAGS=...).
test-regression:
	@$(GO) test $(REGRESSION_FLAGS) $(PKGS)

# claude plugin test cannot start in 2.1.347 (session token); tests/kit.ts stands in for its kit, engine tests skip.
test-mods:  ## Run mods/ tests under Node with a stand-in testing kit (FILES=name filters)
	@node mods/tests/run.mjs $(FILES)

BENCH_PKGS  ?= ./internal/workflow ./internal/tools/toolset ./internal/bank ./internal/proxy/dialect ./internal/driver/opencode ./internal/driver/pi
BENCH_FLAGS ?= -bench=. -benchmem

bench:  ## Run Go benchmarks with -benchmem (BENCH_PKGS=... BENCH_FLAGS=...)
	@$(GO) test -run='^$$' $(BENCH_FLAGS) $(BENCH_PKGS)

# What the Go binary renders or reports from the tree, one kind each; WHAT=plan,graph picks kinds, FIX=1 rewrites.
DOCS_WHAT  := structure plan graph
DOCS_KINDS := $(if $(filter all,$(WHAT)),$(DOCS_WHAT),$(subst $(C_COMMA), ,$(WHAT)))

docs: BIN := $(LINT_BIN)
docs: compile  ## Reports generated in Go: structure map, plan index, graph findings (WHAT=plan,graph; FIX=1 rewrites the map in layers.md)
	@rc=0; for kind in $(DOCS_KINDS); do case "$$kind" in \
	structure) $(RUN) graph readme $(if $(filter 1,$(FIX)),--write,--check) || rc=1 ;; \
	plan|plans) $(RUN) plan lint || rc=1 ;; \
	graph) $(RUN) graph check || rc=1 ;; \
	*) printf "Unknown docs kind '%s' (use %s)\n" "$$kind" "$(subst $(C_SP),|,$(DOCS_WHAT))"; rc=1 ;; \
	esac; done; exit $$rc

# =============================================================================
# AUDIT
# =============================================================================
# Stages run in parallel on LINT_BIN, one log each, each in its own process group (set -m) so a cancel reaches
# grandchildren. AUDIT_INNER=1 skips the sub-targets' own compile.
AUDIT_LINT   ?= $(MAKE) lint SKIP=docs AUDIT_INNER=1
# One check per kind (`make audit-<kind>`).
AUDIT_WHAT   := vuln prompts
AUDIT_CHECKS ?= $(MAKE) -k $(addprefix audit-,$(AUDIT_WHAT)) BIN=$(BIN) AUDIT_INNER=1
AUDIT_PRE    := $(if $(AUDIT_INNER),,compile)

.PHONY: audit verify
audit: BIN := $(LINT_BIN)
audit: compile  ## Local gate: lint, build, vuln, prompts, plans
	@set -euo pipefail; d=$$(mktemp -d); c=0; rc=0; pids=(); names=(lint checks); set -m; \
	trap 'rm -r -f -- "$$d"' EXIT; \
	stop() { c=$$1; for p in $${pids[@]+"$${pids[@]}"}; do kill -TERM -- -$$p 2>/dev/null || :; done; }; \
	trap 'stop 130' INT; trap 'stop 143' TERM; \
	( $(AUDIT_LINT) ) >"$$d/lint" 2>&1 </dev/null & pids+=($$!); \
	( $(AUDIT_CHECKS) ) >"$$d/checks" 2>&1 </dev/null & pids+=($$!); set +m; \
	for i in 0 1; do n=$${names[$$i]}; if wait $${pids[$$i]}; then s=ok; else s=FAILED; fi; \
		if [ $$c != 0 ]; then wait $${pids[$$i]} 2>/dev/null || :; s=cancelled; fi; \
		[ $$s = ok ] || rc=1; echo "== $$n: $$s =="; cat "$$d/$$n" || rc=1; done; \
	[ $$c = 0 ] || { echo "audit cancelled" >&2; exit $$c; }; \
	[ $$rc = 0 ] || { echo "audit failed: see the FAILED stages above" >&2; exit 1; }
	@$(MAKE) lint-docs CHECK=1 AUDIT_INNER=1
	@echo -e "$(C_OK)audit passed (lint/build + prompts + plans; vuln when installed and online)"

verify: audit  ## audit + doctor + proxy status
	@$(RUN) doctor
	@$(RUN) gateway proxy --status
	@echo -e "$(C_OK)verify passed (audit + doctor + proxy status)"

audit-%: BIN := $(LINT_BIN)
audit-%: $(AUDIT_PRE)  # (audit) one check of $(AUDIT_WHAT)
	@case "$*" in \
	vuln) if ! command -v govulncheck >/dev/null 2>&1; then echo -e "$(C_NOTE)govulncheck not installed — skipped (make install)"; \
		elif ! curl -fsS --connect-timeout 1 -m 3 -o /dev/null https://vuln.go.dev/index/db.json 2>/dev/null; then \
			echo -e "$(C_NOTE)govulncheck skipped (vuln.go.dev unreachable)"; \
		else govulncheck $(PKGS); fi ;; \
	prompts) $(RUN) index build >/dev/null && $(RUN) doctor prompts ;; \
	*) printf "Unknown audit '%s' (use %s)\n" "$*" "$(subst $(C_SP),|,$(AUDIT_WHAT))"; exit 1 ;; \
	esac

# =============================================================================
# CONTAINER
# =============================================================================
TARGET   ?= nested-podman
IMAGE    ?= claude-code-harness:$(TARGET)
IMAGE_SH  = TARGET=$(TARGET) IMAGE=$(IMAGE) container/image.sh

.PHONY: image image-audit image-shell
image:  ## Ubuntu image (TARGET=base|nested-podman)
	$(IMAGE_SH) build

image-audit: image  ## Run make audit inside a fresh Ubuntu container
	$(IMAGE_SH) run make audit

image-shell:  ## Open a shell in the built image (no rebuild)
	$(IMAGE_SH) run bash

# =============================================================================
# DIAGNOSTICS
# =============================================================================
.PHONY: statusline
statusline: BIN := $(LINT_BIN)
statusline: compile  ## Render a sample statusline (COLS=…)
	@echo '{"model":{"id":"claude-sonnet-5","display_name":"Sonnet 5"},"workspace":{"current_dir":"'$(CURDIR)'"},"transcript_path":"/tmp/x","context_window":{"context_window_size":1000000,"used_percentage":42}}' \
		| $(RUN) statusline --cols $${COLS:-120}; echo
