#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Build the kata-deploy image that the kind host cluster needs on arm64.
#
# Kata Containers 4.4.0 has what Cloud Hypervisor with the Rust runtime needs
# on arm64, but for one file. Its kata-deploy image for arm64 holds the Cloud
# Hypervisor program and a Rust shim that drives it, and its installer knows
# the shim clh-runtime-rs there. It does not hold
# configuration-clh-runtime-rs.toml: the release build makes that file only
# where the options of the architecture name the program, and those of arm64
# do not.
#
# This script makes the file with the Makefile of the Rust runtime, puts it
# into the tarball of the Rust shim of the kata-deploy image of Kata, and
# builds an image from that image with the tarball in the place of its own.
# Nothing else in the image changes. On arm64 up.sh loads the image into the
# kind nodes, and kata-deploy-values-arm64.yaml gives the chart its name.
#
# The script and that image can go when a Kata release has the configuration
# for arm64.
#
# On amd64 the image of Kata has the file, and the script does nothing.
#
# Usage:
#   KATA_SRC=<root of a Kata Containers 4.4.0 tree> ./kata-deploy-image.sh
#
# The tree is the one that README.md builds the guest image from. The script
# needs Docker, make, tar and zstd. It compiles nothing, and it leaves the tree
# as it found it.

set -euo pipefail

KATA_VERSION="${KATA_VERSION:-4.4.0}"
# The image of Kata, and the name of the image that this script builds. up.sh
# has the same default for the second one, and kata-deploy-values-arm64.yaml
# names it, so a change here is a change there.
KATA_DEPLOY_SOURCE_IMAGE="${KATA_DEPLOY_SOURCE_IMAGE:-quay.io/kata-containers/kata-deploy:${KATA_VERSION}}"
KATA_DEPLOY_IMAGE="${KATA_DEPLOY_IMAGE:-podvm-kata-deploy:${KATA_VERSION}}"

CONFIG_NAME=configuration-clh-runtime-rs.toml
CONFIG_DIR=opt/kata/share/defaults/kata-containers/runtime-rs
TARBALL=kata-static-shim-v2-rust.tar.zst
TARBALLS_DIR=/opt/kata-artifacts/tarballs

log() { printf '\n=== %s\n' "$*" >&2; }
die() {
  printf 'kata-deploy-image: %s\n' "$*" >&2
  exit 1
}

case "$(uname -m)" in
  aarch64 | arm64) ;;
  *)
    echo "kata-deploy-image: nothing to do on $(uname -m): the kata-deploy image of Kata has ${CONFIG_NAME} there"
    exit 0
    ;;
esac

[[ -n "${KATA_SRC:-}" ]] || die "set KATA_SRC to the root of a Kata Containers ${KATA_VERSION} tree"
runtime_rs="${KATA_SRC}/src/runtime-rs"
[[ -f "${runtime_rs}/config/${CONFIG_NAME}.in" ]] || die "no ${runtime_rs}/config/${CONFIG_NAME}.in: KATA_SRC is not a Kata Containers tree"
for tool in docker make tar zstd; do
  command -v "${tool}" >/dev/null || die "${tool} is not on the search path"
done

work="$(mktemp -d)"
container=""
cleanup() {
  [[ -z "${container}" ]] || docker rm "${container}" >/dev/null 2>&1 || true
  rm -rf "${work}"
}
trap cleanup EXIT

log "${CONFIG_NAME} from ${KATA_SRC}"
# PREFIX is the one of the release build of Kata. CLHCMD is what the options of
# arm64 lack in Kata 4.4.0: with it the Makefile has a rule for the file. It is
# on the command line, so a later tree that has it in its options gives the
# same file. The rule is a sed over the .in file. make prints a line when the
# machine has no cargo, which the rule does not need, so its output shows only
# when it fails.
generated="${runtime_rs}/config/${CONFIG_NAME}"
was_there=no
[[ -e "${generated}" ]] && was_there=yes
if ! make -C "${runtime_rs}" PREFIX=/opt/kata CLHCMD=cloud-hypervisor "config/${CONFIG_NAME}" >"${work}/make.out" 2>&1; then
  cat "${work}/make.out" >&2
  die "the Makefile of the Rust runtime did not make ${CONFIG_NAME}"
fi
mkdir -p "${work}/add/${CONFIG_DIR}"
cp "${generated}" "${work}/add/${CONFIG_DIR}/${CONFIG_NAME}"
chmod 0644 "${work}/add/${CONFIG_DIR}/${CONFIG_NAME}"
[[ "${was_there}" == yes ]] || rm -f "${generated}"
grep -q '^\[hypervisor\.clh\]$' "${work}/add/${CONFIG_DIR}/${CONFIG_NAME}" || die "${CONFIG_NAME} has no [hypervisor.clh] part"
if grep -q '@[A-Z_]*@' "${work}/add/${CONFIG_DIR}/${CONFIG_NAME}"; then
  die "${CONFIG_NAME} still has a placeholder of its .in file"
fi

log "the tarball of the Rust shim from ${KATA_DEPLOY_SOURCE_IMAGE}"
container="$(docker create --platform linux/arm64 "${KATA_DEPLOY_SOURCE_IMAGE}")"
docker cp -q "${container}:${TARBALLS_DIR}/${TARBALL}" "${work}/${TARBALL}"
zstd --decompress --quiet "${work}/${TARBALL}" -o "${work}/shim.tar"
if tar --list --file "${work}/shim.tar" | grep -q "/${CONFIG_NAME}\$"; then
  die "${KATA_DEPLOY_SOURCE_IMAGE} has ${CONFIG_NAME} already: this script and the image of kata-deploy-values-arm64.yaml can go"
fi
# The members of the tarball start with ./opt/kata, and the installer of
# kata-deploy takes that prefix off.
tar --append --file "${work}/shim.tar" --directory "${work}/add" --owner=0 --group=0 --numeric-owner \
  "./${CONFIG_DIR}/${CONFIG_NAME}"
mkdir -p "${work}/context"
zstd --quiet "${work}/shim.tar" -o "${work}/context/${TARBALL}"

log "the image ${KATA_DEPLOY_IMAGE}"
cat >"${work}/context/Dockerfile" <<EOF
FROM ${KATA_DEPLOY_SOURCE_IMAGE}
COPY ${TARBALL} ${TARBALLS_DIR}/${TARBALL}
EOF
docker build --quiet --platform linux/arm64 --tag "${KATA_DEPLOY_IMAGE}" "${work}/context" >/dev/null
log "built ${KATA_DEPLOY_IMAGE}: load it with up.sh"
