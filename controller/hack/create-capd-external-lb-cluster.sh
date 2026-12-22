#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Creates a local CAPD cluster from cli/examples/capd-external-lb-cluster.yaml. The
# cluster uses loadBalancer.external mode, so NVKE does not manage kube-vip, and
# hostCustomization writes kube-vip and FRR static pods on each control-plane node
# to announce the cluster's API endpoint over BGP. The script sets an unused VIP and
# the cluster name in the create cluster request.
#
# Prerequisites:
# - make capd-up
# - cp .env.tilt.example .env.tilt (once, then fill in the credentials)
# - tilt up
# - nvkectl config set-site --name local --url http://localhost:8080 --kubeconfig ~/.kube/config
#
# Optional environment variables:
# - CLUSTER_NAME: the cluster's name, capd-ext by default.
# - CONTROL_PLANE_VIP: the VIP to use, instead of the first unused one.
# - NVKECTL: the nvkectl binary, nvkectl by default.
#
# Usage, from the controller directory: CLUSTER_NAME=ext-a ./hack/create-capd-external-lb-cluster.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
source "${SCRIPT_DIR}/control-plane-vip.sh"

EXAMPLE_FILE="${SCRIPT_DIR}/../../cli/examples/capd-external-lb-cluster.yaml"
EXAMPLE_VIP="172.31.1.250"
EXAMPLE_NAME="my-cluster-ext"

CLUSTER_NAME="${CLUSTER_NAME:-capd-ext}"
DEFAULT_VIP_RANGE="${DEFAULT_VIP_RANGE:-172.31.1.0/24}"
FIRST_CONTROL_PLANE_VIP="${FIRST_CONTROL_PLANE_VIP:-172.31.1.1}"

CLUSTERS="$("${NVKECTL:-nvkectl}" get clusters -o json | jq '{clusters: .}')"
VIP="${CONTROL_PLANE_VIP:-$(first_available_control_plane_vip "${DEFAULT_VIP_RANGE}" "${CLUSTERS}" "${FIRST_CONTROL_PLANE_VIP}")}"

echo "Creating ${CLUSTER_NAME} with external load balancer VIP ${VIP}" >&2
sed -e "s/${EXAMPLE_VIP//./\\.}/${VIP}/g" -e "s/${EXAMPLE_NAME}/${CLUSTER_NAME}/g" "${EXAMPLE_FILE}" |
  "${NVKECTL:-nvkectl}" create cluster -f -
