#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Compare two node qcow2s of one commit: the image built with INSTALL_FROM_SUITE
# off (A) and on (B), for the A/B bake that has to explain every difference
# before the switch defaults to on (#2211).
#
# Usage: compare-images.sh [--expected FILE] <a.qcow2> <b.qcow2> <out-dir>
#
# Writes one diff per section into <out-dir> and a summary, summary.md, that
# can be pasted into the pull request:
#
#   packages     installed packages, by name, architecture and version
#   etc          /etc, less what is unique to each machine
#   units        unit enablement: the links under /etc/systemd/system and the
#                unit files under /usr/lib/systemd/system
#   boot         the grub defaults and the linux lines of grub.cfg
#   initramfs    the file list of each initramfs: the unlock path (cryptsetup,
#                clevis) and the serial console
#   owned        files a package owns whose md5 no longer matches its md5sums
#   unowned      files under the system directories that no package owns
#
# A kernel version in a path or a line is replaced by KVER, so the kernel moving
# to the locked version is not a difference by itself. The packages section
# still shows it.
#
# --expected FILE holds one extended regular expression per line (blank lines
# and # comments are skipped). A line of a diff, "<" or ">" and then the
# content, that matches one is explained: the summary lists it apart from the
# rest, and the run exits 0 only if every difference is explained. Without
# --expected, no difference is explained, and the exit status is 0 after a
# successful run: the diffs are the output.
#
# The disks are read, never changed. libguestfs, as extract-image-sbom.sh uses
# it, needs no root and walks LVM and LUKS itself. The FDE variant needs
# LUKS_PASSPHRASE, the build's placeholder passphrase.
#
# Nothing runs the image's own programs: the shell commands below run in the
# libguestfs appliance (debug sh), on the guest mounted at /sysroot, so an
# amd64 image compares on an arm64 host and the other way round.

set -euo pipefail

USAGE="usage: compare-images.sh [--expected FILE] <a.qcow2> <b.qcow2> <out-dir>"
EXPECTED=""
if [[ "${1:-}" == --expected ]]; then
  EXPECTED="${2:?${USAGE}}"
  shift 2
fi
DISK_A="${1:?${USAGE}}"
DISK_B="${2:?${USAGE}}"
OUT="${3:?${USAGE}}"
LUKS_PASSPHRASE="${LUKS_PASSPHRASE:-}"

export LIBGUESTFS_BACKEND="${LIBGUESTFS_BACKEND:-direct}"

for tool in guestfish lsinitramfs base64 diff tar awk sort; do
  command -v "${tool}" >/dev/null || {
    echo "compare-images: ${tool} is not on PATH" >&2
    exit 1
  }
done
for disk in "${DISK_A}" "${DISK_B}"; do
  [[ -f "${disk}" ]] || { echo "compare-images: no such disk: ${disk}" >&2; exit 1; }
done
if [[ -n "${EXPECTED}" && ! -f "${EXPECTED}" ]]; then
  echo "compare-images: no such file: ${EXPECTED}" >&2
  exit 1
fi
if [[ -e "${OUT}" ]]; then
  echo "compare-images: ${OUT} already exists" >&2
  exit 1
fi

# shellcheck source=os-image/packer/scripts/libguestfs-kernel.sh
source "$(dirname "${BASH_SOURCE[0]}")/libguestfs-kernel.sh"
ensure_appliance_kernel

mkdir -p "${OUT}"
WORK="$(mktemp -d)"
cleanup() {
  guestfish --remote -- exit >/dev/null 2>&1 || true
  rm -rf "${WORK}"
}
trap cleanup EXIT

gf() { guestfish --remote -- "$@"; }

# appliance_sh runs a shell command in the appliance, from the guest's root. A
# relative path resolves inside the guest; an absolute symlink does not, but both
# images are read the same way. guestfish splits debug's arguments on its own
# quoting rules, so the command goes as base64.
appliance_sh() { gf debug sh "echo $(printf 'cd /sysroot && %s' "$1" | base64 | tr -d '\n') | base64 -d | sh"; }

# Directories whose files belong to the system, relative to the guest's root.
# /var holds state, and /home, /root and /tmp hold what the build left behind,
# none of which the cutover touches.
SYSTEM_DIRS="usr etc opt lib bin sbin boot"

# The files unique to each machine or to each bake: the machine id, the SSH host
# keys, and what cloud-init writes about the instance.
ETC_EXCLUDES=(
  --exclude=machine-id
  --exclude='ssh_host_*'
  --exclude=hostname
  --exclude=hosts
  --exclude=cloud/cloud.cfg.d/90_dpkg.cfg
  --exclude='*-' # dpkg's backups of passwd, group and shadow
)

# open_image opens the disk read-only, opens its LUKS containers and its volume
# group, and mounts the root filesystem, and /boot if it is a filesystem of its
# own, as extract-image-sbom.sh does.
open_image() {
  local disk="$1" keys="" partition device fstype line root_device="" opened=0
  if [[ -n "${LUKS_PASSPHRASE}" ]]; then
    keys="${WORK}/keys"
    : >"${keys}"
    chmod 0600 "${keys}"
    for _ in $(seq 1 16); do printf '%s\n' "${LUKS_PASSPHRASE}" >>"${keys}"; done
    eval "$(guestfish --listen --keys-from-stdin <"${keys}")"
  else
    eval "$(guestfish --listen)"
  fi
  gf add-drive "${disk}" readonly:true
  gf run
  if [[ -n "${LUKS_PASSPHRASE}" ]]; then
    while read -r partition; do
      [[ -n "${partition}" ]] || continue
      [[ "$(gf vfs-type "${partition}" 2>/dev/null)" == crypto_LUKS ]] || continue
      gf cryptsetup-open "${partition}" "nvkeluks${opened}"
      opened=$((opened + 1))
    done < <(gf list-partitions)
    if [[ "${opened}" -eq 0 ]]; then
      echo "compare-images: ${disk} was given a LUKS passphrase but has no LUKS partition" >&2
      return 1
    fi
    gf vgscan
    gf vg-activate-all true
  fi
  while read -r line; do
    device="${line%%:*}"
    fstype="${line#*: }"
    case "${fstype}" in
      ext2 | ext3 | ext4 | xfs | btrfs) ;;
      *) continue ;;
    esac
    gf umount-all >/dev/null 2>&1 || true
    gf mount-ro "${device}" / >/dev/null 2>&1 || continue
    if [[ "$(gf exists /var/lib/dpkg/status)" == true ]]; then
      root_device="${device}"
      break
    fi
  done < <(gf list-filesystems)
  if [[ -z "${root_device}" ]]; then
    echo "compare-images: no filesystem in ${disk} carries /var/lib/dpkg/status" >&2
    return 1
  fi
  # A /boot of its own holds the kernels, the initramfs files and grub.cfg.
  if [[ -z "$(gf glob-expand '/boot/vmlinuz-*' 2>/dev/null || true)" ]]; then
    while read -r line; do
      device="${line%%:*}"
      fstype="${line#*: }"
      [[ "${device}" != "${root_device}" ]] || continue
      case "${fstype}" in ext2 | ext3 | ext4 | xfs) ;; *) continue ;; esac
      if gf mount-ro "${device}" /boot >/dev/null 2>&1; then
        if [[ -n "$(gf glob-expand '/boot/vmlinuz-*' 2>/dev/null || true)" ]]; then
          break
        fi
        gf umount /boot >/dev/null 2>&1 || true
      fi
    done < <(gf list-filesystems)
  fi
}

# kernel_version is the version in the name of the image's newest kernel, which
# is what replaces a kernel version in the files below.
kernel_version() {
  gf glob-expand '/boot/vmlinuz-*' 2>/dev/null | sed 's|^/boot/vmlinuz-||' | LC_ALL=C sort -V | sed -n '$p'
}

# extract reads the sections out of one image into dir.
extract() {
  local label="$1" disk="$2" dir="$3" kver initrd
  mkdir -p "${dir}/etc"
  echo "compare-images: reading ${label}: ${disk}"
  open_image "${disk}"
  kver="$(kernel_version)"
  [[ -n "${kver}" ]] || { echo "compare-images: ${disk} holds no kernel in /boot" >&2; return 1; }
  echo "${kver}" >"${dir}/kernel-version"

  # packages: name:arch version, installed only.
  gf download /var/lib/dpkg/status "${dir}/dpkg-status"
  awk -F': ' '
    # The last word of the status is the state: half-installed is not installed.
    function installed(status,   words, n) { n = split(status, words, " "); return n > 0 && words[n] == "installed" && status !~ /^deinstall/ }
    /^Package: / { name = $2 }
    /^Architecture: / { arch = $2 }
    /^Version: / { version = $2 }
    /^Status: / { status = $2 }
    NF == 0 { if (name != "" && installed(status)) print name ":" arch, version; name = arch = version = status = "" }
    END { if (name != "" && installed(status)) print name ":" arch, version }' \
    "${dir}/dpkg-status" | LC_ALL=C sort >"${dir}/packages"

  # etc, with the same files left out of both.
  gf tar-out /etc "${dir}/etc.tar"
  tar -xf "${dir}/etc.tar" -C "${dir}/etc" "${ETC_EXCLUDES[@]}"
  rm -f "${dir}/etc.tar"

  # units: what is enabled, as the links under /etc/systemd/system, and which
  # units exist. A masked unit is a link to /dev/null.
  appliance_sh "find etc/systemd/system -type l -printf '/%p -> %l\n'" | LC_ALL=C sort >"${dir}/unit-links"
  appliance_sh "find usr/lib/systemd/system etc/systemd/system -maxdepth 1 \( -type f -o -type l \) -printf '%f\n'" |
    LC_ALL=C sort -u >"${dir}/unit-files"

  # boot: the grub defaults, and the kernel command lines grub will start.
  {
    # The drop-ins are listed by the guest: the host shell would expand the glob
    # against the host's own files.
    while read -r file; do
      [[ -n "${file}" && "$(gf exists "${file}" 2>/dev/null || true)" == true ]] && { echo "== ${file}"; gf cat "${file}"; }
    done < <(echo /etc/default/grub; gf glob-expand '/etc/default/grub.d/*' 2>/dev/null || true)
    if [[ "$(gf exists /boot/grub/grub.cfg)" == true ]]; then
      echo "== /boot/grub/grub.cfg"
      gf cat /boot/grub/grub.cfg | grep -E '^[[:space:]]*(linux|initrd)[[:space:]]' | sed 's/^[[:space:]]*//'
    else
      echo "== no /boot/grub/grub.cfg"
    fi
  } | sed "s/${kver}/KVER/g" >"${dir}/boot"

  # initramfs: the file list of each initramfs, under the name KVER.
  : >"${dir}/initramfs"
  while read -r initrd; do
    [[ -n "${initrd}" ]] || continue
    echo "== ${initrd}" | sed "s/${kver}/KVER/g" >>"${dir}/initramfs"
    # Ubuntu's initramfs starts with an uncompressed early cpio archive, which
    # initrd-list cannot read; lsinitramfs lists every archive in it.
    gf download "${initrd}" "${WORK}/initrd"
    lsinitramfs "${WORK}/initrd" | sed "s/${kver}/KVER/g" | LC_ALL=C sort >>"${dir}/initramfs"
    rm -f "${WORK}/initrd"
  done < <(gf glob-expand '/boot/initrd.img-*' 2>/dev/null || true)

  # owned: files whose md5 differs from the one their package recorded. The
  # md5sums paths are relative, so they resolve from the guest's root.
  appliance_sh "for f in var/lib/dpkg/info/*.md5sums; do pkg=\${f##*/}; pkg=\${pkg%.md5sums}; md5sum -c --quiet \"\$f\" 2>/dev/null | sed \"s|^|\${pkg}: |\"; done" |
    sed "s/${kver}/KVER/g" | LC_ALL=C sort >"${dir}/owned"

  # unowned: files no package lists. find prints them as the .list files do,
  # from /.
  # shellcheck disable=SC2016 # The appliance's shell expands these.
  appliance_sh 'bash -c '"'"'comm -23 <(find '"${SYSTEM_DIRS}"' -xdev \( -type f -o -type l \) -printf "/%p\n" | LC_ALL=C sort) <(cat var/lib/dpkg/info/*.list | LC_ALL=C sort -u)'"'" |
    sed "s/${kver}/KVER/g" | LC_ALL=C sort >"${dir}/unowned"

  gf umount-all >/dev/null 2>&1 || true
  gf exit >/dev/null 2>&1 || true
}

extract A "${DISK_A}" "${WORK}/a"
extract B "${DISK_B}" "${WORK}/b"

# differ writes the diff of one section, and reports whether there is one.
differ() {
  local section="$1" status=0
  case "${section}" in
    etc) diff -r -u --no-dereference "${WORK}/a/etc" "${WORK}/b/etc" >"${OUT}/${section}.diff" || status=$? ;;
    units)
      { diff -u "${WORK}/a/unit-links" "${WORK}/b/unit-links" || true; diff -u "${WORK}/a/unit-files" "${WORK}/b/unit-files" || true; } \
        >"${OUT}/${section}.diff"
      [[ -s "${OUT}/${section}.diff" ]] && status=1
      ;;
    *) diff -u "${WORK}/a/${section}" "${WORK}/b/${section}" >"${OUT}/${section}.diff" || status=$? ;;
  esac
  [[ "${status}" -le 1 ]] || { echo "compare-images: diff of ${section} failed" >&2; exit 1; }
  return "${status}"
}

# changes writes the changed lines of a section's diff, each marked: + or - for
# a line of a file, ! for a record of a file only one side has, of a type or
# symlink that differs, or of a binary difference. The counts in each hunk
# header tell its lines from the diff's own headers, so a line of content that
# reads "--- old" is kept. Paths are shown without the work directory.
changes() {
  awk '
    {
      if (old > 0 || new > 0) {
        c = substr($0, 1, 1)
        if (c == "-") { print; old-- } else if (c == "+") { print; new-- } else if (c != "\\") { old--; new-- }
        next
      }
      if ($1 == "@@") {
        n = split($2, o, ","); old = (n > 1) ? o[2] + 0 : 1
        n = split($3, w, ","); new = (n > 1) ? w[2] + 0 : 1
        next
      }
      if ($0 ~ /^(Only in |Binary files |File |Symbolic links )/) print "!" $0
    }' "${OUT}/$1.diff" | sed "s|${WORK}/a/|A:/|g; s|${WORK}/b/|B:/|g"
}

# unexplained prints the changed lines no pattern in EXPECTED matches. A pattern
# is an ERE for the content of a line, after its marker: one anchored with ^
# matches at the start of the content, whichever alternative of it.
unexplained() {
  local section="$1" status=0
  changes "${section}" >"${WORK}/changed"
  # No --expected, or one with no pattern in it (an empty -f file would match
  # every line), explains nothing: every change is left. The gate below still
  # runs for a file that was given, so an empty one allows no difference.
  if [[ -z "${EXPECTED}" || ! -s "${WORK}/patterns" ]]; then
    cat "${WORK}/changed"
    return
  fi
  cut -c2- "${WORK}/changed" >"${WORK}/content"
  # grep exits 1 for no match and 2 for an error, such as a pattern that is not a regex.
  grep -nE -f "${WORK}/patterns" "${WORK}/content" >"${WORK}/matched" || status=$?
  [[ "${status}" -le 1 ]] || { echo "compare-images: matching ${section} against ${EXPECTED} failed" >&2; exit 1; }
  # The first file may be empty, so the files are told apart by name, not by NR == FNR.
  cut -d: -f1 "${WORK}/matched" >"${WORK}/matched-lines"
  awk 'FILENAME == ARGV[1] { seen[$1] = 1; next } !(FNR in seen)' "${WORK}/matched-lines" "${WORK}/changed"
}

# expected_patterns checks each pattern of EXPECTED is a regex and writes them,
# less comments and blank lines, to ${WORK}/patterns.
expected_patterns() {
  local status=0 line
  grep -Ev '^[[:space:]]*(#|$)' "${EXPECTED}" >"${WORK}/patterns" || status=$?
  [[ "${status}" -le 1 ]] || { echo "compare-images: cannot read ${EXPECTED}" >&2; exit 1; }
  while IFS= read -r line; do
    status=0
    grep -E -e "${line}" </dev/null >/dev/null 2>&1 || status=$?
    [[ "${status}" -le 1 ]] || { echo "compare-images: not a regular expression in ${EXPECTED}: ${line}" >&2; exit 1; }
  done <"${WORK}/patterns"
}
if [[ -n "${EXPECTED}" ]]; then
  expected_patterns
fi

SECTIONS=(packages etc units boot initramfs owned unowned)
total=0
{
  echo "# A/B image comparison"
  echo
  echo "- A: \`$(basename "${DISK_A}")\`, kernel \`$(cat "${WORK}/a/kernel-version")\`"
  echo "- B: \`$(basename "${DISK_B}")\`, kernel \`$(cat "${WORK}/b/kernel-version")\`"
  echo
  echo "| Section | Changed lines | Unexplained |"
  echo "|---|---|---|"
} >"${OUT}/summary.md"
details=""
for section in "${SECTIONS[@]}"; do
  changed=0
  if ! differ "${section}"; then
    changed="$(changes "${section}" | wc -l | tr -d ' ')"
  fi
  unexplained "${section}" >"${OUT}/${section}.unexplained"
  left="$(wc -l <"${OUT}/${section}.unexplained" | tr -d ' ')"
  total=$((total + left))
  echo "| ${section} | ${changed} | ${left} |" >>"${OUT}/summary.md"
  if [[ "${left}" -gt 0 ]]; then
    details+=$'\n'"## ${section}: unexplained"$'\n\n```\n'"$(head -n 200 "${OUT}/${section}.unexplained")"$'\n```\n'
    if [[ "${left}" -gt 200 ]]; then
      details+="(first 200 of ${left}; see ${section}.unexplained)"$'\n'
    fi
  fi
done
printf '%s' "${details}" >>"${OUT}/summary.md"
echo
cat "${OUT}/summary.md"

if [[ -n "${EXPECTED}" && "${total}" -gt 0 ]]; then
  echo "compare-images: ${total} lines of difference are not explained by ${EXPECTED}" >&2
  exit 1
fi
