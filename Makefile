# =============================================================================
# ENVIRONMENT
# =============================================================================
SHELL           := /bin/bash
.SHELLFLAGS     := -euo pipefail -c
MAKEFLAGS       += --no-print-directory

GO              ?= go
BINARY          := claude-code
BIN             := bin/$(BINARY)
HOOK_BIN        := bin/.hookd
HOOK_BIN_MAX    := 28311552
RTKWRAP_BIN     := bin/.rtkwrap
STAMP_FILE      := bin/.build-stamp
PKGS            := ./...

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
# BUILD & CHECK
# =============================================================================
.PHONY: build vet structure structure-check graph-check plans-check clean

build:  ## Build present binaries under bin/ (claude-code, .hookd <= 27 MiB, .rtkwrap)
	@mkdir -p bin
	@if [ -d cmd/claude-code ]; then \
		$(GO) build -trimpath -o "$(BIN)" ./cmd/claude-code; \
	else \
		echo "note: cmd/claude-code not present yet"; \
	fi
	@if [ -d cmd/harness-hook ]; then \
		$(GO) build -trimpath -o "$(HOOK_BIN)" ./cmd/harness-hook; \
		size=$$(wc -c < "$(HOOK_BIN)" | tr -d ' '); \
		[ "$$size" -le $(HOOK_BIN_MAX) ] || { \
			echo "build: $(HOOK_BIN) is $$size bytes (limit $(HOOK_BIN_MAX))" >&2; exit 1; \
		}; \
	fi
	@if [ -d cmd/rtkwrap ]; then \
		$(GO) build -trimpath -ldflags="-s -w" -o "$(RTKWRAP_BIN)" ./cmd/rtkwrap; \
	fi

vet:  ## Run go vet across all packages
	@if find cmd internal -name '*.go' 2>/dev/null | grep -q .; then \
		$(GO) vet $(PKGS); \
	else \
		echo "note: no .go files yet"; \
	fi

structure: build  ## Regenerate the structure section in README.md from layers.toml and the tree
	@$(BIN) graph readme --write

structure-check: build  ## Report whether README.md structure section differs from the tree
	@$(BIN) graph readme --check

graph-check: build  ## Report layer, complexity, comment, and blank-import findings (report only)
	@$(BIN) graph check

plans-check:  ## Report plans/ naming or index mismatches (report only, exits 0)
	@bad=0; \
	for f in plans/*.md; do \
		b=$$(basename "$$f"); \
		[ "$$b" = "README.md" ] && continue; \
		if ! [[ "$$b" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}-[a-z0-9-]+\.md$$ ]]; then \
			echo "non-matching plan name: $$f"; bad=1; \
		fi; \
	done; \
	if [ -f plans/README.md ]; then \
		grep -oE '20[0-9]{2}-[0-9]{2}-[0-9]{2}-[a-z0-9-]+\.md' plans/README.md | sort -u | while read -r ref; do \
			[ -f "plans/$$ref" ] || echo "missing indexed plan: plans/$$ref"; \
		done; \
	fi; \
	exit 0

clean:  ## Remove built binaries under bin/
	@rm -f "$(BIN)" "$(HOOK_BIN)" "$(RTKWRAP_BIN)" "$(STAMP_FILE)"
