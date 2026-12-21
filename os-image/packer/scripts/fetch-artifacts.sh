#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Run on the Packer host. Builds the nvke-agent Debian package from this checkout's
# source (agent/) and the node .deb packages (os-image/packages/) into a scratch
# directory, then publishes them all with `nvke-os publish` as one signed apt
# suite, nvke-<version>, at ARTIFACTS_DIR/debs: the image's local apt repository.
# ARTIFACTS_DIR ends up holding debs/ and the files staged from os-image/files/.

set -euo pipefail

ARTIFACTS_DIR="${ARTIFACTS_DIR:?ARTIFACTS_DIR is required}"
# Set explicitly by the Packer Makefile from the requested image architecture,
# so this always matches the guest being built rather than the host.
ARCH="${ARCH:?ARCH is required}"
SOURCE_ROOT="${SOURCE_ROOT:?SOURCE_ROOT is required}"
# The image's Ubuntu release, which selects the DOCA OVS build.
UBUNTU_SERIES="${NKE_TARGET_UBUNTU_SERIES:?NKE_TARGET_UBUNTU_SERIES is required}"

case "${ARCH}" in
  amd64|arm64) ;;
  *)
    echo "unsupported ARCH=${ARCH} (expected amd64 or arm64)" >&2
    exit 1
    ;;
esac

script_repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd -P)"
if [[ ! "${SOURCE_ROOT}" -ef "${script_repo_root}" ]]; then
  echo "SOURCE_ROOT ${SOURCE_ROOT} does not own ${BASH_SOURCE[0]}" >&2
  exit 1
fi
repo_root="${script_repo_root}"

if [[ "${NKE_BUILD_IN_PLACE:-0}" != 1 ]]; then
  exec bash "$(dirname "${BASH_SOURCE[0]}")/package-builder.sh"
fi

mkdir -p "${ARTIFACTS_DIR}"

if ! command -v go >/dev/null 2>&1; then
  echo "go is required to build nvke-agent (agent/) and nvke-os (os-image/) from source" >&2
  echo "https://go.dev/dl/" >&2
  exit 1
fi
# nvke-os publish runs these. Each is checked here, before anything is built,
# rather than failing the run after every package build.
for tool in reprepro:reprepro gpg:gnupg dpkg-deb:dpkg-dev; do
  name="${tool%%:*}" apt_package="${tool#*:}"
  if ! command -v "${name}" >/dev/null 2>&1; then
    echo "${name} is required to publish the image's apt repository" >&2
    echo "install the ${apt_package} apt package on a host; the Nix builds get it from os-image/nix/build-tools.nix" >&2
    exit 1
  fi
done

# The repository's suite is nvke-<version>. The Nix guests export VERSION:
# their checkout has no .git.
version="${VERSION:-}"
if [[ -z "${version}" ]]; then
  version="$(git -C "${repo_root}" describe --tags --always --dirty --match 'v*')" || version=""
fi
if [[ -z "${version}" ]]; then
  echo "VERSION is required: git describe cannot name ${repo_root}, so set VERSION to the image version" >&2
  exit 1
fi

# Every build writes into this scratch directory; only the published repository
# leaves it. It is removed on every exit, so the Nix guests never return it.
scratch="$(mktemp -d "${ARTIFACTS_DIR}/.fetch-artifacts.XXXXXX")"
trap 'rm -rf -- "${scratch}"' EXIT

# Built first, so a compile failure stops the run before the package builds.
# CGO_ENABLED=0 keeps it independent of the C toolchain the agent build uses.
echo "building nvke-os (${repo_root}/os-image)"
(cd "${repo_root}/os-image" && CGO_ENABLED=0 go build -o "${scratch}/nvke-os" ./cmd/nvke-os)

# Use the package target so dpkg owns the agent, updater, and their units.
# An exact output path avoids selecting a stale version from agent/bin.
echo "building nvke-agent deb from source (${repo_root}/agent, ${ARCH})"
make -C "${repo_root}/agent" "deb-${ARCH}" DEB_OUTPUT="${scratch}/nvke-agent.deb"

# The debs a node installs at cluster create. Without the kubeadm one a node
# built here cannot obtain kubeadm at all: there is no bundle server to fall
# back to. Both architectures have a lock. bundle.sh runs the downloaded
# kubeadm, so the Packer host has to be the target architecture.
# Each package Makefile also writes a flat Packages index into OUT_DIR; publish
# reads only the debs.
echo "building nvke-kubeadm-distro debs (${repo_root}/os-image/packages/kubeadm-distro)"
kubeadm_distro_args=(OUT_DIR="${scratch}" ARCH="${ARCH}")
if [[ -n "${K8S_VERSIONS:-}" ]]; then
  kubeadm_distro_args+=(K8S_VERSIONS="${K8S_VERSIONS}")
fi
make -C "${repo_root}/os-image/packages/kubeadm-distro" debs "${kubeadm_distro_args[@]}"

echo "building nvke-cni-calico debs (${repo_root}/os-image/packages/cni-calico)"
cni_calico_args=(OUT_DIR="${scratch}" ARCH="${ARCH}")
if [[ -n "${CALICO_VERSIONS:-}" ]]; then
  cni_calico_args+=(CALICO_VERSIONS="${CALICO_VERSIONS}")
fi
make -C "${repo_root}/os-image/packages/cni-calico" debs "${cni_calico_args[@]}"

echo "building nvke-cni-ovn debs (${repo_root}/os-image/packages/cni-ovn)"
cni_ovn_args=(OUT_DIR="${scratch}" ARCH="${ARCH}")
if [[ -n "${OVN_STREAMS:-}" ]]; then
  cni_ovn_args+=(OVN_STREAMS="${OVN_STREAMS}")
fi
make -C "${repo_root}/os-image/packages/cni-ovn" debs "${cni_ovn_args[@]}"

# The spire-agent deb: the upstream SPIRE agent and the TPM node attestor
# plugin, plus the units that run them. Its lock pins both architectures.
# A site cluster attests its nodes by TPM, so the image
# needs the plugin to join one; without it the agent can only use a join token,
# which the site cluster never mints.
echo "building spire-agent deb (${repo_root}/os-image/packages/spire-agent)"
spire_args=(OUT_DIR="${scratch}" ARCH="${ARCH}"
  IMDS_AGENT_FILE="${IMDS_AGENT_FILE:-}" IMDS_AGENT_SHA256="${IMDS_AGENT_SHA256:-}"
  IMDS_AGENT_ARCH="${IMDS_AGENT_ARCH:-}")
if [[ -n "${SPIRE_VERSION:-}" ]]; then
  spire_args+=(SPIRE_VERSION="${SPIRE_VERSION}")
fi
if [[ -n "${TPM_PLUGIN_VERSION:-}" ]]; then
  spire_args+=(TPM_PLUGIN_VERSION="${TPM_PLUGIN_VERSION}")
fi
make -C "${repo_root}/os-image/packages/spire-agent" debs "${spire_args[@]}"

# NVIDIA's DOCA Open vSwitch, which replaces Ubuntu's openvswitch-switch.
# provision.sh installs it at bake time. DOCA builds each Ubuntu release
# separately, so this is the one package set that depends on the target series.
echo "fetching DOCA OVS debs (${repo_root}/os-image/packages/doca-ovs, Ubuntu ${UBUNTU_SERIES})"
doca_args=(OUT_DIR="${scratch}" ARCH="${ARCH}" UBUNTU_SERIES="${UBUNTU_SERIES}")
if [[ -n "${DOCA_VERSION:-}" ]]; then
  doca_args+=(DOCA_VERSION="${DOCA_VERSION}")
fi
make -C "${repo_root}/os-image/packages/doca-ovs" debs "${doca_args[@]}"

# The node's system configuration: conntrack tuning, the etcd user and data
# directory, and the masks on multipathd, the background apt timers and DOCA's
# ovs-exporter.
# Architecture-independent, so there is no ARCH to pass.
echo "building nvke-node-sysconfig deb (${repo_root}/os-image/packages/nvke-node-sysconfig)"
make -C "${repo_root}/os-image/packages/nvke-node-sysconfig" debs OUT_DIR="${scratch}"

echo "building nvke-node-boot deb (${repo_root}/os-image/packages/nvke-node-boot)"
make -C "${repo_root}/os-image/packages/nvke-node-boot" debs OUT_DIR="${scratch}"

echo "building nvke-node-identity deb (${repo_root}/os-image/packages/nvke-node-identity)"
make -C "${repo_root}/os-image/packages/nvke-node-identity" debs OUT_DIR="${scratch}"

# publish refuses an existing --out. nvke-agent.deb is where an earlier build
# staged the agent, which is now in the repository. With no stream list, the
# package Makefiles build their default streams and publish expects every
# locked one, so each package's lock directory must hold its defaults only.
publish_args=(--debs "${scratch}" --out "${ARTIFACTS_DIR}/debs" --version "${version}" --arch "${ARCH}"
  --packages-dir "${repo_root}/os-image/packages")
if [[ -n "${K8S_VERSIONS:-}" ]]; then
  publish_args+=(--k8s-versions "${K8S_VERSIONS}")
fi
if [[ -n "${CALICO_VERSIONS:-}" ]]; then
  publish_args+=(--calico-versions "${CALICO_VERSIONS}")
fi
if [[ -n "${OVN_STREAMS:-}" ]]; then
  publish_args+=(--ovn-streams "${OVN_STREAMS}")
fi
# PUBLISH_LOCKED=1 publishes the release lock's set (#2611): the rendered
# metapackages join our debs, and main holds exactly the lock's set, its Ubuntu
# packages fetched from the snapshot. The Makefile sets it with INSTALL_FROM_SUITE
# (#2211, on by default): the build installs the base from the suite.
# LOCK_DEB_CACHE keeps those debs across runs.
if [[ "${PUBLISH_LOCKED:-0}" == 1 ]]; then
  spec="${repo_root}/os-image/release/${UBUNTU_SERIES}.yaml"
  make -C "${repo_root}/os-image" nfpm
  nfpm_bin="${repo_root}/os-image/bin/nfpm-v$(make -s --no-print-directory -C "${repo_root}" print-NFPM_VERSION)/nfpm"
  echo "rendering the metapackages (${spec})"
  "${scratch}/nvke-os" render --spec "${spec}" --arch "${ARCH}" --version "${version}" --out "${scratch}/render" --nfpm "${nfpm_bin}"
  # ${scratch} is publish's --debs, so the rendered debs join ours there; the
  # nvke-os binary beside them is not a deb, and publish ignores it.
  mv -- "${scratch}/render"/*.deb "${scratch}/"
  publish_args+=(--lock "${spec%.yaml}.lock.yaml")
  if [[ -n "${LOCK_DEB_CACHE:-}" ]]; then
    publish_args+=(--cache "${LOCK_DEB_CACHE}")
  fi
  # The base is built for ${ARCH} and names its kernel and bootloader, but not a
  # layout's packages, which differ between images of one architecture.
  # provision.sh installs those by name beside it, one list per layout, or the
  # closure step removes them (#2768).
  install -d -m 0755 "${scratch}/roots"
  for layout in lvm lvm-luks; do
    "${scratch}/nvke-os" roots --spec "${spec}" --layout "${layout}" >"${scratch}/roots/${layout}"
  done
fi
rm -rf -- "${ARTIFACTS_DIR}/debs" "${ARTIFACTS_DIR}/nvke-agent.deb"
echo "publishing suite nvke-${version} (${ARTIFACTS_DIR}/debs)"
"${scratch}/nvke-os" publish "${publish_args[@]}"

files_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../files" && pwd)"
if [[ -d "${scratch}/roots" ]]; then
  # Replace the lists of an earlier run: moving onto a directory nests inside it.
  rm -rf -- "${ARTIFACTS_DIR}/roots"
  mv -- "${scratch}/roots" "${ARTIFACTS_DIR}/roots"
fi
install -m 0644 "${files_dir}/00-dhcp-all.yaml" "${ARTIFACTS_DIR}/00-dhcp-all.yaml"
install -m 0644 "${files_dir}/99-disable-network-config.cfg" "${ARTIFACTS_DIR}/99-disable-network-config.cfg"
