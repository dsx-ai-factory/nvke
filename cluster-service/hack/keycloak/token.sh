#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Print an access token for a lab user. The password is the username.
# Lab secret, committed on purpose.
#
# Usage:
#   ./token.sh                      # cluster-admin
#   ./token.sh cluster-viewer
#   ./token.sh catalog-admin

set -euo pipefail

HOST="${KEYCLOAK_HOSTNAME:-keycloak.nvke.test}"
PORT="${KEYCLOAK_HOST_PORT:-8180}"
USER_NAME="${1:-cluster-admin}"

curl -sS --resolve "${HOST}:${PORT}:127.0.0.1" \
  -d grant_type=password \
  -d client_id=nvke-static \
  -d client_secret=nvke-static-lab-secret \
  -d "username=${USER_NAME}" \
  -d "password=${USER_NAME}" \
  -d scope=openid \
  "http://${HOST}:${PORT}/realms/nvke/protocol/openid-connect/token" |
  python3 -c '
import json, sys
raw = sys.stdin.read()
try:
    body = json.loads(raw)
except json.JSONDecodeError:
    sys.stderr.write(raw or "token request returned an empty body\n")
    sys.exit(1)
token = body.get("access_token")
if not token:
    sys.stderr.write(body.get("error_description") or body.get("error") or raw)
    sys.stderr.write("\n")
    sys.exit(1)
print(token)
'
