#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Source-chart smoke test on a disposable Kind cluster. Requires Docker,
# Go, GNU Make, Helm, Helmfile, jq, kubectl, OpenSSL, and Kind and clusterctl at the
# versions in make/tool-versions.mk. On macOS, run with MAKE=gmake.
#
# From the NVKE checkout, build the image and run the test:
#   image=docker.io/library/cluster-api-provider-provisioned:helmfile-smoke
#   docker build -t "$image" -f cluster-api-provider-provisioned/Dockerfile .
#   KIND_EXPERIMENTAL_PROVIDER=docker cli/e2e/bootstrap-with-manifest/helmfile-smoke.sh "$image"

set -euo pipefail
umask 077

if [[ $# -ne 1 ]]; then
  echo "Usage: $0 <local-provisioned-provider-image:tag>" >&2
  exit 2
fi
provider_image="$1"
if [[ "${provider_image##*/}" != ?*:?* || "$provider_image" == *@* ]]; then
  echo 'The local provisioned-provider image must have a tag.' >&2
  exit 2
fi

for tool in clusterctl go helm helmfile jq kind kubectl openssl; do
  command -v "$tool" >/dev/null || { echo "Required tool unavailable: $tool" >&2; exit 1; }
done

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "$script_dir/../../.." && pwd)"
postgres_chart="$repo_root/controller/deploy/charts/postgresql"
kind_version="$("${MAKE:-make}" -C "$repo_root" --no-print-directory print-KIND_VERSION)"
installed_kind_version="$(kind version | awk 'NR == 1 { print $2 }')"
[[ -n "$kind_version" && "$installed_kind_version" == "$kind_version" ]] || {
  echo "Expected Kind $kind_version, found $installed_kind_version." >&2
  exit 1
}

capi_version="$("${MAKE:-make}" -C "$repo_root" --no-print-directory print-CAPI_VERSION)"
cert_manager_version="$("${MAKE:-make}" -C "$repo_root" --no-print-directory print-CERT_MANAGER_VERSION)"
[[ -n "$capi_version" && -n "$cert_manager_version" ]] || {
  echo "Expected NVKE CAPI and cert-manager version pins." >&2
  exit 1
}
installed_clusterctl_version="$(clusterctl version -o short)"
[[ "$installed_clusterctl_version" == "$capi_version" ]] || {
  echo "Expected clusterctl $capi_version, found $installed_clusterctl_version." >&2
  exit 1
}

tmp="$(mktemp -d "${TMPDIR:-/tmp}/nvke-helmfile.XXXXXXXX")"
cluster="nvke-helmfile-$(basename "$tmp" | cut -d. -f2 | tr '[:upper:]' '[:lower:]')"
kubeconfig="$tmp/kubeconfig"

cleanup() {
  if [[ $? -ne 0 && -s "$kubeconfig" ]]; then
    kubectl --kubeconfig "$kubeconfig" --request-timeout=5s get pods -A >&2 || true
  fi
  kind delete cluster --name "$cluster" --kubeconfig "$kubeconfig" || true
  rm -rf -- "$tmp"
}
trap cleanup EXIT

"${MAKE:-make}" -C "$repo_root/cluster-api-provider-provisioned" chart-package CHART_OUTPUT_DIR="$tmp/charts"
provider_charts=("$tmp/charts/"*.tgz)
[[ ${#provider_charts[@]} -eq 1 && -f "${provider_charts[0]}" ]] || {
  echo 'Expected one packaged provisioned-provider chart.' >&2
  exit 1
}

bundle="$tmp/bundle"
mkdir -p "$bundle/charts"
cp "$script_dir/helmfile.yaml" "$bundle/"
cp -R "$postgres_chart" "$bundle/charts/postgresql"
mv "${provider_charts[0]}" "$bundle/charts/provisioned.tgz"
jq -n --arg repository "${provider_image%:*}" --arg tag "${provider_image##*:}" \
  '{manager: {image: {$repository, $tag}}}' >"$bundle/provider-image.yaml"

go -C "$repo_root/cli" test -tags helmfile_e2e -c -o "$tmp/install.test" ./internal/bootstrap/helmfile

kind create cluster --name "$cluster" --kubeconfig "$kubeconfig" --wait 3m
kind load docker-image "$provider_image" --name "$cluster"

# Let clusterctl expand the override path inside its temporary config.
# shellcheck disable=SC2016
printf 'overridesFolder: "${NVKE_SMOKE_OVERRIDES}"\ncert-manager:\n  version: "%s"\n' \
  "$cert_manager_version" >"$tmp/clusterctl.yaml"
NVKE_SMOKE_OVERRIDES="$tmp/overrides" clusterctl init --kubeconfig "$kubeconfig" --config "$tmp/clusterctl.yaml" \
  --core "cluster-api:$capi_version" --bootstrap "kubeadm:$capi_version" \
  --control-plane "kubeadm:$capi_version" --wait-providers
unset GITHUB_TOKEN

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
  # Exercise caller-relative kubeconfig resolution from outside the bundle.
  (cd "$tmp" && ./install.test -test.run '^TestInstallSourceCharts$' -bundle-dir bundle -kubeconfig kubeconfig)
  kubectl --kubeconfig "$kubeconfig" wait --for=condition=Established --timeout=2m \
    crd/provisionedclusters.infrastructure.cluster.x-k8s.io \
    crd/provisionedhostclaims.infrastructure.cluster.x-k8s.io \
    crd/provisionedmachines.infrastructure.cluster.x-k8s.io \
    crd/provisionedmachinetemplates.infrastructure.cluster.x-k8s.io
  kubectl --kubeconfig "$kubeconfig" -n provisioned-system rollout status \
    deployment/provisioned-controller-manager --timeout=2m
  kubectl --kubeconfig "$kubeconfig" -n provisioned-system wait --for=condition=Ready --timeout=2m \
    pod -l app.kubernetes.io/name=cluster-api-provider-provisioned
  kubectl --kubeconfig "$kubeconfig" -n postgres rollout status deployment/postgres-postgresql --timeout=2m
  local owned_secret
  owned_secret="$(kubectl --kubeconfig "$kubeconfig" -n postgres get secret postgres-postgresql --ignore-not-found -o name)"
  if [[ -n "$owned_secret" ]]; then
    echo 'The PostgreSQL chart created its own Secret.' >&2
    exit 1
  fi
  # Read the original password from stdin. Socket readiness can precede TCP.
  # shellcheck disable=SC2016
  kubectl --kubeconfig "$kubeconfig" -n postgres exec -i deploy/postgres-postgresql -- timeout 60s sh -ec '
    test "$POSTGRES_USER" = nvke_smoke
    PGPASSWORD="$(cat)"
    test "$POSTGRES_PASSWORD" = "$PGPASSWORD"
    export PGPASSWORD PGCONNECT_TIMEOUT=2 LC_ALL=C
    query() {
      psql -wX -h postgres-postgresql -U "$POSTGRES_USER" -d postgres -Atqc "SELECT 1"
    }
    until result="$(query)"; do sleep 1; done
    test "$result" = 1

    if rejected="$(PGPASSWORD=wrong-for-smoke-test query 2>&1)"; then
      echo "PostgreSQL accepted an incorrect password." >&2
      exit 1
    fi
    case "$rejected" in
      *"password authentication failed"*) ;;
      *) printf "%s\n" "$rejected" >&2; exit 1 ;;
    esac
  ' <"$tmp/password"
}

original_secret="$(secret_version)"
sync_and_check
sync_and_check
if [[ "$(secret_version)" != "$original_secret" ]]; then
  echo 'Helmfile changed the pre-created PostgreSQL Secret.' >&2
  exit 1
fi
echo 'Helmfile installed both charts twice and preserved the PostgreSQL Secret.'
