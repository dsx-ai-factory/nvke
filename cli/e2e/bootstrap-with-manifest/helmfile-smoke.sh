#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Verify signed OCI bundles and install the provisioned seed twice on disposable Kind.
# See README.md for the local image builds and invocation.

set -euo pipefail
umask 077

if [[ $# -ne 2 ]]; then
  echo "Usage: $0 <local-provisioned-image:tag> <local-controller-image:tag>" >&2
  exit 2
fi
for tool in clusterctl cosign crane go helm helmfile jq kind kubectl openssl oras shasum yq; do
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

registry_pid=
cleanup() {
  if [[ -n "$registry_pid" ]]; then
    kill "$registry_pid" 2>/dev/null || true
    wait "$registry_pid" 2>/dev/null || true
  fi
  rm -rf -- "$tmp"
}
trap cleanup EXIT

"$script_dir/stage-seed.sh" "$tmp/producer" "$1" "$2"
# A distinct, synthetic management-plane input exercises staging without a second install.
mkdir -p "$tmp/site/charts"
cp "$tmp/producer/charts/postgresql.tgz" "$tmp/site/charts/"
(cd "$tmp/site" && shasum -a 256 charts/postgresql.tgz >charts.sha256)
cat >"$tmp/site/helmfile.yaml" <<'YAML'
releases:
  - name: site-db
    namespace: site
    chart: ./charts/postgresql.tgz
YAML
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
fingerprint=$(openssl pkey -pubin -in "$tmp/signer.pub" -outform DER | shasum -a 256 | awk '{print $1}')
echo "Signer public key SHA-256 $fingerprint"

publish() {
  local role=$1 source=$2 repository="$host/nvke/$1" digest
  # COPYFILE_DISABLE avoids macOS adding extended attributes as extra tar entries.
  COPYFILE_DISABLE=1 tar -czf "$tmp/$role.tar.gz" -C "$source" .
  digest=$(cd "$tmp" && oras push --plain-http --format json --artifact-type application/vnd.nvke.install.v1 \
    "$repository:fixture" "$role.tar.gz:application/vnd.nvke.helmfile.v1+gzip" | jq -er '.digest')
  cosign sign --yes --key "$tmp/signer.key" --use-signing-config=false --tlog-upload=false \
    --allow-http-registry "$repository@$digest" >&2
  echo "$role subject $repository@$digest" >&2
  rm -rf -- "$source" "$tmp/$role.tar.gz"
  echo "$digest"
}
seed_digest=$(publish seed "$tmp/producer")
site_digest=$(publish site "$tmp/site")
mkdir "$tmp/consumer"
go -C "$repo_root/cli" test -tags helmfile_e2e -c -o "$tmp/install.test" ./internal/bootstrap/seedbundle
"$tmp/install.test" -test.v -test.run '^TestRegistryToKind$' -test.timeout 45m \
  -registry "$host" -seed-digest "$seed_digest" -site-digest "$site_digest" -signer "$tmp/signer.pub" -wrong-signer "$tmp/other.pub" \
  -staging "$tmp/consumer" -cluster "$cluster" -provider-image "$1" -controller-image "$2" \
  -check "$script_dir/check-seed.sh"
