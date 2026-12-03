#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

set -euo pipefail

config="${INOTIFY_CONFIG:-/usr/lib/sysctl.d/90-nvke-inotify.conf}"
proc_dir="${INOTIFY_PROC_DIR:-/proc/sys/fs/inotify}"
checked=0
while read -r key equals minimum extra; do
  [[ -z "${key}" || "${key}" == \#* ]] && continue
  if [[ ! "${key}" =~ ^fs\.inotify\.(max_user_instances|max_user_watches|max_queued_events)$ ||
        "${equals}" != = || ! "${minimum}" =~ ^[0-9]+$ || -n "${extra}" ]]; then
    echo "check-inotify: invalid setting in ${config}: ${key}" >&2
    exit 1
  fi
  actual="$(cat "${proc_dir}/${key##*.}")"
  if [[ ! "${actual}" =~ ^[0-9]+$ ]] || (( actual < minimum )); then
    echo "check-inotify: ${key} is ${actual}, below image minimum ${minimum}" >&2
    exit 1
  fi
  checked=$((checked + 1))
done <"${config}"
[[ "${checked}" == 3 ]] || { echo 'check-inotify: expected three image defaults' >&2; exit 1; }
echo 'check-inotify: effective limits meet the image defaults'
