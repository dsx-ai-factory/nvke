#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Install the pinned OpenBao `bao` binary into .local/openbao/<ver>-<os>-<arch>/
# and print its absolute path, and nothing else, on stdout. Progress and errors
# go to stderr, so a caller can use it as:
#
#     NVKE_TEST_OPENBAO_BIN="$(hack/install-openbao.sh)"
#
# The version and the digests come from make/tool-versions.mk. Only an archive
# whose SHA-256 matches the committed digest is unpacked; on a mismatch nothing
# is left in the cache.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# shellcheck source=read-tool-version.sh
. "${repo_root}/hack/read-tool-version.sh"

version="$(read_tool_version OPENBAO_VERSION)"
case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) echo "ERROR: OpenBao install supports Linux and macOS" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "ERROR: OpenBao install supports amd64 and arm64" >&2; exit 1 ;;
esac
platform="${os}-${arch}"
checksum="$(read_tool_version "OPENBAO_SHA256_$(printf '%s_%s' "${os}" "${arch}" | tr '[:lower:]' '[:upper:]')")"
bin_dir="${repo_root}/.local/openbao/${version}-${platform}"

verify_sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    printf '%s  %s\n' "$1" "$2" | sha256sum -c - >&2
  else
    printf '%s  %s\n' "$1" "$2" | shasum -a 256 -c - >&2
  fi
}

if [[ ! -x "${bin_dir}/bao" ]]; then
  mkdir -p "${bin_dir}"
  tmp="$(mktemp -d "${bin_dir}/tmp.XXXXXX")"
  trap 'rm -rf "${tmp}"' EXIT
  trap 'exit 1' HUP INT TERM

  archive="openbao_${version}_${os}_${arch}.tar.gz"
  echo "Installing OpenBao ${version} (${platform})" >&2
  # Retry flags follow .github/workflows/README.md invariant 9, with longer
  # time limits: the ~70 MB archive outran 120 seconds per attempt on a
  # developer link, and curl's retries start the download over.
  curl -fSL --retry 8 --retry-all-errors --retry-max-time 1200 --connect-timeout 10 --max-time 600 \
    "https://github.com/openbao/openbao/releases/download/v${version}/${archive}" \
    -o "${tmp}/${archive}" >&2
  if ! verify_sha256 "${checksum}" "${tmp}/${archive}"; then
    rm -f "${tmp}/${archive}"
    echo "ERROR: ${archive} does not match the digest pinned in make/tool-versions.mk" >&2
    exit 1
  fi
  tar -xzf "${tmp}/${archive}" -C "${tmp}" bao
  # Same directory as the destination, so the rename is atomic and a reader
  # never sees a half-written binary.
  mv "${tmp}/bao" "${bin_dir}/bao"
fi

printf '%s\n' "${bin_dir}/bao"
