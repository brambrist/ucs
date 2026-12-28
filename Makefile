# Unified Configuration Service (UCS)
#
# Usage:
#   make            # show help
#   make check      # fmt-check + vet + race tests (what CI should run)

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

# --------------------------------------------------------------- entrypoints --
# Discover each cmd/<name>/main.go entry point for release and debug builds.
CMD_SOURCES := $(sort $(wildcard cmd/*/main.go))
CMD_NAMES   := $(notdir $(patsubst cmd/%/main.go,%,$(CMD_SOURCES)))
BINARIES    := $(addprefix $(BIN_DIR)/,$(CMD_NAMES))

# ------------------------------------------------------------------- targets ---
.PHONY: help
help: ## Show this help
	@printf '\033[1mUCS — Unified Configuration Service\033[0m\n\n'
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) \
		| awk -F':.*?## ' '{printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'
	@printf '\n  Variables: GO, VERSION, COMMIT, BUILD_DATE, BIN_DIR\n\n'

.PHONY: all
all: build ## Alias for build

.PHONY: build
build: $(BINARIES) ## Compile every cmd/<name> into $(BIN_DIR)

$(BIN_DIR):
	@mkdir -p $(BIN_DIR)

# One explicit phony rule per command (make skips implicit-rule search for
# phony targets), so every release build relinks. The Go build cache keeps
# that cheap, and VERSION / COMMIT / BUILD_DATE are not files make can track.
define binary_rule
.PHONY: $(1)
$(1): $(BIN_DIR)
	@echo "==> building $(notdir $(1))"
	@$(GO) build $(GOFLAGS) $(BUILD_FLAGS) -ldflags '$(LDFLAGS)' -o $(1) ./cmd/$(notdir $(1))
endef
$(foreach binary,$(BINARIES),$(eval $(call binary_rule,$(binary))))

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

.PHONY: cover
cover: ## Write a coverage profile to $(COVERAGE_FILE) and print a summary
	@mkdir -p $(BIN_DIR)
	@$(GO) test $(GOFLAGS) $(TEST_FLAGS) -coverprofile=$(COVERAGE_FILE) -covermode=atomic ./...
	@$(GO) tool cover -func=$(COVERAGE_FILE) | tail -n 1

.PHONY: cover-html
cover-html: cover ## Render the coverage profile in a browser
	@$(GO) tool cover -html=$(COVERAGE_FILE)

.PHONY: fmt
fmt: ## Format the tree in place
	@gofmt -s -w .

.PHONY: fmt-check
fmt-check: ## Fail if any file needs gofmt
	@out="$$(gofmt -s -l . )"; \
	if [ -n "$$out" ]; then \
		echo "gofmt required on:"; echo "$$out"; exit 1; \
	fi
	@echo "==> gofmt clean"

.PHONY: vet
vet: ## Run go vet
	@$(GO) vet ./...

.PHONY: tidy
tidy: ## Sync go.mod / go.sum
	@$(GO) mod tidy
	@$(GO) mod verify

.PHONY: check
check: fmt-check vet test-race ## Full local gate: fmt-check + vet + race tests

.PHONY: verify
verify: ## Fail unless go.mod/go.sum are already tidy (no files modified)
	@$(GO) mod tidy -diff
	@$(GO) mod verify

.PHONY: clean
clean: ## Remove build artefacts
	@rm -rf $(BIN_DIR)
	@rm -f $(COVERPROFILE)
	@$(GO) clean -testcache

.PHONY: run-example
run-example: ## Parse the checkout fixture through the source reader
	@$(GO) test ./source -run TestCheckout -v
