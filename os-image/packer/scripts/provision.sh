#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Guest provisioner. Artifacts are already in /var/tmp/nke-image.

set -euo pipefail

SRC=/var/tmp/nke-image
ROOT_FS_LABEL="${ROOT_FS_LABEL:?ROOT_FS_LABEL is required}"
UBUNTU_SERIES="${UBUNTU_SERIES:?UBUNTU_SERIES is required}"
# Where this image takes Ubuntu packages from (#2206): "archive", the live
# archive, or "snapshot", the one snapshot UBUNTU_SNAPSHOT_URI names.
UBUNTU_SOURCE="${UBUNTU_SOURCE:?UBUNTU_SOURCE is required}"
case "${UBUNTU_SOURCE}" in
  snapshot) UBUNTU_SNAPSHOT_URI="${UBUNTU_SNAPSHOT_URI:?UBUNTU_SNAPSHOT_URI is required}" ;;
  archive) ;;
  *) echo "UBUNTU_SOURCE is ${UBUNTU_SOURCE}, not snapshot or archive" >&2; exit 1 ;;
esac

# INSTALL_FROM_SUITE is the switch of #2211, on by default: the image holds the
# closure of nvke-node-base, installed from the build's suite, and nothing else.
# 0 builds the image as it was before, until NVKR's switch-over removes that
# path. LAYOUT names the release spec's layout, whose packages are installed
# beside the base.
INSTALL_FROM_SUITE="${INSTALL_FROM_SUITE:-1}"
case "${INSTALL_FROM_SUITE}" in
  0) ;;
  1) LAYOUT="${LAYOUT:?LAYOUT is required when INSTALL_FROM_SUITE=1}" ;;
  *) echo "INSTALL_FROM_SUITE is ${INSTALL_FROM_SUITE}, not 0 or 1" >&2; exit 1 ;;
esac

# autoinstall chose its release-specific packages from the caller's
# ubuntu_series; refuse an image whose installed release disagrees.
# shellcheck disable=SC1090 # Tests point OS_RELEASE at a fixture.
installed_series=$(. "${OS_RELEASE:-/etc/os-release}" && echo "${VERSION_ID}")
if [[ "${installed_series}" != "${UBUNTU_SERIES}" ]]; then
  echo "ubuntu_series is ${UBUNTU_SERIES}, but the installed system is Ubuntu ${installed_series}" >&2
  exit 1
fi

sudo install -d -m 0755 /usr/lib/nvke /etc/nke /var/lib/nke /usr/local/bin
# Kata's erofs snapshotter: containerd converts image layers to erofs (with
# dm-verity metadata) and hands them to the guest as block devices. Load both
# modules at boot rather than relying on on-demand loading. 26.04 only,
# matching erofs-utils in cidata/autoinstall-lvm.pkrtpl.
if [[ "${UBUNTU_SERIES}" == 26.04 ]]; then
  printf '%s\n' erofs dm-verity | sudo tee /etc/modules-load.d/nvke-kata.conf >/dev/null
fi

# ${SRC}/debs is the suite `nvke-os publish` signed for this build: its main
# component holds our own debs, its kubernetes component the Kubernetes
# catalog. The three blocks between BEGIN and END lines below run unchanged in
# the container tests, extracted in order into one `set -euo pipefail` shell
# that defines SRC and a sudo function. So they pass environment as
# `sudo env NAME=value cmd`, share state only through nvke_suite,
# nvke_build_source_uri and nvke_build_server_pid, and use only POSIX options
# of grep, sed and find, plus awk, sort, python3, install, cp, rm, apt-get and
# dpkg.

# BEGIN nvke-catalog
# The image keeps the catalog, and nothing of main, as a signed local
# repository, so cluster create's `apt-get install` of a stream or a CNI by
# name resolves offline and apt checks the signature. The pin, below 100, lets
# apt install a catalog package by name but never upgrade an installed package
# from the catalog. No Kubernetes package is installed into the image.
suites=()
for dir in "${SRC}"/debs/dists/*/; do
  if [[ -d "${dir}" ]]; then
    dir="${dir%/}"
    suites+=("${dir##*/}")
  fi
done
if [[ "${#suites[@]}" -ne 1 ]]; then
  echo "expected one suite under ${SRC}/debs/dists, found ${#suites[@]}" >&2
  exit 1
fi
nvke_suite="${suites[0]}"
sudo install -m 0644 "${SRC}/debs/nvke-archive-keyring.gpg" /usr/share/keyrings/nvke-archive-keyring.gpg
sudo install -d -m 0755 /usr/lib/nvke/debs /usr/lib/nvke/debs/dists "/usr/lib/nvke/debs/dists/${nvke_suite}" /usr/lib/nvke/debs/pool
for name in Release InRelease Release.gpg; do
  sudo install -m 0644 "${SRC}/debs/dists/${nvke_suite}/${name}" "/usr/lib/nvke/debs/dists/${nvke_suite}/${name}"
done
# find lists each directory before what it holds.
catalog=$(find "${SRC}/debs/dists/${nvke_suite}/kubernetes" "${SRC}/debs/pool/kubernetes" -type d -o -type f)
while IFS= read -r path; do
  if [[ -d "${path}" ]]; then
    sudo install -d -m 0755 "/usr/lib/nvke/debs/${path#"${SRC}/debs/"}"
  else
    sudo install -m 0644 "${path}" "/usr/lib/nvke/debs/${path#"${SRC}/debs/"}"
  fi
done <<<"${catalog}"
printf 'deb [signed-by=/usr/share/keyrings/nvke-archive-keyring.gpg] file:/usr/lib/nvke/debs %s kubernetes\n' \
  "${nvke_suite}" >"${SRC}/nke-local.list"
sudo install -m 0644 "${SRC}/nke-local.list" /etc/apt/sources.list.d/nke-local.list
printf '%s\n' 'Package: *' "Pin: release n=${nvke_suite},c=kubernetes" 'Pin-Priority: 90' >"${SRC}/90-nvke-catalog.pref"
sudo install -m 0644 "${SRC}/90-nvke-catalog.pref" /etc/apt/preferences.d/90-nvke-catalog.pref
# END nvke-catalog

# BEGIN nvke-build-source
# Our own debs are installed with apt from main, which the guest serves from
# ${SRC}/debs on loopback, unprivileged, for this build only. The source is
# signed-by the suite's key and sits beside the build's Ubuntu source, which
# supplies their remaining dependencies. nvke-build-source-cleanup removes it before
# the image is finished: no node may carry a source that points at the build.
# - nvke-agent: the package enables the agent and creates the default
#   environment file, but the golden image has no instance identity yet, so
#   NKE_AGENT_SKIP_START=1, which its maintainer scripts inherit through apt,
#   starts it only on first boot.
# - nvke-node-identity: the image's identity ordering, under which nvke-agent
#   starts after spire-agent and waits for the SPIFFE socket. It is a package
#   of its own, not part of nvke-agent's, so an agent upgrade retains it.
# - spire-agent: unlike the CNI and kubeadm-distro debs, which nvke-agent
#   installs from the catalog by name at cluster create, choosing a variant and
#   a version then, SPIRE is how a node gets an identity at all, so it is baked
#   in. Its postinst creates the spire user, adds it to tss and enables both
#   units, so nothing here repeats that.
# - doca-openvswitch-switch: NVIDIA's DOCA Open vSwitch in kernel mode, in
#   place of Ubuntu's openvswitch-switch (which it Provides, with the same
#   units). ovn-kubernetes runs against the host's OVS (values-nke.yaml:
#   ovs-node false). It is baked in because installing OVS on a live node
#   disrupts host networking.
# - The Calico manifests package of main's newest Calico stream, by version,
#   when main offers one.
# A missing nvke-node-identity, spire-agent or doca-openvswitch-switch fails
# apt, and the build.
# INSTALL_FROM_SUITE=1 installs none of that by name. The suite then holds the
# release lock's set, and nvke-node-base, built for this architecture, brings the
# lot, its kernel and bootloader included, so the closure step marks every
# installed package auto, installs the base and the layout's packages by name
# (roots, which the base cannot name), marks them manual, and leaves the autoremove at the end of this script
# to remove the rest. The suite is pinned at 1001 so apt takes the locked version
# of a package the ISO ships newer, with --allow-downgrades.
# DOCA goes first, in an install of its own: nvke-node-sysconfig masks
# ovs-exporter.service, and the mask has to follow DOCA's postinst, as it does
# in the build above.
# The server binds port 0 and writes the port it got to a file; its output
# goes to a log, so the Packer SSH session does not wait on it.
python3 -c '
import functools, http.server, os, sys
directory, port_file = sys.argv[1:]
handler = functools.partial(http.server.SimpleHTTPRequestHandler, directory=directory)
server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
with open(port_file + ".new", "w") as f:
    print(server.server_address[1], file=f)
os.replace(port_file + ".new", port_file)
server.serve_forever()
' "${SRC}/debs" "${SRC}/nvke-build-source.port" </dev/null >"${SRC}/nvke-build-source.log" 2>&1 &
nvke_build_server_pid=$!
# A failed bake must not leave a source that points at a dead port.
trap 'kill "${nvke_build_server_pid}" 2>/dev/null || true; sudo rm -f /etc/apt/sources.list.d/nvke-build.list /etc/apt/preferences.d/91-nvke-build.pref' EXIT
nvke_build_source_uri=$(python3 -c '
import sys, time, urllib.request
port_file, log = sys.argv[1:]
deadline = time.monotonic() + 60
while True:
    try:
        with open(port_file) as f:
            uri = f"http://127.0.0.1:{int(f.read())}/"
        urllib.request.urlopen(uri, timeout=5).close()
        break
    except (OSError, ValueError):
        if time.monotonic() > deadline:
            with open(log) as f:
                sys.exit(f"the build source did not answer within 60 seconds; its output:\n{f.read()}")
        time.sleep(0.2)
print(uri)
' "${SRC}/nvke-build-source.port" "${SRC}/nvke-build-source.log")
# BEGIN nvke-ubuntu-sources
# INSTALL_FROM_SUITE=1: the installer wrote its source into the image, the suite
# on the build host or, without installer_suite_uri, Ubuntu's. From here the
# suite is the only origin (#2213): remove every apt source but the catalog's,
# before apt reads anything, so no install below can resolve from Ubuntu and no
# node carries an installer source. INSTALL_FROM_SUITE=0 keeps them, as it did before.
if [[ "${INSTALL_FROM_SUITE}" == 1 ]]; then
  sudo rm -f /etc/apt/sources.list
  sudo find /etc/apt/sources.list.d -mindepth 1 -maxdepth 1 ! -name nke-local.list -delete
fi
# END nvke-ubuntu-sources
printf 'deb [signed-by=/usr/share/keyrings/nvke-archive-keyring.gpg] %s %s main\n' \
  "${nvke_build_source_uri}" "${nvke_suite}" >"${SRC}/nvke-build.list"
sudo install -m 0644 "${SRC}/nvke-build.list" /etc/apt/sources.list.d/nvke-build.list
sudo apt-get update
if [[ "${INSTALL_FROM_SUITE}" == 1 ]]; then
  printf '%s\n' 'Package: *' "Pin: release n=${nvke_suite},c=main" 'Pin-Priority: 1001' >"${SRC}/91-nvke-build.pref"
  sudo install -m 0644 "${SRC}/91-nvke-build.pref" /etc/apt/preferences.d/91-nvke-build.pref
  # The base names this architecture's kernel and bootloader. The roots are the
  # layout's packages, which it cannot, installed beside it by name. A
  # KERNEL_PACKAGE=linux-generic build (Apple-silicon HVF) wants the generic
  # kernel booted, so it is a root too and the image holds both kernels.
# BEGIN nvke-roots
  read_roots() {
    nvke_roots=()
    local root
    while IFS= read -r root; do
      # A layout with no packages of its own (lvm) has an empty list: one newline.
      [[ -n "${root}" ]] || continue
      nvke_roots+=("${root}")
    done <"$1"
  }
# END nvke-roots
  read_roots "${SRC}/roots/${LAYOUT:?LAYOUT is required when INSTALL_FROM_SUITE=1}"
  if [[ "${KERNEL_PACKAGE:-}" == linux-generic ]]; then
    nvke_roots+=(linux-generic)
  fi
  nvke_closure=(nvke-node-base ${nvke_roots[@]+"${nvke_roots[@]}"})
  # Every package is auto, so only the base and the roots survive the autoremove.
  dpkg-query -W -f='${Package}\n' | sudo xargs apt-mark auto >/dev/null
  # The build disk is small and each install below can bring a second kernel, so
  # empty apt's download cache before every one: it holds the previous install's
  # debs, which nothing needs again. The df lines show the room each one had.
  df -h / /var/cache/apt/archives
  sudo apt-get clean
  sudo env DEBIAN_FRONTEND=noninteractive NKE_AGENT_SKIP_START=1 apt-get install -y --allow-downgrades doca-openvswitch-switch
  sudo apt-get clean
  df -h / /var/cache/apt/archives
  sudo env DEBIAN_FRONTEND=noninteractive NKE_AGENT_SKIP_START=1 apt-get install -y --allow-downgrades "${nvke_closure[@]}"
  sudo apt-get clean
  df -h /
  # An install marks a new package manual but leaves an upgraded one auto.
  sudo apt-mark manual "${nvke_closure[@]}" doca-openvswitch-switch >/dev/null
  # The installer can leave a package newer than the lock names (the live archive
  # is ahead of the lock's snapshot, and the ISO ships point-release versions),
  # and an unversioned dependency is satisfied by it, so the installs above leave
  # it be. With the suite pinned at 1001, dist-upgrade moves every package the
  # suite serves to the suite's version: the image holds the locked set whatever
  # the installer pulled.
  sudo env DEBIAN_FRONTEND=noninteractive NKE_AGENT_SKIP_START=1 apt-get -y --allow-downgrades dist-upgrade
  sudo apt-get clean
  build_packages=()
else
build_packages=(nvke-agent nvke-node-identity spire-agent doca-openvswitch-switch)
calico_manifests=$(awk '$1 == "Package:" && index($2, "nvke-cni-calico-manifests-") == 1 { print $2 }' \
  "${SRC}/debs/dists/${nvke_suite}/main/binary-$(dpkg --print-architecture)/Packages" | LC_ALL=C sort -V | sed -n '$p')
if [[ -n "${calico_manifests}" ]]; then
  build_packages+=("${calico_manifests}")
fi
sudo env DEBIAN_FRONTEND=noninteractive NKE_AGENT_SKIP_START=1 apt-get install -y "${build_packages[@]}"
fi
# END nvke-build-source

# Ubuntu's package enables openvswitch-switch.service; DOCA's postinst does not.
sudo systemctl enable openvswitch-switch.service

# The node's system configuration, installed from a package so it is versioned
# and tested: the conntrack
# tuning, the etcd user and data directory, and the masks on multipathd, the
# background apt timers and DOCA's ovs-exporter. The package's README says why
# each is there.
#
# After DOCA on purpose: the package masks ovs-exporter.service, and DOCA's
# postinst enables it. Installed in this order the unit is enabled and then
# masked, as it always was here. It comes from main through the build source,
# like the packages above, but in an install of its own: apt orders one
# install's packages by their dependencies, and none makes it wait for DOCA.
sudo env DEBIAN_FRONTEND=noninteractive apt-get install -y nvke-node-sysconfig

# The boot configuration: the tool that points the kernel console at a serial
# device, so boot messages and the disk-unlock prompt reach a serial console and
# a BMC as well as the VGA framebuffer. The device is the build's choice (the
# architecture default, or SERIAL_CONSOLE), so the package carries the tool and
# this passes it the device. It writes the grub drop-in and runs update-grub.
SERIAL_CONSOLE="${SERIAL_CONSOLE:?SERIAL_CONSOLE is required}"
sudo env DEBIAN_FRONTEND=noninteractive apt-get install -y nvke-node-boot
sudo /usr/lib/nvke/configure-console.sh "${SERIAL_CONSOLE}"

# Give cloud-image importers a stable root-filesystem identifier. Do not rely
# on a device path because it can change between the build VM and a target.
root_device="$(findmnt -n -o SOURCE /)"
if [[ ! -b "${root_device}" ]]; then
  echo "Root filesystem source is not a block device: ${root_device}" >&2
  exit 1
fi
sudo e2label "${root_device}" "${ROOT_FS_LABEL}"
if [[ "$(sudo e2label "${root_device}")" != "${ROOT_FS_LABEL}" ]]; then
  echo "Failed to label the root filesystem ${ROOT_FS_LABEL}" >&2
  exit 1
fi

# containerd's erofs snapshotter enables fs-verity on
# /var/lib/containerd/io.containerd.snapshotter.v1.erofs at startup, and with
# the ext4 feature off every plugin that depends on it fails to load, CRI
# included ("enable fsverity failed: operation not supported"), so the node
# goes NotReady as soon as Kata configures that snapshotter. The feature can
# be set on the mounted filesystem.
if [[ "${UBUNTU_SERIES}" == 26.04 ]]; then
  sudo tune2fs -O verity "${root_device}"
fi

# Golden image: next boot must look like a new instance, without the Packer
# SSH key or a machine-id from this build VM.
sudo cloud-init clean --logs --seed || true
if [[ -f /etc/machine-id ]]; then
  sudo truncate -s 0 /etc/machine-id
fi
sudo rm -f /var/lib/dbus/machine-id
sudo rm -f /home/ubuntu/.ssh/authorized_keys

sudo install -d -m 0755 /etc/cloud/cloud.cfg.d /etc/netplan
sudo install -m 0644 "${SRC}/99-disable-network-config.cfg" /etc/cloud/cloud.cfg.d/99-disable-network-config.cfg
# Set discovery policy after cloud-init clean removes ds-identify.cfg.
if [[ -f "${SRC}/99-site-datasource.cfg" ]]; then
  sudo install -m 0644 "${SRC}/99-site-datasource.cfg" /etc/cloud/cloud.cfg.d/99-site-datasource.cfg
  printf '%s\n' 'policy: enabled' | sudo tee /etc/cloud/ds-identify.cfg >/dev/null
fi
sudo install -m 0600 "${SRC}/00-dhcp-all.yaml" /etc/netplan/00-dhcp-all.yaml
# Remove the installer config so DHCP cannot also run on a bridged physical NIC.
sudo rm -f /etc/netplan/50-cloud-init.yaml

# cidata/autoinstall-lvm.pkrtpl sets kernel.package to the NVIDIA-tuned
# flavor specifically so, per its own comment, "there's no generic kernel to
# reboot into or purge afterward" -- but curtin installs it alongside the
# live ISO's default linux-generic rather than replacing it, leaving a
# second, never-booted kernel (image + modules + headers, ~450MB) on the
# golden image. Guard on the running kernel so this can never remove what's
# actually booted, in case that assumption ever stops holding.
#
# KERNEL_PACKAGE=linux-generic (Apple-silicon HVF images) asks for the generic
# flavor as the booted kernel, so there is nothing to purge.
purge_generic_kernel() {
  running_kernel="$(uname -r)"
  if [[ "${running_kernel}" == *generic* ]]; then
    echo "refusing to purge the generic kernel: the running kernel (${running_kernel}) looks like a generic flavor" >&2
    exit 1
  fi

  for pkg in linux-generic linux-headers-generic linux-image-generic; do
    if dpkg-query -W -f='${Status}' "${pkg}" 2>/dev/null | grep -q "^install ok installed$"; then
      sudo apt-get -y purge "${pkg}"
    fi
  done

  # Purging the meta-packages above does not cascade to their versioned
  # dependents: `apt-get autoremove` (below) deliberately never fully removes
  # a kernel family -- /etc/apt/apt.conf.d/01autoremove's
  # VersionedKernelPackages groups every "linux-.*" package and keeps at least
  # one full kernel per flavor installed as a safety net against an
  # unbootable system, regardless of its auto-install mark. Confirmed on a
  # real build: autoremove left linux-image-*-generic, linux-modules-*-generic,
  # linux-headers-*-generic/*-generic's arch-independent linux-headers-<ver>,
  # linux-tools-*-generic and its zfs modules all installed. Purge that whole
  # family by exact name instead, the same way an explicit `apt-get purge
  # <version>` from the command line bypasses the same protection.
  # dpkg-query -W lists a package regardless of its current state, so an
  # already-purged package still known to dpkg (e.g. the old
  # linux-image-unsigned-7.0.0-14-generic rc-state leftover the "Cleaning up"
  # autoremove below sweeps up) can match this glob and win `head -1` over the
  # actually-installed kernel -- filter to installed packages explicitly.
  # Querying with no pattern (filtering in awk instead) also avoids dpkg-query
  # exiting 1 -- which set -euo pipefail would treat as fatal here -- on a
  # system where dpkg has no record at all matching the glob.
  # Consume all input: exiting awk early can give dpkg-query SIGPIPE under pipefail.
  generic_image_pkg="$(dpkg-query -W -f='${Package}\t${Status}\n' 2>/dev/null |
    awk -F'\t' '!found && $1 ~ /^linux-image-.*-generic$/ && $2 == "install ok installed" { print $1; found=1 }')"
  if [[ -n "${generic_image_pkg}" ]]; then
    ver="${generic_image_pkg#linux-image-}" # e.g. 7.0.0-31-generic
    ver_noflavor="${ver%-generic}"          # e.g. 7.0.0-31
    generic_kernel_candidates=(
      "linux-image-${ver}"
      "linux-modules-${ver}"
      "linux-modules-extra-${ver}"
      "linux-headers-${ver}"
      "linux-headers-${ver_noflavor}"
      "linux-tools-${ver}"
      "linux-tools-${ver_noflavor}"
      "linux-main-modules-zfs-${ver}"
    )
    generic_kernel_pkgs=()
    for pkg in "${generic_kernel_candidates[@]}"; do
      if dpkg-query -W -f='${Status}' "${pkg}" 2>/dev/null | grep -q "^install ok installed$"; then
        generic_kernel_pkgs+=("${pkg}")
      fi
    done
    if [[ "${#generic_kernel_pkgs[@]}" -gt 0 ]]; then
      sudo apt-get -y purge "${generic_kernel_pkgs[@]}"
    fi
  fi
}
if [[ "${KERNEL_PACKAGE:-}" == linux-generic ]]; then
  echo "KERNEL_PACKAGE=linux-generic: keeping the generic kernel"
else
  purge_generic_kernel
fi

# The installer's NVIDIA kernel is the one this VM booted, so apt kept it when
# the base replaced it with the locked version (docs/closure-proof.md). Purge it
# when the lock does not need it: its packages are those of the running release
# and its ABI, and one that purging would drag a manual package (the base or a root) out with
# stays, which is the case when the running kernel is the locked one. linux-base
# refuses to remove the running kernel unless DEBIAN_FRONTEND=noninteractive
# reaches its prerm, and sudo strips it, so it goes through env. Last among the
# package steps: the purge removes /lib/modules/<release>.
# BEGIN nvke-installer-kernel
purge_installer_kernel() {
  local running base candidates cand removed keep purge=()
  running="$(uname -r)"
  # The ABI is the version and the build number, whatever the flavor after them
  # (-nvidia, -nvidia-64k): the headers and tools packages are named by it.
  if [[ "${running}" =~ ^[0-9.]+-[0-9]+ ]]; then
    base="${BASH_REMATCH[0]}"
  else
    base="${running}"
  fi
  candidates="$(dpkg-query -W -f='${Package}\t${Status}\n' |
    awk -F'\t' -v running="${running}" -v base="${base}" '
      function ends(s, suffix) { return length(s) > length(suffix) && substr(s, length(s) - length(suffix) + 1) == suffix }
      $2 == "install ok installed" && $1 ~ /^linux-/ && (ends($1, "-" running) || ends($1, "-" base)) { print $1 }')"
  local manual
  manual="$(apt-mark showmanual)"
  for cand in ${candidates}; do
    keep=0
    removed="$(apt-get -s purge "${cand}" | awk '$1 == "Purg" || $1 == "Remv" { print $2 }')"
    for pkg in ${removed}; do
      if [[ "${pkg}" != "${cand}" ]] && grep -qxF "${pkg}" <<<"${manual}"; then
        keep=1
      fi
    done
    if [[ "${keep}" -eq 0 ]]; then
      purge+=("${cand}")
    fi
  done
  if [[ "${#purge[@]}" -gt 0 ]]; then
    sudo env DEBIAN_FRONTEND=noninteractive apt-get -y purge "${purge[@]}"
  fi
}
# END nvke-installer-kernel
# A KERNEL_PACKAGE=linux-generic build keeps the NVIDIA kernel the base names
# beside the generic one, and grub starts the newest version by default, which
# can be the NVIDIA kernel that does not boot under HVF. GRUB_TOP_LEVEL puts the
# generic kernel first, so the default entry no longer depends on version order.
# BEGIN nvke-generic-kernel-pin
pin_generic_kernel() {
  local generic
  generic="$({ compgen -G '/boot/vmlinuz-*-generic' || true; } | sed 's|.*/||' | LC_ALL=C sort -V | sed -n '$p')"
  if [[ -z "${generic}" ]]; then
    echo "provision: KERNEL_PACKAGE=linux-generic but no generic kernel is installed in /boot" >&2
    return 1
  fi
  printf 'GRUB_TOP_LEVEL=/boot/%s\n' "${generic}" >"${SRC}/90-nvke-default-kernel.cfg"
  sudo install -d -m 0755 /etc/default/grub.d
  sudo install -m 0644 "${SRC}/90-nvke-default-kernel.cfg" /etc/default/grub.d/90-nvke-default-kernel.cfg
  sudo update-grub
}
# END nvke-generic-kernel-pin
if [[ "${INSTALL_FROM_SUITE}" == 1 ]]; then
  if [[ "${KERNEL_PACKAGE:-}" == linux-generic ]]; then
    pin_generic_kernel
  else
    purge_installer_kernel
  fi
fi

# Ubuntu splits linux-firmware into one binary package per hardware vendor,
# but the linux-firmware meta-package hard-Depends on all of them, and
# linux-image-nvidia (the kernel this image actually boots) hard-Depends on
# that meta -- `apt-get purge` on an unwanted vendor split would therefore
# either be refused or cascade into removing the booted kernel's own
# package. There is no clean `apt purge` here, so delete the files each
# unwanted package owns directly and leave dpkg's database (and every
# Depends chain through it) untouched.
#
# This image only ever runs on bare-metal NVIDIA GPU nodes with Mellanox
# ConnectX NICs -- ConnectX firmware lives on-card (flashed via MFT), not in
# this package, and linux-firmware-mellanox-spectrum is for Mellanox
# Spectrum *switch* ASICs, not NICs. None of the phone/laptop wifi+BT,
# integrated graphics, or switch-ASIC vendors below apply. Kept:
# linux-firmware-misc (carries the intel-ucode CPU microcode, vendor-
# independent), linux-firmware-nvidia-graphics, and linux-firmware-intel-misc
# (unclear which Intel NIC/adapter firmware it bundles; small enough to
# leave alone rather than guess).
unwanted_firmware_pkgs=(
  linux-firmware-qualcomm-misc
  linux-firmware-qualcomm-wireless
  linux-firmware-qualcomm-graphics
  linux-firmware-intel-wireless
  linux-firmware-intel-graphics
  linux-firmware-mellanox-spectrum
  linux-firmware-marvell-prestera
  linux-firmware-marvell-wireless
  linux-firmware-amd-graphics
  linux-firmware-amd-misc
  linux-firmware-mediatek
  linux-firmware-broadcom-wireless
  linux-firmware-realtek
  linux-firmware-qlogic
  linux-firmware-netronome
)
for pkg in "${unwanted_firmware_pkgs[@]}"; do
  if dpkg-query -W -f='${Status}' "${pkg}" 2>/dev/null | grep -q "^install ok installed$"; then
    dpkg -L "${pkg}" | while IFS= read -r f; do
      if [[ -f "${f}" ]]; then
        sudo rm -f "${f}"
      fi
    done
  fi
done

# Smaller qcow2: apt's package cache and now-unreferenced blocks (deleted
# files, old package versions) don't shrink the disk image on their own --
# fstrim tells the guest kernel to discard them, which the disk_discard =
# "unmap" builder setting (nvke-node-fde.pkr.hcl / nvke-node-non-fde.pkr.hcl)
# passes through to the backing qcow2 so Packer's own post-build compaction
# ("Converting hard drive...") actually has free space to reclaim. Must run
# last: any write after this leaves blocks un-trimmed again.
echo "Cleaning up package cache and trimming filesystem..."
if [[ "${INSTALL_FROM_SUITE}" == 1 ]]; then
  # The suite and the catalog are the only sources, so a package they do not
  # serve has only dpkg's own status as a source. The installer leaves a few: apt keeps them because
  # an installed package Depends on them by name (lsb-base, which the lock
  # satisfies with sysvinit-utils' Provides) or Suggests them (squashfs-tools),
  # and the lock never names them. Stop honouring Suggests, then purge what is
  # still unserved; a package the lock needs is served, so it stays.
  sudo apt-get -y --purge -o APT::AutoRemove::SuggestsImportant=false autoremove
  # python3-apt, as test_suite_origin.py asks it: an installed version no index
  # lists has no uri, so only dpkg's status holds it.
  unserved=()
  while IFS= read -r pkg; do
    [[ -n "${pkg}" ]] && unserved+=("${pkg}")
  done < <(python3 -c '
import apt
for pkg in apt.Cache():
    if pkg.is_installed and not pkg.installed.uris:
        print(pkg.fullname)
')
  # The installer leaves a handful. Hundreds mean the lookup is wrong, and
  # purging them would take the system with it.
  if ((${#unserved[@]} > 20)); then
    echo "refusing to purge ${#unserved[@]} unserved packages: ${unserved[*]}" >&2
    exit 1
  fi
  if ((${#unserved[@]})); then
    echo "Purging packages neither the suite nor the catalog serves: ${unserved[*]}"
    sudo env DEBIAN_FRONTEND=noninteractive apt-get -y --purge remove "${unserved[@]}"
  fi
fi
sudo apt-get -y --purge autoremove
sudo apt-get clean

# BEGIN image-tests
# Image tests. They read the indexes removed below, and the build source the
# cleanup below stops.
# INSTALL_FROM_SUITE=1: apt reads only the suite and the catalog, and every
# installed package is at a version one of them serves (#2213).
# INSTALL_FROM_SUITE=0: every Ubuntu package came from the snapshot, and every
# other one from the catalog or the build source (#2206). The live archive pins
# nothing to test against, so an archive build skips that test; boot-smoke still
# checks its sources.
if [[ "${INSTALL_FROM_SUITE}" == 1 ]]; then
  NVKE_BUILD_SOURCE_URI="${nvke_build_source_uri}" python3 /var/tmp/test_suite_origin.py
elif [[ "${UBUNTU_SOURCE}" == snapshot ]]; then
  NVKE_BUILD_SOURCE_URI="${nvke_build_source_uri}" python3 /var/tmp/test_ubuntu_snapshot.py
fi
sudo rm -f /var/tmp/test_ubuntu_snapshot.py /var/tmp/test_suite_origin.py
# END image-tests

# BEGIN nvke-build-source-cleanup
# Stop the build source and drop it, so the update after the cleanup below
# indexes only the signed catalog and no node carries a source that points at
# the build.
kill "${nvke_build_server_pid}" || true
wait "${nvke_build_server_pid}" || true
sudo rm -f /etc/apt/sources.list.d/nvke-build.list /etc/apt/preferences.d/91-nvke-build.pref
trap - EXIT
# END nvke-build-source-cleanup

# apt's downloaded package indexes and installed man/doc/translation files
# are dead weight on a golden image that never runs `apt-get update`/install
# again after this: nothing on the node reads them. `en` is kept under
# /usr/share/locale so English program strings still resolve; compiled
# system locales (/usr/lib/locale, used by glibc for LC_* generation) are
# untouched -- this only drops the separate per-package translation catalogs.
# Keep each package's copyright file and symlinked doc directories: the SBOM
# reads licenses from them. Links left dangling by the cleanup go too.
# BEGIN apt-lists-removal
sudo rm -rf /var/lib/apt/lists/*
# END apt-lists-removal
sudo find /usr/share/doc -mindepth 1 ! -type d ! -name copyright ! \( -type l ! -path '/usr/share/doc/*/*' \) -delete
sudo find /usr/share/doc -mindepth 1 -type d -empty -delete
sudo find /usr/share/doc -type l ! -exec test -e {} \; -delete
sudo rm -rf /usr/share/man/*
find /usr/share/locale -mindepth 1 -maxdepth 1 ! -name en -exec sudo rm -rf {} +

# Index only the local repo, after the cleanup above, so cluster create needs
# no apt-get update of its own and no Ubuntu archive lists get baked in.
if [[ -f /etc/apt/sources.list.d/nke-local.list ]]; then
  sudo apt-get update \
    -o Dir::Etc::sourcelist=/etc/apt/sources.list.d/nke-local.list \
    -o Dir::Etc::sourceparts=- \
    -o APT::Get::List-Cleanup=0
fi

# The uploaded artifacts (gigabytes of debs) must not stay in the qcow2.
sudo rm -rf /var/tmp/nke-image

sudo fstrim -av || true

# Belt-and-suspenders for fstrim/disk_discard=unmap: TRIM passthrough
# through virtio isn't guaranteed, especially under the tcg (software
# emulation) accelerator this module's Makefile falls back to when the
# builder has no usable /dev/kvm. Any block fstrim failed to discard still
# looks "used" to qemu-img's sparse detection. Zero-filling the rest of the
# free space guarantees those blocks compress away regardless. Skipped on
# LUKS: zeros written through dm-crypt come out as ciphertext, not zeros, so
# this does nothing there -- the FDE variant relies on the discard chain
# (disk_discard=unmap + crypttab's discard option) alone.
if ! sudo lsblk -ln -o FSTYPE | grep -q crypto_LUKS; then
  echo "Zeroing free space for better compression..."
  AVAILABLE_MB=$(df -m / | tail -1 | awk '{print $4}')
  RESERVE_MB=100
  FILL_MB=$((AVAILABLE_MB - RESERVE_MB))
  if [[ ${FILL_MB} -gt 0 ]]; then
    sudo dd if=/dev/zero of=/EMPTY bs=1M count="${FILL_MB}" || true
    sudo rm -f /EMPTY
    sync
  fi
fi
