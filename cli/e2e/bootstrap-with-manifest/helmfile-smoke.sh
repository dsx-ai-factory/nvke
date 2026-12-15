#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Install the staged provisioned-seed graph twice on a disposable Kind cluster.
# See README.md for the local image builds and invocation.

set -euo pipefail
umask 077

if [[ $# -ne 2 ]]; then
  echo "Usage: $0 <local-provisioned-image:tag> <local-controller-image:tag>" >&2
  exit 2
fi
for tool in clusterctl go helm helmfile jq kind kubectl openssl shasum yq; do
  command -v "$tool" >/dev/null || { echo "Required tool unavailable: $tool" >&2; exit 1; }
done

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "$script_dir/../../.." && pwd)"
kind_version="$("${MAKE:-make}" -C "$repo_root" --no-print-directory print-KIND_VERSION)"
installed_kind_version="$(kind version | awk 'NR == 1 { print $2 }')"
[[ -n "$kind_version" && "$installed_kind_version" == "$kind_version" ]] || {
  echo "Expected Kind $kind_version, found $installed_kind_version." >&2
  exit 1
}

helmfile_version=$("${MAKE:-make}" -s -C "$repo_root" print-HELMFILE_VERSION)
[[ "$(helmfile --version)" == "helmfile version ${helmfile_version#v}" ]] || { echo "Expected Helmfile $helmfile_version." >&2; exit 1; }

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

"$script_dir/stage-seed.sh" "$tmp/staged" "$1" "$2"
# Exercise the exact files an external producer would archive. The installer runs
# after extraction at a different path and gets only the bundle and kubeconfig.
tar -czf "$tmp/seed.tar.gz" -C "$tmp/staged" .
mkdir "$tmp/bundle"
tar -xzf "$tmp/seed.tar.gz" -C "$tmp/bundle"
(cd "$tmp/bundle" && shasum -a 256 -c charts.sha256)

go -C "$repo_root/cli" test -tags helmfile_e2e -c -o "$tmp/install.test" ./internal/bootstrap/helmfile

kind create cluster --name "$cluster" --kubeconfig "$kubeconfig" --wait 3m
kind load docker-image "$1" "$2" --name "$cluster"

printf '%s' postgres >"$tmp/username"
openssl rand -hex 24 | tr -d '\n' >"$tmp/password"
{
  printf 'postgres://postgres:'
  cat "$tmp/password"
  printf '@postgres-postgresql.postgres.svc.cluster.local:5432/nvke-controller?sslmode=disable'
} >"$tmp/connection"
for ns in postgres temporal nvke-controller; do
  kubectl --kubeconfig "$kubeconfig" create namespace "$ns"
done
kubectl --kubeconfig "$kubeconfig" -n postgres create secret generic nvke-database \
  --from-file="username=$tmp/username" --from-file="password=$tmp/password"
kubectl --kubeconfig "$kubeconfig" -n temporal create secret generic nvke-database --from-file="postgres-password=$tmp/password"
kubectl --kubeconfig "$kubeconfig" -n nvke-controller create secret generic nvke-database --from-file="database-connection-string=$tmp/connection"

secret_version() {
  local ns
  for ns in postgres temporal nvke-controller; do
    kubectl --kubeconfig "$kubeconfig" -n "$ns" get secret nvke-database \
      -o 'jsonpath={.metadata.uid}/{.metadata.resourceVersion}{"\n"}'
  done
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
  local workload
  for workload in cert-manager/deployment/cert-manager-webhook \
    capi-system/deployment/capi-controller-manager \
    capi-kubeadm-bootstrap-system/deployment/capi-kubeadm-bootstrap-controller-manager \
    capi-kubeadm-control-plane-system/deployment/capi-kubeadm-control-plane-controller-manager \
    spire-server/statefulset/spire-server temporal/deployment/temporal-frontend \
    postgres/deployment/postgres-postgresql nvke-controller/deployment/nvke-controller; do
    kubectl --kubeconfig "$kubeconfig" -n "${workload%%/*}" rollout status "${workload#*/}" --timeout=2m
  done
  # The controller's /readyz checks its database connection and Temporal frontend.
  kubectl --kubeconfig "$kubeconfig" --request-timeout=15s get --raw \
    /api/v1/namespaces/nvke-controller/services/http:nvke-controller-external:http/proxy/readyz >/dev/null
  # Check the live registration, including the attested service account for admin access.
  kubectl --kubeconfig "$kubeconfig" -n spire-server exec spire-server-0 -c spire-server -- \
    bin/spire-server entry show -spiffeID spiffe://nvkectl-bootstrap.nke.local/nvke-service/nvke-controller -output json |
    jq -e 'any(.entries[]; .admin and any(.selectors[]; .type == "k8s" and .value == "sa:nvke-controller"))' >/dev/null
  local owned_secret
  owned_secret="$(kubectl --kubeconfig "$kubeconfig" -n postgres get secret postgres-postgresql --ignore-not-found -o name)"
  if [[ -n "$owned_secret" ]]; then
    echo 'The PostgreSQL chart created its own Secret.' >&2
    exit 1
  fi
  # Read the original password from stdin. Socket readiness can precede TCP.
  # shellcheck disable=SC2016
  kubectl --kubeconfig "$kubeconfig" -n postgres exec -i deploy/postgres-postgresql -- timeout 60s sh -ec '
    test "$POSTGRES_USER" = postgres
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
  echo 'Helmfile changed a prerequisite database Secret.' >&2
  exit 1
fi
echo 'The provisioned seed is ready after two syncs with its original database credentials.'
