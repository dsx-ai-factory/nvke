# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

##@ Help

.PHONY: help
help: ## Show the available targets.
	@awk 'BEGIN { FS = ":.*## " } \
		/^##@ / { printf "\n%s\n", substr($$0, 5) } \
		/^[a-z][a-z0-9-]*:.*## / { printf "  %-22s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)
	@echo

GO ?= go

# NFPM_VERSION comes from make/tool-versions.mk, which owns it.
include ../../../make/tool-versions.mk

# Where the .deb is written. Required by `debs`.
OUT_DIR ?=

# The package version. Nothing is downloaded, so there is no upstream version to
# follow: bump this when the package's content changes.
# 0.1.0 holds the conntrack settings, the etcd directory and the masks.
DEB_VERSION ?= 0.1.0

BIN_DIR ?= $(CURDIR)/bin
NFPM_BIN := $(BIN_DIR)/nfpm-v$(NFPM_VERSION)/nfpm

##@ Build

# The package is architecture-independent (shell, unit and config files), so
# there is no ARCH.
.PHONY: debs
debs: check-deb-tools ## Build nvke-node-sysconfig_<version>_all.deb into OUT_DIR, plus a flat apt index.
	$(RM) "$(OUT_DIR)"/nvke-node-sysconfig_*_all.deb
	DEB_VERSION="$(DEB_VERSION)" NFPM_BIN="$(NFPM_BIN)" ./packaging/build-deb.sh "$(OUT_DIR)"
	@# Index everything in OUT_DIR: the other node packages share it.
	@cd "$(OUT_DIR)" && dpkg-scanpackages . /dev/null >Packages
	@echo "wrote $(OUT_DIR)/Packages"

.PHONY: nfpm
nfpm: $(NFPM_BIN) ## Build the pinned nfpm (goreleaser) into ./bin.

# nfpm is a build-host tool. Built without cgo it is static and runs on any
# Linux, including a NixOS guest without nix-ld, even with CC exported.
$(NFPM_BIN):
	@CGO_ENABLED=0 GOBIN=$(dir $(NFPM_BIN)) $(GO) install github.com/goreleaser/nfpm/v2/cmd/nfpm@v$(NFPM_VERSION)

##@ Checks

.PHONY: test
test: nfpm ## Build the package and inspect it. test/install.sh covers install and remove on a systemd host.
	NFPM_BIN="$(NFPM_BIN)" $(GO) test ./test/...

# Ubuntu release for test-container: 24.04 or 26.04.
UBUNTU ?= 24.04

.PHONY: test-container
test-container: nfpm ## Run test/install.sh in a disposable systemd container (needs Docker).
	@set -eu; d="$$(mktemp -d)"; trap 'rm -rf "$$d"' EXIT; \
	DEB_VERSION="$(DEB_VERSION)" NFPM_BIN="$(NFPM_BIN)" ./packaging/build-deb.sh "$$d"; \
	UBUNTU="$(UBUNTU)" ../test-harness/run-in-container.sh test/install.sh "$$d/nvke-node-sysconfig_$(DEB_VERSION)_all.deb"

.PHONY: clean
clean: ## Remove the built tools.
	$(RM) -r "$(BIN_DIR)"

.PHONY: check-deb-tools
check-deb-tools: $(NFPM_BIN) ## Fail early when the Debian packaging tools are missing.
	@set -eu; \
	if ! command -v dpkg-scanpackages >/dev/null 2>&1; then \
		echo "nvke-node-sysconfig: dpkg-scanpackages is required to index OUT_DIR." >&2; \
		echo "  install it with: apt install dpkg-dev" >&2; \
		exit 1; \
	fi
	@case "$(OUT_DIR)" in \
	  /*) ;; \
	  "") echo "nvke-node-sysconfig: OUT_DIR is required, as an absolute path." >&2; exit 1 ;; \
	  *) echo "nvke-node-sysconfig: OUT_DIR must be an absolute path, got '$(OUT_DIR)'." >&2; exit 1 ;; \
	esac
