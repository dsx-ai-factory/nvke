#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Prepares a development OpenBao server for NVKE external PKI:
#
#   setup.sh OUT_DIR <setup-vault-pki.sh arguments>
#
# With an admin token for the server in VAULT_TOKEN, its address in VAULT_ADDR
# and the CA of its listener in VAULT_CACERT, it creates the namespace nvke when
# it is missing, runs deploy/setup-vault-pki.sh in that namespace with the
# remaining arguments, and writes what a client of the root needs to OUT_DIR:
#
#   root-issuer-id   the ID of the root issuer nvke-root
#   root-ca.crt      the root certificate, PEM
#   root-ca.sha384   the SHA-384 of the root certificate's DER, lowercase hex
#
# The vault CLI is the pinned OpenBao binary from hack/install-openbao.sh,
# linked as vault. A rerun is safe: the setup script is idempotent.
set -euo pipefail

[[ $# -ge 1 ]] || { echo "usage: ${0##*/} OUT_DIR <setup-vault-pki.sh arguments>" >&2; exit 2; }
out_dir="$1"
shift
: "${VAULT_ADDR:?VAULT_ADDR must be set}"
: "${VAULT_TOKEN:?VAULT_TOKEN must be set}"
command -v openssl >/dev/null || { echo "openssl is required" >&2; exit 1; }

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
bao="$("${repo_root}/hack/install-openbao.sh")"
bin_dir="$(mktemp -d)"
trap 'rm -rf "${bin_dir}"' EXIT
ln -s "${bao}" "${bin_dir}/vault"
export PATH="${bin_dir}:${PATH}"
# bao reads its BAO_* variables before the VAULT_* ones; only the VAULT_* ones may remain.
unset BAO_ADDR BAO_TOKEN BAO_CACERT BAO_NAMESPACE VAULT_NAMESPACE

# Tilt's port-forward to the server can start after the server is ready.
for _ in $(seq 60); do
  vault status >/dev/null 2>&1 && break
  sleep 2
done
vault status >/dev/null || { echo "OpenBao at ${VAULT_ADDR} is not reachable or is sealed" >&2; exit 1; }

vault namespace lookup nvke >/dev/null 2>&1 || vault namespace create nvke >/dev/null
VAULT_NAMESPACE=nvke "${repo_root}/deploy/setup-vault-pki.sh" "$@"

mkdir -p "${out_dir}"
# The controller's Tilt release watches these files, so each is replaced only
# when its content changes: a rerun against the same root redeploys nothing.
VAULT_NAMESPACE=nvke vault read -field=issuer_id nvke-pki/issuer/nvke-root >"${out_dir}/root-issuer-id.new"
VAULT_NAMESPACE=nvke vault read -field=certificate nvke-pki/issuer/nvke-root >"${out_dir}/root-ca.crt.new"
openssl x509 -in "${out_dir}/root-ca.crt.new" -outform DER | openssl dgst -sha384 -r | cut -d' ' -f1 >"${out_dir}/root-ca.sha384.new"
for file in root-issuer-id root-ca.crt root-ca.sha384; do
  test -s "${out_dir}/${file}.new"
  if cmp -s "${out_dir}/${file}.new" "${out_dir}/${file}"; then
    rm -f "${out_dir}/${file}.new"
  else
    mv "${out_dir}/${file}.new" "${out_dir}/${file}"
  fi
done

echo "OpenBao namespace:   nvke"
echo "Root issuer ID:      $(cat "${out_dir}/root-issuer-id")"
echo "Root CA SHA-384:     $(cat "${out_dir}/root-ca.sha384")"
echo "Root CA certificate: ${out_dir}/root-ca.crt"
