#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail
umask 077

if [[ $# -ne 2 ]]; then
  echo "Usage: $0 <postgres-chart-directory> <provisioned-provider-archive>" >&2
  exit 2
fi

for tool in clusterctl helm helmfile kind kubectl openssl; do
  command -v "$tool" >/dev/null || { echo "Required tool unavailable: $tool" >&2; exit 1; }
done

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "$script_dir/../../.." && pwd)"
postgres_chart="$(cd "$1" && pwd)"
provider_chart="$(cd "$(dirname "$2")" && pwd)/$(basename "$2")"
[[ -f "$postgres_chart/Chart.yaml" && -f "$provider_chart" ]] || {
  echo "Expected a PostgreSQL chart directory and a packaged provisioned-provider chart." >&2
  exit 1
}

capi_version="$("${MAKE:-make}" -C "$repo_root" --no-print-directory print-CAPI_VERSION)"
cert_manager_version="$("${MAKE:-make}" -C "$repo_root" --no-print-directory print-CERT_MANAGER_VERSION)"
[[ -n "$capi_version" && -n "$cert_manager_version" ]] || {
  echo "Expected NVKE CAPI and cert-manager version pins." >&2
  exit 1
}
tmp="$(mktemp -d "${TMPDIR:-/tmp}/nvke-helmfile.XXXXXXXX")"
cluster="nvke-helmfile-$(basename "$tmp" | cut -d. -f2 | tr '[:upper:]' '[:lower:]')"
kubeconfig="$tmp/kubeconfig"

cleanup() {
  kind delete cluster --name "$cluster" --kubeconfig "$kubeconfig" || true
  rm -rf -- "$tmp"
}
trap cleanup EXIT

kind create cluster --name "$cluster" --kubeconfig "$kubeconfig" --image kindest/node:v1.33.1 --wait 3m
kind load docker-image docker.io/library/cluster-api-provider-provisioned:helmfile-smoke --name "$cluster"

# Use only the temporary cluster and clusterctl config regardless of host defaults.
printf 'cert-manager:\n  version: "%s"\n' "$cert_manager_version" >"$tmp/clusterctl.yaml"
clusterctl init --kubeconfig "$kubeconfig" --config "$tmp/clusterctl.yaml" \
  --core "cluster-api:$capi_version" --bootstrap "kubeadm:$capi_version" \
  --control-plane "kubeadm:$capi_version" --wait-providers
kubectl --kubeconfig "$kubeconfig" -n cert-manager rollout status deployment/cert-manager-webhook --timeout=2m

printf '%s' nvke_smoke >"$tmp/username"
openssl rand -hex 24 | tr -d '\n' >"$tmp/password"
kubectl --kubeconfig "$kubeconfig" create namespace postgres
kubectl --kubeconfig "$kubeconfig" -n postgres create secret generic nvke-smoke-postgres \
  --from-file="username=$tmp/username" --from-file="password=$tmp/password"

secret_version() {
  kubectl --kubeconfig "$kubeconfig" -n postgres get secret nvke-smoke-postgres \
    -o 'jsonpath={.metadata.uid}/{.metadata.resourceVersion}'
}

sync_and_check() {
  NVKE_SMOKE_POSTGRES_CHART="$postgres_chart" NVKE_SMOKE_PROVIDER_CHART="$provider_chart" \
    helmfile --kubeconfig "$kubeconfig" --file "$script_dir/helmfile.yaml.gotmpl" sync --skip-deps
  kubectl --kubeconfig "$kubeconfig" wait --for=condition=Established --timeout=2m \
    crd/provisionedclusters.infrastructure.cluster.x-k8s.io \
    crd/provisionedhostclaims.infrastructure.cluster.x-k8s.io \
    crd/provisionedmachines.infrastructure.cluster.x-k8s.io \
    crd/provisionedmachinetemplates.infrastructure.cluster.x-k8s.io
  kubectl --kubeconfig "$kubeconfig" -n provisioned-system rollout status \
    deployment/provisioned-controller-manager --timeout=2m
  kubectl --kubeconfig "$kubeconfig" -n postgres rollout status deployment/postgres-postgresql --timeout=2m
  # Expand the PostgreSQL environment variables in the pod.
  # shellcheck disable=SC2016
  kubectl --kubeconfig "$kubeconfig" -n postgres exec deploy/postgres-postgresql -- sh -ec '
    export PGPASSWORD="$POSTGRES_PASSWORD"
    test "$(psql -h postgres-postgresql -U "$POSTGRES_USER" -d postgres -Atqc "SELECT 1")" = 1
  '
}

original_secret="$(secret_version)"
sync_and_check
sync_and_check
if [[ "$(secret_version)" != "$original_secret" ]]; then
  echo 'Helmfile changed the pre-created PostgreSQL Secret.' >&2
  exit 1
fi
echo 'Helmfile installed both charts twice and preserved the PostgreSQL Secret.'
