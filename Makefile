# codeq build automation.
#
# `make ci` is the single gate for PRs. Everything CI checks is
# reachable from here so contributors can reproduce results locally.

SHELL          := /usr/bin/env bash
GO             := go
GOFLAGS        ?=
PKGS           := ./...
COVER_PROFILE  := coverage.out
COVER_HTML     := coverage.html
BIN_DIR        := bin
# Build identity of both binaries (internal/buildinfo): the server reports it
# on GET /version and the CLI in `codeq version`. `make build VERSION=1.2.3`
# sets the version; without VERSION it comes from `git describe`. VERSION gets
# no default of its own: `make changelog-release` has to be told one.
BUILD_VERSION   = $(or $(VERSION),$(shell git describe --tags --match 'v[0-9]*' --always --dirty 2>/dev/null | sed 's/^v//'))
COMMIT         ?= $(shell git rev-parse HEAD 2>/dev/null)
BUILT_AT       ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS        ?= -s -w -X main.version=$(BUILD_VERSION) -X main.commit=$(COMMIT) -X main.builtAt=$(BUILT_AT)
BUILD_TAGS     ?=
# Performance scenarios (internal/bench and the raft bench/profile tests) are
# behind this tag so a plain `go test ./...` never runs them.
BENCH_TAG      := bench
BASE_REV       ?= origin/main

GOLANGCI_LINT_VERSION    := v2.12.2
GOVULNCHECK_VERSION      := v1.1.4
GOSEC_VERSION            := v2.28.0
GO_TEST_COVERAGE_VERSION := v2.11.4
ACTIONLINT_VERSION       := v1.7.12
BUF_VERSION              := v1.76.0
PROTOC_GEN_GO_VERSION    := v1.36.12
PROTOC_GEN_GO_GRPC_VERSION := v1.6.2
OASDIFF_VERSION          := v1.46.0
# golang.org/x/exp has no releases: this is the commit of its apidiff.
APIDIFF_VERSION          := v0.0.0-20261221221335-b60be12c2001
KIND_VERSION             := v0.33.0

TOOL_BIN := $(CURDIR)/$(BIN_DIR)/tools
# Analyzers refuse code newer than the Go that built them, so the pinned
# tools are compiled with the repository toolchain, not the system one.
TOOL_GO  := GOTOOLCHAIN=go$(shell cat .go-version) GOBIN=$(TOOL_BIN) $(GO)
export PATH := $(TOOL_BIN):$(PATH)

.DEFAULT_GOAL := help

.PHONY: help
help: ## Print this help.
	@awk 'BEGIN {FS = ":.*##"; printf "Targets:\n"} \
	      /^[a-zA-Z_-]+:.*##/ {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}' \
	      $(MAKEFILE_LIST)

##@ Build

.PHONY: build
build: build-server build-cli ## Build all binaries into ./bin

.PHONY: build-server
build-server: ## Build the server binary.
	@mkdir -p $(BIN_DIR)
	$(GO) build $(GOFLAGS) -tags "$(BUILD_TAGS)" -ldflags "$(LDFLAGS)" \
		-o $(BIN_DIR)/codeq-server ./cmd/server

.PHONY: build-cli
build-cli: ## Build the CLI binary.
	@mkdir -p $(BIN_DIR)
	$(GO) build $(GOFLAGS) -tags "$(BUILD_TAGS)" -ldflags "$(LDFLAGS)" \
		-o $(BIN_DIR)/codeq ./cmd/codeq

.PHONY: install
install: ## Install both binaries into $$GOBIN.
	$(GO) install $(GOFLAGS) -tags "$(BUILD_TAGS)" -ldflags "$(LDFLAGS)" \
		./cmd/server ./cmd/codeq

##@ Quality

.PHONY: fmt
fmt: tools-lint ## Format code (gofumpt + gci + goimports); generated files are left alone.
	@golangci-lint fmt $(PKGS)

.PHONY: vet
vet: ## Run go vet, including the tagged performance, fault-injection, upgrade, chart and browser tests.
	$(GO) vet -tags=$(BENCH_TAG),$(CHAOS_TAG),$(UPGRADE_TAG),$(HELM_TAG),$(BROWSER_TAG) $(PKGS)

# Linters with no finding anywhere in the repository. They are enforced on
# every line, not only on new ones, so a clean category cannot regress. Add a
# linter here in the PR that takes its count to zero.
ZERO_LINTERS := bodyclose,copyloopvar,depguard,errcheck,errorlint,exhaustive,gocritic,govet,ineffassign,intrange,misspell,nakedret,nilerr,nolintlint,perfsprint,prealloc,sloglint,staticcheck,thelper,unconvert,unparam,unused,usestdlibvars,usetesting,whitespace

.PHONY: lint lint-zero lint-audit
lint: tools-lint lint-zero ## Reject new lint findings, and any finding of a clean linter.
	@golangci-lint run --timeout=5m --new-from-rev=$(BASE_REV) $(PKGS)

lint-zero: tools-lint ## Reject any finding of the linters that are clean repository-wide.
	@golangci-lint run --timeout=5m --enable-only $(ZERO_LINTERS) $(PKGS)
	@golangci-lint fmt --diff $(PKGS) | (! grep -q .) || (echo "run 'make fmt'" && exit 1)

lint-audit: tools-lint ## Report the complete pre-existing lint inventory.
	@golangci-lint run --timeout=5m --issues-exit-code=0 $(PKGS)

# gh-aw generates the lock files and the maintenance workflow; what they hold is
# not ours to fix. actionlint passes the shell of a workflow to shellcheck.
WORKFLOWS     := $(filter-out %.lock.yml %/agentics-maintenance.yml,$(wildcard .github/workflows/*.yml))
SHELL_SCRIPTS := install.sh $(wildcard scripts/*.sh scripts/*/*.sh internal/tools/release/testdata/bin/*)

.PHONY: lint-workflows
lint-workflows: $(TOOL_BIN)/actionlint ## Check the workflows and the shell scripts (needs shellcheck).
	@command -v shellcheck >/dev/null || { echo "shellcheck is not installed (https://www.shellcheck.net)" >&2; exit 1; }
	@actionlint $(WORKFLOWS)
	@shellcheck $(SHELL_SCRIPTS)

##@ Test

.PHONY: test
test: ## Run unit tests with race detector.
	$(GO) test -short -race -shuffle=on -count=1 -timeout=25m \
		-coverprofile=$(COVER_PROFILE) -covermode=atomic $(PKGS)

.PHONY: test-short fuzz tenant-fuzz tenant-mutation
test-short: ## Run short unit tests (no race, faster local loop).
	$(GO) test -short -count=1 -timeout=5m $(PKGS)

# How long `make fuzz` gives each target.
FUZZ_TIME ?= 10s

fuzz: ## Fuzz every fuzz target of the module for FUZZ_TIME each (default 10s).
	GO="$(GO)" scripts/fuzz.sh $(FUZZ_TIME)

tenant-fuzz: ## Fuzz canonical and legacy tenant claim resolution.
	$(GO) test ./internal/authclaims -run '^$$' -fuzz '^FuzzResolveTenantID$$' -fuzztime=10s

tenant-mutation: ## Mutation-test the tenant claim security boundary.
	$(GO) run github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0 unleash ./internal/authclaims --workers=2 --threshold-efficacy=80 --threshold-mcover=80

.PHONY: test-integration
test-integration: ## Run only the end-to-end packages (real HTTP, gRPC, Pebble and Raft).
	$(GO) test -race -count=1 -timeout=25m \
		./internal/bootstrap/server/... ./pkg/adminclient/... ./pkg/producerclient/... ./pkg/workerclient/... ./examples/...

.PHONY: test-npm
test-npm: ## Run the tests of the npm package (needs Node.js 18 or newer).
	node --test npm/test/postinstall.test.js

.PHONY: cover cover-check
cover: test cover-check ## Run tests and enforce coverage thresholds.

cover-check: tools-cover ## Enforce thresholds against an existing coverage profile.
	@go-test-coverage --config .testcoverage.yml

.PHONY: cover-html
cover-html: test ## Open the coverage report in a browser.
	$(GO) tool cover -html=$(COVER_PROFILE) -o $(COVER_HTML)
	@echo "wrote $(COVER_HTML)"

.PHONY: bench
bench: ## Run benchmarks.
	$(GO) test -tags=$(BENCH_TAG) -run=^$$ -bench=. -benchmem -timeout=30m $(PKGS)

##@ Protobuf

.PHONY: proto proto-check proto-breaking
proto: tools-proto ## Regenerate the gRPC stubs from the .proto files.
	@buf generate

proto-check: proto ## Fail when the checked-in stubs differ from the .proto files.
	@git diff --exit-code -- '*.pb.go'

proto-breaking: $(TOOL_BIN)/buf ## Fail when the .proto files break a client of the last release (needs the release tags).
	@scripts/proto-breaking.sh

##@ Security

.PHONY: sec vuln gosec
sec: vuln gosec ## Run security scanners (govulncheck + gosec).

vuln: $(TOOL_BIN)/govulncheck ## Report known vulnerabilities reachable from the code.
	@govulncheck $(PKGS)

gosec: $(TOOL_BIN)/gosec ## Reject unsuppressed medium/high gosec findings.
	@gosec -quiet -track-suppressions -nosec-require-justification \
		-nosec-require-rules -severity=medium -confidence=medium $(PKGS)

##@ Changelog

.PHONY: changelog-check changelog-release
changelog-check: ## Validate the fragments in changelog.d.
	@$(GO) run ./internal/tools/changelog check

changelog-release: ## Move the fragments into CHANGELOG.md and UPGRADING.md, and set the chart's version (VERSION=x.y.z).
	@test -n "$(VERSION)" || { echo "usage: make changelog-release VERSION=x.y.z" >&2; exit 2; }
	@$(GO) run ./internal/tools/changelog release "$(VERSION)"

# The tests come first: they show that the tool still finds what breaks a client.
.PHONY: api-check
api-check: $(TOOL_BIN)/oasdiff ## Check that the changelog announces what breaks clients of the HTTP API (needs the release tags).
	@$(GO) test -count=1 ./internal/tools/changelog -oasdiff=$(TOOL_BIN)/oasdiff
	@scripts/api-check.sh

.PHONY: go-api-check
go-api-check: $(TOOL_BIN)/apidiff ## Fail when a program that builds with the last release would not build with pkg/ now (needs the release tags).
	@scripts/go-api-check.sh

##@ CI

.PHONY: ci
ci: tidy-check changelog-check api-check go-api-check vet lint test cover-check sec ## Full PR gate.

##@ Tooling

.PHONY: tools
tools: tools-lint tools-cover tools-sec tools-proto $(TOOL_BIN)/actionlint $(TOOL_BIN)/oasdiff $(TOOL_BIN)/apidiff ## Install all dev tools.

.PHONY: tools-lint
tools-lint: $(TOOL_BIN)/golangci-lint

.PHONY: tools-cover
tools-cover: $(TOOL_BIN)/go-test-coverage

.PHONY: tools-proto
tools-proto: $(TOOL_BIN)/buf $(TOOL_BIN)/protoc-gen-go $(TOOL_BIN)/protoc-gen-go-grpc

.PHONY: tools-sec
tools-sec: $(TOOL_BIN)/govulncheck $(TOOL_BIN)/gosec

$(TOOL_BIN)/golangci-lint:
	@mkdir -p $(TOOL_BIN)
	$(TOOL_GO) install \
		github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

$(TOOL_BIN)/govulncheck:
	@mkdir -p $(TOOL_BIN)
	$(TOOL_GO) install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)

$(TOOL_BIN)/gosec:
	@mkdir -p $(TOOL_BIN)
	$(TOOL_GO) install github.com/securego/gosec/v2/cmd/gosec@$(GOSEC_VERSION)

$(TOOL_BIN)/go-test-coverage:
	@mkdir -p $(TOOL_BIN)
	$(TOOL_GO) install \
		github.com/vladopajic/go-test-coverage/v2@$(GO_TEST_COVERAGE_VERSION)

$(TOOL_BIN)/actionlint:
	@mkdir -p $(TOOL_BIN)
	$(TOOL_GO) install github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)

$(TOOL_BIN)/buf:
	@mkdir -p $(TOOL_BIN)
	$(TOOL_GO) install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)

$(TOOL_BIN)/protoc-gen-go:
	@mkdir -p $(TOOL_BIN)
	$(TOOL_GO) install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)

$(TOOL_BIN)/protoc-gen-go-grpc:
	@mkdir -p $(TOOL_BIN)
	$(TOOL_GO) install \
		google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)

$(TOOL_BIN)/oasdiff:
	@mkdir -p $(TOOL_BIN)
	$(TOOL_GO) install github.com/oasdiff/oasdiff@$(OASDIFF_VERSION)

$(TOOL_BIN)/apidiff:
	@mkdir -p $(TOOL_BIN)
	$(TOOL_GO) install golang.org/x/exp/cmd/apidiff@$(APIDIFF_VERSION)

$(TOOL_BIN)/kind:
	@mkdir -p $(TOOL_BIN)
	$(TOOL_GO) install sigs.k8s.io/kind@$(KIND_VERSION)

##@ Housekeeping

.PHONY: tidy
tidy: ## go mod tidy.
	$(GO) mod tidy

.PHONY: tidy-check
tidy-check: ## Fail when go.mod or go.sum differ from go mod tidy.
	$(GO) mod tidy -diff

.PHONY: clean
clean: ## Remove build artifacts and coverage outputs.
	rm -rf $(BIN_DIR) $(COVER_PROFILE) $(COVER_HTML)

##@ Fault injection

# The scenarios of internal/chaos start real server processes, so they are
# behind this tag and a plain `go test ./...` never runs them.
CHAOS_TAG  := chaos
# Extra flags for the scenarios, e.g. CHAOS_ARGS='-chaos.seed=7 -run KillLeader'.
CHAOS_ARGS ?=

.PHONY: test-chaos test-chaos-long
test-chaos: ## Run the fault-injection scenarios on three-node clusters (short set; docs/resilience.md).
	$(GO) test -tags=$(CHAOS_TAG) -count=1 -timeout=25m -v ./internal/chaos/ $(CHAOS_ARGS)

test-chaos-long: ## Run the fault-injection scenarios with five minutes of faults each.
	$(GO) test -tags=$(CHAOS_TAG) -count=1 -timeout=180m -v ./internal/chaos/ -chaos.duration=5m $(CHAOS_ARGS)

# How long the soak runs, and how long each of its rounds injects faults.
SOAK       ?= 2h
SOAK_ROUND ?= 10m

.PHONY: test-chaos-soak
test-chaos-soak: ## Run rounds of random faults for SOAK (default 2h), each round for SOAK_ROUND on a new cluster.
	$(GO) test -tags=$(CHAOS_TAG) -count=1 -timeout=0 -v ./internal/chaos/ -run '^TestChaos_Soak$$' \
		-chaos.soak=$(SOAK) -chaos.duration=$(SOAK_ROUND) $(CHAOS_ARGS)

##@ Upgrades

# The upgrade scenarios run on the harness of internal/chaos and also build the
# server of the previous release from its tag, so they have a tag of their own.
UPGRADE_TAG := upgrade

.PHONY: test-upgrade
test-upgrade: ## Upgrade a three-node cluster from the previous release, and roll one back (docs/upgrading.md).
	$(GO) test -tags=$(CHAOS_TAG),$(UPGRADE_TAG) -count=1 -timeout=20m -v -run '^TestUpgrade_' ./internal/chaos/ $(CHAOS_ARGS)

##@ Helm chart

# The scenarios of internal/charttest build server images and run them in a
# Kubernetes cluster of their own, so they are behind this tag.
HELM_TAG  := helm
# Extra flags for the scenarios, e.g. HELM_ARGS='-run Move -kind.keep'.
HELM_ARGS ?=

.PHONY: lint-helm test-helm
# values.yaml leaves the identity provider of the producers to the operator, and the
# chart installs nothing without one.
lint-helm: ## Lint and render the Helm chart with each of its value files (needs helm).
	@for values in helm/codeq/values*.yaml; do \
		echo "$$values"; \
		set -- helm/codeq --values "$$values" --set config.identityServiceUrl=https://issuer.example.com; \
		helm lint --strict --quiet "$$@" && \
		helm template codeq "$$@" >/dev/null || exit 1; \
	done

test-helm: $(TOOL_BIN)/kind ## Install, upgrade and move the Helm chart in a kind cluster (needs Docker, helm and kubectl).
	$(GO) test -tags=$(HELM_TAG) -count=1 -timeout=20m -v ./internal/charttest/ $(HELM_ARGS)

##@ Alert rules

# promtool cannot be installed with "go install", so it comes from the image that
# the local development stack runs.
PROMETHEUS_IMAGE = $(shell sed -n 's/^ *image: \(prom\/prometheus:.*\)$$/\1/p' deploy/docker-compose/local-dev/compose.yaml)

.PHONY: test-alerts
test-alerts: ## Test when each Prometheus alert fires and when it does not (needs Docker).
	@docker run --rm --network none --entrypoint promtool \
		--volume "$(CURDIR)/deploy/observability:/rules:ro" \
		$(PROMETHEUS_IMAGE) test rules /rules/alerting-rules.test.yml

##@ Web console

# These tests open the web console in a headless browser, so they are behind this
# tag. CODEQ_BROWSER names the program if it is not found by itself, and
# CODEQ_PICTURES a directory for a picture of every view.
BROWSER_TAG  := browser
# Extra flags for the tests, e.g. BROWSER_ARGS='-run FitsTheScreen'.
BROWSER_ARGS ?=

.PHONY: test-browser
test-browser: ## Open the web console in a headless browser (needs Chrome or Chromium; docs/console.md).
	$(GO) test -tags=$(BROWSER_TAG) -count=1 -timeout=15m -v -run '^TestConsole' ./internal/bootstrap/server/ $(BROWSER_ARGS)
