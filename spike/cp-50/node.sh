#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Host-side CP-50 bootstrap sequence: what InitControlPlane and JoinControlPlane do on a node.
# Runs as root from the directory bootstrap.sh stages: host.env, kubeadm.yaml.tmpl, pki/, files/.
# Usage: node.sh stage | init | join <seed-ip> | verify
set -euo pipefail
cd "$(dirname "$0")"
# shellcheck source=/dev/null
source host.env # NODE_NAME NODE_IP ENDPOINT_IP K8S_PATCH

PKI=/etc/kubernetes/pki
CA_FILES=(ca.crt ca.key front-proxy-ca.crt front-proxy-ca.key etcd/ca.crt etcd/ca.key sa.key sa.pub)
kc() { kubectl --kubeconfig /etc/kubernetes/super-admin.conf "$@"; }
log() { echo "[$(date +%T) $NODE_NAME] $*"; }

wait_for() {
  local what=$1
  shift
  for _ in $(seq 1 120); do
    if "$@"; then return 0; fi
    sleep 5
  done
  log "timed out waiting for $what" >&2
  return 1
}

apiserver_ready() { [[ $(curl -sk https://127.0.0.1:6443/readyz) == ok ]]; }
etcd_healthy() {
  curl -sf --cacert $PKI/etcd/ca.crt --cert $PKI/etcd/healthcheck-client.crt --key $PKI/etcd/healthcheck-client.key \
    https://127.0.0.1:2379/health >/dev/null
}

etcdctl() {
  local image
  image=$(ctr -n k8s.io images ls -q | grep '^registry.k8s.io/etcd:' | head -1)
  ctr -n k8s.io run --rm --net-host \
    --mount "type=bind,src=$PKI/etcd,dst=$PKI/etcd,options=rbind:ro" \
    "$image" "cp50-etcdctl-$$-$RANDOM" etcdctl \
    --cacert $PKI/etcd/ca.crt --cert $PKI/etcd/healthcheck-client.crt --key $PKI/etcd/healthcheck-client.key "$@"
}

# $1 is the YAML spliced into etcd.local.extraArgs; empty for the first host.
render() {
  awk -v name="$NODE_NAME" -v ip="$NODE_IP" -v ep="$ENDPOINT_IP" -v k8s="$K8S_PATCH" -v etcd="$1" '
    /__ETCD_JOIN_ARGS__/ { if (etcd != "") print etcd; next }
    { gsub(/__NODE_NAME__/, name); gsub(/__NODE_IP__/, ip); gsub(/__ENDPOINT_IP__/, ep); gsub(/__K8S_PATCH__/, k8s); print }
  ' kubeadm.yaml.tmpl >kubeadm.yaml
}

stage() {
  for f in "${CA_FILES[@]}"; do
    if [[ -f $PKI/$f ]] && ! cmp -s "pki/$f" "$PKI/$f"; then
      log "refusing: $PKI/$f differs from the staged material" >&2
      exit 1
    fi
  done
  install -d -m 0755 $PKI $PKI/etcd
  for f in "${CA_FILES[@]}"; do
    case $f in *.key) mode=0600 ;; *) mode=0644 ;; esac
    install -m "$mode" "pki/$f" "$PKI/$f"
  done
  install -D -m 0644 files/audit-policy.yaml /etc/kubernetes/policies/audit-policy.yaml
  install -D -m 0644 files/auth-config.yaml /etc/kubernetes/oidc/auth-config.yaml
  install -D -m 0644 files/kube-apiserver-base-graceful-shutdown+merge.yaml \
    /etc/kubernetes/patches/kube-apiserver-base-graceful-shutdown+merge.yaml
  # Clears the package drop-in's --bootstrap-kubeconfig/--kubeconfig so the kubelet never registers a Node.
  install -d /etc/systemd/system/kubelet.service.d
  printf '[Service]\nEnvironment="KUBELET_KUBECONFIG_ARGS="\n' >/etc/systemd/system/kubelet.service.d/20-nvke-isolated.conf
  systemctl daemon-reload
  log "staged"
}

certs_and_kubeconfigs() {
  kubeadm init phase certs all --config kubeadm.yaml
  # No kubeconfig kubelet: a system:node credential would sit unused on disk.
  for k in admin super-admin controller-manager scheduler; do
    kubeadm init phase kubeconfig "$k" --config kubeadm.yaml
  done
}

static_pods_and_kubelet() {
  kubeadm init phase etcd local --config kubeadm.yaml
  kubeadm init phase control-plane all --config kubeadm.yaml
  kubeadm init phase kubelet-start --config kubeadm.yaml
}

init() {
  render ""
  certs_and_kubeconfigs
  static_pods_and_kubelet
  wait_for "etcd health" etcd_healthy
  wait_for /readyz apiserver_ready
  kc create clusterrolebinding kubeadm:cluster-admins --clusterrole=cluster-admin \
    --group=kubeadm:cluster-admins --dry-run=client -o yaml | kc apply -f -
  log "init done"
}

members() { etcdctl --endpoints "https://$1:2379" member list -w json --hex; }

# -w simple, not JSON: etcd 3.6's --hex JSON omits isLearner, and plain JSON IDs overflow jq's float64.
promote() {
  local seed=$1 peer=$2 out id learner
  for _ in $(seq 1 120); do
    if out=$(etcdctl --endpoints "https://$seed:2379" member list -w simple); then
      read -r id learner < <(awk -F', ' -v p="$peer" '$4 == p { print $1, $6 }' <<<"$out")
      if [[ $learner == false ]]; then return 0; fi
      etcdctl --endpoints "https://$seed:2379" member promote "$id" && continue
    fi
    sleep 5
  done
  log "timed out promoting $peer" >&2
  return 1
}

join() {
  local seed=$1 peer="https://$NODE_IP:2380" list initial
  render ""
  certs_and_kubeconfigs
  list=$(members "$seed")
  if ! jq -e --arg p "$peer" '.members[] | select(.peerURLs[0] == $p)' <<<"$list" >/dev/null; then
    etcdctl --endpoints "https://$seed:2379" member add "$NODE_NAME" --learner --peer-urls "$peer"
    list=$(members "$seed")
  else
    log "etcd already has a member for $peer; not adding"
  fi
  initial=$(jq -r --arg n "$NODE_NAME" --arg p "$peer" \
    '[.members[] | "\(if .peerURLs[0] == $p then $n else .name end)=\(.peerURLs[0])"] | join(",")' <<<"$list")
  render "    - name: initial-cluster
      value: $initial
    - name: initial-cluster-state
      value: existing"
  static_pods_and_kubelet
  promote "$seed" "$peer"
  wait_for /readyz apiserver_ready
  log "join done"
}

fingerprint() { openssl x509 -noout -fingerprint -sha256 -in "$1" | cut -d= -f2; }

kubelet_report() {
  local pid args
  pid=$(pidof kubelet) || { log "Q3 FAIL: kubelet is not running"; return; }
  args=$(tr '\0' ' ' <"/proc/$pid/cmdline")
  if [[ $args == *kubeconfig* ]]; then log "Q3 FAIL: kubelet has a kubeconfig: $args"; else log "Q3 ok: kubelet args: $args"; fi
  log "Q3 containerRuntimeEndpoint: $(grep -h containerRuntimeEndpoint /var/lib/kubelet/config.yaml /var/lib/kubelet/instance-config.yaml 2>/dev/null | paste -sd ';')"
  log "Q3 running containers: $(crictl ps -q --state running 2>/dev/null | wc -l), drop-ins: $(systemctl show kubelet -p DropInPaths --value)"
}

verify() {
  log "Q1 /readyz: $(curl -sk https://127.0.0.1:6443/readyz)"
  log "Q1 nodes: $(kc get nodes -o name 2>/dev/null | wc -l)"
  log "Q1 pods in kube-system: $(kc -n kube-system get pods -o name 2>/dev/null | wc -l)"
  for obj in kube-system/configmap/kubeadm-config kube-system/configmap/kubelet-config \
    kube-public/configmap/cluster-info kube-system/secret/kubeadm-certs; do
    if kc -n "${obj%%/*}" get "${obj#*/}" >/dev/null 2>&1; then log "Q1 FAIL: $obj exists"; else log "Q1 ok: no $obj"; fi
  done
  for c in ca.crt front-proxy-ca.crt etcd/ca.crt; do
    [[ $(fingerprint "$PKI/$c") == "$(fingerprint "pki/$c")" ]] && log "Q2 ok: $c $(fingerprint "$PKI/$c")" || log "Q2 FAIL: $c"
  done
  cmp -s pki/sa.pub $PKI/sa.pub && log "Q2 ok: sa.pub $(sha256sum $PKI/sa.pub | cut -c1-16)" || log "Q2 FAIL: sa.pub"
  kubelet_report
  log "Q4 admin.conf can-i '*' '*': $(kubectl --kubeconfig /etc/kubernetes/admin.conf auth can-i '*' '*' 2>&1)"
  etcdctl --endpoints https://127.0.0.1:2379 member list -w table
  etcdctl --endpoints https://127.0.0.1:2379 endpoint health --cluster -w table || true
}

case ${1:-} in
  stage) stage ;;
  init) init ;;
  join) join "${2:?seed ip}" ;;
  verify) verify ;;
  kubelet) kubelet_report ;;
  *)
    echo "usage: $0 stage | init | join <seed-ip> | verify | kubelet" >&2
    exit 2
    ;;
esac
