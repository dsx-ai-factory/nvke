#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# The closure step, proved with real apt: mark every package auto, install the
# base metapackage, then autoremove. See closure-proof.md.
#
# Runs as root inside an Ubuntu container, with VARIANT in meta, bare or
# notrunning (how the installer's kernel is installed):
#
#   docker run --rm -i -e VARIANT=meta ubuntu:24.04 bash -s < os-image/docs/closure-proof.sh
#
# It exits 0 when apt did what the document says, and prints what it saw.

set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
VARIANT="${VARIANT:?VARIANT is required: meta, bare or notrunning}"

say() { printf '\n=== %s\n' "$*"; }
installed() { dpkg-query -W -f='${Status}' "$1" 2>/dev/null | grep -q '^install ok installed$'; }
fail=0
expect() { # expect present|absent <package> <why>
  local want=$1 pkg=$2 why=$3 got=absent
  installed "${pkg}" && got=present
  if [[ "${got}" == "${want}" ]]; then
    printf 'ok    %-8s %-32s %s\n' "${want}" "${pkg}" "${why}"
  else
    printf 'FAIL  %-8s %-32s %s (it is %s)\n' "${want}" "${pkg}" "${why}" "${got}"
    fail=1
  fi
}

# mkdeb <name> <version> <depends> builds an empty architecture-all package.
mkdeb() {
  local dir
  dir=$(mktemp -d)
  mkdir -p "${dir}/pkg/DEBIAN" /tmp/debs
  {
    printf 'Package: %s\nVersion: %s\nArchitecture: all\nMaintainer: proof <proof@example.com>\n' "$1" "$2"
    printf 'Description: closure proof package\n'
    [[ -z "$3" ]] || printf 'Depends: %s\n' "$3"
  } >"${dir}/pkg/DEBIAN/control"
  dpkg-deb --build "${dir}/pkg" "/tmp/debs/$1_$2_all.deb" >/dev/null
}

apt-get update -qq
. /etc/os-release
echo "Ubuntu ${VERSION_ID}, apt $(apt-get --version | head -1), kernel $(uname -r)"

say "1. the installer leaves packages the base does not need"
apt-get install -y -qq --no-install-recommends tree bc >/dev/null

say "2. the installer's kernel (${VARIANT})"
RUNNING=$(uname -r)
case "${VARIANT}" in
  meta) # the running kernel, installed through a metapackage like linux-image-generic
    INSTALLER_KERNEL="linux-image-${RUNNING}"
    mkdeb "${INSTALLER_KERNEL}" "${RUNNING}" ""
    mkdeb linux-image-installer "${RUNNING}" "${INSTALLER_KERNEL}"
    dpkg -i "/tmp/debs/${INSTALLER_KERNEL}_${RUNNING}_all.deb" "/tmp/debs/linux-image-installer_${RUNNING}_all.deb" >/dev/null
    ;;
  bare) # the running kernel, with nothing depending on it
    INSTALLER_KERNEL="linux-image-${RUNNING}"
    mkdeb "${INSTALLER_KERNEL}" "${RUNNING}" ""
    dpkg -i "/tmp/debs/${INSTALLER_KERNEL}_${RUNNING}_all.deb" >/dev/null
    ;;
  notrunning) # control: an older kernel that is not the running one
    INSTALLER_KERNEL="linux-image-5.0.0-1-generic"
    mkdeb "${INSTALLER_KERNEL}" 5.0.0-1 ""
    dpkg -i "/tmp/debs/${INSTALLER_KERNEL}_5.0.0-1_all.deb" >/dev/null
    ;;
  *) echo "VARIANT is ${VARIANT}, not meta, bare or notrunning" >&2; exit 2 ;;
esac

say "3. mark every package auto"
apt-mark showmanual | xargs apt-mark auto >/dev/null
echo "manual packages now: $(apt-mark showmanual | wc -l)"

say "4. install the base: a metapackage that needs jq and brings the spec's kernel"
mkdeb linux-image-99.0.0-1-nvidia 99.0.0-1 ""
mkdeb linux-image-nvidia 99.0.0-1 "linux-image-99.0.0-1-nvidia"
mkdeb nvke-node-base 1 "jq, linux-image-nvidia"
apt-get install -y -qq --no-install-recommends \
  /tmp/debs/linux-image-99.0.0-1-nvidia_99.0.0-1_all.deb /tmp/debs/linux-image-nvidia_99.0.0-1_all.deb \
  /tmp/debs/nvke-node-base_1_all.deb >/dev/null
echo "manual packages now: $(apt-mark showmanual | tr '\n' ' ')"

say "5. what apt decides about kernels (Debug::pkgAutoRemove)"
apt-get -s -o Debug::pkgAutoRemove=true autoremove 2>&1 | grep -E '^(Found kernel|Amount of kernels|Keeping previous)' | sort -u

say "6. autoremove --purge"
apt-get -y --purge autoremove >/dev/null 2>&1

say "7. result"
expect absent tree "an installer leftover, not in the closure"
expect absent bc "an installer leftover, not in the closure"
expect present jq "in the closure: the base depends on it"
expect present nvke-node-base "the base"
expect present linux-image-99.0.0-1-nvidia "the spec's kernel, from the base"
# The finding: apt keeps the running kernel and the two newest, whatever their mark.
expect present "${INSTALLER_KERNEL}" "the installer's kernel survives autoremove"

exit "${fail}"
