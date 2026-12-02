#!/bin/sh
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Keep the controller image's cosign on the version NVKR qualifies for the nvkr
# it ships, or on a recorded, temporary deviation from it.
#
#   nvkr-cosign-pin-check.sh <nvkr-policy> <arch> <cosign-version> <cosign-digest> [deviation]
#
# <nvkr-policy> is NVKR's inputs/policies/nvke-composite-qualification.yaml, from
# the nvkr module the image builds nvkr from. Its cosign.version and
# cosign.platformDigests are NVKR's pin. The image's cosign passes when:
#   - it is NVKR's pin, and no deviation is recorded; or
#   - a deviation is recorded, and it is a newer patch of NVKR's minor line.
# A deviation fails once NVKR's pin reaches or passes it, so the image returns
# to NVKR's pin as soon as NVKR moves.

set -eu

if [ "$#" -lt 4 ] || [ "$#" -gt 5 ]; then
  echo "usage: $0 <nvkr-policy> <arch> <cosign-version> <cosign-digest> [deviation]" >&2
  exit 2
fi
policy=$1 arch=$2 ours=$3 our_digest=$4 deviation=${5:-}

# The policy's top-level cosign block: two-space version, four-space platform digests.
theirs=$(awk '/^cosign:/ { c = 1; next } c && /^[^ ]/ { exit } c && $1 == "version:" { print $2; exit }' "${policy}")
their_digest=$(awk -v key="linux/${arch}:" '/^cosign:/ { c = 1; next } c && /^[^ ]/ { exit } c && $1 == key { print $2; exit }' "${policy}")
if [ -z "${theirs}" ] || [ -z "${their_digest}" ]; then
  echo "nvkr-cosign-pin-check: ${policy} pins no cosign for linux/${arch}" >&2
  exit 1
fi

if [ "${ours}" = "${theirs}" ] && [ "${our_digest}" = "${their_digest}" ]; then
  if [ -n "${deviation}" ]; then
    echo "nvkr-cosign-pin-check: cosign ${ours} is NVKR's pin; remove COSIGN_DEVIATION" >&2
    exit 1
  fi
  echo "cosign ${ours} is NVKR's pin"
  exit 0
fi

if [ -z "${deviation}" ]; then
  echo "nvkr-cosign-pin-check: cosign ${ours} (${our_digest}) is not NVKR's ${theirs} (${their_digest}) for this nvkr; use NVKR's pin, or record why in COSIGN_DEVIATION" >&2
  exit 1
fi

semver='^v[0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*$'
if ! echo "${ours}" | grep -Eq "${semver}" || ! echo "${theirs}" | grep -Eq "${semver}"; then
  echo "nvkr-cosign-pin-check: cannot compare cosign ${ours} with NVKR's ${theirs}" >&2
  exit 1
fi
if [ "${ours%.*}" != "${theirs%.*}" ]; then
  echo "nvkr-cosign-pin-check: a deviation may only move to a newer patch of NVKR's ${theirs%.*} line, not ${ours}" >&2
  exit 1
fi
if [ "${ours##*.}" -le "${theirs##*.}" ]; then
  echo "nvkr-cosign-pin-check: NVKR pins cosign ${theirs}, at or past ${ours}; drop COSIGN_DEVIATION and use NVKR's pin" >&2
  exit 1
fi
echo "cosign ${ours} deviates from NVKR's ${theirs}: ${deviation}"
