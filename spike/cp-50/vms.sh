#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Boots cp-1..cp-3 for the CP-50 spike: Ubuntu 24.04, nvke-kubeadm-distro, and an
# nvke-agent built from this checkout running plaintext on :50051.
# Prerequisites: make -C controller/nico-sim setup (once per host boot), and
# make -C os-image/packages/kubeadm-distro debs K8S_VERSIONS=$K8S_PATCH OUT_DIR=<sim>/var/files/spike/apt
set -euo pipefail

K8S_PATCH=${K8S_PATCH:-1.36.3}
REPO=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
SIM=$REPO/controller/nico-sim
FILES=$SIM/var/files/spike
IMAGE=${NICO_VMS_BASE_IMAGE:-$SIM/images/ubuntu-cloud.qcow2}

[[ -f $FILES/apt/Packages ]] || { echo "missing $FILES/apt/Packages; build nvke-kubeadm-distro first" >&2; exit 1; }
mkdir -p "$FILES" "$(dirname "$IMAGE")"
make -C "$REPO/agent" deb-amd64 DEB_OUTPUT="$FILES/nvke-agent.deb"
[[ -f $IMAGE ]] || curl -fL -o "$IMAGE" https://cloud-images.ubuntu.com/releases/24.04/release/ubuntu-24.04-server-cloudimg-amd64.img

cd "$SIM"
if ! ./bin/nico-simctl site list >/dev/null 2>&1; then
  CGO_ENABLED=1 make -C "$SIM" build-privileged
  NICO_SIM_LOG_FORMAT=text NICO_VMS_BASE_IMAGE=$IMAGE NICO_VMS_CONSOLE_SSH_PORT=-1 \
    NICO_VMS_VM_VCPUS=2 NICO_VMS_VM_MEMORY_MIB=4096 NICO_VMS_VM_DISK_GIB=30 \
    NICO_VMS_DHCP_HOSTS_DIR=/var/lib/nico-vms/dhcp-hosts NICO_VMS_DHCP_LEASE_FILE=/var/run/nico-vms-dnsmasq.leases \
    setsid -f ./bin/nico-sim >var/nico-sim.log 2>&1
  until ./bin/nico-simctl site list >/dev/null 2>&1; do sleep 2; done
fi

K8S_PATCH=$K8S_PATCH python3 "$REPO/spike/cp-50/create_vms.py"
./bin/nico-simctl instance list
