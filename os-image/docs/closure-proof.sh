#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# The closure step, run with real apt: mark every package auto, install the
# lock's roots by name, then autoremove. See closure-proof.md.
#
# Runs as root inside an Ubuntu container. VARIANT is how the installer's kernels
# are installed (running, generic or bare3). ROOTS is what step 2 installs: lock,
# the base plus the kernel, the bootloader and layout packages and the required
# set, as the lock requests them, or base, the base alone, as a control.
#
#   ${NVKE_OS_CONTAINER_RUNTIME:-docker} run --rm -i -e VARIANT=running -e ROOTS=lock ubuntu:24.04 \
#     bash -s < os-image/docs/closure-proof.sh
#
# It exits 0 when apt did what the document says, and prints what it saw.

set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
VARIANT="${VARIANT:?VARIANT is required: running, generic or bare3}"
ROOTS="${ROOTS:-lock}"

say() { printf '\n=== %s\n' "$*"; }
installed() { dpkg-query -W -f='${Status}' "$1" 2>/dev/null | grep -q '^install ok installed$'; }
fail=0
expect() { # expect present|absent <package> <why>
  local want=$1 pkg=$2 why=$3 got=absent
  installed "${pkg}" && got=present
  if [[ "${got}" == "${want}" ]]; then
    printf 'ok    %-8s %-34s %s\n' "${want}" "${pkg}" "${why}"
  else
    printf 'FAIL  %-8s %-34s %s (it is %s)\n' "${want}" "${pkg}" "${why}" "${got}"
    fail=1
  fi
}

# mkdeb <dir> <name> <version> <depends> [extra control line...] builds an empty
# architecture-all package into <dir>.
mkdeb() {
  local out=$1 name=$2 version=$3 depends=$4 build line
  shift 4
  build=$(mktemp -d)
  mkdir -p "${build}/pkg/DEBIAN" "${out}"
  {
    printf 'Package: %s\nVersion: %s\nArchitecture: all\nMaintainer: proof <proof@example.com>\n' "${name}" "${version}"
    printf 'Description: closure proof package\n'
    [[ -z "${depends}" ]] || printf 'Depends: %s\n' "${depends}"
    for line in "$@"; do printf '%s\n' "${line}"; done
  } >"${build}/pkg/DEBIAN/control"
  dpkg-deb --build "${build}/pkg" "${out}/${name}_${version}_all.deb" >/dev/null
}

apt-get update -qq
apt-get install -y -qq apt-utils >/dev/null
# shellcheck disable=SC1091 # the container's file, not part of this repository
. /etc/os-release
RUNNING=$(uname -r)
echo "Ubuntu ${VERSION_ID}, apt $(apt-get --version | head -1), running kernel ${RUNNING}, variant ${VARIANT}, roots ${ROOTS}"

# The lock's required set: every Essential and Priority: required package. The
# lock adds it because apt resolves against an empty dpkg status.
REQUIRED=$(dpkg-query -W -f='${Package} ${Priority} ${Essential}\n' | awk '$2 == "required" || $3 == "yes" { print $1 }' | sort -u)

say "1. the installer leaves packages the base does not need"
# tree is a plain leftover. efibootmgr and cryptsetup-bin stand for the bootloader
# and layout depends, which the lock requests apart from the base.
apt-get install -y -qq tree efibootmgr cryptsetup-bin >/dev/null

say "2. the installer's kernels (${VARIANT})"
INST=/tmp/installer-debs
KERNELS=("linux-image-${RUNNING}")
case "${VARIANT}" in
  running) # the booted NVIDIA kernel behind the flavor metapackage, as curtin installs it
    mkdeb "${INST}" "linux-image-${RUNNING}" "${RUNNING}" ""
    mkdeb "${INST}" linux-image-nvidia 1.0 "linux-image-${RUNNING}"
    dpkg -i "${INST}/linux-image-${RUNNING}_${RUNNING}_all.deb" "${INST}/linux-image-nvidia_1.0_all.deb" >/dev/null
    ;;
  generic) # as running, plus the ISO's never-booted generic kernel behind its metapackages
    mkdeb "${INST}" "linux-image-${RUNNING}" "${RUNNING}" ""
    mkdeb "${INST}" linux-image-nvidia 1.0 "linux-image-${RUNNING}"
    mkdeb "${INST}" linux-image-5.0.0-1-generic 5.0.0-1 ""
    mkdeb "${INST}" linux-image-generic 5.0.0-1 "linux-image-5.0.0-1-generic"
    mkdeb "${INST}" linux-generic 5.0.0-1 "linux-image-generic"
    dpkg -i "${INST}/linux-image-${RUNNING}_${RUNNING}_all.deb" "${INST}/linux-image-nvidia_1.0_all.deb" \
      "${INST}/linux-image-5.0.0-1-generic_5.0.0-1_all.deb" "${INST}/linux-image-generic_5.0.0-1_all.deb" \
      "${INST}/linux-generic_5.0.0-1_all.deb" >/dev/null
    KERNELS+=(linux-image-5.0.0-1-generic)
    ;;
  bare3) # three versioned kernels and nothing depending on any of them
    mkdeb "${INST}" "linux-image-${RUNNING}" "${RUNNING}" ""
    mkdeb "${INST}" linux-image-5.0.0-1-generic 5.0.0-1 ""
    mkdeb "${INST}" linux-image-7.0.0-1-generic 7.0.0-1 ""
    dpkg -i "${INST}"/linux-image-*_all.deb >/dev/null
    KERNELS+=(linux-image-5.0.0-1-generic linux-image-7.0.0-1-generic)
    ;;
  *) echo "VARIANT is ${VARIANT}, not running, generic or bare3" >&2; exit 2 ;;
esac

say "3. a local repository with the base and the spec's kernel"
REPO=/srv/repo
mkdeb "${REPO}" linux-image-99.0.0-1-nvidia 99.0.0-1 ""
mkdeb "${REPO}" linux-image-nvidia 99.0.0-1 "linux-image-99.0.0-1-nvidia"
# The base needs jq and recommends bc. It has no kernel, bootloader or layout
# packages: the lock requests those apart from it.
mkdeb "${REPO}" nvke-node-base 1 "jq" "Recommends: bc"
(cd "${REPO}" && apt-ftparchive packages . >Packages)
echo "deb [trusted=yes] file:${REPO} ./" >/etc/apt/sources.list.d/proof.list
apt-get update -qq

say "4. mark every package auto"
apt-mark showmanual | xargs apt-mark auto >/dev/null
echo "manual packages now: $(apt-mark showmanual | wc -l)"

say "5. install the roots by name, with Recommends on as the lock resolves"
# shellcheck disable=SC2086 # one word per package name
case "${ROOTS}" in
  lock) WANT=$(printf '%s\n' nvke-node-base linux-image-nvidia efibootmgr cryptsetup-bin ${REQUIRED} | sort -u) ;;
  base) WANT=nvke-node-base ;;
  *) echo "ROOTS is ${ROOTS}, not lock or base" >&2; exit 2 ;;
esac
# shellcheck disable=SC2086 # one word per package name
apt-get install -y -qq ${WANT} >/dev/null
# apt-get install marks an installed, up-to-date package manual, but a package the
# install upgrades keeps its auto mark. So the roots listed here are the ones the
# install upgraded, which depends on how far the image lags the archive.
STILL_AUTO=$(comm -12 <(echo "${WANT}") <(apt-mark showauto | sort -u) | tr '\n' ' ')
echo "roots that apt-get install left auto: ${STILL_AUTO:-none}"
# shellcheck disable=SC2086
apt-mark manual ${WANT} >/dev/null
MANUAL=$(apt-mark showmanual | sort -u)
if [[ "${MANUAL}" == "${WANT}" ]]; then
  echo "ok    after apt-mark manual, the manual set is exactly the requested roots ($(wc -l <<<"${MANUAL}") packages)"
else
  echo "FAIL  the manual set differs from the requested roots:"
  diff <(echo "${WANT}") <(echo "${MANUAL}") || true
  fail=1
fi

say "6. what apt decides about kernels (Debug::pkgAutoRemove)"
apt-get -s -o Debug::pkgAutoRemove=true autoremove 2>&1 | grep -E '^(Found kernel|Amount of kernels|Keeping|Removing)' | sort -u || true

say "7. autoremove --purge"
apt-get -y --purge autoremove >/dev/null 2>&1

say "8. result"
expect absent tree "an installer leftover, not in the closure"
expect present jq "the base depends on it"
expect present bc "the base recommends it, and the lock resolves with Recommends on"
expect present nvke-node-base "the base"
if [[ "${ROOTS}" == lock ]]; then
  expect present linux-image-nvidia "a root: the lock requests the kernel"
  expect present linux-image-99.0.0-1-nvidia "the spec's kernel, from linux-image-nvidia"
  expect present efibootmgr "a root: a bootloader package the lock requests"
  expect present cryptsetup-bin "a root: a layout depend the lock requests"
else
  # The control: the base alone does not name them, so the step removes them.
  expect absent efibootmgr "not in the base's closure, so removed"
  expect absent cryptsetup-bin "not in the base's closure, so removed"
  expect absent linux-image-99.0.0-1-nvidia "the base does not bring the spec's kernel"
  # What else went: every required package the base's closure does not need.
  REMOVED_REQUIRED=$(for p in ${REQUIRED}; do installed "${p}" || printf '%s ' "${p}"; done)
  echo "required packages removed: ${REMOVED_REQUIRED:-none}"
fi
case "${VARIANT}" in
  running)
    expect present "linux-image-${RUNNING}" "the running kernel: apt always keeps it"
    ;;
  generic)
    expect present "linux-image-${RUNNING}" "the running kernel: apt always keeps it"
    expect present linux-image-generic "matches NeverAutoRemove (^linux-image-[a-z0-9]*\$)"
    expect present linux-image-5.0.0-1-generic "kept by linux-image-generic, which autoremove never removes"
    expect absent linux-generic "not in NeverAutoRemove and nothing depends on it"
    ;;
  bare3)
    expect present "linux-image-${RUNNING}" "the running kernel: apt always keeps it"
    expect absent linux-image-5.0.0-1-generic "neither running nor the newest other kernel"
    if [[ "${ROOTS}" == lock ]]; then
      expect absent linux-image-7.0.0-1-generic "neither running nor the newest other kernel: 99 is"
    else
      expect present linux-image-7.0.0-1-generic "the newest other kernel: 99 is not installed"
    fi
    ;;
esac

exit "${fail}"
