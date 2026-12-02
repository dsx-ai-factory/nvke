#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Remove what up.sh made: the simulator, the kind cluster, the loop devices with
# their files, and the Docker network of the node network. Delete each tenant
# cluster through the NVKE API first: that is the way a worker container of the
# simulator goes. After a run that failed, or with a simulator that is gone,
# worker containers can still be there, and this script removes them. A
# control plane pod that still runs is gone with the kind cluster, and
# detach-loop.sh then frees its volumes from the loop devices of the kubelet.
#
# The kernel modules and the inotify limit of the step host stay.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-podvm}"
STATE_DIR="${PODVM_KIND_STATE_DIR:-${XDG_STATE_HOME:-${HOME}/.local/state}/podvm-kind}"
NODE_NETWORK=podvm-nodenet

log() { printf '\n=== %s\n' "$*" >&2; }
as_root() { if [[ "$(id -u)" -eq 0 ]]; then "$@"; else sudo "$@"; fi; }

pid_file="${STATE_DIR}/nico-sim/nico-sim.pid"
if [[ -s "${pid_file}" ]] && kill -0 "$(cat "${pid_file}")" 2>/dev/null; then
  log "stopping nico-sim"
  kill "$(cat "${pid_file}")"
fi
rm -f "${pid_file}"

log "deleting the kind cluster ${KIND_CLUSTER_NAME}"
kind delete cluster --name "${KIND_CLUSTER_NAME}"

# The loop devices that sit on the files of this directory, and those whose
# file was here and is deleted: a loop device stays on a file that is
# deleted. loop-devices.sh takes a device by the file itself and not by its
# path, so a device of another container with the same path stays.
log "detaching the loop devices of ${STATE_DIR}/disks"
devices=""
if [[ -d "${STATE_DIR}/disks" ]]; then
  devices="$(as_root "${HERE}/loop-devices.sh" "${STATE_DIR}/disks" | awk '{print $1}')"
fi
if [[ -n "${devices}" ]]; then
  # shellcheck disable=SC2086  # one argument for each device
  as_root "${HERE}/detach-loop.sh" ${devices}
fi
rm -f "${STATE_DIR}"/disks/*.img

# A worker of the simulator is a container on the node network, and Docker
# does not remove a network that a container is on. The label is the one that
# the simulator gives each container that it makes.
workers="$(docker ps --all --quiet --filter "label=nvidia.com/nico-containers.managed=true" --filter "network=${NODE_NETWORK}")"
if [[ -n "${workers}" ]]; then
  log "removing the worker containers of nico-sim on ${NODE_NETWORK}"
  # shellcheck disable=SC2086  # one argument for each container ID
  docker rm --force --volumes ${workers} >/dev/null
fi

if docker network inspect "${NODE_NETWORK}" >/dev/null 2>&1; then
  log "removing the Docker network ${NODE_NETWORK}"
  docker network rm "${NODE_NETWORK}" >/dev/null
fi
