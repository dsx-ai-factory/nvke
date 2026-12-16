#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

kubectl=(kubectl --context "$1" --namespace "$2")
secret_name=$3
audience=$4
manager=deployment/cluster-service-controller-manager
account=$("${kubectl[@]}" get "$manager" -o jsonpath='{.spec.template.spec.serviceAccountName}')
account_uid=$("${kubectl[@]}" get serviceaccount "$account" -o jsonpath='{.metadata.uid}')

# Request enough time for the 75-minute CAPD job. Keep the token in the pipe.
# Server-side apply refreshes a reused cluster without saving the token in an apply annotation.
"${kubectl[@]}" create token "$account" --audience="$audience" --duration=75m |
  jq -Rce --arg name "$secret_name" --arg account "$account" --arg uid "$account_uid" '
    select(length > 0) | {
      apiVersion: "v1", kind: "Secret",
      metadata: {name: $name, ownerReferences: [{apiVersion: "v1", kind: "ServiceAccount", name: $account, uid: $uid}]},
      data: {token: @base64}
    }' |
  "${kubectl[@]}" apply --server-side -f - -o name 2>/dev/null || {
    echo "Could not provision Secret $2/$secret_name for ServiceAccount $account" >&2
    exit 1
  }

"${kubectl[@]}" rollout status "$manager" deployment/cluster-service-tenant-api deployment/cluster-service-operator-api --timeout=5m
