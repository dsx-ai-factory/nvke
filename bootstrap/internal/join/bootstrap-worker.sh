#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
set -euo pipefail

# __NVKE_BOOTSTRAP_VARS__

: "${CA_CERT_PATH:?CA_CERT_PATH must be set}"
: "${BOOTSTRAP_KUBECONFIG:?BOOTSTRAP_KUBECONFIG must be set}"
: "${KUBELET_KUBECONFIG:?KUBELET_KUBECONFIG must be set}"
: "${KUBELET_CONFIG:?KUBELET_CONFIG must be set}"
: "${KUBELET_DROPIN_DIR:?KUBELET_DROPIN_DIR must be set}"
: "${CRI_SOCKET_PATH:=}"
: "${NODE_NAME:=}"
: "${CLEANUP_BOOTSTRAP_KUBECONFIG:=false}"
: "${DISABLE_REGISTRATION_AFTER_JOIN:=true}"

readonly LOG_INTERVAL_SECONDS=60

log() { echo "[nvke-bootstrap] $*"; }
die() { echo "[nvke-bootstrap] ERROR: $*" >&2; exit 1; }

for f in "$CA_CERT_PATH" "$KUBELET_CONFIG" "$BOOTSTRAP_KUBECONFIG"; do
  [ -s "$f" ] || die "required file missing or empty: $f"
done
mkdir -p "$KUBELET_DROPIN_DIR"

if systemctl is-active --quiet systemd-resolved && [ -s /run/systemd/resolve/resolv.conf ]; then
  resolv_dropin="${KUBELET_DROPIN_DIR}/00-nvke-resolv-conf.conf"
  cat <<'EOF' >"${resolv_dropin}.tmp"
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
resolvConf: /run/systemd/resolve/resolv.conf
EOF
  chmod 0644 "${resolv_dropin}.tmp"
  mv -f "${resolv_dropin}.tmp" "$resolv_dropin"
fi

if [ -n "$CRI_SOCKET_PATH" ]; then
  log "Waiting for CRI socket ${CRI_SOCKET_PATH}"
  elapsed=0
  while [ ! -S "$CRI_SOCKET_PATH" ]; do
    [ "$elapsed" -ge 60 ] && die "timed out waiting 60s for CRI socket at ${CRI_SOCKET_PATH}"
    sleep 1
    elapsed=$((elapsed + 1))
  done
fi

log "Starting kubelet service"
systemctl daemon-reload
systemctl enable kubelet
systemctl restart kubelet

log "Waiting for TLS bootstrap (${KUBELET_KUBECONFIG})"
elapsed=0
while [ ! -s "$KUBELET_KUBECONFIG" ] || ! systemctl is-active --quiet kubelet; do
  sleep 2
  elapsed=$((elapsed + 2))
  if [ $((elapsed % LOG_INTERVAL_SECONDS)) -eq 0 ]; then
    log "Still waiting for TLS bootstrap (${KUBELET_KUBECONFIG}, elapsed=${elapsed}s)"
    journalctl -u kubelet -n 10 --no-pager >&2 || true
  fi
done
log "Kubelet TLS bootstrap succeeded"

if [ "$CLEANUP_BOOTSTRAP_KUBECONFIG" = "true" ]; then
  rm -f "$BOOTSTRAP_KUBECONFIG"
fi

command -v kubectl >/dev/null 2>&1 || die "kubectl not found to verify Node registration"

node_name="$(printf '%s' "${NODE_NAME:-$(hostname)}" | tr '[:upper:]' '[:lower:]')"

log "Waiting for Node ${node_name} to register"
elapsed=0
while ! kubectl --kubeconfig="$KUBELET_KUBECONFIG" --request-timeout=10s get node "$node_name" >/dev/null 2>&1; do
  sleep 2
  elapsed=$((elapsed + 2))
  if [ $((elapsed % LOG_INTERVAL_SECONDS)) -eq 0 ]; then
    log "Still waiting for Node ${node_name} registration (elapsed=${elapsed}s)"
    journalctl -u kubelet -n 10 --no-pager >&2 || true
  fi
done
log "Node ${node_name} registered"

if [ "$DISABLE_REGISTRATION_AFTER_JOIN" = "true" ]; then
  disable_dropin="${KUBELET_DROPIN_DIR}/99-nvke-disable-registration.conf"
  cat <<'EOF' >"${disable_dropin}.tmp"
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
registerNode: false
EOF
  chmod 0640 "${disable_dropin}.tmp"
  mv -f "${disable_dropin}.tmp" "$disable_dropin"
  log "Disabled kubelet self-registration for subsequent restarts (${disable_dropin})"
fi
