#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Checks a booted node's instance metadata service guard. boot-smoke.sh and
# demo-fde.sh pipe it to the guest over ssh (`ssh ... bash -s <
# check-imds-guard.sh`), so the FDE and non-FDE images get the same checks.
# Needs passwordless sudo, and socat, which the image installs.
#
# A test VM has no metadata service. The pod layer is checked for
# enforcement, not just configuration (systemd starts the slice without its
# IP firewall if the kernel lacks cgroup BPF): a private network namespace
# serves both metadata addresses on its loopback, and a connection from
# kubepods.slice must fail while the same connection from system.slice
# succeeds. Nothing is added to the node's own network namespace. The host
# layer is checked by a connection from user nobody, which the guard must
# reset. os-image/files/test/imds-guard-functional.sh checks who can and
# cannot reach a metadata service in more cases.
#
# Warns, without failing, if the node's SPIRE agent or node agent is
# configured with a metadata endpoint the guard does not cover.

set -euo pipefail

IMDS_IPV4=169.254.169.254
IMDS_IPV6=fd00:76b9::254
PATH="${PATH}:/usr/sbin:/sbin"
NETNS="nvke-imds-check-$$"

fail() {
  echo "check-imds-guard: FAIL: $*" >&2
  exit 1
}
warn() { echo "check-imds-guard: WARNING: $*" >&2; }

cleanup() {
  sudo systemctl stop "${NETNS}-v4.service" "${NETNS}-v6.service" >/dev/null 2>&1 || true
  sudo ip netns del "${NETNS}" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# --- the unit -----------------------------------------------------------------
systemctl is-active --quiet nvke-imds-guard.service || fail "nvke-imds-guard.service is not active"
systemctl is-enabled --quiet nvke-imds-guard.service || fail "nvke-imds-guard.service is not enabled"
systemctl is-active --quiet nvke-imds-guard-watch.service ||
  fail "nvke-imds-guard-watch.service is not active: nothing loads the table again if it is removed"
for unit in spire-agent.service nvke-agent.service; do
  grep -qw nvke-imds-guard.service <<<"$(systemctl show "${unit}" -p Requires --value)" ||
    fail "${unit} does not require nvke-imds-guard.service"
  grep -qw nvke-imds-guard.service <<<"$(systemctl show "${unit}" -p After --value)" ||
    fail "${unit} is not ordered after nvke-imds-guard.service"
done

# --- the host layer: the nftables table ---------------------------------------
rules="$(sudo nft list table inet nvke_imds_guard 2>/dev/null)" ||
  fail "the nvke_imds_guard nftables table is not loaded"
spire_uid="$(id -u spire)" || fail "no spire user"
for want in "meta skuid { 0, ${spire_uid} } accept" \
  "ip daddr ${IMDS_IPV4} meta l4proto tcp jump imds" \
  "ip6 daddr ${IMDS_IPV6} meta l4proto tcp jump imds"; do
  grep -qF "${want}" <<<"${rules}" || fail "the nvke_imds_guard table has no '${want}': ${rules}"
done

# User nobody is turned away by the guard's TCP reset at once, whatever is or
# is not listening behind the address. IPv4 only: a test VM has a default
# route for it, and none for the IPv6 address.
count() {
  local chain
  chain="$(sudo nft list chain inet nvke_imds_guard imds)"
  awk '/reject/ { for (i = 1; i <= NF; i++) if ($i == "packets") print $(i + 1) }' <<<"${chain}"
}
before="$(count)"
rc=0
sudo timeout 5 setpriv --reuid nobody --regid nogroup --clear-groups -- \
  bash -c "exec 3<>/dev/tcp/${IMDS_IPV4}/80" 2>/dev/null || rc=$?
after="$(count)"
((rc != 0)) || fail "user nobody connected to ${IMDS_IPV4}:80"
((after > before)) || fail "a connection from user nobody did not hit the guard's reject rule (${before} -> ${after})"

# --- the pod layer: kubepods.slice --------------------------------------------
sudo ip netns add "${NETNS}"
sudo ip -n "${NETNS}" link set lo up
sudo ip -n "${NETNS}" addr add "${IMDS_IPV4}/32" dev lo
sudo ip -n "${NETNS}" -6 addr add "${IMDS_IPV6}/128" dev lo
sudo systemd-run --quiet --unit="${NETNS}-v4" --slice=system.slice -- \
  ip netns exec "${NETNS}" socat "TCP4-LISTEN:80,bind=${IMDS_IPV4},reuseaddr,fork" SYSTEM:true
sudo systemd-run --quiet --unit="${NETNS}-v6" --slice=system.slice -- \
  ip netns exec "${NETNS}" socat "TCP6-LISTEN:80,bind=[${IMDS_IPV6}],ipv6only=1,reuseaddr,fork" SYSTEM:true

# connect SLICE ADDRESS: open a TCP connection to ADDRESS:80 inside the private
# namespace from a scope in SLICE; succeeds only if it is accepted.
connect() {
  sudo systemd-run --quiet --scope --slice="$1" -- \
    ip netns exec "${NETNS}" timeout 3 bash -c "exec 3<>/dev/tcp/$2/80" 2>/dev/null
}
for address in "${IMDS_IPV4}" "${IMDS_IPV6}"; do
  ok=
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    connect system.slice "${address}" && ok=1 && break
    sleep 0.5
  done
  [[ -n "${ok}" ]] || fail "the check's own listener on ${address} never answered from system.slice"
  ! connect kubepods-besteffort.slice "${address}" ||
    fail "a process in kubepods.slice connected to ${address}: the slice's IP firewall is not enforced"
done
deny="$(systemctl show kubepods.slice -p IPAddressDeny --value)"
for want in "${IMDS_IPV4}/32" "${IMDS_IPV6}/128"; do
  grep -qw -- "${want}" <<<"${deny}" || fail "kubepods.slice has IPAddressDeny='${deny}', want ${want}"
done

# --- endpoints the guard does not cover ---------------------------------------
# host URL: the host part of an http(s) URL, without brackets.
host() { sed -E 's#^[a-zA-Z]+://(\[([^]]+)\]|([^/:]+)).*#\2\3#' <<<"$1"; }
covered() { [[ "$1" == "${IMDS_IPV4}" || "$1" == "${IMDS_IPV6}" ]]; }

if sudo test -r /etc/spire-agent/agent.conf; then
  endpoint="$(sudo awk '/NodeAttestor[[:space:]]+"dsx_imds"/ { found = 1 }
    found && /endpoint[[:space:]]*=/ { if (match($0, /"[^"]+"/)) print substr($0, RSTART + 1, RLENGTH - 2); exit }' \
    /etc/spire-agent/agent.conf 2>/dev/null || true)"
  if [[ -n "${endpoint}" ]] && ! covered "$(host "${endpoint}")"; then
    warn "the SPIRE dsx_imds attestor uses ${endpoint}, which the guard does not cover"
  fi
fi
for file in /etc/default/nvke-agent /etc/default/nke-agent; do
  sudo test -r "${file}" || continue
  url="$(sudo grep -oE '(--dsx-identity-metadata-url[= ]|NKE_DSX_IDENTITY_METADATA_URL=)"?[^" ]+' "${file}" |
    sed -E 's/^[^=[:space:]]+[= ]"?//' | head -n1 || true)"
  if [[ -n "${url}" ]] && ! covered "$(host "${url}")"; then
    warn "nvke-agent uses the metadata service at ${url} (${file}), which the guard does not cover"
  fi
done

echo "check-imds-guard: guard active, spire uid ${spire_uid} and root allowed, nobody rejected, kubepods.slice enforces ${deny}"
