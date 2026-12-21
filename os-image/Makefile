# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# The licence header template lives once, at the repository root.
##@ Help

# Same awk as the sibling modules: sections come from ##@ lines and entries from
# the ## comment on each target, so the list is read from this file and cannot go
# stale.
.PHONY: help
help: ## Show the available targets.
	@awk 'BEGIN { FS = ":.*## " } \
		/^##@ / { printf "\n%s\n", substr($$0, 5) } \
		/^[a-z][a-z0-9-]*:.*## / { printf "  %-22s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)
	@echo

REPO_ROOT ?= $(shell git rev-parse --show-toplevel)

# Module-level targets, matching the other workspace members. The root Makefile
# builds nvke-os-image-check into the repository's bin/ as part of `make build`;
# this file is for working inside os-image/ alone, and it is what the Lint
# workflow invokes.
#
# Every dependency here is public, so these targets can run with GOWORK=off.

GO ?= go
BINARIES := nvke-os-image-check nvke-os nvke-os-node

# Go tool install location (GOPATH/bin, unless GOBIN is set); matches the
# sibling modules.
GOBIN ?= $(shell $(GO) env GOBIN)
ifeq (,$(GOBIN))
GOBIN = $(shell $(GO) env GOPATH)/bin
endif

# ADDLICENSE_VERSION comes from make/tool-versions.mk, which owns it.
include ../make/tool-versions.mk
# golangci-lint pin and bootstrap, shared with every other module.
include ../make/golangci.mk
include ../make/coverage.mk

# Version stamping, mirroring cli/Makefile.
#
# Every component is versioned by the repository's bare vX.Y.Z tags. --match
# is not optional: the repository also carries prefixed tags, and an unmatched
# describe returns whichever is nearest. The chain is the nearest v* tag, the
# commit, then v0.0.0 for a build outside a git checkout.
_CHECK_VERSION := $(shell git describe --tags --always --dirty --match 'v*' 2>/dev/null || echo "v0.0.0")
CHECK_VERSION ?= $(_CHECK_VERSION)

# "main", not the full import path. The variable lives in package main, and for
# that package the linker matches on the package NAME. Given the import path it
# finds no symbol and silently changes nothing -- no error, no warning, just a
# binary that still reports "dev". Hence the version assertion in `make build`.
CHECK_LDFLAGS := -X 'main.version=$(CHECK_VERSION)'

GO_TEST_FLAGS ?=

.PHONY: build compile test fmt lint license file-license-check clean boot-smoke run-vm

build: ## Build nvke-os-image-check, nvke-os and nvke-os-node into bin/.
	@# A wrong -X symbol is silently ignored by the linker, so the only way to
	@# know the stamping worked is to ask each binary. Cheap, and it fails loudly.
	@for b in $(BINARIES); do \
	  $(GO) build -ldflags "$(CHECK_LDFLAGS)" -o bin/$$b ./cmd/$$b || exit 1; \
	  out="$$(bin/$$b --version)" || { echo "ERROR: bin/$$b --version failed"; exit 1; }; \
	  case "$$out" in \
	    ""|*dev*|*unknown*|*v0.0.0*) \
	      echo "ERROR: $$b was built without version information: $$out"; \
	      echo "       The -X symbol in CHECK_LDFLAGS no longer matches the variable in cmd/$$b."; \
	      exit 1;; \
	    *) echo "  $$out";; \
	  esac; \
	done

compile: ## Type-check every package, including the ones with no binary.
	$(GO) build ./...

# nvke-os render builds debs with nfpm; its tests run this pinned build.
NFPM_BIN := $(CURDIR)/bin/nfpm-v$(NFPM_VERSION)/nfpm

test: test-qemu $(NFPM_BIN) ## Run this module's tests. (run by the merge gate)
	@$(COVERAGE_MKDIR)
	NFPM_BIN="$(NFPM_BIN)" $(GO) test $(GO_TEST_FLAGS) $(GO_COVER_FLAGS) ./...

.PHONY: nfpm
nfpm: $(NFPM_BIN) ## Build the pinned nfpm (goreleaser) into ./bin, for nvke-os render.

# Without cgo it is static, as the package Makefiles build it. A configured
# GOPROXY wins; Go's default becomes agent/Makefile's, which falls back to
# direct on any proxy error.
NFPM_GOPROXY = $(shell p=$$($(GO) env GOPROXY); [ "$$p" = "https://proxy.golang.org,direct" ] && p='https://proxy.golang.org|direct'; echo "$$p")
$(NFPM_BIN):
	@CGO_ENABLED=0 GOBIN=$(dir $(NFPM_BIN)) GOPROXY='$(NFPM_GOPROXY)' $(GO) install github.com/goreleaser/nfpm/v2/cmd/nfpm@v$(NFPM_VERSION)

fmt: ## Format the source with golangci-lint's formatters.
	@$(GOLANGCI_LINT_RUN) fmt ./...

lint: ## Run golangci-lint over this module. (run by the merge gate)
	@$(GOLANGCI_LINT_RUN) run --timeout 10m --max-same-issues 0 --max-issues-per-linter 0 ./...

license: ## Ensure license headers at code.
	$(GO) run github.com/google/addlicense@$(ADDLICENSE_VERSION) -f $(REPO_ROOT)/hack/license-header.tmpl -c "NVIDIA CORPORATION & AFFILIATES" .

file-license-check: license ## Verify all files have license headers.
	@if ! git diff --exit-code -- . > /dev/null 2>&1; then \
		echo "License headers are missing or outdated. Please run 'make license' locally and commit the changes."; \
		echo "Files with missing/outdated license headers:"; \
		git diff --name-only -- .; \
		exit 1; \
	fi

boot-smoke: ## Boot the packer/output qcow2 in QEMU and confirm cloud-init completes.
	./packer/scripts/boot-smoke.sh

run-vm: ## Boot a qcow2 and leave it running for interactive SSH. QCOW=path required; see the script header for OVMF_CODE/TPM.
	./packer/scripts/run-vm.sh

clean:
	rm -rf bin

.PHONY: notices
notices: ## Regenerate THIRD_PARTY_NOTICES.md for the os-image binaries.
	@# The tool and the script both live in controller/, a sibling of this
	@# module. `go-licenses`, not `bin/go-licenses`: the real rule's target is an
	@# absolute path, so a relative name does not match it.
	@#
	@# GOWORK is deliberately NOT set to off here, unlike the other targets in
	@# this file. os-image requires github.com/dsx-ai-factory/nvke/agent, which resolves
	@# only through the workspace; with the workspace off, go-licenses cannot
	@# load the module and fails before it collects anything.
	@$(MAKE) --no-print-directory -C ../controller go-licenses
	@MODULE_ROOT="$(CURDIR)" \
		OUTPUT="$(CURDIR)/THIRD_PARTY_NOTICES.md" \
		PACKAGES="./cmd/..." \
		GO_LICENSES="$(CURDIR)/../controller/bin/go-licenses" \
		bash ../controller/hack/generate-notices

.PHONY: notices-check
notices-check: ## Verify THIRD_PARTY_NOTICES.md is up to date. (advisory; not in the merge gate)
	@# git diff says nothing about an untracked path, so check tracking first --
	@# otherwise a deleted or never-committed notices file passes silently.
	@git ls-files --error-unmatch THIRD_PARTY_NOTICES.md > /dev/null 2>&1 \
		|| { echo "THIRD_PARTY_NOTICES.md is not tracked by git. Run 'make notices' and commit it."; exit 1; }
	@$(MAKE) --no-print-directory notices
	@if ! git diff --exit-code -- THIRD_PARTY_NOTICES.md > /dev/null 2>&1; then \
		echo "THIRD_PARTY_NOTICES.md is out of date. Please run 'make notices' locally and commit the changes."; \
		git diff --name-only -- THIRD_PARTY_NOTICES.md; \
		exit 1; \
	fi

.PHONY: image image-native test-qemu lock lock-check
ARCH ?= amd64
VARIANT ?= non-fde

image: ## Bake with native or Nix-path package builds (ARCH=amd64|arm64, VARIANT=fde|non-fde).
	@case "$(VARIANT)" in fde|non-fde) ;; *) echo "VARIANT must be fde or non-fde" >&2; exit 1 ;; esac
	$(MAKE) -C packer os-image-$(VARIANT) ARCH=$(ARCH)

image-native: ## Bake with native Linux KVM; fail if acceleration is unavailable.
	$(MAKE) image REQUIRE_ACCELERATION=1

##@ Release lock

SERIES ?= 26.04
# Built debs, as a bake leaves them; LOCK_ARCHS=amd64 relocks one architecture,
# and LOCK_SNAPSHOT moves the Ubuntu snapshot (a first lock needs it).
LOCK_DEBS ?= packer/artifacts
LOCK_ARCHS ?=
LOCK_SNAPSHOT ?=

lock: ## Resolve release/$(SERIES).yaml into its lock in the series' pinned ubuntu image (needs Docker and LOCK_DEBS).
	LOCK_SNAPSHOT=$(LOCK_SNAPSHOT) bash ./packer/scripts/lock.sh $(SERIES) lock $(LOCK_DEBS) $(LOCK_ARCHS)

lock-check: ## Fail unless release/$(SERIES).lock.yaml reproduces (same variables as lock).
	bash ./packer/scripts/lock.sh $(SERIES) check $(LOCK_DEBS) $(LOCK_ARCHS)

.PHONY: test-imds-guard
test-imds-guard: ## Exercise the metadata service guard, installed from the nvke-node-identity deb, in a systemd container (needs Docker; IMAGE=ubuntu:24.04 for the other series). Advisory, not in test.
	bash ./files/test/imds-guard-functional.sh

test-qemu: ## Test QEMU selection, the build entrypoint and both package-build drivers, without a VM.
	bash ./packer/scripts/qemu-arch-test.sh
	python3 ./packer/scripts/test_build_entrypoint.py
	python3 ./nix/test_build_packages.py
	python3 ./nix/test_build_packages_stock.py
