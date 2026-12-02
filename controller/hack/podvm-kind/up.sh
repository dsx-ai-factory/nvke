#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Bring up a kind host cluster that can run the control plane nodes of a tenant
# cluster as Kata pods, through cluster-api-provider-podvm. A site brings its
# own Kata, node network, load balancer and block storage; this is the same
# set for one machine with Docker and KVM. README.md has the whole run.
#
# Usage:
#   ./up.sh              # every step below, in this order
#   ./up.sh STEP...      # only the steps named
#
#   host       load the kernel modules of Kata, raise the inotify limit
#   network    the Docker network of the node network
#   cluster    the kind cluster
#   nodes      in each kind node: D-Bus, loop device nodes, the bridge of the
#              node network, the CNI plugins bridge and static
#   multus     Multus, and the pod namespace with its network attachment
#   kata       Kata Containers with the runtime class kata-podvm
#   metallb    MetalLB with a pool on the node network
#   storage    loop devices and the local static provisioner in block mode
#
# Not in the default run:
#   sim        start the NICo simulator, with its workers on the node network
#   sim-check  end with an error when the simulator is gone or does not answer
#   sim-probe  ask the simulator from a pod of the host cluster, as CAPNICo does
#   env        print the settings that deploy-stack.sh needs for this cluster
#
# Every step can run again. Nothing here survives a restart of the machine or
# of a kind node: run the script again after one.
#
# With NKE_E2E_DOCKERHUB_MIRROR set to the host of a registry, as in the E2E
# lanes, the node image of kind comes through that mirror, and containerd of
# each kind node pulls the images of Docker Hub through it. A CI runner needs
# that, because many runners share one address towards Docker Hub.
#
# The steps host and sim load kernel modules with modprobe, as root. Where that
# does not work, as on a CI runner that is a container with no module files, a
# privileged container of the Docker daemon loads them: with the module files
# of the daemon, or with those of NKE_E2E_HOST_MODULES_DIR of this machine,
# where a workflow stages them.

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/../../.." && pwd)"
# The helpers that the E2E lanes share: e2e_host_loads_openvswitch,
# pull_with_retry and kind_config_for_mirror.
# shellcheck source=controller/hack/backend-e2e-lib.sh
source "${REPO}/controller/hack/backend-e2e-lib.sh"

KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME:-podvm}"
STATE_DIR="${PODVM_KIND_STATE_DIR:-${XDG_STATE_HOME:-${HOME}/.local/state}/podvm-kind}"
# The directory with vmlinux and kata-containers.img, which README.md builds.
KATA_GUEST_DIR="${KATA_GUEST_DIR:-${STATE_DIR}/kata-guest}"
POD_NAMESPACE="${POD_NAMESPACE:-podvm-clusters}"
# Volume places on each kind worker. One machine of the provider takes one
# place: a volume of 20G and one of 8G. Two leave room to replace a node.
PLACES_PER_NODE="${PLACES_PER_NODE:-2}"

KATA_VERSION="${KATA_VERSION:-4.4.0}"
# The kata-deploy image of arm64, which kata-deploy-image.sh builds. That
# script has the same default, and kata-deploy-values-arm64.yaml names the
# image, so a change here is a change there.
KATA_DEPLOY_IMAGE="${KATA_DEPLOY_IMAGE:-podvm-kata-deploy:${KATA_VERSION}}"
METALLB_VERSION="${METALLB_VERSION:-0.16.2}"
MULTUS_VERSION="${MULTUS_VERSION:-v4.3.2}"
CNI_PLUGINS_VERSION="${CNI_PLUGINS_VERSION:-v1.10.0}"
LOCAL_STATIC_PROVISIONER_VERSION="${LOCAL_STATIC_PROVISIONER_VERSION:-2.10.0}"

# The node network. metallb.yaml and the example requests name addresses of
# this subnet, so a change here is a change there. Docker gives out the first
# /24, to the kind nodes and to the workers of the simulator.
NODE_NETWORK=podvm-nodenet
NODE_SUBNET=172.28.0.0/16
NODE_IP_RANGE=172.28.0.0/24
NODE_BRIDGE=br-nodenet
NODE_IFNAME=nodenet0
NICO_SIM_PORT=18080

log() { printf '\n=== %s\n' "$*" >&2; }
die() { printf 'podvm-kind: %s\n' "$*" >&2; exit 1; }
as_root() { if [[ "$(id -u)" -eq 0 ]]; then "$@"; else sudo "$@"; fi; }
k() { kubectl --context "kind-${KIND_CLUSTER_NAME}" "$@"; }
nodes() { kind get nodes --name "${KIND_CLUSTER_NAME}"; }
workers() { nodes | grep -v -- '-control-plane$'; }
# fetch URL FILE: a download with the retries of the workflows. To a file and
# not to a pipe, because curl cannot take back what it wrote to a pipe.
fetch() { curl -fsSL --retry 8 --retry-all-errors --retry-max-time 240 -o "$2" "$1"; }

# helm_install RELEASE ARGS...: helm upgrade --install on the kind cluster,
# four times at most, with 20 s, 60 s and 120 s between the tries. A chart
# fetch that fails, as on an error of the place that serves the chart, then
# does not end the step. The waits grow, because such a place can fail for
# some minutes and a try right after the failure can meet the same fault.
# helm upgrade --install is safe to call again: it goes on with the release
# that is there. Only a helm that fails within a minute is called again: a
# fetch fails in seconds, and a helm that waited for its pods and gave up
# would give up again. Each failure that gets one more try prints one line
# with the release and the error of helm. The last failure ends the step with
# what helm said and with its exit code.
helm_install() {
  local attempt started rc err reason
  local -a waits=(20 60 120)
  err="$(mktemp)"
  for attempt in 1 2 3 4; do
    started="${SECONDS}"
    rc=0
    helm --kube-context "kind-${KIND_CLUSTER_NAME}" upgrade --install "$@" 2>"${err}" || rc=$?
    cat "${err}" >&2
    if ((rc == 0 || attempt == 4 || SECONDS - started >= 60)); then
      rm -f "${err}"
      return "${rc}"
    fi
    reason="$(grep -m 1 -i 'error' "${err}" || tail -n 1 "${err}")"
    printf 'podvm-kind: helm upgrade --install %s failed with exit code %s, try %s of 4: %s; the next try starts in %s s\n' \
      "$1" "${rc}" "${attempt}" "${reason:0:240}" "${waits[attempt - 1]}" >&2
    sleep "${waits[attempt - 1]}"
  done
}

# The image of a kind node, as kind.yaml names it, through the Docker Hub
# mirror when one is set. It has the modprobe that a privileged container
# needs to load a kernel module.
node_image() {
  local image
  image="$(awk '$1 == "image:" && !seen++ {print $2}' "${HERE}/kind.yaml")"
  [[ -n "${image}" ]] || die "no node image in ${HERE}/kind.yaml"
  printf '%s' "${NKE_E2E_DOCKERHUB_MIRROR:+${NKE_E2E_DOCKERHUB_MIRROR}/}${image}"
}

# module_there MODULE: the kernel has the module, loaded or built in.
module_there() {
  local module="$1" builtin
  [[ -e "/sys/module/${module}" ]] && return 0
  for builtin in "/lib/modules/$(uname -r)/modules.builtin" "${NKE_E2E_HOST_MODULES_DIR:-/lib/modules}/$(uname -r)/modules.builtin"; do
    [[ -r "${builtin}" ]] || continue
    sed 's#.*/##; s/\.ko$//; s/-/_/g' "${builtin}" | grep -Fxq "${module}" && return 0
  done
  return 1
}

# docker_modprobe IMAGE MODULE...: modprobe in a privileged container of the
# Docker daemon, in the two ways of e2e_host_loads_openvswitch. First with the
# module files of the machine that runs the daemon. Then with the module files
# of this machine, streamed into the container: those of
# NKE_E2E_HOST_MODULES_DIR, where a workflow stages them for a runner that has
# none, or else /lib/modules.
docker_modprobe() {
  local image="$1" kernel root="${NKE_E2E_HOST_MODULES_DIR:-/lib/modules}"
  shift
  kernel="$(uname -r)"
  if docker run --rm --privileged -v /lib/modules:/lib/modules:ro --entrypoint modprobe "${image}" -a "$@"; then
    return 0
  fi
  if [[ ! -d "${root}/${kernel}" ]]; then
    log "this machine has no module files in ${root}/${kernel} to hand to a container"
    return 1
  fi
  log "handing the module files of ${root}/${kernel} of this machine to a privileged container"
  # shellcheck disable=SC2016  # the shell of the container expands its own arguments
  tar -C "${root}" -cf - "${kernel}" |
    docker run --rm --privileged -i --entrypoint /bin/sh "${image}" -c \
      'mkdir -p /lib/modules && tar -C /lib/modules -xf - && exec modprobe -a "$@"' modprobe "$@"
}

# open_module_device MODULE: for a module with a device node that is there
# before the module is. The kernel loads such a module by itself at the first
# open of the node, with the module files of the machine and not of a
# container.
open_module_device() {
  local node
  case "$1" in
    vhost_net) node=/dev/vhost-net ;;
    vhost_vsock) node=/dev/vhost-vsock ;;
    tun) node=/dev/net/tun ;;
    *) return 0 ;;
  esac
  [[ -c "${node}" ]] || return 0
  log "opening ${node}, so that the kernel loads $1 by itself"
  as_root sh -c ": <${node}" 2>/dev/null || true
}

# load_modules MODULE...: a module that the kernel has, loaded or built in,
# stays as it is. modprobe as root is the way of a machine of a person. A CI
# runner is a container: its sudo can lack CAP_SYS_MODULE, and it can have no
# /lib/modules at all. Then a privileged container of the Docker daemon loads
# the module, as e2e_host_loads_openvswitch does it for the other lanes. That
# helper knows the one module openvswitch, so docker_modprobe does the same
# for each other module. The last way is an open of the device node of the
# module.
load_modules() {
  local module image missing=() left=()
  for module in "$@"; do
    module_there "${module}" || missing+=("${module}")
  done
  ((${#missing[@]} > 0)) || return 0
  as_root modprobe -a "${missing[@]}" && return 0
  log "modprobe as root does not load ${missing[*]} on this machine: a privileged container tries"
  image="$(node_image)"
  docker image inspect "${image}" >/dev/null 2>&1 || pull_with_retry "${image}" >&2
  for module in "${missing[@]}"; do
    module_there "${module}" && continue
    if [[ "${module}" == openvswitch ]]; then
      e2e_host_loads_openvswitch "${image}" >&2 || true
    else
      docker_modprobe "${image}" "${module}" >&2 || true
    fi
    module_there "${module}" || open_module_device "${module}"
    module_there "${module}" || left+=("${module}")
  done
  ((${#left[@]} == 0)) || die "cannot load the kernel module(s) ${left[*]}. Tried, in this order: modprobe as root with /lib/modules of this machine; modprobe in a privileged container with /lib/modules of the Docker daemon; modprobe in a privileged container with the module files of ${NKE_E2E_HOST_MODULES_DIR:-/lib/modules}/$(uname -r) of this machine; an open of the device node of the module"
}

step_host() {
  [[ -e /dev/kvm ]] || die "no /dev/kvm: Kata needs KVM, and in a virtual machine nested virtualization"
  log "kernel modules vhost_vsock and vhost_net, and the inotify limit"
  load_modules vhost_vsock vhost_net
  # Cloud Hypervisor opens /dev/net/tun for the network of a guest. Where tun
  # is a module, the kernel loads it by itself at that open, with the module
  # files of the machine. This loads it before, where files for it are at
  # hand, and does not stop the step where they are not: a kernel can have tun
  # built in and no list of its built-in modules in reach of this script.
  (load_modules tun) || log "tun is not loaded: it must be built into the kernel, or the kernel must load it by itself for the first guest"
  if [[ "$(sysctl -n fs.inotify.max_user_instances)" -lt 8192 ]]; then
    as_root sysctl -q -w fs.inotify.max_user_instances=8192
  fi
}

step_network() {
  log "Docker network ${NODE_NETWORK} (${NODE_SUBNET})"
  docker network inspect "${NODE_NETWORK}" >/dev/null 2>&1 \
    || docker network create --subnet "${NODE_SUBNET}" --ip-range "${NODE_IP_RANGE}" "${NODE_NETWORK}" >/dev/null
}

step_cluster() {
  local image config="${STATE_DIR}/kind.yaml"
  log "kind cluster ${KIND_CLUSTER_NAME}"
  if kind get clusters 2>/dev/null | grep -Fxq "${KIND_CLUSTER_NAME}"; then
    context_namespace
    return 0
  fi
  # kind pulls the node image one time and does not try again.
  image="$(node_image)"
  docker image inspect "${image}" >/dev/null 2>&1 || pull_with_retry "${image}" >&2
  mkdir -p "${STATE_DIR}"
  kind_config_for_mirror "${HERE}/kind.yaml" "${config}"
  kind create cluster --name "${KIND_CLUSTER_NAME}" --config "${config}"
  context_namespace
}

# kind makes a context with no namespace, and kubectl then takes default. Not
# so in a pod, as a CI runner can be one: there kubectl takes the namespace of
# the service account of that pod, which this cluster does not have. So the
# context names default, and a kubectl with no -n means the same everywhere.
context_namespace() {
  kubectl config set-context "kind-${KIND_CLUSTER_NAME}" --namespace=default >/dev/null
}

# With a Docker Hub mirror, containerd of a kind node pulls the images of
# Docker Hub through it. configure_kind_dockerhub_mirror of backend-e2e-lib.sh
# writes the same two files for the one node of its cluster, and this cluster
# has four.
node_dockerhub_mirror() {
  local node="$1" mirror="${NKE_E2E_DOCKERHUB_MIRROR:-}" host
  [[ -n "${mirror}" ]] || return 0
  for host in docker.io registry-1.docker.io; do
    docker exec "${node}" mkdir -p "/etc/containerd/certs.d/${host}"
    printf '%s\n' \
      "server = \"https://${mirror}\"" \
      '' \
      "[host.\"https://${mirror}\"]" \
      '  capabilities = ["pull", "resolve"]' |
      docker exec -i "${node}" cp /dev/stdin "/etc/containerd/certs.d/${host}/hosts.toml"
  done
}

# node_setup runs in a kind node. A stock kind node lacks three things that a
# real node has: the D-Bus system bus, which the Rust runtime of Kata asks
# systemd for cgroups over; loop device nodes, which the kubelet needs for a
# raw block volume; and a bridge on the node network. The bridge takes the
# address of the interface, so the node and its pods reach the node network.
node_setup() {
  cat <<EOF
set -eu
command -v dbus-daemon >/dev/null || {
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq -o Acquire::Retries=5
  apt-get install -y -qq -o Acquire::Retries=5 --no-install-recommends dbus
}
systemctl start dbus.socket dbus.service
i=0
while [ \$i -le 127 ]; do
  [ -e /dev/loop\$i ] || mknod -m 660 /dev/loop\$i b 7 \$i
  i=\$((i + 1))
done
ip link show ${NODE_BRIDGE} >/dev/null 2>&1 || ip link add ${NODE_BRIDGE} type bridge
if [ ! -e /sys/class/net/${NODE_BRIDGE}/brif/${NODE_IFNAME} ]; then
  ip link set ${NODE_BRIDGE} address "\$(cat /sys/class/net/${NODE_IFNAME}/address)"
  ip link set ${NODE_IFNAME} master ${NODE_BRIDGE}
fi
ip link set ${NODE_IFNAME} up
ip link set ${NODE_BRIDGE} up
addr="\$(ip -o -4 addr show dev ${NODE_IFNAME} | awk '{print \$4}' | head -n 1)"
if [ -n "\$addr" ]; then
  ip addr del "\$addr" dev ${NODE_IFNAME}
  ip addr replace "\$addr" dev ${NODE_BRIDGE}
fi
EOF
}

step_nodes() {
  local node plugins="${STATE_DIR}/cni-plugins-${CNI_PLUGINS_VERSION}.tgz"
  mkdir -p "${STATE_DIR}"
  if [[ ! -s "${plugins}" ]]; then
    log "downloading the CNI plugins ${CNI_PLUGINS_VERSION}"
    fetch "https://github.com/containernetworking/plugins/releases/download/${CNI_PLUGINS_VERSION}/cni-plugins-linux-$(go_arch)-${CNI_PLUGINS_VERSION}.tgz" \
      "${plugins}.part"
    mv "${plugins}.part" "${plugins}"
  fi
  for node in $(nodes); do
    log "${node}: D-Bus, loop device nodes, bridge ${NODE_BRIDGE}, CNI plugins"
    node_dockerhub_mirror "${node}"
    docker exec "${node}" test -e "/sys/class/net/${NODE_IFNAME}" \
      || docker network connect --driver-opt "com.docker.network.endpoint.ifname=${NODE_IFNAME}" "${NODE_NETWORK}" "${node}"
    node_setup | docker exec -i "${node}" sh
    docker exec -i "${node}" tar -xz -C /opt/cni/bin --no-anchored bridge static <"${plugins}"
  done
}

go_arch() {
  case "$(uname -m)" in
    x86_64) echo amd64 ;;
    aarch64 | arm64) echo arm64 ;;
    *) die "unsupported architecture $(uname -m)" ;;
  esac
}

step_multus() {
  local manifest="${STATE_DIR}/multus-daemonset-${MULTUS_VERSION}.yml"
  log "Multus ${MULTUS_VERSION}"
  mkdir -p "${STATE_DIR}"
  fetch "https://raw.githubusercontent.com/k8snetworkplumbingwg/multus-cni/${MULTUS_VERSION}/deployments/multus-daemonset.yml" \
    "${manifest}"
  # The manifest of a release names the image by a moving tag.
  sed "s#multus-cni:snapshot#multus-cni:${MULTUS_VERSION}#" "${manifest}" | k apply -f -
  k -n kube-system rollout status daemonset/kube-multus-ds --timeout=300s
  log "namespace ${POD_NAMESPACE} with the network attachment nodenet"
  k create namespace "${POD_NAMESPACE}" --dry-run=client -o yaml | k apply -f -
  k label namespace "${POD_NAMESPACE}" --overwrite pod-security.kubernetes.io/enforce=privileged
  sed "s/^  namespace: .*/  namespace: ${POD_NAMESPACE}/" \
    "${REPO}/cluster-api-provider-podvm/config/samples/networkattachmentdefinition.yaml" | k apply -f -
}

step_kata() {
  local node file values=(--values "${HERE}/kata-deploy-values.yaml")
  # The kata-deploy image of Kata has the Cloud Hypervisor configuration of the
  # Rust runtime for amd64 only. On arm64 the chart takes the image that
  # kata-deploy-image.sh builds, which has it.
  if [[ "$(go_arch)" == arm64 ]]; then
    values+=(--values "${HERE}/kata-deploy-values-arm64.yaml")
    docker image inspect "${KATA_DEPLOY_IMAGE}" >/dev/null 2>&1 \
      || die "no image ${KATA_DEPLOY_IMAGE}: README.md says how to build it with kata-deploy-image.sh"
  fi
  for file in vmlinux kata-containers.img; do
    [[ -s "${KATA_GUEST_DIR}/${file}" ]] || die "no ${KATA_GUEST_DIR}/${file}: README.md says how to build it"
  done
  for node in $(nodes); do
    log "${node}: the guest kernel and the guest image"
    docker exec "${node}" mkdir -p /opt/kata-podvm
    for file in vmlinux kata-containers.img; do
      docker cp -q "${KATA_GUEST_DIR}/${file}" "${node}:/opt/kata-podvm/${file}"
    done
    if [[ "$(go_arch)" == arm64 ]]; then
      log "${node}: the image ${KATA_DEPLOY_IMAGE}"
      docker save --platform linux/arm64 "${KATA_DEPLOY_IMAGE}" \
        | docker exec -i "${node}" ctr -n k8s.io images import --digests - >/dev/null
    fi
  done
  log "Kata Containers ${KATA_VERSION}"
  helm_install kata-deploy \
    oci://ghcr.io/kata-containers/kata-deploy-charts/kata-deploy --version "${KATA_VERSION}" \
    --namespace kube-system "${values[@]}" --wait --timeout 15m
}

step_metallb() {
  local _
  log "MetalLB ${METALLB_VERSION}"
  helm_install metallb metallb \
    --repo https://metallb.github.io/metallb --version "${METALLB_VERSION}" \
    --namespace metallb-system --create-namespace --wait --timeout 10m
  # The webhook of MetalLB can refuse the pool for some seconds after the wait.
  for _ in $(seq 1 30); do
    k apply -f "${HERE}/metallb.yaml" && return 0
    sleep 5
  done
  die "MetalLB did not take ${HERE}/metallb.yaml"
}

# attach_loop FILE: a loop device with direct I/O on the file. In a container,
# as a CI runner is one, /dev is not the devtmpfs of the kernel. A loop device
# that the kernel makes after the start of the container has no node there,
# and losetup says that the node is lost. The node is made then, as the step
# nodes makes them in a kind node, and losetup runs a second time.
attach_loop() {
  local file="$1" dev free
  if dev="$(as_root losetup --find --show --direct-io=on "${file}")"; then
    printf '%s' "${dev}"
    return 0
  fi
  free="$(as_root losetup --find)" || return 1
  free="${free%% *}"
  [[ "${free}" == /dev/loop* && ! -e "${free}" ]] || return 1
  log "no device node ${free} on this machine: making it"
  as_root mknod -m 660 "${free}" b 7 "${free#/dev/loop}" || return 1
  as_root losetup --find --show --direct-io=on "${file}"
}

# One sparse file and one loop device for each volume, with direct I/O, and in
# the kind worker a link to the device. The provisioner makes one volume of
# each link.
step_storage() {
  local node place spec name size file dev majmin pair found
  local -a attached=()
  mkdir -p "${STATE_DIR}/disks"
  for node in $(workers); do
    log "${node}: ${PLACES_PER_NODE} volume places"
    docker exec "${node}" mkdir -p /mnt/podvm-disks
    for place in $(seq 0 $((PLACES_PER_NODE - 1))); do
      for spec in var:20G etcd:8G; do
        name="${spec%%:*}-${place}"
        size="${spec##*:}"
        file="${STATE_DIR}/disks/${node}-${name}.img"
        [[ -f "${file}" ]] || truncate -s "${size}" "${file}"
        # A device that an earlier up.sh attached to this file. Not with
        # losetup --associated: for a device that it cannot open, it takes
        # the path in place of the file, and so a device of another
        # container whose file has the same path.
        dev="$(as_root "${HERE}/loop-devices.sh" "${file}" | awk 'NR == 1 {print $1}')"
        [[ -n "${dev}" ]] || dev="$(attach_loop "${file}")" || die "cannot attach a loop device to ${file}"
        attached+=("${dev} ${file}")
        majmin="$(cat "/sys/block/${dev##*/}/dev")"
        docker exec "${node}" sh -c "[ -e ${dev} ] || mknod -m 660 ${dev} b ${majmin%%:*} ${majmin##*:}"
        docker exec "${node}" ln -sfn "${dev}" "/mnt/podvm-disks/${name}"
      done
    done
  done
  # down.sh and a later up.sh find these devices with loop-devices.sh, by the
  # device number and the inode of each file. A file system can give stat
  # other numbers for a file than the kernel keeps for its loop device.
  # loop-devices.sh would then find no device, down.sh would detach none, and
  # nothing would say so. So the proof is here, where the devices are known:
  # it must print each device of this step with its file.
  found="$(as_root "${HERE}/loop-devices.sh" "${STATE_DIR}/disks")"
  for pair in "${attached[@]}"; do
    if ! grep -Fxq "${pair}" <<<"${found}"; then
      # shellcheck disable=SC2046  # one argument for each device
      as_root losetup --detach $(printf '%s\n' "${attached[@]}" | awk '{print $1}') || true
      die "loop-devices.sh does not find ${pair%% *} by its file ${pair#* }: stat and the kernel do not agree on the device number and the inode of a file in ${STATE_DIR}/disks. down.sh could not detach the loop devices of this host cluster, so this step detached them again. Put PODVM_KIND_STATE_DIR on another file system"
    fi
  done
  log "local static provisioner ${LOCAL_STATIC_PROVISIONER_VERSION}"
  helm_install local-static-provisioner local-static-provisioner \
    --repo https://kubernetes-sigs.github.io/sig-storage-local-static-provisioner \
    --version "${LOCAL_STATIC_PROVISIONER_VERSION}" \
    --namespace local-static-provisioner --create-namespace \
    --values "${HERE}/local-static-provisioner-values.yaml" --wait --timeout 5m
}

kind_gateway() {
  docker network inspect kind -f '{{range .IPAM.Config}}{{println .Gateway}}{{end}}' \
    | grep -Eo '^[0-9]+(\.[0-9]+){3}$' | head -n 1
}

# The simulator runs on this machine and listens on the gateway of the kind
# network, where CAPNICo reaches it. A worker is a container on the node
# network alone, so it has the node address that the tunnels of the pod network
# need, and it reaches the control plane Service and the SPIRE server there.
step_sim() {
  local sim="${REPO}/controller/nico-sim" gateway _
  gateway="$(kind_gateway)"
  [[ -n "${gateway}" ]] || die "cannot read the gateway of the Docker network kind"
  load_modules openvswitch
  # The pod network of a worker has Geneve tunnels. The kernel loads geneve by
  # itself when Open vSwitch asks for the first tunnel, with the module files
  # of the machine. This loads it before, where files for it are at hand, and
  # does not stop the step where they are not.
  (load_modules geneve) || log "geneve is not loaded: the kernel must load it by itself for the first tunnel of a worker"
  if curl -fsS -m 2 "http://${gateway}:${NICO_SIM_PORT}/healthz" >/dev/null 2>&1; then
    log "something answers on ${gateway}:${NICO_SIM_PORT} already"
    return 0
  fi
  log "building and starting nico-sim on ${gateway}:${NICO_SIM_PORT}"
  make -C "${sim}" build >/dev/null
  mkdir -p "${STATE_DIR}/nico-sim"
  (
    cd "${sim}"
    export NICO_SIM_LISTEN_ADDR="${gateway}:${NICO_SIM_PORT}" NICO_SIM_DB_PATH="${STATE_DIR}/nico-sim/nico-sim.db"
    export NICO_SIM_FILES_DIR="${STATE_DIR}/nico-sim/files" NICO_SIM_SEED_PATH="${sim}/internal/seed/default-seed.yaml"
    export NICO_VMS_VM_BACKEND=mock NICO_VMS_BGP_ENABLED=false NICO_VMS_CONSOLE_SSH_PORT=-1
    # The range of the mock backend of the simulator, which makes no network. So README.md does not list it.
    export NICO_VMS_BRIDGE_CIDR="${NICO_VMS_BRIDGE_CIDR:-172.30.0.0/24}"
    export NICO_CONTAINERS_ENABLED=true NICO_CONTAINERS_REQUIRE_HEALTHY=true
    export NICO_CONTAINERS_NODE_NETWORK="${NODE_NETWORK}" NICO_CONTAINERS_SPIRE_ATTESTATION_METHOD=joinToken
    export NICO_CONTAINERS_NODE_IMAGE="${CAPD_KINDEST_NODE_IMAGE:-cwe-capd-kindest-node:local}"
    nohup ./bin/nico-sim >"${STATE_DIR}/nico-sim/nico-sim.log" 2>&1 &
    echo $! >"${STATE_DIR}/nico-sim/nico-sim.pid"
  )
  for _ in $(seq 1 30); do
    curl -fsS -m 1 "http://${gateway}:${NICO_SIM_PORT}/healthz" >/dev/null 2>&1 && return 0
    sleep 1
  done
  die "nico-sim did not answer; the log is ${STATE_DIR}/nico-sim/nico-sim.log"
}

# The simulator is a process of this machine, and nothing starts it again. A
# wait for a worker runs to its limit when the process is gone, so a script
# that waits asks here before each look.
step_sim_check() {
  local gateway pid pid_file="${STATE_DIR}/nico-sim/nico-sim.pid" sim_log="${STATE_DIR}/nico-sim/nico-sim.log"
  if [[ -s "${pid_file}" ]]; then
    pid="$(cat "${pid_file}")"
    kill -0 "${pid}" 2>/dev/null || die "nico-sim is gone (process ${pid}); the log is ${sim_log}"
  fi
  gateway="$(kind_gateway)"
  [[ -n "${gateway}" ]] || die "cannot read the gateway of the Docker network kind"
  curl -fsS -m 5 "http://${gateway}:${NICO_SIM_PORT}/healthz" >/dev/null 2>&1 \
    || die "nico-sim does not answer on ${gateway}:${NICO_SIM_PORT}; the log is ${sim_log}"
}

# CAPNICo is a pod of the host cluster and reaches the simulator at the gateway
# of the kind network. A firewall of the machine can drop that path while the
# check of the step sim, which asks from the machine itself, passes. So this
# step asks from a pod.
step_sim_probe() {
  local gateway phase="" pod=nico-sim-probe _
  gateway="$(kind_gateway)"
  [[ -n "${gateway}" ]] || die "cannot read the gateway of the Docker network kind"
  log "asking nico-sim on ${gateway}:${NICO_SIM_PORT} from a pod of the host cluster"
  k delete pod "${pod}" --ignore-not-found --timeout=60s >/dev/null
  k run "${pod}" --image=busybox:1.36 --restart=Never --quiet -- \
    wget -q -T 10 -O /dev/null "http://${gateway}:${NICO_SIM_PORT}/healthz"
  for _ in $(seq 1 60); do
    phase="$(k get pod "${pod}" -o jsonpath='{.status.phase}' 2>/dev/null || true)"
    [[ "${phase}" == Succeeded || "${phase}" == Failed ]] && break
    sleep 2
  done
  if [[ "${phase}" != Succeeded ]]; then
    k describe pod "${pod}" | tail -n 20 >&2 || true
    k logs "${pod}" >&2 || true
    k delete pod "${pod}" --wait=false >/dev/null || true
    die "a pod of the host cluster does not reach nico-sim on ${gateway}:${NICO_SIM_PORT} (pod phase ${phase:-unknown}): a firewall of the machine can drop packets from the Docker network kind"
  fi
  k delete pod "${pod}" --wait=false >/dev/null
}

# The address of the control plane node of the host cluster on the node
# network. A node of a tenant cluster reaches the SPIRE server there.
step_env() {
  local vip
  vip="$(docker exec "${KIND_CLUSTER_NAME}-control-plane" ip -o -4 addr show dev "${NODE_BRIDGE}" | awk '{print $4}' | cut -d/ -f1 | head -n 1)"
  [[ -n "${vip}" ]] || die "${KIND_CLUSTER_NAME}-control-plane has no address on ${NODE_BRIDGE}: run the step nodes"
  cat <<EOF
export STACK_DIR=${REPO}
export DEPLOY_TARGET=podvm-e2e
export KIND_CLUSTER_NAME=${KIND_CLUSTER_NAME}
export MANAGEMENT_VIP=${vip}
export NODE_AGENT_SPIRE_ATTESTATION_METHOD=joinToken
export NODE_REBOOT_SOFT_REBOOT_ENABLED=false
export NVKE_CONTROLLER_RELEASES_DIR=${REPO}/controller/test/fixtures/releases
EOF
}

if [[ $# -eq 0 ]]; then
  set -- host network cluster nodes multus kata metallb storage
fi
for step in "$@"; do
  case "${step}" in
    host | network | cluster | nodes | multus | kata | metallb | storage | sim | env) "step_${step}" ;;
    sim-check | sim-probe) "step_${step//-/_}" ;;
    *) die "unknown step ${step}: see the header of $0" ;;
  esac
done
