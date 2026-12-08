#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Qualify nvke-node-boot's install, run, remove and purge on a disposable systemd
# host or in the container harness. Run as root:
#
#   sudo test/install.sh <path-to-built.deb>
#
# update-grub is replaced with `true` through NVKE_UPDATE_GRUB, so this needs no
# bootloader. What the kernel does with the resulting command line needs a real
# boot, which boot-smoke covers.
set -euo pipefail

deb="${1:?pass the absolute path to the built Debian package}"
if [ "$(id -u)" != 0 ]; then
  echo "Package qualification requires root on a disposable host" >&2
  exit 1
fi
if [ "$(dpkg-query -W -f='${db:Status-Status}' nvke-node-boot 2>/dev/null || true)" = installed ]; then
  echo "Refusing to replace an existing nvke-node-boot outside the test fixture" >&2
  exit 1
fi

script=/usr/lib/nvke/configure-console.sh
dropin_dir=/etc/default/grub.d
dropin="${dropin_dir}/50-nvke-console.cfg"
if [ -e "${dropin}" ]; then
  echo "Refusing to replace an existing ${dropin} outside the test fixture" >&2
  exit 1
fi
made_dir=0
[ -d "${dropin_dir}" ] || made_dir=1

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# Runs on every exit, including a failed assertion, and keeps that exit status.
cleanup() {
  status=$?
  dpkg -P nvke-node-boot >/dev/null 2>&1 || true
  rm -f "${dropin}" /tmp/nvke-boot-injected
  [ "${made_dir}" = 1 ] && rmdir "${dropin_dir}" 2>/dev/null || true
  exit "${status}"
}
trap cleanup EXIT

install_deb() { DEBIAN_FRONTEND=noninteractive dpkg -i "${deb}"; }
configure() { NVKE_UPDATE_GRUB=true "${script}" "$@"; }

# What grub sees: source the drop-in the way /etc/default/grub does, with an
# installer line that carries its own console= and a netconsole= that must stay.
sourced() {
  bash -c '
    GRUB_CMDLINE_LINUX_DEFAULT="quiet console=ttyS0,115200n8 netconsole=4444@10.0.0.1/eth0,514@10.0.0.2/"
    . "$1"
    printf "%s\n%s\n" "${GRUB_CMDLINE_LINUX}" "${GRUB_CMDLINE_LINUX_DEFAULT}"
  ' _ "${dropin}"
}

assert_installed() {
  test -x "${script}" || fail "${script} is not executable"
  test "$(stat -c '%a %U:%G' "${script}")" = '755 root:root' || fail "${script} is $(stat -c '%a %U:%G' "${script}"), not 755 root:root"
  test "$(dpkg-query -S "${script}" | cut -d: -f1)" = nvke-node-boot || fail "${script} is not owned by nvke-node-boot"
  # The package owns the tool and nothing else: the generated drop-in is not its file.
  if dpkg-query -S "${dropin}" >/dev/null 2>&1; then fail "${dropin} is owned by a package"; fi
  test "$(dpkg-query -L nvke-node-boot | grep -c '^/etc/')" = 0 || fail "the package installs something under /etc"
}

assert_dropin() {
  tty="$1"
  test -f "${dropin}" || fail "${dropin} was not written"
  test "$(stat -c '%a %U:%G' "${dropin}")" = '644 root:root' || fail "${dropin} is $(stat -c '%a %U:%G' "${dropin}"), not 644 root:root"
  got="$(sourced)"
  want_linux="console=tty0 console=${tty},115200"
  test "$(echo "${got}" | sed -n 1p)" = "${want_linux}" || fail "GRUB_CMDLINE_LINUX is '$(echo "${got}" | sed -n 1p)', not '${want_linux}'"
  # The installer's console= goes, netconsole= and the other arguments stay.
  test "$(echo "${got}" | sed -n 2p)" = "quiet netconsole=4444@10.0.0.1/eth0,514@10.0.0.2/" || fail "GRUB_CMDLINE_LINUX_DEFAULT is '$(echo "${got}" | sed -n 2p)'"
  # No half-written file is left in the directory.
  test -z "$(find "${dropin_dir}" -name '.50-nvke-console.*')" || fail "a temporary file was left in ${dropin_dir}"
}

# 1. Install: the tool is in place, with the right mode and owner, and no drop-in yet.
install_deb
assert_installed
test ! -e "${dropin}" || fail "install wrote ${dropin} before the tool was run"

# 2. Run it with a device: the drop-in is written and grub sees the serial console last.
configure ttyS1
assert_dropin ttyS1

# 3. Run it again with another device: it replaces the drop-in, it does not add to it.
configure ttyAMA0
assert_dropin ttyAMA0
test "$(grep -c '^GRUB_CMDLINE_LINUX=' "${dropin}")" = 1 || fail "the drop-in has more than one GRUB_CMDLINE_LINUX"

# 4. A bad device is refused with status 2 and leaves the drop-in as it was.
before="$(cksum <"${dropin}")"
for bad in 'ttyS0"; touch /tmp/nvke-boot-injected; "' 'ttyS 0' 'ttyS0;id' 'console' '../ttyS0' ''; do
  status=0
  configure "${bad}" >/dev/null 2>&1 || status=$?
  test "${status}" = 2 || fail "'${bad}' exited ${status}, not 2"
done
status=0
configure >/dev/null 2>&1 || status=$?
test "${status}" = 2 || fail "no argument exited ${status}, not 2"
test ! -e /tmp/nvke-boot-injected || fail "a bad device name ran a command"
test "$(cksum <"${dropin}")" = "${before}" || fail "a refused run changed the drop-in"

# 5. Reinstalling the same version changes neither the tool nor the drop-in.
install_deb
assert_installed
assert_dropin ttyAMA0

# 6. Remove: the tool goes, the console setting stays, as it does for a conffile.
dpkg -r nvke-node-boot
test ! -e "${script}" || fail "${script} survived remove"
test -f "${dropin}" || fail "remove took away the node's console setting"

# 7. Install again, then purge: the generated drop-in goes with it.
install_deb
assert_installed
dpkg -P nvke-node-boot
test ! -e "${script}" || fail "${script} survived purge"
test ! -e "${dropin}" || fail "${dropin} survived purge"

echo "PASS: nvke-node-boot install and remove"
