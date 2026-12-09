#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Start lab Keycloak on localhost:8180 and, when a Kind cluster is present, on
# the kind Docker network under the hostname keycloak.nvke.test.
#
# Usage:
#   ./up.sh           # start and wait until OIDC discovery answers
#   ./up.sh --ensure  # keep a matching container, then wire DNS and wait
#   ./up.sh --verify  # also mint a password-grant token and probe Kind

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CONTAINER_NAME="${CONTAINER_NAME:-nvke-keycloak}"
KIND_NETWORK="${KIND_NETWORK:-kind}"
KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-controller-capi}"
KUBE_CONTEXT="${KUBE_CONTEXT:-kind-${KIND_CLUSTER_NAME}}"
HOSTNAME_NAME="${KEYCLOAK_HOSTNAME:-keycloak.nvke.test}"
HOST_PORT="${KEYCLOAK_HOST_PORT:-8180}"
HTTPS_PORT="${KEYCLOAK_HTTPS_PORT:-8443}"
ISSUER="http://${HOSTNAME_NAME}:${HOST_PORT}/realms/nvke"
COREFILE_BEGIN="# nvke-keycloak-begin"
COREFILE_END="# nvke-keycloak-end"

VERIFY=0
ENSURE=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --verify) VERIFY=1; shift ;;
    --ensure) ENSURE=1; shift ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
done

# Hash of the realm file. The same contents keep the same stamp on macOS and
# Linux; a modification time does not, and GNU stat -f prints filesystem
# statistics before it fails.
realm_stamp() {
  openssl dgst -sha256 "$1" | awk '{print $NF}'
}

info() { echo "[keycloak:up] $*"; }
die() { echo "[keycloak:up] ERROR: $*" >&2; exit 1; }

export PATH="/opt/homebrew/bin:/usr/local/bin:${PATH}"
command -v docker >/dev/null 2>&1 || die "docker is required"
command -v python3 >/dev/null 2>&1 || die "python3 is required"
command -v openssl >/dev/null 2>&1 || die "openssl is required"

CERT_DIR="${HERE}/.certs"
IMAGE="${KEYCLOAK_IMAGE:-quay.io/keycloak/keycloak:26.3.3}"
REALM_FILE="${HERE}/realm/nvke-realm.json"
REALM_STAMP="$(realm_stamp "${REALM_FILE}")"

# The container records the realm file's hash when it starts. A later --ensure
# reimports only when that file's contents change, because Keycloak imports the
# realm once, into a fresh container. A matching container stays up. Network,
# DNS, and readiness still run, so a start that died after docker run can finish.
SKIP_REPLACE=0
if [[ "${ENSURE}" -eq 1 && "${VERIFY}" -eq 0 && -f "${CERT_DIR}/tls.crt" && -f "${CERT_DIR}/tls.key" ]] && docker ps --format '{{.Names}}' | grep -qx "${CONTAINER_NAME}"; then
  have="$(docker inspect -f '{{index .Config.Labels "nvke.realm-stamp"}}' "${CONTAINER_NAME}" 2>/dev/null || true)"
  if [[ "${have}" == "${REALM_STAMP}" ]]; then
    info "${CONTAINER_NAME} is running and matches ${REALM_FILE}; leaving the container in place."
    SKIP_REPLACE=1
  else
    info "Realm file is newer than ${CONTAINER_NAME}; replacing it."
  fi
fi

if [[ "${SKIP_REPLACE}" -eq 0 ]]; then
  if [[ ! -f "${CERT_DIR}/tls.crt" || ! -f "${CERT_DIR}/tls.key" ]]; then
    info "Minting a lab certificate in ${CERT_DIR}."
    mkdir -p "${CERT_DIR}"
    openssl req -x509 -newkey rsa:2048 -nodes \
      -keyout "${CERT_DIR}/tls.key" -out "${CERT_DIR}/tls.crt" -days 3650 \
      -config "${HERE}/openssl.cnf"
  else
    info "Reusing ${CERT_DIR}/tls.crt."
  fi

  if docker ps -a --format '{{.Names}}' | grep -qx "${CONTAINER_NAME}"; then
    info "Replacing existing ${CONTAINER_NAME}."
    CONTAINER_NAME="${CONTAINER_NAME}" "${HERE}/down.sh"
  fi

  info "Starting ${CONTAINER_NAME} from ${IMAGE}..."
  docker run -d \
    --name "${CONTAINER_NAME}" \
    --label "nvke.realm-stamp=${REALM_STAMP}" \
    --publish "${HOST_PORT}:${HOST_PORT}" \
    --publish "${HTTPS_PORT}:${HTTPS_PORT}" \
    --volume "${HERE}/realm:/opt/keycloak/data/import:ro" \
    --volume "${CERT_DIR}:/opt/keycloak/conf/tls:ro" \
    --env KC_BOOTSTRAP_ADMIN_USERNAME=admin \
    --env KC_BOOTSTRAP_ADMIN_PASSWORD=admin \
    --env KC_HTTP_ENABLED=true \
    --env KC_HTTP_HOST=0.0.0.0 \
    --env "KC_HTTP_PORT=${HOST_PORT}" \
    --env "KC_HTTPS_PORT=${HTTPS_PORT}" \
    --env KC_HTTPS_CERTIFICATE_FILE=/opt/keycloak/conf/tls/tls.crt \
    --env KC_HTTPS_CERTIFICATE_KEY_FILE=/opt/keycloak/conf/tls/tls.key \
    --env "KC_HOSTNAME=http://${HOSTNAME_NAME}:${HOST_PORT}" \
    --env "KC_HOSTNAME_ADMIN=http://localhost:${HOST_PORT}" \
    --env KC_HOSTNAME_STRICT=true \
    "${IMAGE}" \
    start-dev --import-realm >/dev/null
fi

kind_ip=""
if docker network inspect "${KIND_NETWORK}" >/dev/null 2>&1; then
  connected="$(docker inspect -f '{{range $k,$v := .NetworkSettings.Networks}}{{$k}} {{end}}' "${CONTAINER_NAME}")"
  if [[ " ${connected} " != *" ${KIND_NETWORK} "* ]]; then
    info "Attaching ${CONTAINER_NAME} to Docker network ${KIND_NETWORK}."
    docker network connect "${KIND_NETWORK}" "${CONTAINER_NAME}"
  fi
  kind_ip="$(docker inspect -f "{{(index .NetworkSettings.Networks \"${KIND_NETWORK}\").IPAddress}}" "${CONTAINER_NAME}")"
  [[ -n "${kind_ip}" ]] || die "Keycloak has no address on ${KIND_NETWORK}"
  info "Kind reachability: ${HOSTNAME_NAME} -> ${kind_ip}:${HOST_PORT}"
  "${HERE}/lib.sh" inject-kind-hosts "${HOSTNAME_NAME}" "${kind_ip}"
  if kubectl --context "${KUBE_CONTEXT}" get ns kube-system >/dev/null 2>&1; then
    "${HERE}/lib.sh" patch-coredns "${KUBE_CONTEXT}" "${HOSTNAME_NAME}" "${kind_ip}" "${COREFILE_BEGIN}" "${COREFILE_END}"
  else
    info "No kube-system in context ${KUBE_CONTEXT}; skip CoreDNS (Kind cluster not ready)."
  fi
else
  info "Docker network ${KIND_NETWORK} not found; serving localhost only. Re-run after Kind is up to wire the cluster."
fi

info "Waiting for ${ISSUER}/.well-known/openid-configuration ..."
"${HERE}/lib.sh" wait-discovery "http://127.0.0.1:${HOST_PORT}" "${HOSTNAME_NAME}" "${HOST_PORT}" "${ISSUER}"

info "Admin console: http://localhost:${HOST_PORT}  (admin / admin, lab only)"
info "Issuer:        ${ISSUER}"
info "JWKS:          https://${HOSTNAME_NAME}:${HTTPS_PORT}/realms/nvke/protocol/openid-connect/certs"
info "CLI client:    nvke-cli (public, PKCE, password grant enabled)"
info "Users: password equals username. Callers are listed in README.md."
info "Static client: nvke-static / nvke-static-lab-secret"

if [[ "${VERIFY}" -eq 1 ]]; then
  "${HERE}/lib.sh" verify-token "${HOSTNAME_NAME}" "${HOST_PORT}" "${ISSUER}"
  if [[ -n "${kind_ip}" ]] && kubectl --context "${KUBE_CONTEXT}" get ns kube-system >/dev/null 2>&1; then
    "${HERE}/lib.sh" verify-kind "${KUBE_CONTEXT}" "${HOSTNAME_NAME}" "${HOST_PORT}" "${ISSUER}"
  fi
fi
