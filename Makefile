# Unified Configuration Service (UCS)
#
# Usage:
#   make            # show help
#   make check      # fmt-check + vet + lint + race tests (what CI runs)
#   make docs-install docs-check   # documentation toolchain and gate (CI docs job)

SHELL := /bin/bash
.DEFAULT_GOAL := help
MAKEFLAGS += --no-print-directory

# ---------------------------------------------------------------- toolchain ---
GO              ?= go
GOFLAGS         ?=
BUILD_FLAGS     ?= -trimpath
TEST_FLAGS      ?= -count=1

BIN_DIR         := bin
DEBUG_DIR       := $(BIN_DIR)/debug
COVERAGE_FILE   := $(BIN_DIR)/coverage.out
COVERPROFILE    := coverage.out

# Metadata stamped into the binaries (override with: make VERSION=1.2.3 build)
VERSION         ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT          ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_DATE      ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKG             ?= github.com/brambrist/ucs

BUILDINFO_LDFLAGS := -X '$(PKG)/internal/buildinfo.Version=$(VERSION)' \
	-X '$(PKG)/internal/buildinfo.Commit=$(COMMIT)' \
	-X '$(PKG)/internal/buildinfo.Date=$(BUILD_DATE)'
LDFLAGS := -s -w $(BUILDINFO_LDFLAGS)

# ------------------------------------------------------------------ quality ---
# The formatters and the linter are Go tool dependencies (the `tool` directives
# in go.mod), so every checkout runs the versions pinned there.
GOFUMPT   := $(GO) tool gofumpt
GOIMPORTS := $(GO) tool goimports -local $(PKG)
GOLANGCI  := $(GO) tool golangci-lint

# ------------------------------------------------------------- integration ---
# Local replica set for the integration tests (see test/README.md). The data
# directory lives under the ignored bin/; make clean removes it together with
# the build artefacts once mongod no longer uses it. mongod resolves paths
# relative to its own working directory, and --fork moves it to /, so mongo-up
# hands every path to mongod as absolute.
MONGO_PORT      ?= 27018
MONGO_DBPATH    ?= $(BIN_DIR)/mongo/data
MONGO_LOG       ?= $(BIN_DIR)/mongo/mongod.log
MONGO_PIDFILE   ?= $(BIN_DIR)/mongo/mongod.pid
MONGO_URI       ?= mongodb://127.0.0.1:$(MONGO_PORT)/?replicaSet=ucs-test
FAILPOINTS      ?= 1
# Packages run one at a time: MongoDB has one server-wide failCommand fail
# point, and parallel packages that configure it can replace each other's.
INTEGRATION_FLAGS ?= -p 1

# True only while something listens on the local MongoDB port. bash opens the
# connection itself, so the probe needs no nc, lsof or mongosh.
mongo-listening := (exec 3<>"/dev/tcp/127.0.0.1/$(MONGO_PORT)") 2>/dev/null

# --------------------------------------------------------------- entrypoints --
# Discover each cmd/<name>/main.go entry point for release and debug builds.
CMD_SOURCES := $(sort $(wildcard cmd/*/main.go))
CMD_NAMES   := $(notdir $(patsubst cmd/%/main.go,%,$(CMD_SOURCES)))
BINARIES    := $(addprefix $(BIN_DIR)/,$(CMD_NAMES))

# --------------------------------------------------------------- documentation ---
# Docs-as-code toolchain (see docs/README.md). `make docs-install` puts the
# Python packages into $(VENV)/ at the repository root from the pins in
# tools/docs/requirements.txt, the Node packages into tools/docs/node_modules
# from the lockfile, and the Vale style pack into .vale/styles. Vale and
# lychee themselves come from the platform (brew install vale lychee); CI
# downloads the pinned releases.
PYTHON          ?= python3
VENV            := .venv
DOCS_TOOLS      := tools/docs
NODE_BIN        := $(DOCS_TOOLS)/node_modules/.bin
MARKDOWNLINT    := $(NODE_BIN)/markdownlint-cli2
PRETTIER        := $(NODE_BIN)/prettier
SPECTRAL        := $(NODE_BIN)/spectral
MKDOCS          := $(VENV)/bin/mkdocs
# Material 9.7 prints a notice about the next major version of MkDocs on every
# run. It is not a build warning; hiding it keeps the real output readable.
MKDOCS_ENV      := NO_MKDOCS_2_WARNING=1

# Everything prettier formats and checks; .prettierignore narrows it. The
# Markdown lychee checks (the globs reach lychee quoted, it expands them).
PRETTIER_FILES  := "**/*.md" "**/*.{yaml,yml}"
LYCHEE_FILES    := 'docs/**/*.md' $(wildcard *.md) 'cmd/**/*.md' test/README.md build/README.md api/README.md
# The prose Vale checks; .vale.ini limits the lint to the files in its scope.
VALE_ROOTS      := docs $(wildcard *.md)

# The CLI reference pages, generated from the help text of the real commands
# (scripts/genclidoc; `go generate ./internal/cli ./internal/server` runs the
# same generator). The gate configuration excludes them from the Markdown
# linters, so docs-cli-check proves two things itself: a fresh
# generation into a temporary directory matches the committed pages byte for
# byte, and the pages are prettier-clean.
GENCLIDOC       := $(GO) run ./scripts/genclidoc
CLI_DOCS        := docs/reference/cli/ucsd.md docs/reference/cli/ucsctl.md

# ------------------------------------------------------------------- targets ---
.PHONY: help
help: ## Show this help
	@printf '\033[1mUCS — Unified Configuration Service\033[0m\n\n'
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) \
		| awk -F':.*?## ' '{printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'
	@printf '\n  Variables: GO, VERSION, COMMIT, BUILD_DATE, BIN_DIR, PYTHON\n\n'

.PHONY: all
all: build ## Alias for build

.PHONY: build
build: $(BINARIES) ## Compile every cmd/<name> into $(BIN_DIR)

$(BIN_DIR):
	@mkdir -p $(BIN_DIR)

# Track inputs rather than the bin directory, whose mtime changes on relink.
GO_SOURCES := $(shell find . \
 -type d \( -name .git -o -name bin -o -name tmp -o -name .tmp -o -name temp -o -name .cache -o -name .venv -o -name node_modules -o -path ./tools/strata \) -prune -o \
 -type f -name '*.go' -print)
$(BINARIES): $(BIN_DIR)/%: $(GO_SOURCES) go.mod go.sum Makefile | $(BIN_DIR)
	@echo "==> building $*"
	@$(GO) build $(GOFLAGS) $(BUILD_FLAGS) -ldflags '$(LDFLAGS)' -o $@ ./cmd/$*

.PHONY: debug
debug: ## Build Delve-ready command binaries in $(DEBUG_DIR)
	@mkdir -p $(DEBUG_DIR)
	@$(GO) build $(GOFLAGS) -trimpath=false -gcflags='all=-N -l' \
		-ldflags '$(BUILDINFO_LDFLAGS)' -o $(DEBUG_DIR)/ $(addprefix ./cmd/,$(CMD_NAMES))

.PHONY: test
test: ## Run the unit suite (no MongoDB cluster required)
	@$(GO) test $(GOFLAGS) $(TEST_FLAGS) ./...

.PHONY: test-race
test-race: ## Run the unit suite with the race detector
	@$(GO) test $(GOFLAGS) -race $(TEST_FLAGS) ./...

.PHONY: test-integration
test-integration: ## Run the full suite against the test replica set (see test/README.md)
	@UCS_TEST_MONGO_URI='$(MONGO_URI)' UCS_TEST_MONGO_FAILPOINTS=$(FAILPOINTS) \
		$(GO) test $(GOFLAGS) $(INTEGRATION_FLAGS) $(TEST_FLAGS) ./...

.PHONY: mongo-up
mongo-up: ## Start a local replica-set mongod on 127.0.0.1:$(MONGO_PORT) for the integration tests
	@mongod="$$(brew --prefix mongodb-community@8.0 2>/dev/null)/bin/mongod"; \
	if ! [ -x "$$mongod" ]; then mongod="$$(command -v mongod 2>/dev/null)"; fi; \
	if [ -z "$$mongod" ]; then \
		echo "mongod not found: install it (brew install mongodb-community@8.0) or put it on PATH" >&2; exit 1; \
	fi; \
	if $(mongo-listening); then \
		echo "127.0.0.1:$(MONGO_PORT) is already in use; refusing to start another mongod. Stop it first or choose another MONGO_PORT." >&2; exit 1; \
	fi; \
	mkdir -p "$(abspath $(MONGO_DBPATH))" "$(abspath $(dir $(MONGO_LOG)))"; \
	"$$mongod" --replSet ucs-test --bind_ip localhost --port $(MONGO_PORT) \
		--setParameter enableTestCommands=1 --dbpath "$(abspath $(MONGO_DBPATH))" \
		--logpath "$(abspath $(MONGO_LOG))" --pidfilepath "$(abspath $(MONGO_PIDFILE))" --fork
	@echo "==> mongod listens on 127.0.0.1:$(MONGO_PORT); the replica set initiates on the first test run"

.PHONY: mongo-down
mongo-down: ## Stop the mongod listening on 127.0.0.1:$(MONGO_PORT)
	@if ! $(mongo-listening); then \
		echo "==> nothing listens on 127.0.0.1:$(MONGO_PORT)"; exit 0; \
	fi; \
	$(GO) run ./test/mongoshutdown 127.0.0.1:$(MONGO_PORT) || exit $$?; \
	for _ in $$(seq 1 100); do \
		if ! $(mongo-listening); then echo "==> mongod stopped"; exit 0; fi; \
		sleep 0.1; \
	done; echo "mongod still listens on 127.0.0.1:$(MONGO_PORT) after 10 seconds" >&2; exit 1

.PHONY: cover
cover: ## Write a coverage profile to $(COVERAGE_FILE) and print a summary
	@mkdir -p $(BIN_DIR)
	@$(GO) test $(GOFLAGS) $(TEST_FLAGS) -coverprofile=$(COVERAGE_FILE) -covermode=atomic ./...
	@$(GO) tool cover -func=$(COVERAGE_FILE) | tail -n 1

.PHONY: cover-html
cover-html: cover ## Render the coverage profile in a browser
	@$(GO) tool cover -html=$(COVERAGE_FILE)

.PHONY: fmt
fmt: ## Format the tree in place with gofumpt, then goimports
	@$(GOFUMPT) -w .
	@$(GOIMPORTS) -w .

.PHONY: fmt-check
fmt-check: ## Fail if any file needs gofumpt or goimports (no files modified)
	@out="$$($(GOFUMPT) -l . && $(GOIMPORTS) -l .)"; status=$$?; \
	if [ $$status -ne 0 ]; then exit $$status; fi; \
	if [ -n "$$out" ]; then \
		echo "gofumpt or goimports required on:"; echo "$$out"; exit 1; \
	fi
	@echo "==> gofumpt and goimports clean"

.PHONY: lint
lint: ## Run golangci-lint with the linters and formatters in .golangci.yml
	@$(GOLANGCI) run ./...

.PHONY: lint-fix
lint-fix: ## Apply the fixes golangci-lint can make on its own
	@$(GOLANGCI) run --fix ./...

.PHONY: vet
vet: ## Run go vet
	@$(GO) vet ./...

.PHONY: tidy
tidy: ## Sync go.mod / go.sum
	@$(GO) mod tidy
	@$(GO) mod verify

.PHONY: check
check: fmt-check vet lint test-race ## Full local gate: fmt-check + vet + lint + race tests (CI runs the same)

.PHONY: verify
verify: ## Fail unless go.mod/go.sum are already tidy (no files modified)
	@$(GO) mod tidy -diff
	@$(GO) mod verify

# The docs-* targets run the tools that `make docs-install` put in place, so
# each one depends on this guard instead of failing with "command not found".
.PHONY: docs-tools
docs-tools:
	@for tool in $(MKDOCS) $(MARKDOWNLINT) $(PRETTIER) $(SPECTRAL); do \
		if [ ! -x "$$tool" ]; then echo "$$tool is missing: run make docs-install" >&2; exit 1; fi; \
	done
	@for tool in vale lychee; do \
		if ! command -v "$$tool" >/dev/null 2>&1; then \
			echo "$$tool is not on PATH: install it (brew install $$tool)" >&2; exit 1; \
		fi; \
	done

.PHONY: docs-install
docs-install: ## Install the docs toolchain: $(VENV)/, tools/docs/node_modules, Vale styles
	@if [ ! -x $(VENV)/bin/python ]; then \
		echo "==> creating $(VENV) with $$($(PYTHON) --version 2>&1)"; \
		$(PYTHON) -m venv $(VENV); \
	fi
	$(VENV)/bin/python -m pip install --disable-pip-version-check -r $(DOCS_TOOLS)/requirements.txt
	npm ci --prefix $(DOCS_TOOLS)
	vale sync

.PHONY: docs-format
docs-format: docs-tools ## Apply prettier and the markdownlint fixes to the Markdown and YAML files
	@$(PRETTIER) --write $(PRETTIER_FILES)
	@$(MARKDOWNLINT) --fix

.PHONY: docs-lint
docs-lint: docs-tools ## Lint the docs: markdownlint, prettier --check, vale at error level
	@$(MARKDOWNLINT)
	@$(PRETTIER) --check $(PRETTIER_FILES)
	@vale --minAlertLevel error $(VALE_ROOTS)

.PHONY: docs-link-check
docs-link-check: docs-tools ## Check local links and fragments of the docs Markdown (lychee, offline)
	@lychee $(LYCHEE_FILES)

.PHONY: docs-api-lint
docs-api-lint: docs-tools ## Lint api/openapi.yaml with spectral (.spectral.yaml)
	@$(SPECTRAL) lint api/openapi.yaml --ruleset .spectral.yaml

.PHONY: docs-generate
docs-generate: ## Regenerate the CLI reference pages from the help text of the commands
	@$(GENCLIDOC)

.PHONY: docs-cli-check
docs-cli-check: docs-tools ## Fail unless the CLI reference pages match a fresh generation and are prettier-clean (no files modified)
	@tmp="$$(mktemp -d)"; trap 'rm -rf "$$tmp"' EXIT; \
	$(GENCLIDOC) -out "$$tmp" || exit $$?; \
	for page in $(CLI_DOCS); do \
		generated="$$tmp/$$(basename "$$page")"; \
		if ! cmp -s "$$page" "$$generated"; then \
			echo "$$page is out of date: run make docs-generate and commit the result" >&2; \
			diff -u "$$page" "$$generated" >&2; exit 1; \
		fi; \
	done
	@$(PRETTIER) --check --ignore-path /dev/null $(CLI_DOCS)
	@echo "==> CLI reference pages match the generator and are prettier-clean"

.PHONY: docs-build
docs-build: docs-tools ## Build the site into site/ (mkdocs build --strict: every warning fails)
	@$(MKDOCS_ENV) $(MKDOCS) build --strict --clean

.PHONY: docs-serve
docs-serve: docs-tools ## Preview the site with live reload on http://127.0.0.1:8000
	@$(MKDOCS_ENV) $(MKDOCS) serve

.PHONY: docs-check
docs-check: docs-lint docs-link-check docs-api-lint docs-cli-check docs-build ## Full docs gate: docs-lint + docs-link-check + docs-api-lint + docs-cli-check + docs-build

.PHONY: clean
clean: ## Remove build artefacts
	@if $(mongo-listening); then \
		echo "==> keeping $(BIN_DIR)/mongo: mongod still uses it (run make mongo-down first)"; \
		find $(BIN_DIR) -mindepth 1 -maxdepth 1 ! -name mongo -exec rm -rf {} +; \
	else \
		rm -rf $(BIN_DIR); \
	fi
	@rm -f $(COVERPROFILE)
	@$(GO) clean -testcache

.PHONY: run-example
run-example: ## Parse the checkout fixture through the source reader
	@$(GO) test ./source -run TestCheckout -v
