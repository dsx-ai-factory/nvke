#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# What check.sh and check-ctrd.sh share. Source it; it defines functions and the
# failure count.

failures=0
ok() { echo "[container-engine] ok: $*"; }
warn() { echo "[container-engine] WARN: $*" >&2; }
fail() {
  echo "[container-engine] FAIL: $*" >&2
  failures=$((failures + 1))
}

# check_sudo ENGINE [WHY] fails, and ends the check, when sudo would prompt. WHY
# adds a reason to the one every engine has.
check_sudo() {
  if (( EUID != 0 )) && ! sudo -n true 2>/dev/null; then
    fail "passwordless sudo is required: containerd is a rootful service, ${2:+$2, }so every $1 call runs through 'sudo -n'," \
      "and a prompt would hang the tools that call it. Grant it (a NOPASSWD sudoers rule for this user), then run this again."
    # Nothing below can run as root without it.
    exit 1
  fi
}

# check_cni_plugins "PLUGIN..." DIR... fails for the plugins that none of the
# directories holds.
check_cni_plugins() {
  local plugins="$1" plugin dir found missing=()
  shift
  for plugin in ${plugins}; do
    found=false
    for dir in "$@"; do
      if [[ -x "${dir}/${plugin}" ]]; then
        found=true
        break
      fi
    done
    [[ "${found}" == true ]] || missing+=("${plugin}")
  done
  if (( ${#missing[@]} > 0 )); then
    fail "CNI plugins missing from $*: ${missing[*]}. Install the containernetworking plugins, or set CNI_PATH."
  else
    ok "CNI plugins in $*"
  fi
}

# check_not_overlay WHAT PATH FIX fails when PATH, or the nearest directory
# above it that exists, is on overlayfs: the nodes' own containerd cannot mount
# overlay there.
check_not_overlay() {
  local what="$1" path="$2" fix="$3" probe="$2" fstype
  while [[ ! -e "${probe}" && "${probe}" != / ]]; do probe="$(dirname "${probe}")"; done
  fstype="$(stat -f -c %T "${probe}" 2>/dev/null || true)"
  if [[ "${fstype}" == overlay* ]]; then
    fail "${what} ${path} is on ${fstype}: the nodes' containerd cannot mount overlay there. ${fix}"
  else
    ok "${what} ${path} is on ${fstype:-an unknown filesystem}"
  fi
}
