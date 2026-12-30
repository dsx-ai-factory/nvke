#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Smoke test: boot a qcow2 the non-FDE build produced and confirm it comes up
# clean (cloud-init completes, SSH answers, nvke-agent and spire-agent units
# are installed and enabled, conntrack-tune.service sized the conntrack
# limits; see check-conntrack.sh). Does not exercise SPIRE/nvke-agent against a
# real server -- just proves the image boots on its own.
#
# The image's signed apt catalog is compared with the repository the bake
# published, which NVKE_PUBLISHED_REPO names. It defaults to artifacts/debs,
# where prepare-artifacts leaves it, so run this in the checkout that baked
# the image; without that tree it fails before booting.
#
# QCOW defaults to the single *.qcow2 under output-non-fde/ (its filename
# encodes the Ubuntu version/arch, e.g. nvke-node-non-fde-ubuntu-26.04.1-amd64.qcow2
# -- see vm_name in nvke-node-non-fde.pkr.hcl). This variant is UEFI-installed,
# firmware is discovered automatically; override both paths together when necessary:
#   OVMF_CODE=/usr/share/OVMF/OVMF_CODE_4M.fd \
#     OVMF_VARS_TEMPLATE=/usr/share/OVMF/OVMF_VARS_4M.fd ./boot-smoke.sh
# The FDE variant needs its own passphrase/TPM handling instead of this
# script -- see ../../demo-fde.sh.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=qemu-arch.sh
source "${ROOT}/scripts/qemu-arch.sh"
QCOW="${QCOW:-}"
if [[ -z "${QCOW}" ]]; then
  shopt -s nullglob
  non_fde_qcows=("${ROOT}/output-non-fde"/*.qcow2)
  shopt -u nullglob
  if [[ ${#non_fde_qcows[@]} -eq 1 ]]; then
    QCOW="${non_fde_qcows[0]}"
  else
    echo "boot-smoke: QCOW not set and found ${#non_fde_qcows[@]} qcow2 files under output-non-fde/ (need exactly 1); run 'make os-image-non-fde' or set QCOW explicitly" >&2
    exit 1
  fi
fi
SSH_KEY="${SSH_KEY:-${ROOT}/.ssh/id_ed25519}"
SSH_PORT="${SSH_PORT:-2222}"
image_arch="$(nke_arch_from_qcow "${QCOW}")"
nvke_qemu_env "${image_arch}"
# The serial device the image was built with: SERIAL_CONSOLE when the build
# overrode it, else the architecture default. Same defaults as packer/locals.pkr.hcl.
case "${image_arch}" in
  arm64) expected_console="${SERIAL_CONSOLE:-ttyAMA0}" ;;
  *) expected_console="${SERIAL_CONSOLE:-ttyS0}" ;;
esac
OVMF_CODE="${OVMF_CODE:-${EFI_CODE_DEFAULT}}"
OVMF_VARS_TEMPLATE="${OVMF_VARS_TEMPLATE:-${EFI_VARS_DEFAULT}}"
ROOT_FS_LABEL="${ROOT_FS_LABEL:-cloudimg-rootfs}"
TARGET_DISK_SIZE="${TARGET_DISK_SIZE:-20G}"
if [[ "${NKE_ACCELERATED}" -eq 1 ]]; then
  BOOT_TIMEOUT="${BOOT_TIMEOUT:-180}"
else
  BOOT_TIMEOUT="${BOOT_TIMEOUT:-2400}"
fi

if [[ ! -f "${QCOW}" ]]; then
  echo "boot-smoke: no image at ${QCOW}, run 'make os-image-non-fde' first" >&2
  exit 1
fi
if [[ ! -f "${SSH_KEY}" ]]; then
  echo "boot-smoke: no ssh key at ${SSH_KEY}, run 'make ssh-key' first" >&2
  exit 1
fi

# BEGIN published-expectations (test_provision.PublishedExpectationsTest runs this block)
# What the bake published for this architecture, which catalog-check compares
# with the booted image: the nvke-agent version in main, and the Kubernetes
# streams in kubernetes. Read before booting, so a missing or ambiguous tree
# costs no boot. It runs on macOS too: POSIX awk and bash 3.2 only.
NVKE_PUBLISHED_REPO="${NVKE_PUBLISHED_REPO:-${ROOT}/artifacts/debs}"
published_fail() {
  echo "boot-smoke: NVKE_PUBLISHED_REPO=${NVKE_PUBLISHED_REPO}: $1; point it at the published tree the bake consumed (prepare-artifacts leaves it at packer/artifacts/debs)" >&2
  exit 1
}
[[ -d "${NVKE_PUBLISHED_REPO}" ]] || published_fail "no such directory"
shopt -s nullglob
published_suites=("${NVKE_PUBLISHED_REPO}"/dists/*/)
shopt -u nullglob
[[ ${#published_suites[@]} -eq 1 ]] || published_fail "dists/ holds ${#published_suites[@]} suites, not exactly 1"
published_main="${published_suites[0]}main/binary-${image_arch}/Packages"
published_kubernetes="${published_suites[0]}kubernetes/binary-${image_arch}/Packages"
for packages in "${published_main}" "${published_kubernetes}"; do
  [[ -f "${packages}" ]] || published_fail "no ${packages}"
done
published_agent_version="$(awk '
  /^Package:/ { package = $2 }
  /^Version:/ { version = $2 }
  NF == 0 { if (package == "nvke-agent") print version; package = version = "" }
  END { if (package == "nvke-agent") print version }' "${published_main}")"
case "${published_agent_version}" in
  "") published_fail "${published_main} has no nvke-agent stanza" ;;
  *[[:space:]]*) published_fail "${published_main} has several nvke-agent stanzas" ;;
esac
# Sorted by insertion, since POSIX awk has no sort.
published_streams="$(LC_ALL=C awk '
  /^Package:/ && $2 ~ /^nvke-kubeadm-distro-[0-9]/ {
    for (i = n++; i > 0 && streams[i - 1] > $2; i--) streams[i] = streams[i - 1]
    streams[i] = $2
  }
  END { for (i = 0; i < n; i++) printf "%s%s", (i ? " " : ""), streams[i] }' "${published_kubernetes}")"
[[ -n "${published_streams}" ]] || published_fail "${published_kubernetes} has no nvke-kubeadm-distro-<version> stream"
# END published-expectations

WORKDIR="$(mktemp -d)"
DISK="${WORKDIR}/nvke-node-smoke.qcow2"
SEED="${WORKDIR}/seed.iso"
PIDFILE="${WORKDIR}/qemu.pid"

cleanup() {
  if [[ -f "${PIDFILE}" ]] && kill -0 "$(cat "${PIDFILE}")" 2>/dev/null; then
    kill "$(cat "${PIDFILE}")" 2>/dev/null || true
    wait "$(cat "${PIDFILE}")" 2>/dev/null || true
  fi
  rm -rf "${WORKDIR}"
}
trap cleanup EXIT

# Load the artifact into an independent target and make that target larger
# than the build disk. This exercises the same size change as a deployment to
# a larger physical disk and never mutates the source artifact.
qemu-img convert -f qcow2 -O qcow2 "${QCOW}" "${DISK}"
qemu-img resize "${DISK}" "${TARGET_DISK_SIZE}" >/dev/null
target_disk_bytes="$(qemu-img info --output=json "${DISK}" | awk '/"virtual-size"/ {gsub(/[^0-9]/, "", $0); print; exit}')"
if [[ -z "${target_disk_bytes}" ]]; then
  echo "boot-smoke: could not determine target disk size" >&2
  exit 1
fi

cat >"${WORKDIR}/user-data" <<EOF
#cloud-config
ssh_authorized_keys:
  - $(cat "${SSH_KEY}.pub")
EOF
echo "instance-id: nke-boot-smoke
local-hostname: nke-boot-smoke" >"${WORKDIR}/meta-data"

cloud-localds "${SEED}" "${WORKDIR}/user-data" "${WORKDIR}/meta-data"

EFIVARS="${WORKDIR}/OVMF_VARS.fd"
install -m 0600 "${OVMF_VARS_TEMPLATE}" "${EFIVARS}"

echo "boot-smoke: starting VM (ssh on 127.0.0.1:${SSH_PORT})"
"${QEMU_BIN}" \
  -m 2048 -smp 2 \
  -machine "type=${QEMU_MACHINE}" \
  -cpu "${QEMU_CPU}" \
  "${ACCEL_ARGS[@]}" \
  -nographic \
  -drive "if=pflash,format=raw,readonly=on,file=${OVMF_CODE}" \
  -drive "if=pflash,format=raw,file=${EFIVARS}" \
  -drive if=virtio,file="${DISK}",format=qcow2 \
  -drive if=virtio,file="${SEED}",format=raw \
  -netdev user,id=net0,hostfwd=tcp::"${SSH_PORT}"-:22 \
  -device virtio-net,netdev=net0 \
  -pidfile "${PIDFILE}" \
  &

deadline=$((SECONDS + BOOT_TIMEOUT))
# timeout wraps the ssh call itself: ConnectTimeout only bounds the SSH
# handshake, not 'cloud-init status --wait' actually returning on the guest.
# Without this, a guest that connects but never finishes cloud-init blocks
# forever inside the `until` condition -- the deadline check below never
# runs, since it's in the loop body, not the condition.
until timeout 30 ssh -i "${SSH_KEY}" -p "${SSH_PORT}" \
    -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    -o ConnectTimeout=5 -o BatchMode=yes \
    ubuntu@127.0.0.1 'cloud-init status --wait' 2>/dev/null; do
  if (( SECONDS > deadline )); then
    echo "boot-smoke: VM did not become SSH-reachable within ${BOOT_TIMEOUT}s" >&2
    exit 1
  fi
  sleep 5
done

echo "boot-smoke: VM booted and completed cloud-init OK"

# ssh joins the words after the destination into one command line, which the
# guest's shell splits again. Each argument is quoted for that shell: unquoted,
# an empty UBUNTU_SNAPSHOT_URI would vanish and shift the rest, and the
# space-separated streams would split.
# BEGIN guest-handoff (test_provision.BootSmokeGuestHandoffTest runs this block)
# INSTALL_FROM_SUITE-1, not :-1: an empty value is off, as the Makefile reads it.
timeout 30 ssh -i "${SSH_KEY}" -p "${SSH_PORT}" \
    -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    -o ConnectTimeout=5 -o BatchMode=yes \
    ubuntu@127.0.0.1 bash -s -- "$(printf '%q ' "${ROOT_FS_LABEL}" "${target_disk_bytes}" "${UBUNTU_SOURCE:-archive}" \
        "${expected_console}" "${UBUNTU_SNAPSHOT_URI:-}" "${published_agent_version}" "${published_streams}" \
        "${INSTALL_FROM_SUITE-1}")" <<'EOF'
set -euo pipefail
root_fs_label=$1
target_disk_bytes=$2
ubuntu_source=$3
expected_console=$4
expected_snapshot=$5
expected_agent_version=$6
expected_streams=$7
install_from_suite=$8
test "$(findmnt -n -o LABEL /)" = "${root_fs_label}"
systemctl is-active lvm-growth-firstboot.service
root_bytes=$(df -B1 --output=size / | tail -n 1 | tr -d ' ')
minimum_root_bytes=$((target_disk_bytes * 80 / 100))
test "${root_bytes}" -ge "${minimum_root_bytes}"
systemctl is-enabled nvke-agent.service
systemctl is-enabled spire-agent.service
systemctl is-enabled nvke-spire-configure.service
# multipathd must stay masked, both units: it races Longhorn for newly
# attached volumes and leaves them unformattable (nvke-node-sysconfig's nfpm.yaml
# has the mechanism). is-enabled exits non-zero for a masked unit, so compare its
# output rather than relying on its status.
test "$(systemctl is-enabled multipathd.service)" = masked
test "$(systemctl is-enabled multipathd.socket)" = masked
# errexit does not apply to a negated command, so branch explicitly rather
# than writing `! systemctl is-active` -- that would let the rest of the
# assertions run, and pass, with multipathd active.
if systemctl is-active --quiet multipathd.service; then
  echo "boot-smoke: multipathd.service is active; it will claim Longhorn volumes" >&2
  exit 1
fi
# Background apt must stay masked: its first-boot run restarts systemd's
# services under kubeadm and the kubelet never starts (see nvke-node-sysconfig's nfpm.yaml).
for unit in apt-daily.timer apt-daily-upgrade.timer unattended-upgrades.service; do
  test "$(systemctl is-enabled "${unit}")" = masked
done
# Kata's erofs snapshotter on 26.04: erofs and dm-verity loaded at boot,
# mkfs.erofs 1.8.2 or later, and fs-verity on the root filesystem that holds
# /var/lib/containerd.
if [[ "$(. /etc/os-release && echo "${VERSION_ID}")" == 26.04 ]]; then
  test -d /sys/module/erofs
  test -d /sys/module/dm_verity
  mkfs.erofs -V
  dpkg --compare-versions "$(dpkg-query -W -f='${Version}' erofs-utils)" ge 1.8.2
  sudo tune2fs -l "$(findmnt -n -o SOURCE /)" | grep -E '^Filesystem features:' | grep -qw verity
fi
test -x /usr/local/bin/nvke-agent
test -x /usr/local/bin/nvke-agent-updater
# The mode bits say nothing about whether the binary runs: -version exits 0
# only if it matches the image's architecture and resolves its libraries.
/usr/local/bin/nvke-agent -version
/usr/local/bin/nvke-agent-updater -version
dpkg-query -W -f='${Status}\n' nvke-agent | grep -Fxq 'install ok installed'
for path in /usr/local/bin/nvke-agent /usr/local/bin/nvke-agent-updater \
  /etc/systemd/system/nvke-agent.service /etc/systemd/system/nvke-agent-updater@.service; do
  test "$(dpkg-query -S "${path}" | cut -d: -f1)" = nvke-agent
done
systemctl cat nvke-agent.service | grep -Fx 'ExecStartPre=/usr/lib/nvke/wait-spiffe-socket.sh'
test -x /usr/local/bin/spire-agent
test -x /usr/local/lib/spire-agent/tpm_attestor_agent
test -x /usr/local/bin/get_tpm_pubhash
test -x /usr/lib/nvke/spire-configure.sh
test -x /usr/lib/nvke/wait-spiffe-socket.sh
# The identity ordering comes from nvke-node-identity: dpkg owns the script and
# the drop-in, and systemd merges that drop-in (and only that one) into the
# agent's unit. DropInPaths is the canonical path, /usr/lib on a merged-/usr image.
dpkg-query -W -f='${Status}\n' nvke-node-identity | grep -Fxq 'install ok installed'
identity_dropin=/lib/systemd/system/nvke-agent.service.d/50-nvke-identity.conf
for path in /usr/lib/nvke/wait-spiffe-socket.sh "${identity_dropin}"; do
  test "$(dpkg-query -S "${path}" | cut -d: -f1)" = nvke-node-identity
done
test "$(systemctl show nvke-agent.service -p DropInPaths --value)" = "$(readlink -f "${identity_dropin}")"
systemctl show nvke-agent.service -p After --value | tr ' ' '\n' | grep -Fxq spire-agent.service
systemctl show nvke-agent.service -p Wants --value | tr ' ' '\n' | grep -Fxq spire-agent.service
test "$(systemctl show nvke-agent.service -p ExecStartPre | grep -o 'path=/usr/lib/nvke/wait-spiffe-socket.sh' | wc -l)" = 1
# The paths above would also pass against the raw-binary install this package
# replaced, so assert dpkg actually owns them.
dpkg-query -W -f='${Status}\n' spire-agent | grep -Fxq 'install ok installed'
test "$(dpkg-query -S /usr/local/bin/spire-agent | cut -d: -f1)" = spire-agent
# A unit left in /etc would mask the vendor unit the package ships in /lib.
test ! -e /etc/systemd/system/spire-agent.service
id -u spire >/dev/null
# A profile's agent.conf carries plugin_checksum = "${TPM_PLUGIN_CHECKSUM}"
# verbatim. Without both halves of this, SPIRE compares the plugin against that
# literal string, refuses to load it, and the node never attests.
test "$(. /etc/spire-agent/spire-agent.env; echo "${TPM_PLUGIN_CHECKSUM}")" \
    = "$(sha256sum /usr/local/lib/spire-agent/tpm_attestor_agent | cut -d' ' -f1)"
if test -e /usr/local/lib/spire-agent/dsx-imds-node-attestor-agent; then
    test -x /usr/local/lib/spire-agent/dsx-imds-node-attestor-agent
    test "$(dpkg-query -S /usr/local/lib/spire-agent/dsx-imds-node-attestor-agent | cut -d: -f1)" = spire-agent
    test "$(. /etc/spire-agent/spire-agent.env; echo "${DSX_IMDS_PLUGIN_CHECKSUM}")" \
        = "$(sha256sum /usr/local/lib/spire-agent/dsx-imds-node-attestor-agent | cut -d' ' -f1)"
fi
grep -Fq -- -expandEnv /lib/systemd/system/spire-agent.service
# The node's system configuration comes from nvke-node-sysconfig. dpkg must own
# every file in it: the same paths would also pass against loose files that
# nothing in the package owns.
dpkg-query -W -f='${Status}\n' nvke-node-sysconfig | grep -Fxq 'install ok installed'
for path in /usr/lib/nvke/configure-conntrack.sh /lib/systemd/system/conntrack-tune.service \
  /usr/lib/sysctl.d/50-nvke-conntrack-timeouts.conf /usr/lib/modules-load.d/50-nvke-conntrack.conf \
  /usr/lib/sysusers.d/50-nvke-etcd.conf /usr/lib/tmpfiles.d/50-nvke-etcd.conf; do
  test "$(dpkg-query -S "${path}" | cut -d: -f1)" = nvke-node-sysconfig
done
# Every masked unit is a link to /dev/null that the package owns. The
# is-enabled checks above and below only say the unit is masked; a link left by
# `systemctl mask` would pass them too, and nothing in the package would own it.
for unit in multipathd.service multipathd.socket apt-daily.timer apt-daily-upgrade.timer \
  apt-daily.service apt-daily-upgrade.service unattended-upgrades.service ovs-exporter.service; do
  test "$(readlink "/etc/systemd/system/${unit}")" = /dev/null
  test "$(dpkg-query -S "/etc/systemd/system/${unit}" | cut -d: -f1)" = nvke-node-sysconfig
done
# The etcd data directory: etcd:etcd at 0700, so kubeadm reuses it rather than
# creating a root:root one (CIS 1.1.12). The user is a system user with no login.
test "$(stat -c '%U:%G %a' /var/lib/etcd)" = 'etcd:etcd 700'
test "$(getent passwd etcd | cut -d: -f7)" = /bin/false
test "$(getent passwd etcd | cut -d: -f3)" -lt 1000
# The copies provision.sh used to write: a unit left in /etc would mask the
# vendor unit the package ships in /lib.
test ! -e /etc/systemd/system/conntrack-tune.service
test ! -e /etc/sysctl.d/10-nke-conntrack-timeouts.conf
test ! -e /etc/modules-load.d/nf_conntrack.conf
# The serial console comes from nvke-node-boot's configure-console.sh. dpkg owns
# the script; the drop-in it generated names the device this image's
# architecture (or SERIAL_CONSOLE) calls for, and the kernel is running with it
# after console=tty0. A wrong default would pass a check that only looked for
# some tty.
dpkg-query -W -f='${Status}\n' nvke-node-boot | grep -Fxq 'install ok installed'
test "$(dpkg-query -S /usr/lib/nvke/configure-console.sh | cut -d: -f1)" = nvke-node-boot
grep -Fxq "GRUB_CMDLINE_LINUX=\"console=tty0 console=${expected_console},115200\"" /etc/default/grub.d/50-nvke-console.cfg
# Order matters: the last console= owns /dev/console. Require tty0, then the
# serial device, and no other device after it (grub appends
# GRUB_CMDLINE_LINUX_DEFAULT after ours, so a console there would take the
# console over; the drop-in removes the installer's). A repeat of the same
# device, bare or with the baud rate, changes nothing, so it is allowed.
consoles="$(grep -Eo '(^| )console=[^ ]*' /proc/cmdline | tr -d ' ' | tr '\n' ' ')"
ours="console=tty0 console=${expected_console},115200 "
case " ${consoles}" in
*" ${ours}"*) ;;
*) echo "kernel consoles lack '${ours}': ${consoles}" >&2; false ;;
esac
after="${consoles##*"${ours}"}"
after="${after//"console=${expected_console},115200 "/}"
if test -n "${after//"console=${expected_console} "/}"; then
    echo "a console other than ${expected_console} follows ours: ${consoles}" >&2
    false
fi
# Persistent upload scratch must not remain in the golden image, nor must the
# image tests provision.sh ran.
test ! -e /var/tmp/nke-image
test ! -e /var/tmp/test_ubuntu_snapshot.py
test ! -e /var/tmp/test_suite_origin.py

# An image installed from the suite (#2211) holds nvke-node-base, which only that
# build installs. INSTALL_FROM_SUITE=1 names such a build, so the base missing
# then fails the run rather than skipping the checks. The base is manual, so the
# autoremove that made the image its closure keeps it; the build's own source
# and its pin are gone, and no source of any kind skips verification.
base_installed=0
if dpkg-query -W -f='${Status}\n' nvke-node-base 2>/dev/null | grep -Fxq 'install ok installed'; then
    base_installed=1
fi
if [[ "${install_from_suite}" == 1 && "${base_installed}" -eq 0 ]]; then
    echo "boot-smoke: INSTALL_FROM_SUITE=1, but nvke-node-base is not installed" >&2
    exit 1
fi
if [[ "${base_installed}" -eq 1 ]]; then
    apt-mark showmanual | grep -Fxq nvke-node-base
    test ! -e /etc/apt/sources.list.d/nvke-build.list
    test ! -e /etc/apt/preferences.d/91-nvke-build.pref
    if [[ "${install_from_suite}" == 1 ]]; then
        # The suite was the build's only origin (#2213): the catalog's list is
        # the only apt source file, and no Ubuntu list is left.
        test "$(ls -A /etc/apt/sources.list.d)" = nke-local.list
        test ! -s /etc/apt/sources.list
    fi
    if grep -rEiq 'trusted[=:] *(yes|true)' /etc/apt/sources.list /etc/apt/sources.list.d; then
        echo "an apt source sets trusted=yes" >&2
        exit 1
    fi
    # The kernel that booted is the base's, not the installer's: the purge left
    # one versioned kernel image, and it is the running one. An Apple-silicon
    # HVF build keeps linux-generic beside it on purpose, and is the exception.
    kernel_release="$(uname -r)"
    kernel_images="$(dpkg-query -W -f='${Package} ${Status}\n' 'linux-image-[0-9]*' | awk '$NF == "installed" { print $1 }')"
    if ! dpkg-query -W -f='${Status}\n' linux-generic 2>/dev/null | grep -Fxq 'install ok installed'; then
        if test "${kernel_images}" != "linux-image-${kernel_release}"; then
            echo "boot-smoke: the installed kernel images are not just the running ${kernel_release}: ${kernel_images}" >&2
            exit 1
        fi
    fi
    grep -Fxq "linux-image-${kernel_release}" <<<"${kernel_images}"
fi

# OVN runs Open vSwitch on the host, and the pre-kubeadm commands no longer
# reach a repository that could supply it, so the image has to carry it.
command -v ovs-vsctl >/dev/null
# It is DOCA's build, not Ubuntu's, and DOCA's metrics listener stays off.
dpkg-query -W -f='${Status}\n' doca-openvswitch-switch | grep -Fxq 'install ok installed'
test "$(systemctl is-enabled ovs-exporter.service)" = masked
systemctl is-enabled openvswitch-switch.service
# Enabled is not running: prove the daemons started and answer on their socket.
systemctl is-active openvswitch-switch.service
sudo ovs-vsctl show >/dev/null

# BEGIN apt-sources-check (test_provision.BootSmokeSourcesTest runs this block)
# INSTALL_FROM_SUITE=1: after first boot apt reads the signed catalog and nothing
# else (#2213). INSTALL_FROM_SUITE=0: apt still reads the live archive, or an Ubuntu snapshot
# (exactly UBUNTU_SNAPSHOT_URI when the caller sets it) after a
# UBUNTU_SOURCE=snapshot build, the local repo and nothing else (#2206). apt's
# own parser lists them, so they count exactly as apt counts them.
# The local repo is the signed catalog, verified with the image's keyring, and
# no source skips verification.
apt_uris=$(python3 -c '
import apt_pkg
apt_pkg.init()
sources = apt_pkg.SourceList()
sources.read_main_list()
print("\n".join(sorted({index.uri for index in sources.list})))')
if [[ "${install_from_suite}" == 1 ]]; then
    want="the signed catalog"
    ubuntu=()
elif [[ "${ubuntu_source}" == archive ]]; then
    want="the live Ubuntu archive"
    ubuntu=(-E -x -e 'http://(archive|security)\.ubuntu\.com/ubuntu/' -e 'http://ports\.ubuntu\.com/ubuntu-ports/')
elif [[ -n "${expected_snapshot}" ]]; then
    want="the Ubuntu snapshot ${expected_snapshot}"
    ubuntu=(-F -x -e "${expected_snapshot%/}/")
else
    want="the Ubuntu snapshot"
    ubuntu=(-E -x -e 'https?://[^[:space:]]+/[0-9]{8}T[0-9]{6}Z/')
fi
if [[ "${install_from_suite}" == 1 ]]; then
    foreign=$(grep -Fvx -e 'file:/usr/lib/nvke/debs/' <<<"${apt_uris}" || true)
    ubuntu_found=1
else
    foreign=$(grep -Fvx -e 'file:/usr/lib/nvke/debs/' <<<"${apt_uris}" | grep -v "${ubuntu[@]}" || true)
    ubuntu_found=0
    ! grep -q "${ubuntu[@]}" <<<"${apt_uris}" || ubuntu_found=1
fi
if [[ -n "${foreign}" ]]; then
    echo "apt sources other than ${want} and the local repo:" >&2
    echo "${foreign}" >&2
    exit 1
fi
if [[ "${ubuntu_found}" -eq 0 ]]; then
    echo "no apt source is ${want}; they are:" >&2; echo "${apt_uris}" >&2; exit 1
fi
if [[ "${install_from_suite}" == 1 ]]; then
    grep -Fxq 'file:/usr/lib/nvke/debs/' <<<"${apt_uris}" ||
        { echo "no apt source is the signed catalog; they are:" >&2; echo "${apt_uris}" >&2; exit 1; }
fi
# apt_pkg has no field for a source's options, so read them from the files apt
# reads, as apt reads them: the main list and the parts directory apt is
# configured with, .sources files as deb822 stanzas and every other file as
# one-line entries. Stanzas with Enabled: no are skipped, and # lines are
# dropped first: apt skips them, python-apt's TagFile does not.
apt_option_problems=$(python3 -c '
import glob, os, re, tempfile
import apt_pkg
apt_pkg.init()
LOCAL_REPO = "file:/usr/lib/nvke/debs/"
KEYRING = "/usr/share/keyrings/nvke-archive-keyring.gpg"
# Each option that turns off verification of a source, and its deb822 field.
INSECURE = {"trusted": "Trusted", "allow-insecure": "Allow-Insecure", "allow-weak": "Allow-Weak",
            "allow-downgrade-to-insecure": "Allow-Downgrade-To-Insecure"}

def entries(path):
    """Yields (uri, options) for each enabled source in path."""
    if path.endswith(".sources"):
        with open(path) as text, tempfile.TemporaryFile("w+") as stripped:
            stripped.writelines(line for line in text if not line.startswith("#"))
            stripped.seek(0)
            for stanza in apt_pkg.TagFile(stripped):
                if apt_pkg.string_to_bool(stanza.get("Enabled", "yes")) == 0:
                    continue
                options = {"signed-by": stanza.get("Signed-By", "")}
                options.update((option, stanza.get(field, "")) for option, field in INSECURE.items())
                for uri in stanza.get("URIs", "").split():
                    yield uri, options
    else:
        with open(path) as text:
            for line in text:
                entry = re.match(r"\s*\S+\s+(?:\[([^]]*)\]\s*)?(\S+)", line.split("#", 1)[0])
                if entry:
                    yield entry[2], dict(option.split("=", 1) for option in (entry[1] or "").split() if "=" in option)

parts = apt_pkg.config.find_dir("Dir::Etc::sourceparts")
paths = [apt_pkg.config.find_file("Dir::Etc::sourcelist")]
paths += sorted(glob.glob(parts + "*.list") + glob.glob(parts + "*.sources"))
local = []
for path in filter(os.path.isfile, paths):
    for uri, options in entries(path):
        uri = uri.rstrip("/") + "/"
        for option in INSECURE:
            if apt_pkg.string_to_bool(options.get(option, "")) == 1:
                print(f"{path}: {uri} carries {option}=yes")
        if uri == LOCAL_REPO:
            local.append((path, options.get("signed-by", "") or "no keyring"))
if not local:
    print(f"no apt source is {LOCAL_REPO}")
for path, keyring in local:
    if keyring != KEYRING:
        print(f"{path}: {LOCAL_REPO} is signed-by {keyring}, not {KEYRING}")')
if [[ -n "${apt_option_problems}" ]]; then
    echo "${apt_option_problems}" >&2
    exit 1
fi
# END apt-sources-check

# BEGIN catalog-check (the container tier runs this block against real apt)
# The signed catalog verifies with the image's keyring on its own, and serves
# what this build published: the nvke-agent the image runs, and every
# Kubernetes stream. Only nke-local.list is updated, and the other lists stay.
[[ -n "${expected_agent_version}" ]] || { echo "catalog-check: expected_agent_version is empty" >&2; exit 1; }
[[ -n "${expected_streams}" ]] || { echo "catalog-check: expected_streams is empty" >&2; exit 1; }
if ! catalog_update=$(sudo apt-get update -o Dir::Etc::sourcelist=/etc/apt/sources.list.d/nke-local.list \
        -o Dir::Etc::sourceparts=- -o APT::Get::List-Cleanup=0 2>&1) ||
    grep -Eq '^(W|E|Err):' <<<"${catalog_update}"; then
    echo "catalog-check: apt-get update of nke-local.list failed or warned:" >&2
    echo "${catalog_update}" >&2
    exit 1
fi
installed_agent_version=$(dpkg-query -W -f='${Version}' nvke-agent)
[[ "${installed_agent_version}" == "${expected_agent_version}" ]] || {
    echo "catalog-check: nvke-agent ${installed_agent_version} is installed, but the bake published ${expected_agent_version}" >&2
    exit 1
}
for stream in ${expected_streams}; do
    simulated=$(apt-get install --simulate "${stream}" 2>&1) || {
        echo "catalog-check: the published stream ${stream} does not install from the catalog:" >&2
        echo "${simulated}" >&2
        exit 1
    }
done
# END catalog-check

# BEGIN calico-absence-check (the container tier runs this block against real apt)
# Check control-field names, including legacy packages and renamed deb files.
installed_packages=$(dpkg-query -W -f='${Package} ${Status}\n')
if grep -E '^(nvke|nke)-cni-calico[^ ]* install ok installed$' <<<"${installed_packages}"; then
    echo "calico-absence-check: a Calico package is installed" >&2
    exit 1
fi
catalog_packages=$(apt-cache pkgnames)
if grep -E '^(nvke|nke)-cni-calico' <<<"${catalog_packages}"; then
    echo "calico-absence-check: the local catalog offers Calico" >&2
    exit 1
fi
# The payload is normally removed by provisioning. If it remains, inspect it
# too, along with the catalog pool and apt's package cache.
cache_roots=(/usr/lib/nvke/debs /var/cache/apt/archives)
if [[ -d /var/tmp/nke-image ]]; then
    cache_roots+=(/var/tmp/nke-image)
fi
# The SSH user cannot traverse apt's 0700 partial directory. Metadata reads
# need the same privilege when a deb is below a protected cache directory.
sudo find "${cache_roots[@]}" -type f -name '*.deb' -print0 |
while IFS= read -r -d '' deb; do
    package=$(sudo dpkg-deb --field "${deb}" Package)
    case "${package}" in
        nvke-cni-calico*|nke-cni-calico*)
            echo "calico-absence-check: cached Calico package ${deb}" >&2
            exit 1 ;;
    esac
done
for payload in /usr/share/nvke-cni/calico /usr/share/nke-cni/calico /usr/lib/nvke/cni-calico /usr/lib/nke/cni-calico; do
    if [[ -e "${payload}" || -L "${payload}" ]]; then
        echo "calico-absence-check: Calico payload remains at ${payload}" >&2
        exit 1
    fi
done
# END calico-absence-check

# The local apt repo has to offer what a node installs at cluster create.
# These are staged rather than installed, so nothing above would notice them
# missing: the arm64 image shipped with no kubeadm at all, and the failure
# only showed up inside a tenant guest, mid-provision.
# Not `| grep -q`: grep exits at the first match and SIGPIPEs apt-cache, which
# set -o pipefail above then reports as a failure.
have_in_local_repo() {
    [[ -n "$(apt-cache search --names-only "^$1-[0-9]")" ]] ||
        { echo "the image's local apt repo offers no $1-* package" >&2; return 1; }
}
have_in_local_repo nvke-kubeadm-distro
# The OVN pair as well, and the charts half especially: the pre-kubeadm
# commands install both from this repo and nothing else offers them, and the
# agent refuses to run helm without the charts deb already registered in dpkg
# (errCNIChartsDebNotInstalled), which terminates provisioning without a retry.
have_in_local_repo nvke-cni-ovn-images
have_in_local_repo nvke-cni-ovn-charts
# The package Provides its previous name, so a node that asks apt for
# nke-kubeadm-distro-<ver> or nke-cni-*-images-<ver> still installs it.
# showpkg lists that provider under Reverse Provides.
provides_previous_name() {
    local real old
    real="$(apt-cache search --names-only "^$1-[0-9]" | awk 'NR==1 { print $1 }')"
    [[ -n "${real}" ]] || { echo "no $1 package to check Provides against" >&2; return 1; }
    case "${real}" in
        nvke-kubeadm-distro-*) old="nke-kubeadm-distro-${real#nvke-kubeadm-distro-}" ;;
        nvke-cni-*) old="nke-cni-${real#nvke-cni-}" ;;
        *) echo "no previous name for ${real}" >&2; return 1 ;;
    esac
    apt-cache showpkg "${old}" | grep -Fq "${real}" || {
        echo "apt-cache showpkg ${old} does not list ${real} as a provider" >&2
        return 1
    }
}
provides_previous_name nvke-kubeadm-distro

EOF
# END guest-handoff

# Conntrack tuning, checked by a script shared with demo-fde.sh.
timeout 60 ssh -i "${SSH_KEY}" -p "${SSH_PORT}" \
    -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
    -o ConnectTimeout=5 -o BatchMode=yes \
    ubuntu@127.0.0.1 bash -s <"${ROOT}/scripts/check-conntrack.sh"

echo "boot-smoke: image contract and root-filesystem growth are satisfied"
