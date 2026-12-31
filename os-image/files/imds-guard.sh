#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Loads the nvke_imds_guard nftables table, so that on this node only root and
# the SPIRE agent can reach the instance metadata service, and keeps it loaded.
# Run by nvke-imds-guard.service from early boot, and by
# nvke-imds-guard-watch.service after it.
#
# Why: on some platforms the metadata service issues a token that identifies
# this node (GET /latest/meta-data/identity?aud=..., header Metadata: true),
# and the SPIRE agent (dsx_imds) or the node agent can authenticate with it.
# Nothing on the metadata service tells callers apart, so the node must.
#
# What it does: a non-root process, other than the SPIRE agent's user, that
# opens a TCP connection to a metadata address gets a TCP reset. That covers
# every port, because the same address also serves user-data on 7777, and the
# SPIRE attestor's endpoint is a site setting. Root is allowed: cloud-init and
# the node agent read the metadata service as root, and root on the host owns
# the node anyway. A packet the host's own routing forwards to a metadata
# address is rejected: every legitimate client runs in the host's namespace.
#
# Pods are blocked separately, by IPAddressDeny on kubepods.slice
# (/lib/systemd/system/kubepods.slice.d/50-nvke-imds-guard.conf). It must name
# the same addresses as IMDS_IPV4 and IMDS_IPV6 below; files/test/
# imds_guard_test.go fails when they differ.
#
#   imds-guard.sh           load the table once (nvke-imds-guard's ExecReload)
#   imds-guard.sh --start   load it, retrying (nvke-imds-guard's ExecStart)
#   imds-guard.sh --watch   load it, then check it every WATCH_INTERVAL
#                           seconds and load it again if it is missing or
#                           changed (nvke-imds-guard-watch's ExecStart)
#   imds-guard.sh --print   write the ruleset to stdout

set -euo pipefail

# The metadata addresses. An identity token is served on port 80 at both; the
# IPv6 one is used where the node's network has IPv6.
# NICo's metadata service (cloud-init user-data, the kube-vip peer ASN) is on
# 7777 at the IPv4 one.
IMDS_IPV4=169.254.169.254
IMDS_IPV6=fd00:76b9::254
# The user spire-agent.service runs as (User=spire). The spire-agent package's
# postinst creates it with a dynamic system uid, so it is looked up each time
# rather than written down here.
SPIRE_USER=spire
TABLE=nvke_imds_guard

# Anything with CAP_NET_ADMIN in the host's network namespace can delete the
# table, and `nft flush ruleset` (nftables.service's stop and reload) removes
# it. The watcher puts it back within this many seconds. That bounds an
# accidental removal; it does not stop a process that removes the table and
# connects at once.
WATCH_INTERVAL="${NVKE_IMDS_GUARD_WATCH_INTERVAL:-5}"
# At start, a failed load is retried this many times, this many seconds apart,
# before the unit fails. spire-agent.service and nvke-agent.service wait for it.
# nvke-imds-guard.service's TimeoutStartSec must stay above the total.
START_ATTEMPTS="${NVKE_IMDS_GUARD_START_ATTEMPTS:-10}"
START_DELAY="${NVKE_IMDS_GUARD_START_DELAY:-3}"

log() { echo "nvke-imds-guard: $*" >&2; }

allowed_uids() {
  local spire_uid
  if spire_uid="$(id -u "${SPIRE_USER}" 2>/dev/null)"; then
    echo "0, ${spire_uid}"
  else
    # Without the user the SPIRE agent cannot run at all; allow root only.
    log "no ${SPIRE_USER} user; only root may reach the metadata service"
    echo 0
  fi
}

# The table is created, deleted and recreated in one transaction, so a load
# replaces the rules atomically and never leaves the addresses open.
ruleset() {
  local uids="$1"
  cat <<EOF
table inet ${TABLE}
delete table inet ${TABLE}
table inet ${TABLE} {
	chain output {
		type filter hook output priority filter; policy accept;
		ip daddr ${IMDS_IPV4} meta l4proto tcp jump imds
		ip6 daddr ${IMDS_IPV6} meta l4proto tcp jump imds
	}
	chain imds {
		# The SYN was already checked; let its connection finish and close.
		ct state established,related accept
		meta skuid { ${uids} } accept
		limit rate 6/minute burst 5 packets log prefix "nvke-imds-guard: " level warn
		counter reject with tcp reset
	}
	chain forward {
		type filter hook forward priority filter; policy accept;
		ip daddr ${IMDS_IPV4} counter reject with icmpx admin-prohibited
		ip6 daddr ${IMDS_IPV6} counter reject with icmpx admin-prohibited
	}
}
EOF
}

# The loaded table as nft lists it, without counter values, which change;
# empty if the table is not loaded.
loaded_table() {
  { nft list table inet "${TABLE}" 2>/dev/null || true; } | sed -E 's/counter packets [0-9]+ bytes [0-9]+/counter/'
}

# apply UIDS: load the ruleset for UIDS.
apply() {
  ruleset "$1" | nft -f -
}

case "${1:-}" in
  --print)
    ruleset "$(allowed_uids)"
    ;;
  "")
    uids="$(allowed_uids)"
    apply "${uids}"
    log "${IMDS_IPV4} and ${IMDS_IPV6} restricted to uids ${uids}"
    ;;
  --start)
    uids="$(allowed_uids)"
    attempt=1
    until apply "${uids}"; do
      if ((attempt >= START_ATTEMPTS)); then
        log "could not load the ${TABLE} table after ${attempt} attempts"
        exit 1
      fi
      log "loading the ${TABLE} table failed (attempt ${attempt} of ${START_ATTEMPTS}); retrying in ${START_DELAY}s"
      sleep "${START_DELAY}"
      attempt=$((attempt + 1))
    done
    log "${IMDS_IPV4} and ${IMDS_IPV6} restricted to uids ${uids}"
    ;;
  --watch)
    # Load first, so the reference is this script's table, never one that was
    # changed while no watcher ran.
    uids="$(allowed_uids)"
    until apply "${uids}"; do
      log "loading the ${TABLE} table failed; retrying in ${WATCH_INTERVAL}s"
      sleep "${WATCH_INTERVAL}"
      uids="$(allowed_uids)"
    done
    reference="$(loaded_table)"
    log "watching the ${TABLE} table every ${WATCH_INTERVAL}s"
    while sleep "${WATCH_INTERVAL}"; do
      current_uids="$(allowed_uids 2>/dev/null)"
      current="$(loaded_table)"
      # A missing table always counts as removed, even if it was already
      # missing when the reference was taken.
      [[ -n "${current}" && "${current}" == "${reference}" && "${current_uids}" == "${uids}" ]] && continue
      uids="${current_uids}"
      if [[ -z "${current}" ]]; then
        log "the ${TABLE} table was removed; loading it again"
      else
        log "the ${TABLE} table was changed; loading it again"
      fi
      if apply "${uids}"; then
        reference="$(loaded_table)"
      else
        log "loading the ${TABLE} table failed; retrying in ${WATCH_INTERVAL}s"
      fi
    done
    ;;
  *)
    echo "usage: $0 [--start | --watch | --print]" >&2
    exit 2
    ;;
esac
