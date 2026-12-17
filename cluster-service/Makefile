# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

GO ?= go
GOTOOLCHAIN ?= go$(shell awk '/^go /{print $$2; exit}' $(CURDIR)/../go.work)
export GOTOOLCHAIN
BIN_DIR ?= $(CURDIR)/bin
MANAGER_ARGS ?=
VERSION ?= $(shell git describe --tags --always --dirty --match 'v*' 2>/dev/null || echo dev)
RELEASE_LDFLAGS ?= -s -w -buildid=
MANAGER_LDFLAGS := -X 'main.version=$(VERSION)' $(RELEASE_LDFLAGS)
GO_TEST_FLAGS ?=
GINKGO_FLAGS ?=
# TEST_RACE=false runs the tests without the race detector. Only the macOS leg
# of unit-tests-os.yml sets it; every other caller keeps the default.
TEST_RACE ?= true
GO_RACE_FLAG = $(if $(filter true,$(TEST_RACE)),-race)
GINKGO_RACE_FLAG = $(if $(filter true,$(TEST_RACE)),--race)
LINT_FLAGS ?=
OPENAPI_FIELD_NAMING ?= snake_case
.DEFAULT_GOAL := help

# Runtime target and image used by the container build/push targets.
DOCKER_TARGET ?= manager
IMG ?= cluster-service-$(DOCKER_TARGET):dev

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: license
license: ## Add the repository's license header to source files.
	$(GO) run github.com/google/addlicense@v1.1.1 -f ../hack/license-header.tmpl -c "NVIDIA CORPORATION & AFFILIATES" -ignore 'bin/**' -ignore 'dist/**' .

.PHONY: manifests-state manifests
manifests-state: controller-gen ## Generate internal deepcopy methods, datastore CRDs, and RBAC.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./..."
	"$(CONTROLLER_GEN)" crd:crdVersions=v1,headerFile=hack/boilerplate.yaml.txt paths=./apis/... output:crd:artifacts:config=config/crd/bases
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role,headerFile=hack/boilerplate.yaml.txt paths=./controllers/... output:rbac:artifacts:config=config/rbac

manifests: manifests-state kustomize ## Generate canonical schemas, RBAC and runtime manifests.
	mkdir -p dist chart/files
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

.PHONY: generate generate-check generate-public generate-public-check
generate: generate-openapi ## Generate internal schemas, public projections, registrations, and OpenAPI specs.

generate-check: controller-gen ## Verify all generated API files without rewriting them.
	@output=$$(mktemp -d); \
	trap 'rm -rf "$$output"' EXIT; \
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./..." output:object:dir="$$output"; \
	"$(CONTROLLER_GEN)" crd:crdVersions=v1,headerFile=hack/boilerplate.yaml.txt paths=./apis/... output:crd:dir="$$output/crds"; \
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role,headerFile=hack/boilerplate.yaml.txt paths=./controllers/... output:rbac:dir="$$output/rbac"; \
	if ! diff -u apis/v1/zz_generated.deepcopy.go "$$output/zz_generated.deepcopy.go" || \
	   ! diff -ru config/crd/bases "$$output/crds" || \
	   ! diff -u config/rbac/role.yaml "$$output/rbac/role.yaml"; then \
		echo "Generated API files are stale. Run make generate OPENAPI_FIELD_NAMING=$(OPENAPI_FIELD_NAMING)."; \
		exit 1; \
	fi
	$(MAKE) --no-print-directory generate-public-check
	$(GO) run ./cmd/openapi-gen -field-naming=$(OPENAPI_FIELD_NAMING) -check

generate-public: manifests-state ## Generate the explicitly selected public resources and registrations.
	$(GO) run ./cmd/public-gen

generate-public-check: ## Verify public projections match their source types and configuration.
	$(GO) run ./cmd/public-gen -check

.PHONY: generate-openapi lint-openapi
generate-openapi: generate-public ## Generate tenant and operator specs using OPENAPI_FIELD_NAMING.
	$(GO) run ./cmd/openapi-gen -field-naming=$(OPENAPI_FIELD_NAMING)

lint-openapi: ## Lint public specs with the controller API's rules and pinned tooling.
	$(GO) run github.com/daveshanley/vacuum@$(VACUUM_VERSION) lint --ruleset ../controller/api/openapi-lint.yaml --details --no-banner --no-style --no-clip --min-score 0 openapi/*.openapi.yaml

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

TEST_PROCS ?= 5

.PHONY: test
test: test-api test-integration test-controller ## Run API, unit, resource integration, and controller tests.

# Every package in the module except the ones another target owns, so a new test
# package is run by default instead of being missed until the post-merge Coverage
# lane reports it. Excluded: apis (test-api), controllers (envtest, test-controller)
# and the test-only ./hack package (chart-check). Recursively expanded, so `go list`
# runs only when a recipe uses it.
UNIT_PACKAGES = $(shell $(GO) list ./... | grep -v -E '/(apis|controllers)(/|$$)|/hack$$')

.PHONY: test-unit
test-unit: fmt vet ## Run unit tests without a Kubernetes API server.
	@$(COVERAGE_MKDIR)
	$(GO) test $(GO_TEST_FLAGS) $(GO_RACE_FLAG) -coverprofile=$(call coverprofile,unit) -covermode=$(GO_COVER_MODE) $(UNIT_PACKAGES)
	python3 -B ./hack/test_publish.py

.PHONY: test-integration
test-integration: ENVTEST_K8S_VERSION=1.37.0
test-integration: fmt vet setup-envtest ginkgo ## Run resource and public API integration tests with an isolated envtest API server.
	@$(COVERAGE_MKDIR)
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" "$(GINKGO)" $(GINKGO_FLAGS) --tags=integration_test $(GINKGO_RACE_FLAG) --procs=$(TEST_PROCS) --cover --covermode=$(GO_COVER_MODE) --output-dir=$(COVERAGE_DIR) --coverprofile=$(call coverprofile_name,integration) ./pkg/resource ./pkg/publicapi

.PHONY: test-api
# Separate test invocations need distinct profiles to avoid overwriting coverage.
# hack/coverage.sh treats every coverage/cluster-service*.out as this
# module's, and the suffixes come from make/coverage.mk.
test-api: manifests generate fmt vet setup-envtest ## Run API tests.
	@$(COVERAGE_MKDIR)
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" $(GO) test $(GO_TEST_FLAGS) $(GO_RACE_FLAG) -coverprofile=$(call coverprofile,apis) -covermode=$(GO_COVER_MODE) ./apis/...

.PHONY: test-controller
test-controller: test-unit manifests generate fmt vet setup-envtest ginkgo ## Run controller envtest fixtures.
	@$(COVERAGE_MKDIR)
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" "$(GINKGO)" $(GINKGO_RACE_FLAG) --procs=$(TEST_PROCS) --cover --covermode=$(GO_COVER_MODE) --output-dir=$(COVERAGE_DIR) --coverprofile=$(call coverprofile_name,controllers) ./controllers/...

.PHONY: test-update
test-update: export TESTUTIL_UPDATE_EXPECTED=true
test-update: test-controller test-integration ## Run controller and API integration tests and update expected fixture goldens.

.PHONY: lint
lint: golangci-lint lint-openapi ## Run Go and OpenAPI linters.
	"$(GOLANGCI_LINT)" run $(LINT_FLAGS)

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix $(LINT_FLAGS)

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Build

.PHONY: build build-bin
build: manifests generate fmt vet build-bin ## Build manager and REST binaries.

# The generate steps in `build` exceed the Go Build job timeout.
build-bin: ## Compile the manager and REST binaries without regenerating.
	$(GO) build ./...
	CGO_ENABLED=0 $(GO) build -buildvcs=false -trimpath -ldflags "$(MANAGER_LDFLAGS)" -o $(BIN_DIR)/cluster-service-manager ./cmd
	CGO_ENABLED=0 $(GO) build -buildvcs=false -trimpath -ldflags "$(MANAGER_LDFLAGS)" -o $(BIN_DIR)/tenant-api ./cmd/tenant-api
	CGO_ENABLED=0 $(GO) build -buildvcs=false -trimpath -ldflags "$(MANAGER_LDFLAGS)" -o $(BIN_DIR)/operator-api ./cmd/operator-api

.PHONY: run
run: build ## Run against the datastore API selected by MANAGER_ARGS.
	$(BIN_DIR)/cluster-service-manager $(MANAGER_ARGS)

.PHONY: docker-build
docker-build: ## Build the selected runtime image (DOCKER_TARGET defaults to manager).
	$(CONTAINER_TOOL) build -f Dockerfile --target $(DOCKER_TARGET) --build-arg VERSION=$(VERSION) -t ${IMG} ..

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Deployment
HOST_CONTEXT ?=
STATE_CONTEXT ?=

.PHONY: require-host-context require-state-context
require-host-context:
	@test -n "$(HOST_CONTEXT)" || { echo 'Set HOST_CONTEXT to the services cluster'; exit 1; }
require-state-context:
	@test -n "$(STATE_CONTEXT)" || { echo 'Set STATE_CONTEXT to the datastore cluster'; exit 1; }

TILT_PORT ?= 10351
export TILT_PORT
KIND_CLUSTER_NAME ?= controller-capi

.PHONY: dev tilt-up tilt-down
dev: tilt-up ## Start the existing Tilt development stack.

tilt-up: ## Ensure CAPD and lab Keycloak are up, then start the controller Tilt stack.
	@if ! kubectl --context "kind-$(KIND_CLUSTER_NAME)" get deployment/capd-controller-manager -n capd-system >/dev/null 2>&1; then \
		$(MAKE) -C ../controller capd-up; \
	else \
		echo "✅ CAPD management cluster '$(KIND_CLUSTER_NAME)' is ready"; \
	fi
	hack/keycloak/up.sh --ensure
	cd ../controller && tilt up --port "$(TILT_PORT)"

tilt-down: ## Stop Tilt and lab Keycloak, then delete the Kind management cluster.
	@pid="$$(lsof -ti tcp:$(TILT_PORT) -sTCP:LISTEN 2>/dev/null || true)"; \
	if [ -n "$$pid" ]; then \
		echo "Stopping Tilt on port $(TILT_PORT) (pid $$pid)"; \
		kill $$pid || true; \
	fi
	-cd ../controller && tilt down
	hack/keycloak/down.sh
	$(MAKE) -C ../controller kind-down registry-mirror-down
	@echo "✅ Lab Keycloak and Kind cluster removed"

.PHONY: install install-state
install: install-state ## Install the datastore resources using STATE_CONTEXT.
install-state: require-state-context manifests-state kustomize ## Install CRDs and identity/RBAC on the datastore cluster.
	"$(KUSTOMIZE)" build config/state | "$(KUBECTL)" --context "$(STATE_CONTEXT)" apply --server-side --field-manager=cluster-service-state -f -

.PHONY: deploy
deploy: require-host-context kustomize ## Deploy the runtime and its namespace to HOST_CONTEXT; startup requires its kubeconfig Secret.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" --context "$(HOST_CONTEXT)" apply -f -

.PHONY: undeploy
undeploy: require-host-context kustomize ## Remove runtime resources; preserve state and the host namespace.
	"$(KUSTOMIZE)" build config/base | "$(KUBECTL)" --context "$(HOST_CONTEXT)" delete --ignore-not-found=true -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KUSTOMIZE ?= $(LOCALBIN)/kustomize
KUBEBUILDER ?= $(LOCALBIN)/kubebuilder
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GINKGO ?= $(LOCALBIN)/ginkgo
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
KUBEBUILDER_VERSION ?= v4.15.0
GINKGO_VERSION ?= $(call gomodver,github.com/onsi/ginkgo/v2)
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?([0-9]+)\.([0-9]+).*/release-\1.\2/')
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')
GOLANGCI_LINT_VERSION ?= v2.14.0

# CONTROLLER_TOOLS_VERSION comes from make/tool-versions.mk, which owns it for
# this module and for cluster-api-provider-provisioned/. Included after the
# pins above so the ones derived from go.mod keep their values.
include ../make/tool-versions.mk
include ../make/coverage.mk

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): FORCE | $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: ginkgo
ginkgo: $(GINKGO) ## Download the Ginkgo CLI locally if necessary.
$(GINKGO): FORCE | $(LOCALBIN)
	$(call go-install-tool,$(GINKGO),github.com/onsi/ginkgo/v2/ginkgo,$(GINKGO_VERSION))

# Always run the tool recipes: the version comes from the go.work build list,
# and go-install-tool is a no-op when the pinned binary is already linked.
.PHONY: FORCE
FORCE:

.PHONY: kubebuilder
kubebuilder: $(KUBEBUILDER) ## Download the pinned Kubebuilder CLI.
$(KUBEBUILDER): $(LOCALBIN)
	$(call go-install-tool,$(KUBEBUILDER),sigs.k8s.io/kubebuilder/v4,$(KUBEBUILDER_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): .custom-gcl.yml go.mod go.sum Makefile ../tools/go.mod $(wildcard ../tools/deferredpatch/*.go) | $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))
	"$(GOLANGCI_LINT)" custom --destination "$(LOCALBIN)" --name golangci-lint-custom
	mv -f "$(LOCALBIN)/golangci-lint-custom" "$(GOLANGCI_LINT)"

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef

.PHONY: chart
chart: manifests kubebuilder ## Regenerate the Helm chart from canonical manifests and packaging extensions.
	$(GO) run ./hack/chartgen -kubebuilder "$(KUBEBUILDER)"

##@ Helm Deployment

## Helm binary to use for deploying the chart
HELM ?= helm
## Namespace to deploy the Helm release
HELM_NAMESPACE ?= cluster-service-system
## Name of the Helm release
HELM_RELEASE ?= cluster-service
## Path to the Helm chart directory
HELM_CHART_DIR ?= ./chart
## Additional arguments to pass to helm commands
HELM_EXTRA_ARGS ?=

.PHONY: helm-deploy
helm-deploy: require-host-context ## Deploy manager to the K8s cluster via Helm. Specify an image with IMG.
	@repository="$(IMG)"; tag=latest; \
	if [[ "$$repository" != *@* && "$${repository##*/}" == *:* ]]; then \
		tag="$${repository##*:}"; repository="$${repository%:*}"; \
	fi; \
	$(HELM) --kube-context "$(HOST_CONTEXT)" upgrade --install $(HELM_RELEASE) $(HELM_CHART_DIR) \
		--namespace $(HELM_NAMESPACE) \
		--create-namespace \
		--set-string manager.image.repository="$$repository" \
		--set-string manager.image.tag="$$tag" \
		--wait \
		--timeout 5m \
		$(HELM_EXTRA_ARGS)

.PHONY: helm-uninstall
helm-uninstall: require-host-context ## Uninstall the Helm release from the K8s cluster.
	$(HELM) --kube-context "$(HOST_CONTEXT)" uninstall $(HELM_RELEASE) --namespace $(HELM_NAMESPACE)

.PHONY: chart-check
chart-check: manifests kubebuilder setup-envtest ## Check generation, rendering, RBAC and admission enforcement.
	$(GO) run ./hack/chartgen -kubebuilder "$(KUBEBUILDER)" -check
	$(HELM) lint chart -f config/samples/runtime-values.yaml
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" HELM="$(HELM)" KUBEBUILDER="$(KUBEBUILDER)" KUSTOMIZE="$(KUSTOMIZE)" $(GO) test $(GO_TEST_FLAGS) -tags=integration_test ./hack/... -run 'TestChart|TestGeneration|TestFilterManagerArgs' -count=1

.PHONY: chart-assets-check
chart-assets-check: manifests kubebuilder ## Verify the complete generated chart is current.
	$(GO) run ./hack/chartgen -kubebuilder "$(KUBEBUILDER)" -check

##@ Image publication

.PHONY: release-build
release-build: ## Build/push one runtime by digest (protected publisher inputs required).
	./hack/publish.sh build
