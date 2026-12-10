#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Prepares a Vault or OpenBao namespace for NVKE external PKI. An operator runs
# it once, with an admin token in VAULT_TOKEN:
#
#   setup-vault-pki.sh --jwks-url URL --jwt-bound-issuer ISSUER --jwt-subject-for-nvke-controller ID [--jwks-ca-file FILE]
#
# In VAULT_NAMESPACE, which the operator creates beforehand, it creates:
#   - the PKI mount nvke-pki with the root issuer nvke-root;
#   - the JWT auth mount nvke-jwt, which trusts the given JWKS and issuer;
#   - the policy nvke-controller-manage and the controller's login role nvke-controller.
# Vault cannot constrain the policies the controller writes, so the controller
# can escalate within the namespace: it must be dedicated to NVKE.
#
# A rerun creates whatever is missing and rewrites the JWT config, the policy
# and the role. It needs the vault CLI (OpenBao's bao works, linked as vault).
set -euo pipefail

JWKS_URL="" JWKS_CA_FILE="" BOUND_ISSUER="" CONTROLLER_SUBJECT=""
usage() {
  echo "usage: ${0##*/} --jwks-url URL --jwt-bound-issuer ISSUER --jwt-subject-for-nvke-controller ID [--jwks-ca-file FILE]" >&2
  exit 2
}
while [[ $# -gt 0 ]]; do
  [[ $# -ge 2 ]] || usage
  case "$1" in
    --jwks-url) JWKS_URL="$2" ;;
    --jwks-ca-file) JWKS_CA_FILE="$2" ;;
    --jwt-bound-issuer) BOUND_ISSUER="$2" ;;
    --jwt-subject-for-nvke-controller) CONTROLLER_SUBJECT="$2" ;;
    *) usage ;;
  esac
  shift 2
done
[[ -n "${JWKS_URL}" && -n "${BOUND_ISSUER}" && -n "${CONTROLLER_SUBJECT}" ]] || usage
# bao reads BAO_NAMESPACE before VAULT_NAMESPACE, even when it is empty, so only the one checked below may remain.
unset BAO_NAMESPACE
# Run in the root namespace, an escalated controller would reach the whole server. Vault drops slashes and
# spaces around a namespace path and reads "root" as the root namespace, so those count as root too.
ns="${VAULT_NAMESPACE:-}"
ns="${ns//\//}"
ns="${ns//[[:space:]]/}"
[[ -n "${ns}" && "${ns}" != root ]] || { echo "VAULT_NAMESPACE must name the NVKE namespace, not the root" >&2; exit 2; }

vault read sys/mounts/nvke-pki >/dev/null 2>&1 || vault secrets enable -path=nvke-pki pki
# The mount's max_lease_ttl caps the root and every cluster CA signed under it, so it is set on every run.
vault secrets tune -max-lease-ttl=87600h nvke-pki
vault read nvke-pki/issuer/nvke-root >/dev/null 2>&1 ||
  vault write nvke-pki/root/generate/internal common_name="NVKE cluster root CA" \
    issuer_name=nvke-root key_type=ec key_bits=384 ttl=87600h max_path_length=1

vault read sys/auth/nvke-jwt >/dev/null 2>&1 || vault auth enable -path=nvke-jwt jwt
vault write auth/nvke-jwt/config jwks_url="${JWKS_URL}" bound_issuer="${BOUND_ISSUER}" \
  jwt_supported_algs=ES256,ES384,RS256 ${JWKS_CA_FILE:+jwks_ca_pem=@"${JWKS_CA_FILE}"}

vault policy write nvke-controller-manage - <<'POLICY'
# nvke-controller-manage lets the NVKE controller write the per-cluster login
# roles and ACL policies (nvke-cluster-*) for control-plane node agents in this
# namespace. Vault cannot constrain the text of those policies or the contents
# of bound_claims, so a controller holding this policy can grant itself any
# capability in this namespace and its child namespaces. The namespace is the
# boundary: nothing here reaches its parent or sibling namespaces.

# Per-cluster ACL policies: written whole on every ensure, deleted at teardown.
path "sys/policies/acl/nvke-cluster-*" {
  capabilities = ["create", "update", "delete"]
}

# Per-cluster JWT login roles for control-plane node agents.
path "auth/nvke-jwt/role/nvke-cluster-*" {
  capabilities        = ["create", "update", "delete"]
  required_parameters = ["role_type", "user_claim", "bound_claims_type", "bound_claims", "bound_audiences", "token_policies", "token_no_default_policy", "token_ttl", "token_max_ttl"]
  allowed_parameters = {
    "role_type"               = ["jwt"]
    "user_claim"              = ["sub"]
    "bound_claims_type"       = ["glob"]
    "bound_claims"            = []
    "bound_audiences"         = ["nvke:pki:agent"]
    "token_policies"          = ["nvke-cluster-*"]
    "token_no_default_policy" = [true]
    "token_ttl"               = ["5m"]
    "token_max_ttl"           = ["5m"]
  }
  denied_parameters = {
    "token_policies"  = ["*,*"]
    "bound_audiences" = ["*,*"]
  }
}
POLICY

# A JWT with exactly the controller's subject and audience gets a five-minute
# token that holds the management policy and no other.
vault write auth/nvke-jwt/role/nvke-controller role_type=jwt user_claim=sub bound_subject="${CONTROLLER_SUBJECT}" \
  bound_audiences=nvke:pki:controller token_policies=nvke-controller-manage token_no_default_policy=true \
  token_ttl=5m token_max_ttl=5m
