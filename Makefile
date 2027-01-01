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
PKG             ?= feanor/ucs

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
build: ## Compile every package (no binary emitted when cmd/ is still empty)
ifeq ($(CMD_SOURCES),)
	@echo "==> no cmd/*/main.go yet; verifying all packages compile"
	@$(GO) build $(GOFLAGS) ./...
else
	@$(MAKE) $(BINARIES)
endif

$(BIN_DIR):
	@mkdir -p $(BIN_DIR)

GO_SOURCES := $(shell find . \
 -type d \( -name .git -o -name bin -o -name tmp -o -name .tmp -o -name temp -o -name .cache -o -path ./tools/strata \) -prune -o \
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
verify: tidy ## Confirm go.mod/go.sum are already tidy (no diff produced)
	@git diff --exit-code -- go.mod go.sum >/dev/null \
		|| { echo "go.mod/go.sum are out of date; run 'make tidy'"; exit 1; }

.PHONY: clean
clean: ## Remove build artefacts
	@rm -rf $(BIN_DIR)
	@rm -f $(COVERPROFILE)
	@$(GO) clean -testcache

.PHONY: run-example
run-example: ## Parse the checkout fixture through the source reader
	@$(GO) test ./source -run TestCheckout -v
