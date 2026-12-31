#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Deploy signed seed and management-plane bundles on two disposable Kind clusters.
# See README.md for the local image builds and invocation.

set -euo pipefail
umask 077

if [[ $# -ne 2 ]]; then
  echo "Usage: $0 <local-provisioned-image:tag> <local-controller-image:tag>" >&2
  exit 2
fi
for tool in clusterctl cosign crane go helm helmfile jq kind kubectl oras shasum yq; do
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
cosign_version=$("${MAKE:-make}" -s -C "$repo_root" print-COSIGN_VERSION)
[[ "$(cosign version 2>&1 | awk '$1 == "GitVersion:" { print $2 }')" == "$cosign_version" ]] || { echo "Expected Cosign $cosign_version." >&2; exit 1; }

tmp="$(mktemp -d "${TMPDIR:-/tmp}/nvke-helmfile.XXXXXXXX")"
cluster="nvke-helmfile-$(basename "$tmp" | cut -d. -f2 | tr '[:upper:]' '[:lower:]')"

registry_pid=
cleanup() {
  if [[ -n "$registry_pid" ]]; then
    kill "$registry_pid" 2>/dev/null || true
    wait "$registry_pid" 2>/dev/null || true
  fi
  # The test deletes both clusters itself. A timeout or a kill skips that.
  # The explicit path keeps Kind from locking the caller's kubeconfig.
  kind delete cluster --name "$cluster" --kubeconfig "$tmp/kubeconfig" >/dev/null 2>&1 || true
  kind delete cluster --name "$cluster-site" --kubeconfig "$tmp/kubeconfig" >/dev/null 2>&1 || true
  rm -rf -- "$tmp"
}
trap cleanup EXIT

"$script_dir/stage-seed.sh" "$tmp/producer" "$1" "$2"
# The site uses the same runnable stack with its own SPIRE identity.
cp -R "$tmp/producer" "$tmp/site"
sed -e 's/nvkectl-bootstrap\.nke\.local/nvkectl-site.nke.local/g' \
    -e 's/clusterName: nvkectl-bootstrap$/clusterName: nvkectl-site/' \
    "$tmp/producer/helmfile.yaml" >"$tmp/site/helmfile.yaml"
crane registry serve --address 127.0.0.1:0 >"$tmp/registry.log" 2>&1 &
registry_pid=$!
for _ in {1..60}; do
  port=$(awk '/serving on port [0-9]+$/ { print $NF; exit }' "$tmp/registry.log")
  if [[ -n "$port" ]]; then break; fi
  kill -0 "$registry_pid" || { cat "$tmp/registry.log" >&2; exit 1; }
  sleep 1
done
host="127.0.0.1:${port:?registry did not start}"
export COSIGN_PASSWORD=''
cosign generate-key-pair --output-key-prefix "$tmp/signer"
cosign generate-key-pair --output-key-prefix "$tmp/other"

# publish sets digest. A command substitution would hide a failed push or signature.
publish() {
  local name=$1 source=$2 repository="$host/nvke/$1"
  # COPYFILE_DISABLE avoids macOS adding extended attributes as extra tar entries.
  COPYFILE_DISABLE=1 tar -czf "$tmp/$name.tar.gz" -C "$source" .
  digest=$(cd "$tmp" && oras push --plain-http --format json --artifact-type application/vnd.nvke.install.v1 \
    "$repository:fixture" "$name.tar.gz:application/vnd.nvke.helmfile.v1+gzip" | jq -er '.digest')
  cosign sign --yes --key "$tmp/signer.key" --use-signing-config=false --tlog-upload=false \
    --allow-http-registry "$repository@$digest" >&2
  echo "$name subject $repository@$digest" >&2
  rm -rf -- "$source" "$tmp/$name.tar.gz"
}
publish seed "$tmp/producer"
seed_digest=$digest
publish site "$tmp/site"
site_digest=$digest
# The test reads both bundles from this install manifest.
mkdir "$tmp/release"
cat >"$tmp/release/install-manifest.yaml" <<EOF
apiVersion: nvke.nvidia.com/v1alpha1
kind: InstallManifest
metadata:
  name: helmfile-smoke
spec:
  bootstrapInfraProvider: provisioned
  seedBundle:
    deploymentTool: helmfile
    location: oci://$host/nvke/seed
    digest: $seed_digest
  managementPlaneBundle:
    deploymentTool: helmfile
    location: oci://$host/nvke/site
    digest: $site_digest
EOF
# The test keeps its state under $tmp, so the cleanup removes it after a timeout too.
mkdir "$tmp/consumer" "$tmp/state"
go -C "$repo_root/cli" test -tags helmfile_e2e -c -o "$tmp/nvkedeploy.test" ./internal/nvkedeploy
TMPDIR="$tmp/state" "$tmp/nvkedeploy.test" -test.v -test.run '^TestRegistryToKind$' -test.timeout 45m \
  -registry "$host" -install-manifest "$tmp/release/install-manifest.yaml" -signer "$tmp/signer.pub" -wrong-signer "$tmp/other.pub" \
  -temp-dir "$tmp/consumer" -cluster "$cluster" -provider-image "$1" -controller-image "$2" \
  -check "$script_dir/check-nvke-stack.sh"
