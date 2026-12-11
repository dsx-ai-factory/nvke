#!/bin/bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Qualify nvke-node-identity's install and remove on a disposable systemd host
# (the native CI runner). Run as root:
#
#   sudo test/install.sh <path-to-built.deb>
#
# It stands in for nvke-agent and spire-agent with minimal units, because what
# is under test is how systemd merges the packaged drop-in with a unit that
# lives in /etc, as the agent's does.
set -euo pipefail

deb="${1:?pass the absolute path to the built Debian package}"
if [ "$(id -u)" != 0 ]; then
  echo "Package qualification requires root on a disposable host" >&2
  exit 1
fi
if [ "$(dpkg-query -W -f='${db:Status-Status}' nvke-node-identity 2>/dev/null || true)" = installed ]; then
  echo "Refusing to replace an existing nvke-node-identity outside the test fixture" >&2
  exit 1
fi
if [ -e /etc/systemd/system/nvke-agent.service ] || [ -e /etc/systemd/system/spire-agent.service ]; then
  echo "Refusing to replace an existing nvke-agent or spire-agent unit outside the test fixture" >&2
  exit 1
fi

script=/usr/lib/nvke/wait-spiffe-socket.sh
dropin=/lib/systemd/system/nvke-agent.service.d/50-nvke-identity.conf
etc_dir=/etc/systemd/system/nvke-agent.service.d

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# Runs on every exit, including a failed assertion, and keeps that exit status.
# The package is purged first: the guard above refused to run with it already
# installed, so any copy here came from this fixture, and a failed run must not
# leave it behind to block the next one.
cleanup() {
  status=$?
  dpkg -P nvke-node-identity >/dev/null 2>&1 || true
  rm -f /etc/systemd/system/nvke-agent.service /etc/systemd/system/spire-agent.service
  rm -rf "${etc_dir}"
  systemctl daemon-reload >/dev/null 2>&1 || true
  exit "${status}"
}
trap cleanup EXIT

show() { systemctl show nvke-agent.service "$@"; }

assert_ordered_after_spire() {
  test -e "${dropin}" || fail "${dropin} is missing"
  test -x "${script}" || fail "${script} is not executable"
  for path in "${script}" "${dropin}"; do
    test "$(dpkg-query -S "${path}" | cut -d: -f1)" = nvke-node-identity || fail "${path} is not owned by nvke-node-identity"
  done
  # systemd merges the drop-in in /lib with a unit in /etc, and it is the only
  # one. It reports the canonical path, /usr/lib on a merged-/usr system.
  test "$(show -p DropInPaths --value)" = "$(readlink -f "${dropin}")" || fail "DropInPaths is '$(show -p DropInPaths --value)', not just ${dropin}"
  # spire-agent is in the ordering. The unit's own After=multi-user.target
  # stays, so this does not assert that it is gone.
  after="$(show -p After --value)"
  case " ${after} " in *" spire-agent.service "*) ;; *) fail "nvke-agent is not ordered after spire-agent: ${after}" ;; esac
  case " $(show -p Wants --value) " in *" spire-agent.service "*) ;; *) fail "nvke-agent does not want spire-agent" ;; esac
  show -p ExecStartPre | grep -F "${script}" >/dev/null || fail "ExecStartPre does not run ${script}"
  show -p ExecStartPost | grep -F "/usr/bin/touch /var/lib/spire-agent/.nvke-attested" >/dev/null || fail "ExecStartPost does not touch the attestation marker"
  # Exactly once.
  # systemctl show prints each command as path=... ; argv[]=..., so count path=.
  test "$(show -p ExecStartPre | grep -o "path=${script}" | wc -l)" = 1 || fail "ExecStartPre does not run ${script} exactly once"
}

# 1. The image: the agent unit, from its package, in /etc with
#    After=multi-user.target, and spire-agent beside it.
cat >/etc/systemd/system/spire-agent.service <<'UNIT'
[Unit]
Description=stand-in for spire-agent
[Service]
ExecStart=/bin/sleep infinity
UNIT
cat >/etc/systemd/system/nvke-agent.service <<'UNIT'
[Unit]
Description=stand-in for nvke-agent
After=multi-user.target
[Service]
ExecStart=/bin/sleep infinity
[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
case " $(show -p After --value) " in *" spire-agent.service "*) fail "the fixture's agent is ordered after spire-agent before the package" ;; *) ;; esac

# 2. Install.
DEBIAN_FRONTEND=noninteractive dpkg -i "${deb}"
assert_ordered_after_spire

# 3. Reinstalling the same version changes nothing.
DEBIAN_FRONTEND=noninteractive dpkg -i "${deb}"
assert_ordered_after_spire

# 4. A same-named file in /etc replaces the packaged drop-in: operators keep control.
install -d -m 0755 "${etc_dir}"
printf '[Service]\nEnvironment=OVERRIDDEN=1\n' >"${etc_dir}/50-nvke-identity.conf"
systemctl daemon-reload
case " $(show -p After --value) " in *" spire-agent.service "*) fail "an /etc/.../50-nvke-identity.conf did not replace the packaged drop-in" ;; *) ;; esac
rm -rf "${etc_dir}"
systemctl daemon-reload
assert_ordered_after_spire

# 5. Remove: the files are gone and systemd no longer orders the agent after spire.
dpkg -r nvke-node-identity
for path in "${script}" "${dropin}"; do
  test ! -e "${path}" || fail "${path} survived remove"
done
case " $(show -p After --value) " in *" spire-agent.service "*) fail "nvke-agent is still ordered after spire-agent after remove" ;; *) ;; esac

# 6. Install again, then purge.
DEBIAN_FRONTEND=noninteractive dpkg -i "${deb}"
assert_ordered_after_spire
dpkg -P nvke-node-identity
test ! -e "${dropin}" || fail "${dropin} survived purge"

echo "PASS: nvke-node-identity install and remove"
