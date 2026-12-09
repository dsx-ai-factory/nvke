#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Run `packer build ... TEMPLATE` with the firmware -var flags inserted in front
# of the template, which Packer requires last. A neighbour pod's qemu postinst
# resets the shared /dev/kvm to 0660 for a few seconds (see check-acceleration
# in the Makefile); a build that starts QEMU inside that window dies at once
# although every check passed. Widen the device again and run the build once
# more, keeping the first attempt's log beside the second.
#
# The installer takes every Ubuntu package from one snapshot on
# snapshot.ubuntu.com and, with `fallback: abort`, gives up the moment that
# service answers a check with a 5xx: "aborting install since no mirror is
# usable". Packer then waits the full 30 minutes for an SSH that cannot come.
# Two guards:
#   - before each attempt, fetch the snapshot's InRelease files, retrying, so
#     an outage is reported before a VM boots;
#   - while Packer runs, watch the guest's serial console for that message,
#     stop Packer at once and start again, up to MIRROR_ATTEMPTS builds.
set -euo pipefail

# shellcheck source=qemu-arch.sh
source "$(dirname "${BASH_SOURCE[0]}")/qemu-arch.sh"
nvke_qemu_env "${ARCH:?}"

template="${!#}"
set -- "${@:1:$#-1}" \
  -var "efi_firmware_code=${OVMF_CODE:-$EFI_CODE_DEFAULT}" \
  -var "efi_firmware_vars=${OVMF_VARS_TEMPLATE:-$EFI_VARS_DEFAULT}" \
  "${template}"

# The pin is read from the template's variable defaults, so this file never
# holds a second copy of it. The environment overrides, as it does for Make.
hcl_default() {
  awk -v name="$1" '
    $0 ~ "^variable \"" name "\" " { in_block = 1 }
    in_block && $1 == "default" { gsub(/^[^"]*"|"[^"]*$/, ""); print; exit }
  ' "$(dirname "${BASH_SOURCE[0]}")/../variables.pkr.hcl"
}

snapshot_ready() {
  local release="${UBUNTU_RELEASE:-}" series codename base id suite
  [[ -n "${release}" ]] || return 0
  series="$(cut -d. -f1,2 <<<"${release}")"
  case "${series}" in
    24.04) codename=noble ;;
    26.04) codename=resolute ;;
    *) return 0 ;;
  esac
  command -v curl >/dev/null 2>&1 || return 0
  base="${UBUNTU_SNAPSHOT_BASE_URL:-$(hcl_default ubuntu_snapshot_base_url)}"
  id="${UBUNTU_SNAPSHOT:-$(hcl_default ubuntu_snapshot)}"
  [[ -n "${base}" && -n "${id}" ]] || return 0
  for suite in "${codename}" "${codename}-updates" "${codename}-backports" "${codename}-security"; do
    curl -fsSI --retry 3 --retry-all-errors --retry-delay "${PREFLIGHT_RETRY_DELAY:-5}" --max-time 30 \
      -o /dev/null "${base}/${id}/dists/${suite}/InRelease" || return 1
  done
}

wait_for_snapshot() {
  local tries="${PREFLIGHT_ATTEMPTS:-10}" n=1
  until snapshot_ready; do
    if ((n >= tries)); then
      echo "the Ubuntu snapshot did not answer after ${tries} checks; not starting a build that the installer would abort" >&2
      return 1
    fi
    echo "the Ubuntu snapshot is not answering (check ${n} of ${tries}); waiting before the next" >&2
    sleep "${PREFLIGHT_DELAY:-30}"
    n=$((n + 1))
  done
}

# The guest's serial console sits beside Packer's log, named for the variant.
console_log=""
if [[ -n "${PACKER_LOG_PATH:-}" ]]; then
  variant="$(basename "${PACKER_LOG_PATH}" .log)"
  console_log="$(dirname "${PACKER_LOG_PATH}")/${variant#packer-}-install-console.log"
fi

# Run one build. Exit 75 when the installer gave up for want of a mirror;
# Packer is stopped as soon as the message shows rather than at its SSH timeout.
run_build() {
  local pid status=0
  "$@" &
  pid=$!
  while kill -0 "${pid}" 2>/dev/null; do
    if [[ -n "${console_log}" && -f "${console_log}" ]] && grep -q 'no mirror is usable' "${console_log}"; then
      echo "the installer aborted: no mirror is usable; stopping Packer instead of waiting for SSH" >&2
      kill -TERM "${pid}" 2>/dev/null || true
      wait "${pid}" 2>/dev/null || true
      return 75
    fi
    sleep "${WATCH_SECONDS:-5}"
  done
  wait "${pid}" || status=$?
  return "${status}"
}

mirror_attempts="${MIRROR_ATTEMPTS:-3}"
mirror_try=1
kvm_retried=0
while :; do
  wait_for_snapshot || exit 1
  # A console log left by the last attempt would trip the watcher at once.
  [[ -n "${console_log}" && -f "${console_log}" ]] && : >"${console_log}"
  status=0
  run_build "$@" || status=$?
  if [[ "${status}" -eq 0 ]]; then
    exit 0
  fi

  if [[ "${status}" -eq 75 ]]; then
    if [[ -n "${PACKER_LOG_PATH:-}" && -f "${PACKER_LOG_PATH}" ]]; then
      mv -- "${PACKER_LOG_PATH}" "${PACKER_LOG_PATH%.log}.mirror-unusable-${mirror_try}.log"
    fi
    if ((mirror_try >= mirror_attempts)); then
      echo "the installer found no usable mirror in ${mirror_attempts} builds" >&2
      exit 1
    fi
    delay=$((mirror_try * ${MIRROR_BACKOFF_SECONDS:-60}))
    echo "retrying the build in ${delay}s (build ${mirror_try} of ${mirror_attempts} found no usable mirror)" >&2
    sleep "${delay}"
    mirror_try=$((mirror_try + 1))
    continue
  fi

  if [[ "${kvm_retried}" -eq 0 && -n "${PACKER_LOG_PATH:-}" && -f "${PACKER_LOG_PATH}" ]] &&
    grep -q 'Could not access KVM kernel module' "${PACKER_LOG_PATH}"; then
    echo "QEMU could not open /dev/kvm: a neighbour pod's qemu postinst resets its mode for a few seconds; widening it and retrying the build once" >&2
    mv -- "${PACKER_LOG_PATH}" "${PACKER_LOG_PATH%.log}.kvm-denied.log"
    sudo -n chmod 666 /dev/kvm 2>/dev/null || true
    kvm_retried=1
    continue
  fi
  exit "${status}"
done
