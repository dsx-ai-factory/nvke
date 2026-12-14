#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Call a local cluster-service API as a lab Keycloak user.
# The user name is the role. The password is the same name.
# cluster-* users call the tenant API. catalog-* users call the operator API.
#
# Usage:
#   ./api.sh cluster-viewer GET /v1/clusters
#   ./api.sh cluster-editor POST /v1/clusters --header 'Content-Type: application/json' --data-binary @cluster.json
#   ./api.sh cluster-admin DELETE /v1/clusters/test-docker
#   ./api.sh catalog-reader GET /v1/cluster-releases
#   ./api.sh catalog-admin GET /v1/machine-images
#
# TENANT_API_URL and OPERATOR_API_URL override the Tilt forwards.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
USER_NAME="cluster-admin"
METHOD="GET"

if [[ $# -ge 1 && "$1" != /* && ! "$1" =~ ^(GET|POST|PUT|PATCH|DELETE|HEAD)$ ]]; then
  USER_NAME="$1"
  shift
fi

case "${USER_NAME}" in
  cluster-viewer|cluster-editor|cluster-admin)
    BASE="${TENANT_API_URL:-http://127.0.0.1:8082}"
    REQ_PATH="/v1/clusters"
    ;;
  catalog-reader|catalog-admin)
    BASE="${OPERATOR_API_URL:-http://127.0.0.1:8083}"
    REQ_PATH="/v1/cluster-releases"
    ;;
  *)
    echo "unknown user: ${USER_NAME}" >&2
    echo "cluster-viewer, cluster-editor, cluster-admin, catalog-reader, catalog-admin" >&2
    exit 2
    ;;
esac

if [[ $# -ge 1 && "$1" =~ ^(GET|POST|PUT|PATCH|DELETE|HEAD)$ ]]; then
  METHOD="$1"
  shift
fi
if [[ $# -ge 1 && "$1" == /* ]]; then
  REQ_PATH="$1"
  shift
fi

token="$("${HERE}/token.sh" "${USER_NAME}")"
exec curl --fail-with-body --silent --show-error \
  --request "${METHOD}" \
  --header "Authorization: Bearer ${token}" \
  --header "Accept: application/json" \
  "$@" \
  "${BASE}${REQ_PATH}"
