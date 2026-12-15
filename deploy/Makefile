# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Paths resolve from this file, so `make -C deploy test` and `make -f
# deploy/Makefile test` do the same thing.
DEPLOY_DIR := $(patsubst %/,%,$(dir $(abspath $(lastword $(MAKEFILE_LIST)))))
REPO_DIR := $(abspath $(DEPLOY_DIR)/..)
NVKECTL := $(REPO_DIR)/cli/bin/nvkectl

.PHONY: test test-vault-pki nvkectl
test: nvkectl test-vault-pki ## Run the executor tests in testdata/ against a freshly built nvkectl, and the Vault PKI tests against a pinned OpenBao.
	NVKECTL=$(NVKECTL) $(DEPLOY_DIR)/testdata/test_nvke_deploy.sh

nvkectl: ## Build nvkectl with the cli module's own build target.
	$(MAKE) -C $(REPO_DIR)/cli build

test-vault-pki: ## Run the Vault PKI tests against a pinned OpenBao dev server.
	$(MAKE) -C $(REPO_DIR)/controller test-vault-pki
	$(MAKE) -C $(REPO_DIR)/agent test-vault
