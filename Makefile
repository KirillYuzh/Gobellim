GO       ?= go
# Prefer tools on PATH; fall back to the checked-in copies under .bin.
GOFUMPT  ?= $(shell command -v gofumpt 2>/dev/null || echo "$(CURDIR)/.bin/gofumpt")
GOLANGCI ?= $(shell command -v golangci-lint 2>/dev/null || echo "$(CURDIR)/.bin/golangci-lint")
GOVULNCHECK ?= $(shell command -v govulncheck 2>/dev/null || echo "$(GO) run golang.org/x/vuln/cmd/govulncheck@v1.9.0")

.PHONY: check check-full verify build vet test lint fmt fmt-check tidy tidy-check vuln security security-local

# Core gate: one module, no native libraries, no external services.
check: fmt-check build vet test

check-full: check lint vuln

# Unified gate for every Go module in the repository. Nested modules (such as
# plugins/<kind>/<name>) are excluded by ./... from the root, so each go.mod is
# walked explicitly. Formatting and lint are skipped when the tool is missing.
verify:
	@set -eu; \
	mods=$$(find . \( -name .git -o -name .gocache -o -name .gomodcache -o -name node_modules -o -path ./examples/rag \) -prune -o -name go.mod -print | sed 's|^\./||' | sort); \
	fumpt="$(GOFUMPT)"; \
	lint="$(GOLANGCI)"; \
	if [ -x "$$fumpt" ] || command -v "$$fumpt" >/dev/null 2>&1; then fumpt_ok=1; else fumpt_ok=0; echo "verify: gofumpt not found, formatting check skipped"; fi; \
	if [ -x "$$lint" ] || command -v "$$lint" >/dev/null 2>&1; then lint_ok=1; else lint_ok=0; echo "verify: golangci-lint not found, lint skipped"; fi; \
	if [ "$${CI:-}" = "true" ] && [ "$$fumpt_ok" = 0 -o "$$lint_ok" = 0 ]; then echo "verify: required tools are missing in CI"; exit 1; fi; \
	for mod in $$mods; do \
		dir=$$(dirname "$$mod"); \
		echo "==> verify module $$dir"; \
		( cd "$$dir" && $(GO) build ./... && $(GO) vet ./... && $(GO) test ./... -race -shuffle=on -count=1 ) || exit 1; \
		if [ "$$fumpt_ok" = 1 ]; then \
			out=$$(cd "$$dir" && "$$fumpt" -l .) || exit 1; \
			if [ -n "$$out" ]; then \
				echo "gofumpt: files in $$dir need formatting:"; \
				echo "$$out"; \
				echo "run 'make fmt' to fix"; \
				exit 1; \
			fi; \
		fi; \
		if [ "$$lint_ok" = 1 ]; then \
			( cd "$$dir" && "$$lint" run ) || exit 1; \
		fi; \
	done; \
	echo "verify: ok"

build:
	@$(GO) build ./...

vet:
	@$(GO) vet ./...

test:
	@$(GO) test ./... -race -shuffle=on -count=1

lint:
	@$(GOLANGCI) run

vuln:
	@$(GO) run golang.org/x/vuln/cmd/govulncheck@latest ./...

# security-local runs the repository-local Semgrep rules and govulncheck in
# every Go module. Registry packs are added by `security`.
security-local:
	@set -eu; \
	if ! command -v semgrep >/dev/null 2>&1; then echo "security-local: semgrep not found; install semgrep"; exit 1; fi; \
	echo "==> semgrep (local rules)"; \
	semgrep scan --config .semgrep.yml --metrics=off --error; \
	mods=$$(find . \( -name .git -o -name .gocache -o -name .gomodcache -o -name node_modules -o -path ./examples/rag \) -prune -o -name go.mod -print | sed 's|^\./||' | sort); \
	gv="$(GOVULNCHECK)"; \
	for mod in $$mods; do \
		dir=$$(dirname "$$mod"); \
		echo "==> govulncheck module $$dir"; \
		( cd "$$dir" && $$gv ./... ) || exit 1; \
	done

# security adds the curated Semgrep registry packs on top of security-local.
security: security-local
	@if ! command -v semgrep >/dev/null 2>&1; then echo "security: semgrep not found; install semgrep"; exit 1; fi; \
	echo "==> semgrep (registry packs, advisory)"; \
	semgrep scan --config p/golang --config p/security-audit --metrics=off

fmt:
	@set -eu; \
	mods=$$(find . \( -name .git -o -name .gocache -o -name .gomodcache -o -name node_modules -o -path ./examples/rag \) -prune -o -name go.mod -print | sed 's|^\./||' | sort); \
	for mod in $$mods; do \
		dir=$$(dirname "$$mod"); \
		( cd "$$dir" && $(GOFUMPT) -w . ); \
	done

fmt-check:
	@set -eu; \
	mods=$$(find . \( -name .git -o -name .gocache -o -name .gomodcache -o -name node_modules -o -path ./examples/rag \) -prune -o -name go.mod -print | sed 's|^\./||' | sort); \
	bad=0; \
	for mod in $$mods; do \
		dir=$$(dirname "$$mod"); \
		out=$$(cd "$$dir" && $(GOFUMPT) -l .); \
		if [ -n "$$out" ]; then \
			echo "gofumpt: $$dir needs formatting:"; \
			echo "$$out"; \
			bad=1; \
		fi; \
	done; \
	if [ "$$bad" = 1 ]; then echo "run 'make fmt' to fix"; exit 1; fi

tidy:
	@$(GO) mod tidy

tidy-check:
	@$(GO) mod tidy -diff
