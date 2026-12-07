#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
# Runs inside nixpkgs' stock Linux builder as its unprivileged `builder` user,
# started from the serial console by build-packages-stock.sh, whose header lists
# the files this reads and writes in the /tmp/xchg share. The guest cannot reopen
# a file it created there, so each one is new and named with the run id.
set -uo pipefail
id=${1:?usage: stock-guest.sh RUN_ID}
xchg=${NKE_XCHG:-/tmp/xchg}
: >"$xchg/started-$id"
# Not `( ... ) || status=$?`: that would switch off the subshell's set -e.
(
  set -euo pipefail
  # shellcheck disable=SC1090
  . "$xchg/env-$id.sh"
  rm -f -- "$xchg/env-$id.sh"  # it can hold credentials such as NGC_API_KEY
  work=$HOME/nvke-build
  rm -rf -- "$work"
  mkdir -p "$work/src" "$work/artifacts"
  tar -xf "$xchg/src-$id.tar" -C "$work/src"
  # Rootless podman, configured as the package VM's podman module does: Docker
  # Hub for short names, NixOS's default policy.
  mkdir -p "$HOME/.config/containers"
  printf 'unqualified-search-registries = ["docker.io"]\n' >"$HOME/.config/containers/registries.conf"
  printf '{"default":[{"type":"insecureAcceptAnything"}]}\n' >"$HOME/.config/containers/policy.json"
  export REPO_ROOT=$work/src ARTIFACTS_DIR=$work/artifacts
  # GNU tar keeps archive modes by default only for root, and the package VM
  # builds as root; cni-ovn's image takes its file modes from an unpacked tree.
  export TAR_OPTIONS=--same-permissions
  nix --extra-experimental-features 'nix-command flakes' develop "$work/src/os-image#package-build" \
    --command bash "$work/src/os-image/nix/build-guest.sh"
  tar -cf "$xchg/out-$id.tar" -C "$work/artifacts" .
) >"$xchg/log-$id" 2>&1
echo "$?" >"$xchg/status-$id"
systemctl poweroff
