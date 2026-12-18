# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

REPO_ROOT ?= $(shell git rev-parse --show-toplevel)
LOCALBIN ?= $(CURDIR)/bin

# Go tool install location (GOPATH/bin, unless GOBIN is set); matches
# agent/Makefile and cli/Makefile so the shared golangci.mk macro installs and
# finds the same binary. Module-local tools (controller-gen) use LOCALBIN
# directly instead, via an explicit GOBIN= prefix on their own `go install`.
GOBIN ?= $(shell go env GOBIN)
ifeq (,$(GOBIN))
GOBIN = $(shell go env GOPATH)/bin
endif

CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
SETUP_ENVTEST ?= $(LOCALBIN)/setup-envtest
# CONTROLLER_TOOLS_VERSION, SETUP_ENVTEST_VERSION and ENVTEST_K8S_VERSION come
# from make/tool-versions.mk, which owns them for this tree and for
# cluster-service/.
include ../../make/tool-versions.mk

.DEFAULT_GOAL := help
.PHONY: help test setup-envtest test-envtest controller-gen generate manifests generate-check

help: ## Show the available targets.
	@echo "Usage: make <target>"
	@awk 'BEGIN { FS = ":.*## " } /^[a-z][a-z0-9-]*:.*## / { printf "  %-18s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)
	@echo

test: ## Run unit tests for this package (also covered by controller `make test`).
	go test $(GO_TEST_FLAGS) ./...

setup-envtest: ## Install the pinned setup-envtest binary and the Kubernetes assets it selects.
	@mkdir -p "$(LOCALBIN)"
	@GOBIN="$(LOCALBIN)" go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(SETUP_ENVTEST_VERSION)
	@"$(SETUP_ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" >/dev/null

test-envtest: setup-envtest ## Run the controller tests against a real API server (envtest).
	KUBEBUILDER_ASSETS="$$("$(SETUP_ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" \
		go test $(GO_TEST_FLAGS) -count=1 ./controllers/...

controller-gen: ## Install the pinned controller-gen binary.
	@if [ "$$($(CONTROLLER_GEN) --version 2>/dev/null)" != "Version: $(CONTROLLER_TOOLS_VERSION)" ]; then \
		mkdir -p "$(LOCALBIN)"; \
		GOBIN="$(LOCALBIN)" go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION); \
	fi

generate: controller-gen ## Generate DeepCopy implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./api/..."

manifests: controller-gen ## Generate CRDs from the API types.
	"$(CONTROLLER_GEN)" \
		crd:crdVersions=v1,headerFile="hack/boilerplate.yaml.txt" \
		paths="./api/..." \
		output:crd:artifacts:config=config/crd/bases

generate-check: generate manifests ## Verify generated code and CRDs are current.
	@git diff --exit-code -- api/v1alpha1/zz_generated.deepcopy.go config/crd
	@# git diff says nothing about a path git is not tracking, so a newly
	@# generated file would otherwise pass while never being committed. Same
	@# guard as Makefile's licences-check.
	@untracked=$$(git ls-files --others --exclude-standard -- api/v1alpha1/zz_generated.deepcopy.go config/crd); \
	 [ -z "$$untracked" ] \
		|| { echo "ERROR: generated files are not tracked. Run 'make generate manifests' and commit them:"; printf '%s\n' "$$untracked" | sed 's/^/    /'; exit 1; }
