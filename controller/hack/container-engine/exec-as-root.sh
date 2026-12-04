#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Source it; it defines one function, for the shims in shim/.

# exec_as_root NAMES COMMAND [ARG...] runs COMMAND as root through `sudo -n`, or
# directly when already root. sudo drops the environment, so the variables in
# NAMES, a space-separated list, are passed on when they are set. The caller's
# PATH is not.
exec_as_root() {
  local names=()
  IFS=' ' read -r -a names <<<"$1"
  shift
  if (( EUID == 0 )); then
    exec "$@"
  fi
  local keep=() name
  for name in "${names[@]}"; do
    if [[ -n "${!name:-}" ]]; then
      keep+=("${name}")
    fi
  done
  local sudo_args=(-n)
  if (( ${#keep[@]} > 0 )); then
    sudo_args+=("--preserve-env=$(IFS=,; echo "${keep[*]}")")
  fi
  exec sudo "${sudo_args[@]}" "$@"
}
