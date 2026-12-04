# =============================================================================
# ENVIRONMENT
# =============================================================================
SHELL           := /bin/bash
.SHELLFLAGS     := -euo pipefail -c
MAKEFLAGS       += --no-print-directory

GO_LOCAL_ROOT   ?= $(HOME)/.local/go
GO              ?= $(shell command -v go 2>/dev/null || echo $(GO_LOCAL_ROOT)/bin/go)
GO_VERSION      := $(shell awk '/^go /{print $$2; exit}' go.mod)
BINARY          := claude-code
BIN             := bin/$(BINARY)
HOOK_BIN        := bin/.hookd
HOOK_BIN_MAX    := 28311552# 27 MiB: the hook binary carries SQLite and must stay small enough to start fast
RTKWRAP_BIN     := bin/.rtkwrap
PKGS            := ./...
# One recipe for make and `claude-code install`, so the two produce identical files; the version comes from the VCS stamp.
GO_BUILD        := $(GO) build -trimpath -ldflags="-s -w"

# Before cutover the build installs into its own checkout and reads its own state, never the live harness.
INSTALL_DIR     ?= $(CURDIR)/bin
CONFIG_DIR      ?= $(CURDIR)
RUN             := CLAUDE_CONFIG_DIR="$(CONFIG_DIR)" $(BIN)
CODESIGN_ID     ?= claude-code-local

# =============================================================================
# HELP
# =============================================================================
.DEFAULT_GOAL := help

.PHONY: help list
help:  ## Show available targets
	@printf "\nclaude-code\nUsage: make <target>\n\n"
	@awk -F':' '/^[a-zA-Z0-9_.-]+:.*##/ { \
		desc=$$0; sub(/^.*##[ \t]*/, "", desc); \
		printf "  %-18s %s\n", $$1, desc \
	}' $(MAKEFILE_LIST)
	@printf "\n"

list:  ## List all targets, one per line
	@awk -F':' '/^[a-zA-Z0-9_.-]+:[^=]/ && $$1 !~ /^[._]/ {print $$1}' $(MAKEFILE_LIST) | sort -u

# =============================================================================
# BUILD & INSTALL
# =============================================================================
.PHONY: build install codesign-cert clean toolchain

build:  ## Build the bin/ binaries (claude-code, .hookd <= 27 MiB, .rtkwrap); no install
	@mkdir -p bin
	@$(GO_BUILD) -o "$(BIN)" ./cmd/claude-code
	@$(GO_BUILD) -o "$(HOOK_BIN)" ./cmd/harness-hook
	@$(GO_BUILD) -o "$(RTKWRAP_BIN)" ./cmd/rtkwrap
	@size=$$(wc -c < "$(HOOK_BIN)" | tr -d ' '); \
	[ "$$size" -le $(HOOK_BIN_MAX) ] || { \
		echo "build: $(HOOK_BIN) is $$size bytes (limit $(HOOK_BIN_MAX)): an import pulled heavy code into it" >&2; exit 1; \
	}

install: build  ## Install the binaries and seed settings.json if absent (INSTALL_DIR, CONFIG_DIR; SIGN=1 codesigns)
	@$(RUN) install --root "$(CURDIR)" --bin-dir "$(INSTALL_DIR)" --config-dir "$(CONFIG_DIR)" \
		$(if $(filter 1,$(SIGN)),--codesign "$(CODESIGN_ID)")

codesign-cert:  ## macOS: create the self-signed CODESIGN_ID cert in the login keychain (once per Mac)
	@if [ "$$(uname)" != Darwin ]; then echo "note: codesign-cert is macOS-only; nothing to do"; exit 0; fi; \
	if security find-identity -p codesigning | grep -q '"$(CODESIGN_ID)"'; then echo "OK $(CODESIGN_ID) exists"; exit 0; fi; \
	d="$$(mktemp -d)"; trap 'rm -rf "$$d"' EXIT; pw="$$(openssl rand -hex 16)"; \
	printf '[req]\ndistinguished_name=dn\nprompt=no\n[dn]\nCN=%s\n[ext]\nbasicConstraints=critical,CA:false\nkeyUsage=critical,digitalSignature\nextendedKeyUsage=critical,codeSigning\n' \
		"$(CODESIGN_ID)" > "$$d/c.cnf"; \
	openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -config "$$d/c.cnf" -extensions ext \
		-keyout "$$d/k.pem" -out "$$d/c.pem" 2>/dev/null; \
	openssl pkcs12 -export -legacy -inkey "$$d/k.pem" -in "$$d/c.pem" -out "$$d/id.p12" -passout "pass:$$pw"; \
	security import "$$d/id.p12" -k "$$HOME/Library/Keychains/login.keychain-db" -P "$$pw" -T /usr/bin/codesign >/dev/null; \
	echo "OK $(CODESIGN_ID) created; make install SIGN=1 signs with it"

clean:  ## Remove built binaries under bin/
	@rm -f "$(BIN)" "$(HOOK_BIN)" "$(RTKWRAP_BIN)"

toolchain:  ## Install go.mod's Go to ~/.local/go if no go is on PATH
	@if command -v go >/dev/null 2>&1; then echo "OK go found: $$(go version) ($$(command -v go))"; exit 0; fi; \
	os=$$(uname -s | tr '[:upper:]' '[:lower:]'); arch=$$(uname -m); \
	case "$$arch" in x86_64) arch=amd64;; aarch64|arm64) arch=arm64;; esac; \
	command -v curl >/dev/null 2>&1 || { echo "toolchain: curl not found; install curl and re-run" >&2; exit 1; }; \
	[ ! -e "$(GO_LOCAL_ROOT)" ] || { echo "toolchain: $(GO_LOCAL_ROOT) exists but no go is on PATH; add it to PATH" >&2; exit 1; }; \
	tgz="go$(GO_VERSION).$$os-$$arch.tar.gz"; url="https://dl.google.com/go/$$tgz"; tmp=$$(mktemp -d); \
	trap 'rm -rf "$$tmp"' EXIT; \
	sum() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$$1" | cut -d' ' -f1; else shasum -a 256 "$$1" | cut -d' ' -f1; fi; }; \
	echo "downloading $$url"; \
	curl -fsSL -o "$$tmp/$$tgz" "$$url"; \
	curl -fsSL -o "$$tmp/$$tgz.sha256" "$$url.sha256"; \
	[ "$$(sum "$$tmp/$$tgz")" = "$$(cat "$$tmp/$$tgz.sha256")" ] || { echo "toolchain: sha256 mismatch for $$tgz" >&2; exit 1; }; \
	tar -C "$$tmp" -xzf "$$tmp/$$tgz"; \
	mkdir -p "$(dir $(GO_LOCAL_ROOT))"; \
	mv "$$tmp/go" "$(GO_LOCAL_ROOT)"; \
	echo "OK installed $$($(GO_LOCAL_ROOT)/bin/go version) -> $(GO_LOCAL_ROOT); add $(GO_LOCAL_ROOT)/bin to PATH"

# =============================================================================
# QUALITY (every check reports; none of them gates a commit)
# =============================================================================
.PHONY: format lint vet audit verify structure structure-check graph-check plans-check

format:  ## Auto-fix Go formatting (gofmt -w on cmd/ and internal/)
	@gofmt -w cmd internal

lint: build  ## Check only, never writes: gofmt, go vet, graph check, plans naming
	@unformatted="$$(gofmt -l cmd internal)"; \
	[ -z "$$unformatted" ] || { echo "gofmt: needs formatting:"; echo "$$unformatted"; exit 1; }
	@$(GO) vet $(PKGS)
	@$(RUN) graph check
	@$(MAKE) plans-check

vet:  ## Run go vet across all packages
	@$(GO) vet $(PKGS)

audit: lint structure-check  ## Local check before a push: lint plus the README structure check

verify: audit  ## audit + doctor
	@$(RUN) doctor

structure: build  ## Regenerate the structure section in README.md from layers.toml and the tree
	@$(RUN) graph readme --write

structure-check: build  ## Report whether README.md structure section differs from the tree
	@$(RUN) graph readme --check

graph-check: build  ## Report layer, complexity, comment, and blank-import findings (report only)
	@$(RUN) graph check

plans-check:  ## Report plans/<repo>/ naming or index mismatches (report only, exits 0)
	@for f in plans/*/*.md; do \
		b=$$(basename "$$f"); \
		[ "$$b" = "README.md" ] && continue; \
		if ! [[ "$$b" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}-[a-z0-9-]+\.md$$ ]]; then \
			echo "non-matching plan name: $$f"; \
		fi; \
	done; \
	for idx in plans/*/README.md; do \
		[ -f "$$idx" ] || continue; \
		dir=$$(dirname "$$idx"); \
		grep -oE '20[0-9]{2}-[0-9]{2}-[0-9]{2}-[a-z0-9-]+\.md' "$$idx" | sort -u | while read -r ref; do \
			[ -f "$$dir/$$ref" ] || echo "missing indexed plan: $$dir/$$ref"; \
		done; \
	done; \
	exit 0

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
statusline: build  ## Render a sample statusline (COLS=...)
	@echo '{"model":{"id":"claude-sonnet-5","display_name":"Sonnet 5"},"workspace":{"current_dir":"$(CURDIR)"},"context_window":{"context_window_size":1000000,"used_percentage":42}}' \
		| $(RUN) statusline --cols $${COLS:-120}; echo
