#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Functional test of the instance metadata service guard (imds-guard.sh,
# nvke-imds-guard.service, nvke-imds-guard-watch.service, the kubepods.slice
# drop-in and the agents' drop-ins) on a real kernel and a real systemd, inside
# a disposable privileged container that runs systemd as PID 1. Nothing is
# installed on the Docker host: the namespaces, the nftables table, the users
# and the slices all live in the container, which is removed at the end, with
# its image.
#
#   make -C os-image test-imds-guard            # needs Docker
#   IMAGE=ubuntu:24.04 os-image/files/test/imds-guard-functional.sh
#   DEB=/abs/nvke-node-identity_<v>_all.deb os-image/files/test/imds-guard-functional.sh
#
# The guard is installed the way the image gets it: dpkg installs the
# nvke-node-identity deb, built from this checkout with the package's pinned
# nfpm unless DEB names one, and its postinst enables the guard.
#
# A fake metadata service runs in its own network namespace behind a host
# route, as on a real node: HTTP on 169.254.169.254:80 and :7777 and on
# [fd00:76b9::254]:80. The test checks who can reach it: root, the spire user, another user,
# processes in kubepods.slice, processes in their own network namespace, and a
# VM metadata sidecar's client. It removes and changes the table the ways
# a node can (a NET_ADMIN pod, `nft flush ruleset`, nftables.service) and
# checks it comes back without restarting the agents. It then restarts the
# container to check the unit at boot, and checks that a guard that fails to
# load is retried, keeps spire-agent and nvke-agent from starting while it
# fails, and that check-imds-guard.sh catches a slice that is not enforced.
#
# Exits non-zero if any check fails.

# shellcheck disable=SC2015 # pass and fail always return 0, so `check && pass || fail` is an if-else.
set -euo pipefail

IMDS4=169.254.169.254
IMDS6=fd00:76b9::254
# How long the watcher may take to load a removed table again: its 5-second
# interval and some slack.
HEAL_SECONDS=8

# ---------------------------------------------------------------------------
# Host side: build the image, start the container, run the phases inside it.
# ---------------------------------------------------------------------------
host_main() {
  local here files image container deb debdir
  here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
  files="$(cd "${here}/.." && pwd)"
  image="nvke-imds-guard-test:$$"
  container="nvke-imds-guard-test-$$"

  if [[ -n "${DEB:-}" ]]; then
    deb="${DEB}"
  else
    local package="${files}/../packages/nvke-node-identity"
    debdir="$(mktemp -d)"
    # The package's pinned nfpm, which `make nfpm` builds into its bin/.
    "${MAKE:-make}" -s -C "${package}" nfpm
    local nfpm version
    nfpm="$(find "${package}/bin" -type f -name nfpm | head -n1)"
    version="$(sed -n 's/^DEB_VERSION ?= //p' "${package}/Makefile")"
    DEB_VERSION="${version}" NFPM_BIN="${nfpm}" "${package}/packaging/build-deb.sh" "${debdir}" >/dev/null
    deb="${debdir}/nvke-node-identity_${version}_all.deb"
  fi
  [[ -f "${deb}" ]] || {
    echo "no nvke-node-identity deb at ${deb}" >&2
    return 1
  }
  deb="$(cd "$(dirname "${deb}")" && pwd)/$(basename "${deb}")"

  docker build -q -t "${image}" - >/dev/null <<EOF
FROM ${IMAGE:-ubuntu:26.04}
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      systemd systemd-sysv dbus nftables curl python3 iproute2 iputils-ping util-linux socat \
    && rm -rf /var/lib/apt/lists/*
STOPSIGNAL SIGRTMIN+3
CMD ["/sbin/init"]
EOF

  # shellcheck disable=SC2064 # Expand now: the trap must remove this container and image.
  trap "docker rm -f ${container} >/dev/null 2>&1 || true; docker rmi ${image} >/dev/null 2>&1 || true; rm -rf ${debdir:-/nonexistent}" EXIT
  docker run -d --name "${container}" --privileged --cgroupns=private \
    --sysctl net.ipv6.conf.all.disable_ipv6=0 --sysctl net.ipv6.conf.default.disable_ipv6=0 \
    --tmpfs /run --tmpfs /run/lock \
    -v "${files}:/src:ro" -v "${files}/../packer/scripts:/scripts:ro" "${image}" >/dev/null
  # Copied, not mounted: a VM-backed Docker shares only some host directories.
  docker cp "${deb}" "${container}:/nvke-node-identity.deb" >/dev/null

  local failed=()
  run_phase() { docker exec "${container}" bash /src/test/imds-guard-functional.sh --phase "$1" || failed+=("$1"); }
  wait_for_systemd "${container}"
  run_phase install
  run_phase access
  run_phase heal

  echo "== restarting the container to check the guard at boot"
  docker restart "${container}" >/dev/null
  wait_for_systemd "${container}"
  run_phase boot
  run_phase failure

  if ((${#failed[@]} > 0)); then
    echo "imds-guard-functional: FAILED in phase(s): ${failed[*]}"
    return 1
  fi
  echo "imds-guard-functional: all checks passed"
}

wait_for_systemd() {
  local state
  for _ in $(seq 90); do
    state="$(docker exec "$1" systemctl is-system-running 2>/dev/null || true)"
    case "${state}" in
      running | degraded) return 0 ;;
    esac
    sleep 1
  done
  echo "systemd in $1 did not finish booting (state: ${state})" >&2
  return 1
}

# ---------------------------------------------------------------------------
# Container side.
# ---------------------------------------------------------------------------
failures=0
pass() { echo "PASS: $*"; }
fail() {
  echo "FAIL: $*"
  failures=$((failures + 1))
}

# url FAMILY PORT: the metadata identity URL at the IPv4 (4) or IPv6 (6) address.
url() {
  if [[ "$1" == 6 ]]; then
    echo "http://[${IMDS6}]:$2/latest/meta-data/identity"
  else
    echo "http://${IMDS4}:$2/latest/meta-data/identity"
  fi
}

# probe LABEL WANT FAMILY PORT CMD...: run CMD... followed by curl against a
# metadata address. WANT is "reach" (HTTP 200), "refused" (curl exit 7: the
# nftables table answers with a reset or an ICMP error) or "dropped" (curl exit
# 28: IPAddressDeny drops packets silently, so the connect times out). A
# wrapper that fails to run curl at all matches none of them.
probe() {
  local label="$1" want="$2" family="$3" port="$4"
  shift 4
  local code rc=0 target
  target="$(url "${family}" "${port}")"
  code="$("$@" curl -gsS --max-time 3 -o /dev/null -w '%{http_code}' "${target}" 2>/run/probe.err)" || rc=$?
  if [[ "${want}" == reach && "${rc}" == 0 && "${code}" == 200 ]] ||
    [[ "${want}" == refused && "${rc}" == 7 ]] || [[ "${want}" == dropped && "${rc}" == 28 ]]; then
    pass "${label}: IPv${family} :${port} ${want} (curl ${rc}, http ${code}${rc:+ $(tr -d '\n' </run/probe.err)})"
  else
    fail "${label}: IPv${family} :${port} want ${want}, got curl ${rc}, http ${code}: $(tr -d '\n' </run/probe.err)"
  fi
}

as_user() { setpriv --reuid "$1" --regid "$1" --clear-groups -- "${@:2}"; }

# A pod's container: a transient scope under a pod slice under kubepods.slice,
# which is how runc's systemd driver places it.
in_pod() { systemd-run --quiet --scope --slice=kubepods-besteffort-podtest.slice -- "$@"; }

# Create kubepods.slice the way the kubelet does: a transient unit over D-Bus,
# so the drop-in is checked against a slice no unit file describes.
create_kubepods_slice() {
  systemctl is-active --quiet kubepods.slice && return 0
  busctl -- call org.freedesktop.systemd1 /org/freedesktop/systemd1 org.freedesktop.systemd1.Manager \
    StartTransientUnit 'ssa(sv)a(sa(sv))' kubepods.slice replace 3 \
    Description s "libcontainer container kubepods.slice" \
    Wants as 1 -.slice \
    DefaultDependencies b false \
    0 >/dev/null
}

# Wait until root, which the guard allows, gets an answer on every listener.
wait_for_metadata_service() {
  local target
  for target in "$(url 4 80)" "$(url 4 7777)" "$(url 6 80)"; do
    for _ in $(seq 50); do
      curl -gfsS --max-time 1 -o /dev/null "${target}" 2>/dev/null && break
      sleep 0.2
    done
  done
}

reject_count() {
  local rules
  rules="$(nft list chain inet nvke_imds_guard imds)"
  awk '/counter/ { for (i = 1; i <= NF; i++) if ($i == "packets") print $(i + 1) }' <<<"${rules}"
}

table_loaded() { nft list table inet nvke_imds_guard >/dev/null 2>&1; }

# agent_pids: the main PIDs of spire-agent and nvke-agent, to tell whether
# anything restarted them.
agent_pids() { systemctl show spire-agent.service nvke-agent.service -p MainPID --value | tr '\n' ' '; }

# wait_healed LABEL: wait for the watcher to load the table again, and report
# how long it took.
wait_healed() {
  local start=${SECONDS}
  for _ in $(seq $((HEAL_SECONDS * 5))); do
    # nft lists an inserted single-uid rule by user name: meta skuid "intruder" accept.
    # A here-string, not a pipe: grep -q exits at the first match, nft then
    # dies of SIGPIPE, and under pipefail the negation would read that as healed.
    if table_loaded && ! grep -qE 'skuid [^{ ]+ accept$' <<<"$(nft list chain inet nvke_imds_guard imds)"; then
      pass "$1: table loaded again after about $((SECONDS - start))s"
      return 0
    fi
    sleep 0.2
  done
  fail "$1: table not loaded again within ${HEAL_SECONDS}s"
}

# wait_active UNIT: wait for UNIT to be active, as after a restart delay.
wait_active() {
  for _ in $(seq 50); do
    systemctl is-active --quiet "$1" && return 0
    sleep 0.2
  done
  fail "$1 did not become active"
}

phase_install() {
  echo "== install the nvke-node-identity deb, as the image build does"
  useradd -r -s /bin/false spire
  useradd -r -s /bin/false intruder
  # Stand-ins for the agents' packaged units, which the package's drop-ins
  # extend: spire-agent runs as spire, as the real unit does. The identity
  # drop-in's socket wait is skipped as it is for an agent told
  # --disable-mtls, and its attestation marker needs SPIRE's directory.
  for unit in spire-agent nvke-agent; do
    printf '[Unit]\nDescription=%s stand-in\n[Service]\nExecStart=/bin/sleep infinity\n[Install]\nWantedBy=multi-user.target\n' \
      "${unit}" >"/etc/systemd/system/${unit}.service"
  done
  sed -i 's/^\[Service\]/[Service]\nUser=spire/' /etc/systemd/system/spire-agent.service
  sed -i 's/^\[Service\]/[Service]\nEnvironment=AGENT_ARGS=--disable-mtls/' /etc/systemd/system/nvke-agent.service
  install -d -m 0755 /var/lib/spire-agent
  systemctl daemon-reload
  systemctl enable spire-agent.service nvke-agent.service

  DEBIAN_FRONTEND=noninteractive dpkg -i /nvke-node-identity.deb >/dev/null
  dpkg-query -W -f='${Package} ${Version} Depends: ${Depends}\n' nvke-node-identity | sed 's/^/  /'
  [[ "$(systemctl is-enabled nvke-imds-guard.service || true)" == enabled ]] &&
    pass "the package enabled nvke-imds-guard.service" || fail "the package did not enable nvke-imds-guard.service"
  [[ "$(systemctl is-active nvke-imds-guard.service || true)" == inactive ]] &&
    pass "installing the package did not start the guard" || fail "installing the package started the guard"

  # A metadata service off the host, as on a real node: both addresses in
  # their own network namespace ("imds"), reached over a veth and host
  # routes. Traffic from the host's own sockets leaves through OUTPUT; traffic
  # from another namespace is forwarded. Persistent units, so the boot phase
  # has them too.
  cat >/usr/local/sbin/fake-imds-net <<SCRIPT
#!/bin/sh
set -e
ip netns add imds 2>/dev/null || true
ip link add imds-host type veth peer name imds-peer 2>/dev/null || true
ip link set imds-peer netns imds 2>/dev/null || true
sysctl -qw net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1
ip netns exec imds sysctl -qw net.ipv6.conf.all.disable_ipv6=0
ip addr replace 10.98.0.1/30 dev imds-host
ip addr replace fd99:98::1/64 dev imds-host nodad
ip link set imds-host up
ip route replace ${IMDS4}/32 via 10.98.0.2 dev imds-host
ip -6 route replace ${IMDS6}/128 via fd99:98::2 dev imds-host
ip netns exec imds ip addr replace 10.98.0.2/30 dev imds-peer
ip netns exec imds ip addr replace fd99:98::2/64 dev imds-peer nodad
ip netns exec imds ip addr replace ${IMDS4}/32 dev lo
ip netns exec imds ip addr replace ${IMDS6}/128 dev lo
ip netns exec imds ip link set imds-peer up
ip netns exec imds ip link set lo up
ip netns exec imds ip route replace default via 10.98.0.1
ip netns exec imds ip -6 route replace default via fd99:98::1
SCRIPT
  chmod 0755 /usr/local/sbin/fake-imds-net
  cat >/etc/systemd/system/fake-imds-net.service <<UNIT
[Unit]
DefaultDependencies=no
Before=network-pre.target
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/fake-imds-net
[Install]
WantedBy=sysinit.target
UNIT
  local name bind port units=()
  for name in 4-80 4-7777 6-80; do
    bind="${IMDS4}"
    [[ "${name}" == 6-* ]] && bind="${IMDS6}"
    port="${name#*-}"
    cat >"/etc/systemd/system/fake-imds-${name}.service" <<UNIT
[Unit]
After=fake-imds-net.service
Requires=fake-imds-net.service
[Service]
ExecStartPre=/bin/sh -c 'mkdir -p /run/fake-imds/latest/meta-data && echo host-token >/run/fake-imds/latest/meta-data/identity'
ExecStart=/usr/bin/ip netns exec imds /usr/bin/python3 -m http.server --bind ${bind} --directory /run/fake-imds ${port}
[Install]
WantedBy=multi-user.target
UNIT
    units+=("fake-imds-${name}.service")
  done
  systemctl daemon-reload
  systemctl enable --now fake-imds-net.service "${units[@]}"
  systemctl start spire-agent.service nvke-agent.service
  wait_for_metadata_service
  systemctl is-active --quiet nvke-imds-guard.service && pass "nvke-imds-guard.service is active" ||
    fail "nvke-imds-guard.service is not active"
  journalctl -u nvke-imds-guard.service --no-pager -o cat | sed 's/^/  journal: /'
  exit "$((failures > 0))"
}

phase_access() {
  echo "== ruleset"
  nft list table inet nvke_imds_guard | sed 's/^/  /'
  local spire_uid rules
  spire_uid="$(id -u spire)"
  rules="$(nft list chain inet nvke_imds_guard imds)"
  grep -qF "meta skuid { 0, ${spire_uid} } accept" <<<"${rules}" &&
    pass "ruleset allows uid 0 and spire (${spire_uid})" || fail "ruleset does not allow uid 0 and spire (${spire_uid})"

  echo "== (a) root"
  local before after
  before="$(reject_count)"
  probe "root" reach 4 80
  probe "root" reach 4 7777
  probe "root" reach 6 80
  after="$(reject_count)"
  # Every packet of a root connection, its close included, passes untouched.
  [[ "${before}" == "${after}" ]] && pass "root's connections rejected no packets (${after})" ||
    fail "root's connections hit the reject rule (${before} -> ${after})"

  echo "== (b) spire"
  probe "spire" reach 4 80 as_user spire
  probe "spire" reach 4 7777 as_user spire
  probe "spire" reach 6 80 as_user spire

  echo "== (c) another non-root user"
  probe "intruder" refused 4 80 as_user intruder
  probe "intruder" refused 4 7777 as_user intruder
  probe "intruder" refused 6 80 as_user intruder
  after="$(reject_count)"
  ((after > before)) && pass "reject counter rose (${before} -> ${after})" || fail "reject counter did not rise"

  echo "== (d) kubepods.slice, host network namespace"
  create_kubepods_slice
  local deny
  deny="$(systemctl show kubepods.slice -p IPAddressDeny --value)"
  # systemd lists the addresses in no fixed order.
  [[ "$(tr ' ' '\n' <<<"${deny}" | sort | tr '\n' ' ')" == "${IMDS4}/32 ${IMDS6}/128 " ]] &&
    pass "kubepods.slice IPAddressDeny=${deny}" ||
    fail "kubepods.slice IPAddressDeny is '${deny}'"
  systemctl show kubepods.slice -p FragmentPath -p DropInPaths | sed 's/^/  /'
  probe "root in kubepods" dropped 4 80 in_pod
  probe "root in kubepods" dropped 4 7777 in_pod
  probe "root in kubepods" dropped 6 80 in_pod
  probe "spire in kubepods" dropped 4 80 in_pod setpriv --reuid spire --regid spire --clear-groups --
  probe "spire in kubepods" dropped 6 80 in_pod setpriv --reuid spire --regid spire --clear-groups --
  # The same process outside kubepods.slice reaches it, so the slice is what blocks.
  probe "root in system.slice" reach 4 80 systemd-run --quiet --scope --slice=system.slice --
  probe "root in system.slice" reach 6 80 systemd-run --quiet --scope --slice=system.slice --

  echo "== (e) own network namespace, routed through the host"
  ip netns add podns
  ip link add veth-host type veth peer name veth-pod
  ip link set veth-pod netns podns
  ip netns exec podns sysctl -qw net.ipv6.conf.all.disable_ipv6=0
  ip addr add 10.99.0.1/30 dev veth-host
  ip addr add fd99:99::1/64 dev veth-host nodad
  ip link set veth-host up
  ip netns exec podns ip addr add 10.99.0.2/30 dev veth-pod
  ip netns exec podns ip addr add fd99:99::2/64 dev veth-pod nodad
  ip netns exec podns ip link set veth-pod up
  ip netns exec podns ip link set lo up
  ip netns exec podns ip route add default via 10.99.0.1
  ip netns exec podns ip -6 route add default via fd99:99::1
  ping -c1 -W2 -I veth-host 10.99.0.2 >/dev/null && pass "pod namespace is routed" || fail "pod namespace is not routed"

  # Outside kubepods.slice, the forward chain rejects (an ICMP error: refused).
  # Inside it, the slice drops the packets first (a timeout: dropped).
  probe "root, own netns, system.slice" refused 4 80 ip netns exec podns
  probe "root, own netns, system.slice" refused 6 80 ip netns exec podns
  probe "intruder, own netns, system.slice" refused 4 80 ip netns exec podns setpriv --reuid intruder --regid intruder --clear-groups --
  probe "root, own netns, kubepods" dropped 4 80 in_pod ip netns exec podns
  probe "root, own netns, kubepods" dropped 4 7777 in_pod ip netns exec podns
  probe "root, own netns, kubepods" dropped 6 80 in_pod ip netns exec podns
  ip netns del podns
  ip link del veth-host 2>/dev/null || true

  echo "== (g) a VM metadata sidecar: a server in kubepods.slice, in its own"
  echo "   network namespace, on the metadata addresses; its VM's client outside"
  ip netns add vmpod
  ip netns add vm
  ip link add vm-ctr type veth peer name vm-guest
  ip link set vm-ctr netns vmpod
  ip link set vm-guest netns vm
  local ns
  for ns in vmpod vm; do
    ip netns exec "${ns}" sysctl -qw net.ipv6.conf.all.disable_ipv6=0
    ip netns exec "${ns}" ip link set lo up
  done
  ip netns exec vmpod ip addr add 10.97.0.1/30 dev vm-ctr
  ip netns exec vmpod ip addr add fd99:97::1/64 dev vm-ctr nodad
  ip netns exec vmpod ip addr add "${IMDS4}/32" dev lo
  ip netns exec vmpod ip addr add "${IMDS6}/128" dev lo
  ip netns exec vmpod ip link set vm-ctr up
  ip netns exec vm ip addr add 10.97.0.2/30 dev vm-guest
  ip netns exec vm ip addr add fd99:97::2/64 dev vm-guest nodad
  ip netns exec vm ip link set vm-guest up
  ip netns exec vm ip route add "${IMDS4}/32" via 10.97.0.1
  ip netns exec vm ip -6 route add "${IMDS6}/128" via fd99:97::1
  systemd-run --quiet --unit=fake-sidecar-4 --slice=kubepods-besteffort-podsidecar.slice -- \
    ip netns exec vmpod python3 -m http.server --bind "${IMDS4}" --directory /run/fake-imds 80
  systemd-run --quiet --unit=fake-sidecar-6 --slice=kubepods-besteffort-podsidecar.slice -- \
    ip netns exec vmpod python3 -m http.server --bind "${IMDS6}" --directory /run/fake-imds 80
  for _ in $(seq 25); do
    ip netns exec vm curl -gfsS --max-time 1 -o /dev/null "$(url 4 80)" 2>/dev/null && break
    sleep 0.2
  done
  probe "VM client of a sidecar in kubepods.slice" reach 4 80 ip netns exec vm
  probe "VM client of a sidecar in kubepods.slice" reach 6 80 ip netns exec vm
  systemctl stop fake-sidecar-4.service fake-sidecar-6.service
  ip netns del vm
  ip netns del vmpod

  echo "== kernel log"
  if dmesg 2>/dev/null | grep -m3 'nvke-imds-guard: ' | sed 's/^/  /'; then
    pass "rejections are logged"
  else
    echo "  (netfilter does not log from a container's network namespace; skipped)"
  fi
  exit "$((failures > 0))"
}

phase_heal() {
  echo "== (h) the table is removed or changed, and comes back"
  local pids
  pids="$(agent_pids)"
  # agents_kept STEP: spire-agent and nvke-agent were not restarted by STEP.
  agents_kept() {
    [[ "$(agent_pids)" == "${pids}" ]] && pass "$1: spire-agent and nvke-agent not restarted" ||
      fail "$1: the agents were restarted (${pids} -> $(agent_pids))"
    pids="$(agent_pids)"
  }

  # A process in a pod with only CAP_NET_ADMIN, as a non-root user, in the
  # host's network namespace: a host-network pod granted NET_ADMIN.
  if in_pod setpriv --reuid intruder --regid intruder --clear-groups \
    --inh-caps +net_admin --ambient-caps +net_admin -- nft delete table inet nvke_imds_guard; then
    pass "a NET_ADMIN pod process can delete the table (the documented exposure)"
  else
    fail "a NET_ADMIN pod process could not delete the table; the test did not exercise removal"
  fi
  wait_healed "deleted by a NET_ADMIN pod process"
  grep -q "table was removed; loading it again" <<<"$(journalctl -u nvke-imds-guard-watch.service --no-pager -o cat)" &&
    pass "the watcher logged the removal" || fail "the watcher did not log the removal"
  probe "intruder after re-load" refused 4 80 as_user intruder
  agents_kept "deleted by a NET_ADMIN pod process"

  nft insert rule inet nvke_imds_guard imds meta skuid "$(id -u intruder)" accept
  wait_healed "an accept rule inserted for intruder"
  probe "intruder after the inserted rule is gone" refused 4 80 as_user intruder
  grep -q "table was changed; loading it again" <<<"$(journalctl -u nvke-imds-guard-watch.service --no-pager -o cat)" &&
    pass "the watcher logged the change" || fail "the watcher did not log the change"

  nft flush ruleset
  wait_healed "nft flush ruleset"
  agents_kept "nft flush ruleset"

  systemctl restart nftables.service
  wait_healed "systemctl restart nftables"
  agents_kept "systemctl restart nftables"
  systemctl stop nftables.service
  wait_healed "systemctl stop nftables"
  agents_kept "systemctl stop nftables"

  # A reload of nftables flushes the ruleset and propagates a reload to the
  # guard, which runs just after systemctl returns: well inside the watcher's
  # interval, and done by the guard's ExecReload, not by the watcher.
  systemctl start nftables.service
  wait_healed "systemctl start nftables"
  local reloads
  reloads="$(journalctl -u nvke-imds-guard.service --no-pager -o cat | grep -c '^Reloaded ' || true)"
  systemctl reload nftables.service
  local loaded=
  for _ in $(seq 10); do
    table_loaded && loaded=1 && break
    sleep 0.2
  done
  [[ -n "${loaded}" ]] && pass "systemctl reload nftables: table loaded again within 2s" ||
    fail "systemctl reload nftables: table not loaded again within 2s"
  [[ "$(journalctl -u nvke-imds-guard.service --no-pager -o cat | grep -c '^Reloaded ' || true)" -gt "${reloads}" ]] &&
    pass "systemctl reload nftables reloaded nvke-imds-guard" || fail "systemctl reload nftables did not reload nvke-imds-guard"
  agents_kept "systemctl reload nftables"
  systemctl stop nftables.service
  wait_healed "systemctl stop nftables (cleanup)"

  # The recovery operators use: reload, which does not touch the agents.
  nft delete table inet nvke_imds_guard
  systemctl reload nvke-imds-guard.service
  table_loaded && pass "systemctl reload nvke-imds-guard loads the table at once" ||
    fail "systemctl reload nvke-imds-guard did not load the table"
  agents_kept "systemctl reload nvke-imds-guard"

  # The watcher dies; systemd starts it again, and the agents stay up.
  local main
  main="$(systemctl show nvke-imds-guard-watch.service -p MainPID --value)"
  kill -9 "${main}"
  for _ in $(seq 50); do
    [[ "$(systemctl show nvke-imds-guard-watch.service -p MainPID --value)" != "${main}" ]] &&
      systemctl is-active --quiet nvke-imds-guard-watch.service && break
    sleep 0.2
  done
  systemctl is-active --quiet nvke-imds-guard-watch.service && pass "the watcher was restarted after it was killed" ||
    fail "the watcher was not restarted after it was killed"
  nft delete table inet nvke_imds_guard
  wait_healed "deleted after the watcher restarted"
  agents_kept "the watcher killed and restarted"
  systemctl is-active --quiet spire-agent.service nvke-agent.service && pass "spire-agent and nvke-agent still active" ||
    fail "an agent is not active"
  exit "$((failures > 0))"
}

phase_boot() {
  echo "== (f) at boot"
  wait_for_metadata_service
  systemctl is-active --quiet nvke-imds-guard.service && pass "nvke-imds-guard.service active after boot" ||
    fail "nvke-imds-guard.service not active after boot"
  table_loaded && pass "nvke_imds_guard table loaded at boot" || fail "nvke_imds_guard table missing after boot"
  systemctl show nvke-imds-guard.service -p WantedBy -p RequiredBy -p Before -p After | sed 's/^/  /'

  local unit guard_t unit_t
  guard_t="$(systemctl show nvke-imds-guard.service -p ActiveEnterTimestampMonotonic --value)"
  for unit in spire-agent.service nvke-agent.service; do
    grep -qw nvke-imds-guard.service <<<"$(systemctl show "${unit}" -p Requires --value)" &&
      pass "${unit} Requires nvke-imds-guard.service" || fail "${unit} does not require nvke-imds-guard.service"
    grep -qw nvke-imds-guard.service <<<"$(systemctl show "${unit}" -p After --value)" &&
      pass "${unit} is ordered after nvke-imds-guard.service" || fail "${unit} is not ordered after nvke-imds-guard.service"
    unit_t="$(systemctl show "${unit}" -p ExecMainStartTimestampMonotonic --value)"
    ((unit_t > guard_t)) && pass "${unit} started (${unit_t}us) after the guard was ready (${guard_t}us)" ||
      fail "${unit} started at ${unit_t}us, guard ready at ${guard_t}us"
  done
  # Units with default dependencies -- containerd, the kubelet -- start after
  # sysinit.target, which waits for the guard to be ready.
  local sysinit_t
  sysinit_t="$(systemctl show sysinit.target -p ActiveEnterTimestampMonotonic --value)"
  ((guard_t <= sysinit_t)) && pass "guard ready (${guard_t}us) before sysinit.target (${sysinit_t}us)" ||
    fail "guard ready at ${guard_t}us, after sysinit.target at ${sysinit_t}us"
  systemd-analyze verify /lib/systemd/system/nvke-imds-guard.service 2>&1 | sed 's/^/  verify: /' || true

  # The check boot-smoke.sh and demo-fde.sh run on a built image, run here
  # against the same files. It calls sudo, which the container does not have.
  install_sudo_shim
  bash /scripts/check-imds-guard.sh && pass "check-imds-guard.sh passes" || fail "check-imds-guard.sh fails"

  probe "intruder after boot" refused 4 80 as_user intruder
  probe "intruder after boot" refused 6 80 as_user intruder
  probe "spire after boot" reach 4 80 as_user spire
  create_kubepods_slice
  probe "root in kubepods after boot" dropped 4 80 in_pod
  probe "root in kubepods after boot" dropped 6 80 in_pod
  exit "$((failures > 0))"
}

install_sudo_shim() {
  [[ -x /usr/bin/sudo || -x /usr/local/bin/sudo ]] && return 0
  printf '#!/bin/sh\nexec "$@"\n' >/usr/local/bin/sudo
  chmod 0755 /usr/local/bin/sudo
}

phase_failure() {
  install_sudo_shim

  echo "== (i) a load that fails twice, then works, is retried"
  # /usr/local/sbin comes before /usr/sbin on a service's PATH.
  cat >/usr/local/sbin/nft <<'SCRIPT'
#!/bin/sh
if [ "$1" = -f ]; then
  n=$(cat /run/nft-failures 2>/dev/null || echo 0)
  if [ "${n}" -lt 2 ]; then echo $((n + 1)) >/run/nft-failures; cat >/dev/null; echo "simulated failure" >&2; exit 1; fi
fi
exec /usr/sbin/nft "$@"
SCRIPT
  chmod 0755 /usr/local/sbin/nft
  rm -f /run/nft-failures
  systemctl stop nvke-imds-guard.service
  nft delete table inet nvke_imds_guard 2>/dev/null || true
  systemctl start spire-agent.service nvke-agent.service && pass "agents start after the guard retried" ||
    fail "agents did not start after a passing failure"
  [[ "$(cat /run/nft-failures)" == 2 ]] && pass "two loads failed before one worked" || fail "the failure was not simulated"
  journalctl -u nvke-imds-guard.service --no-pager -o cat | grep -c "attempt .* retrying in" | grep -qx 2 &&
    pass "the guard logged two retries" || fail "the guard did not log two retries"
  table_loaded && pass "table loaded after retries" || fail "table missing after retries"
  rm -f /usr/local/sbin/nft /run/nft-failures
  hash -r

  echo "== (f) a guard that never loads"
  cp /usr/lib/nvke/imds-guard.sh /run/imds-guard.sh.saved
  printf '#!/bin/sh\necho simulated failure >&2\nexit 1\n' >/usr/lib/nvke/imds-guard.sh
  systemctl stop nvke-imds-guard.service
  nft delete table inet nvke_imds_guard 2>/dev/null || true
  systemctl start nvke-imds-guard.service 2>/dev/null && fail "broken guard started" ||
    pass "broken guard fails to start"
  local unit
  for unit in spire-agent.service nvke-agent.service; do
    if systemctl start "${unit}" 2>/dev/null; then
      fail "${unit} started without the guard"
    else
      pass "${unit} refuses to start without the guard ($(systemctl is-active "${unit}" || true))"
    fi
  done
  install -m 0755 /run/imds-guard.sh.saved /usr/lib/nvke/imds-guard.sh
  systemctl reset-failed nvke-imds-guard.service nvke-imds-guard-watch.service
  systemctl start spire-agent.service nvke-agent.service &&
    pass "spire-agent and nvke-agent start once the guard loads" || fail "units did not recover"
  probe "intruder after recovery" refused 4 80 as_user intruder
  # The watcher ran the broken script too; it may still be in its restart delay.
  wait_active nvke-imds-guard-watch.service

  echo "== check-imds-guard.sh catches a kubepods.slice that is not enforced"
  systemctl stop kubepods.slice 2>/dev/null || true
  mv /lib/systemd/system/kubepods.slice.d/50-nvke-imds-guard.conf /run/kubepods-drop-in.saved
  systemctl daemon-reload
  local out
  if out="$(bash /scripts/check-imds-guard.sh 2>&1)"; then
    fail "check-imds-guard.sh passed without the kubepods.slice drop-in"
  elif grep -q "is not enforced" <<<"${out}"; then
    pass "check-imds-guard.sh fails without the drop-in: ${out##*FAIL: }"
  else
    fail "check-imds-guard.sh failed for another reason: ${out}"
  fi
  mv /run/kubepods-drop-in.saved /lib/systemd/system/kubepods.slice.d/50-nvke-imds-guard.conf
  systemctl daemon-reload
  systemctl stop kubepods.slice 2>/dev/null || true
  bash /scripts/check-imds-guard.sh >/dev/null 2>&1 && pass "check-imds-guard.sh passes with the drop-in restored" ||
    fail "check-imds-guard.sh still fails with the drop-in restored"

  echo "== check-imds-guard.sh catches a missing table"
  # Freeze the watcher, so it cannot load the table again.
  systemctl kill --signal=SIGSTOP nvke-imds-guard-watch.service
  nft delete table inet nvke_imds_guard
  if out="$(bash /scripts/check-imds-guard.sh 2>&1)"; then
    fail "check-imds-guard.sh passed without the table"
  elif grep -q "table is not loaded" <<<"${out}"; then
    pass "check-imds-guard.sh fails without the table: ${out##*FAIL: }"
  else
    fail "check-imds-guard.sh failed for another reason: ${out}"
  fi
  systemctl kill --signal=SIGCONT nvke-imds-guard-watch.service
  wait_healed "after the watcher resumed"

  echo "== check-imds-guard.sh warns about an endpoint the guard does not cover"
  mkdir -p /etc/spire-agent
  printf 'plugins {\n    NodeAttestor "dsx_imds" {\n        plugin_data {\n            endpoint = "http://10.1.2.3:8080"\n        }\n    }\n}\n' \
    >/etc/spire-agent/agent.conf
  printf 'AGENT_ARGS="--grpc-auth-mode=tls-jwt --dsx-identity-metadata-url=http://[fd00:76b9::254]"\n' >/etc/default/nvke-agent
  out="$(bash /scripts/check-imds-guard.sh 2>&1)" || true
  grep -q "WARNING: the SPIRE dsx_imds attestor uses http://10.1.2.3:8080" <<<"${out}" &&
    pass "warns about the SPIRE agent's endpoint" || fail "no warning for the SPIRE agent's endpoint: ${out}"
  ! grep -q "WARNING: nvke-agent" <<<"${out}" &&
    pass "no warning for a node agent on the covered IPv6 address" || fail "warned about a covered address: ${out}"
  printf 'NKE_DSX_IDENTITY_METADATA_URL=https://metadata.example:8443\n' >/etc/default/nvke-agent
  out="$(bash /scripts/check-imds-guard.sh 2>&1)" || true
  grep -q "WARNING: nvke-agent uses the metadata service at https://metadata.example:8443" <<<"${out}" &&
    pass "warns about the node agent's endpoint" || fail "no warning for the node agent's endpoint: ${out}"
  rm -f /etc/spire-agent/agent.conf /etc/default/nvke-agent
  exit "$((failures > 0))"
}

case "${1:-}" in
  --phase)
    case "$2" in
      install) phase_install ;;
      access) phase_access ;;
      heal) phase_heal ;;
      boot) phase_boot ;;
      failure) phase_failure ;;
      *)
        echo "unknown phase $2" >&2
        exit 2
        ;;
    esac
    ;;
  *) host_main ;;
esac
