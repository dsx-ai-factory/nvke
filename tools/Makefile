# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

GO ?= go
GOTOOLCHAIN ?= go$(shell awk '/^go /{print $$2; exit}' $(CURDIR)/../go.work)
export GOTOOLCHAIN

GOBIN ?= $(shell $(GO) env GOBIN)
ifeq (,$(GOBIN))
GOBIN = $(shell $(GO) env GOPATH)/bin
endif

include ../make/tool-versions.mk
include ../make/golangci.mk

GO_TEST_FLAGS ?=

.PHONY: help license fmt vet lint test

##@ Help

help: ## Show the available targets.
	@awk 'BEGIN { FS = ":.*## " } \
		/^##@ / { printf "\n%s\n", substr($$0, 5) } \
		/^[a-z][a-z0-9-]*:.*## / { printf "  %-22s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)
	@echo

##@ Development

license: ## Add the repository's license header to source files.
	$(GO) run github.com/google/addlicense@$(ADDLICENSE_VERSION) -f ../hack/license-header.tmpl -c "NVIDIA CORPORATION & AFFILIATES" .

fmt: ## Format the source with golangci-lint's formatters.
	@$(GOLANGCI_LINT_RUN) fmt ./...

vet: ## Run go vet against code.
	$(GO) vet ./...

lint: ## Run golangci-lint over this module. (run by the merge gate)
	@$(GOLANGCI_LINT_RUN) run --timeout 10m

test: ## Compile and run any module tests.
	$(GO) test $(GO_TEST_FLAGS) ./...
