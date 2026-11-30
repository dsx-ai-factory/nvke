#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Drives node.sh on the spike VMs over SSH. ENDPOINT_IP is host 1's address.
# Usage: bootstrap.sh stage <ip> <name> | init <ip> | join <ip> <seed-ip> | verify <ip>
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(git -C "$HERE" rev-parse --show-toplevel)
PKI_DIR=${PKI_DIR:-$REPO/controller/nico-sim/var/spike-pki}
TESTDATA=$REPO/controller/internal/kubeadmconfig/testdata
K8S_PATCH=${K8S_PATCH:-1.36.3}
SSH_OPTS=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR)

on() {
  local ip=$1
  shift
  sshpass -p nke ssh "${SSH_OPTS[@]}" "nke@$ip" "$@"
}

stage() {
  local ip=$1 name=$2 dir
  dir=$(mktemp -d)
  trap 'rm -rf "$dir"' RETURN
  mkdir -p "$dir/cp50/pki/etcd" "$dir/cp50/files"
  cp "$HERE/node.sh" "$HERE/kubeadm.yaml.tmpl" "$dir/cp50/"
  for f in ca.crt ca.key front-proxy-ca.crt front-proxy-ca.key etcd/ca.crt etcd/ca.key sa.key sa.pub; do
    cp "$PKI_DIR/$f" "$dir/cp50/pki/$f"
  done
  cp "$TESTDATA/audit_policy.yaml" "$dir/cp50/files/audit-policy.yaml"
  cp "$TESTDATA/auth_config_anonymous_only.yaml" "$dir/cp50/files/auth-config.yaml"
  cp "$TESTDATA/kube_apiserver_termination_grace_patch.yaml" "$dir/cp50/files/kube-apiserver-base-graceful-shutdown+merge.yaml"
  printf 'NODE_NAME=%s\nNODE_IP=%s\nENDPOINT_IP=%s\nK8S_PATCH=%s\n' "$name" "$ip" "${ENDPOINT_IP:?}" "$K8S_PATCH" >"$dir/cp50/host.env"
  tar -C "$dir" -czf - cp50 | on "$ip" 'sudo rm -rf /root/cp50 && sudo tar -C /root -xzf - && sudo /root/cp50/node.sh stage'
}

case ${1:-} in
  stage) stage "${2:?ip}" "${3:?name}" ;;
  init) on "${2:?ip}" sudo /root/cp50/node.sh init ;;
  join) on "${2:?ip}" sudo /root/cp50/node.sh join "${3:?seed ip}" ;;
  verify) on "${2:?ip}" sudo /root/cp50/node.sh verify ;;
  *)
    echo "usage: $0 stage <ip> <name> | init <ip> | join <ip> <seed-ip> | verify <ip>" >&2
    exit 2
    ;;
esac
