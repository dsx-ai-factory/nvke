#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Check a live NVKE stack and preserve its first observed credentials for the retry.
set -euo pipefail
umask 077
if [[ $# -ne 4 ]]; then
  echo "Usage: $0 <kubeconfig> <state-directory> <revision> <trust-domain>" >&2
  exit 2
fi
# Helm reads these next to --kubeconfig. The deploy removes them too.
unset "${!HELM_KUBE@}" HELM_NAMESPACE
kubeconfig=$1
state=$2
revision=$3
trust_domain=$4

secret_version() {
  local ns
  for ns in postgres temporal nvke-controller; do
    kubectl --kubeconfig "$kubeconfig" -n "$ns" get secret nvke-database \
      -o 'jsonpath={.metadata.uid}/{.metadata.resourceVersion}{"\n"}'
  done
}

if [[ "$revision" == 1 ]]; then
  secret_version >"$state/secrets"
  kubectl --kubeconfig "$kubeconfig" -n postgres get secret nvke-database -o json | jq -jr '.data.password | @base64d' >"$state/password"
  kubectl --kubeconfig "$kubeconfig" get namespace kube-system -o jsonpath='{.metadata.uid}' >"$state/cluster-uid"
else
  diff "$state/secrets" <(secret_version)
fi
releases="$(helm --kubeconfig "$kubeconfig" list -A -o json)"
jq -e --arg revision "$revision" '
  (map(.name) | sort) == ["capi-bootstrap","capi-control-plane","capi-core","cert-manager","nvke-controller","postgres","provisioned","spire","spire-crds","temporal"]
  and all(.[]; (.revision | tostring) == $revision and .status == "deployed")
' <<<"$releases" >/dev/null || {
  echo "Expected the ten releases deployed at revision $revision, found:" >&2
  jq -r '.[] | "\(.name) revision \(.revision) \(.status)"' <<<"$releases" >&2
  exit 1
}
kubectl --kubeconfig "$kubeconfig" wait --for=condition=Established --timeout=2m \
  crd/provisionedclusters.infrastructure.cluster.x-k8s.io \
  crd/provisionedhostclaims.infrastructure.cluster.x-k8s.io \
  crd/provisionedmachines.infrastructure.cluster.x-k8s.io \
  crd/provisionedmachinetemplates.infrastructure.cluster.x-k8s.io
kubectl --kubeconfig "$kubeconfig" -n provisioned-system rollout status \
  deployment/provisioned-controller-manager --timeout=2m
kubectl --kubeconfig "$kubeconfig" -n provisioned-system wait --for=condition=Ready --timeout=2m \
  pod -l app.kubernetes.io/name=cluster-api-provider-provisioned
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
  bin/spire-server entry show -spiffeID "spiffe://$trust_domain/nvke-service/nvke-controller" -output json |
  jq -e 'any(.entries[]; .admin and any(.selectors[]; .type == "k8s" and .value == "sa:nvke-controller"))' >/dev/null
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
' <"$state/password"

echo "All ten releases in $trust_domain at revision $revision are ready with the original database credentials."
