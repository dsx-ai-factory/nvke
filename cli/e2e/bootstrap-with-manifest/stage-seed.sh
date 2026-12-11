#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Stage the source-chart test fixture in a new directory. Release producers
# supply their own verified chart archives and image selections at these paths.
set -euo pipefail
if [[ $# -ne 3 ]]; then
  echo "Usage: $0 <new-directory> <provisioned-image:tag> <controller-image:tag>" >&2
  exit 2
fi
bundle=$1
for image in "$2" "$3"; do
  if [[ "${image##*/}" != ?*:?* || "$image" == *@* ]]; then
    echo 'Local smoke images must have a tag.' >&2
    exit 2
  fi
done
script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd "$script_dir/../../.." && pwd)
manifest="$repo_root/cli/internal/bootstrap/manifest/bootstrap-manifest.yaml"
[[ "$(yq --version)" == *mikefarah/yq/*v4.* ]] || { echo 'Expected mikefarah/yq v4.' >&2; exit 1; }
capi=$("${MAKE:-make}" -s -C "$repo_root" print-CAPI_VERSION)
[[ "$(clusterctl version -o short)" == "$capi" ]] || { echo "Expected clusterctl $capi." >&2; exit 1; }

# Reserve a fresh destination before installing the cleanup trap. A failed
# stage leaves the caller free to retry with the same path.
mkdir "$bundle"
bundle=$(cd "$bundle" && pwd)
tmp=""
cleanup() {
  local status=$?
  if [[ -n "$tmp" ]]; then rm -rf -- "$tmp"; fi
  if [[ $status -ne 0 ]]; then rm -rf -- "$bundle"; fi
}
trap cleanup EXIT
tmp=$(mktemp -d)
mkdir "$bundle/charts" "$bundle/values"

cp "$script_dir/helmfile.yaml" "$bundle/"
cp "$repo_root/cli/internal/bootstrap/controllerdeploy/manifests/"{controller,postgres,spire,temporal}-values.yaml "$bundle/values/"
jq -n --arg repository "${2%:*}" --arg tag "${2##*:}" \
  '{manager: {image: {$repository, $tag, pullPolicy: "IfNotPresent"}}}' >"$bundle/values/provider-image.yaml"
jq -n --arg repository "${3%:*}" --arg tag "${3##*:}" \
  '{image: {$repository, $tag, digest: "", pullPolicy: "IfNotPresent"}}' >"$bundle/values/controller-image.yaml"

# Package in separate directories so each archive has a stable bundle-relative name.
package() {
  local chart=$1 name=$2
  mkdir "$tmp/$name"
  helm package "$chart" --destination "$tmp/$name"
  mv "$tmp/$name/"*.tgz "$bundle/charts/$name.tgz"
}
package "$repo_root/controller/deploy/charts/controller" nvke-controller
package "$repo_root/controller/deploy/charts/postgresql" postgresql
"${MAKE:-make}" -C "$repo_root/cluster-api-provider-provisioned" chart-package CHART_OUTPUT_DIR="$tmp/provisioned"
mv "$tmp/provisioned/"*.tgz "$bundle/charts/provisioned.tgz"

for name in spire-crds spire temporal; do
  pin=$(NAME="$name" yq -e -r '.components[strenv(NAME)].chart | [.name, .repo, .version, .sha256] | @tsv' "$manifest")
  IFS=$'\t' read -r chart repo version digest <<<"$pin"
  helm pull "$chart" --repo "$repo" --version "$version" --destination "$tmp"
  archive="$tmp/$chart-$version.tgz"
  printf '%s  %s\n' "$digest" "$archive" | shasum -a 256 -c -
  mv "$archive" "$bundle/charts/$name.tgz"
done

cert_manager=$("${MAKE:-make}" -s -C "$repo_root" print-CERT_MANAGER_VERSION)
cd "$tmp"
curl -fsSL --retry 5 --retry-all-errors "https://charts.jetstack.io/charts/cert-manager-$cert_manager.tgz" -o cert-manager.tgz
for component in core bootstrap control-plane; do
  file="$component-components.yaml"
  curl -fsSL --retry 5 --retry-all-errors \
    "https://github.com/kubernetes-sigs/cluster-api/releases/download/$capi/$file" -o "$file"
done
shasum -a 256 -c "$script_dir/upstream.sha256"
mv cert-manager.tgz "$bundle/charts/"

# CAPI publishes component manifests. Resolve their default substitutions while
# staging and pass the resulting YAML through Helm verbatim, including CRD schemas.
mkdir home
printf '{}\n' >clusterctl.yaml
for component in core bootstrap control-plane; do
  chart="source-$component"
  mkdir -p "$chart/templates"
  printf 'apiVersion: v2\nname: capi-%s\nversion: %s\n' "$component" "${capi#v}" >"$chart/Chart.yaml"
  # clusterctl normally reads feature gates from the environment. Use upstream
  # defaults consistently and preserve clusterctl discovery of the provider CRDs.
  env -i PATH="$PATH" HOME="$tmp/home" clusterctl generate yaml --config "$tmp/clusterctl.yaml" --from "$component-components.yaml" |
    yq '(select(.kind == "CustomResourceDefinition") | .metadata.labels."clusterctl.cluster.x-k8s.io") = ""' >"$chart/resources.yaml"
  printf '{{ .Files.Get "resources.yaml" }}\n' >"$chart/templates/provider.yaml"
  package "$chart" "capi-$component"
done

(cd "$bundle" && shasum -a 256 charts/*.tgz >charts.sha256)
