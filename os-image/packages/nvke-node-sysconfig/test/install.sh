#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Qualify nvke-node-sysconfig's install and remove on a disposable systemd host
# (the native CI runner). Run as root:
#
#   sudo test/install.sh <path-to-built.deb>
#
# The package is installed into an image at build time, so the cases start from a
# stock image: the background apt timers enabled, no etcd user or directory.
set -euo pipefail

deb="${1:?pass the absolute path to the built Debian package}"
if [ "$(id -u)" != 0 ]; then
  echo "Package qualification requires root on a disposable host" >&2
  exit 1
fi
if [ "$(dpkg-query -W -f='${db:Status-Status}' nvke-node-sysconfig 2>/dev/null || true)" = installed ]; then
  echo "Refusing to replace an existing nvke-node-sysconfig outside the test fixture" >&2
  exit 1
fi
if id -u etcd >/dev/null 2>&1 || [ -e /var/lib/etcd ]; then
  echo "Refusing to touch an existing etcd user or /var/lib/etcd outside the test fixture" >&2
  exit 1
fi

new_timeouts=/usr/lib/sysctl.d/50-nvke-conntrack-timeouts.conf
inotify_conf=/usr/lib/sysctl.d/50-nvke-inotify.conf
new_modules=/usr/lib/modules-load.d/50-nvke-conntrack.conf
new_unit=/lib/systemd/system/conntrack-tune.service
new_sysusers=/usr/lib/sysusers.d/50-nvke-etcd.conf
new_tmpfiles=/usr/lib/tmpfiles.d/50-nvke-etcd.conf
script=/usr/lib/nvke/configure-conntrack.sh
generated=/run/sysctl.d/50-nvke-conntrack.conf
etcd_dir=/var/lib/etcd
inotify_overrides=(/etc/sysctl.d/50-nvke-inotify.conf /etc/sysctl.d/99-nvke-inotify-test.conf)
for path in "${inotify_overrides[@]}"; do
  if [ -e "${path}" ] || [ -L "${path}" ]; then
    echo "Refusing to replace existing operator configuration at ${path}" >&2
    exit 1
  fi
done

# Every unit the package masks.
masked=(multipathd.service multipathd.socket apt-daily.timer apt-daily-upgrade.timer
  apt-daily.service apt-daily-upgrade.service unattended-upgrades.service ovs-exporter.service)

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

owned_by_package() {
  [ "$(dpkg-query -S "$1" | cut -d: -f1)" = nvke-node-sysconfig ] || fail "$1 is not owned by nvke-node-sysconfig"
}

assert_inotify_limits() {
  test "$(sysctl -n fs.inotify.max_user_instances)" = "$1" || fail "unexpected inotify instance limit"
  test "$(sysctl -n fs.inotify.max_user_watches)" = "$2" || fail "unexpected inotify watch limit"
  test "$(sysctl -n fs.inotify.max_queued_events)" = "$3" || fail "unexpected inotify queue limit"
}

set_legacy_inotify_limits() {
  sysctl -w fs.inotify.max_user_instances=128 fs.inotify.max_user_watches=8192 fs.inotify.max_queued_events=16384 >/dev/null
}

assert_installed_state() {
  for path in "${script}" "${new_unit}" "${new_timeouts}" "${inotify_conf}" "${new_modules}" "${new_sysusers}" "${new_tmpfiles}"; do
    owned_by_package "${path}"
  done
  test -x "${script}" || fail "${script} is not executable"
  test "$(systemctl is-enabled conntrack-tune.service)" = enabled || fail "conntrack-tune.service is not enabled"
  assert_inotify_limits 8192 1048576 65536

  # etcd: a system user with no login, and a 0700 directory it owns.
  test "$(getent passwd etcd | cut -d: -f7)" = /bin/false || fail "the etcd user has a login shell"
  test "$(getent passwd etcd | cut -d: -f3)" -lt 1000 || fail "the etcd user is not a system user"
  test "$(stat -c '%U:%G %a' "${etcd_dir}")" = 'etcd:etcd 700' || fail "${etcd_dir} is not etcd:etcd 0700"

  # The masks: package-owned links to /dev/null that systemd reads as masked,
  # and none of those units is running.
  for unit in "${masked[@]}"; do
    test "$(readlink "/etc/systemd/system/${unit}")" = /dev/null || fail "${unit} is not a link to /dev/null"
    owned_by_package "/etc/systemd/system/${unit}"
    test "$(systemctl is-enabled "${unit}" 2>&1 || true)" = masked || fail "${unit} is not masked"
    if systemctl is-active --quiet "${unit}"; then
      fail "${unit} is running"
    fi
  done
}

install_deb() {
  DEBIAN_FRONTEND=noninteractive dpkg -i "${deb}"
}

# 1. A stock image: the background apt timers are enabled and active.
systemctl enable --now apt-daily.timer apt-daily-upgrade.timer >/dev/null 2>&1 || true
systemctl is-active --quiet apt-daily.timer || echo "note: apt-daily.timer is not active on this host, so the stop path is not exercised"

# 2. Install.
set_legacy_inotify_limits
install_deb
assert_installed_state

# 2b. The packaged unit starts. The package does not load nf_conntrack at install
#     (modules-load.d applies it at boot), and configure-conntrack.sh needs it, so
#     load it here for hosts where it is not loaded yet.
modprobe nf_conntrack 2>/dev/null || true
systemctl start conntrack-tune.service
systemctl is-active --quiet conntrack-tune.service || fail "conntrack-tune.service did not start"

# 3. Configuration on upgrade/reinstall applies inotify without a reboot. It
#    must not reset unrelated conntrack settings on a running Kubernetes node.
set_legacy_inotify_limits
sysctl -w net.netfilter.nf_conntrack_tcp_timeout_time_wait=120 >/dev/null
install_deb
assert_installed_state
test "$(sysctl -n net.netfilter.nf_conntrack_tcp_timeout_time_wait)" = 120 || fail "inotify apply changed conntrack"
mkdir -p "${etcd_dir}/member"
printf 'wal' >"${etcd_dir}/member/data"

# 3b. A directory that drifted is corrected again at install, not only at boot,
#     and what is inside it is not touched.
chown root:root "${etcd_dir}"
chmod 0755 "${etcd_dir}"
install_deb
assert_installed_state
test "$(cat "${etcd_dir}/member/data")" = wal || fail "the etcd data was changed"

# 3c. Normal sysctl.d ordering applies on upgrade/reinstall. Both a same-named
#     operator file and a later-sorting file must preserve higher site limits.
for path in "${inotify_overrides[@]}"; do
  cat >"${path}" <<'EOF'
fs.inotify.max_user_instances = 16384
fs.inotify.max_user_watches = 2097152
fs.inotify.max_queued_events = 131072
EOF
  set_legacy_inotify_limits
  install_deb
  assert_inotify_limits 16384 2097152 131072
  test "$(sysctl -n net.netfilter.nf_conntrack_tcp_timeout_time_wait)" = 120 || fail "inotify override apply changed conntrack"
  rm -f "${path}"
done
install_deb
assert_installed_state

# 3d. A running systemd host with read-only /proc/sys still gets a configured
#     package. Only this subprocess sees the read-only mount; the disposable
#     host's mount table stays unchanged. A normal reinstall then applies the
#     persisted defaults again.
set_legacy_inotify_limits
readonly_log="$(mktemp)"
if ! unshare --mount --propagation private /bin/bash -c '
  set -euo pipefail
  mount --bind /proc/sys /proc/sys
  mount -o remount,bind,ro /proc/sys
  DEBIAN_FRONTEND=noninteractive dpkg -i "$1"
' readonly-proc-test "${deb}" >"${readonly_log}" 2>&1; then
  cat "${readonly_log}" >&2
  fail "reinstall with read-only /proc/sys failed"
fi
cat "${readonly_log}"
rm -f "${readonly_log}"
test "$(dpkg-query -W -f='${db:Status-Status}' nvke-node-sysconfig)" = installed || fail "read-only /proc/sys left the package unconfigured"
assert_inotify_limits 128 8192 16384
install_deb
assert_installed_state

# 4. Remove: the unit is off, the generated file is gone, the package files and the
#    masks are gone. The etcd user and directory stay: that is node data.
dpkg -r nvke-node-sysconfig
for path in "${script}" "${new_unit}" "${new_timeouts}" "${inotify_conf}" "${new_modules}" "${new_sysusers}" "${new_tmpfiles}" "${generated}"; do
  test ! -e "${path}" || fail "${path} survived remove"
done
for unit in "${masked[@]}"; do
  test ! -e "/etc/systemd/system/${unit}" || fail "the mask on ${unit} survived remove"
done
test "$(systemctl is-enabled conntrack-tune.service 2>&1 || true)" != enabled || fail "conntrack-tune.service is still enabled after remove"
test "$(cat "${etcd_dir}/member/data")" = wal || fail "remove deleted the etcd data"
id -u etcd >/dev/null || fail "remove deleted the etcd user"

# 5. Purge. Same as remove: node data stays.
install_deb
dpkg -P nvke-node-sysconfig
test ! -e "${new_unit}" || fail "${new_unit} survived purge"
for unit in "${masked[@]}"; do
  test ! -e "/etc/systemd/system/${unit}" || fail "the mask on ${unit} survived purge"
done
test "$(cat "${etcd_dir}/member/data")" = wal || fail "purge deleted the etcd data"

echo "PASS: nvke-node-sysconfig install and remove"
