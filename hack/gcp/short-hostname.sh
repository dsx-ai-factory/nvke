#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Give a Compute Engine VM a short static hostname before it becomes an NVKE
# node.
#
# A Compute Engine VM has no static hostname: it takes the full DNS name from
# its DHCP lease. A node name in a site spec is a single DNS label, and the
# node registers under its hostname, so the two cannot match until the
# hostname is that label.
#
#   sudo hack/gcp/short-hostname.sh
#
# Sets the first label of the hostname as the static hostname, tells
# cloud-init to keep it, and points the short and the full name at the node's
# address in /etc/hosts. It takes no arguments, and running it again changes
# nothing. Run it before the node agent is installed.
# docs/get-started/gcp-capg-install.md is the page.
set -Eeuo pipefail

die() { printf 'short-hostname: %s\n' "$*" >&2; exit 1; }

[[ $EUID -eq 0 ]] || die "run as root"
for cmd in hostnamectl ip awk sed getent; do
	command -v "$cmd" >/dev/null || die "$cmd is not installed"
done
[[ -d /etc/cloud/cloud.cfg.d ]] || die "/etc/cloud/cloud.cfg.d is missing; this image does not use cloud-init"

short="$(hostname)"
short="${short%%.*}"
nic="$(ip -o route show default | awk '{for (i = 1; i < NF; i++) if ($i == "dev") {print $(i + 1); exit}}')"
[[ -n $nic ]] || die "no default route"
addr="$(ip -o -4 addr show dev "$nic" | awk '{sub("/.*", "", $4); print $4; exit}')"
[[ -n $addr ]] || die "no IPv4 address on $nic"
fqdn="$(grep -h '^HOSTNAME=' /run/systemd/netif/leases/* 2>/dev/null | cut -d= -f2 | head -1 || true)"
[[ $fqdn != "$short" ]] || fqdn=""

hostnamectl set-hostname "$short"
printf 'preserve_hostname: true\n' >/etc/cloud/cloud.cfg.d/99-nvke-gcp-hostname.cfg
sed -i '/# nvke-gcp-hostname$/d' /etc/hosts
echo "$addr ${fqdn:+$fqdn }$short # nvke-gcp-hostname" >>/etc/hosts

echo "hostname: $(hostname)"
echo "static hostname: $(hostnamectl --static)"
echo "resolves to: $(getent ahostsv4 "$short" | awk 'NR == 1 {print $1}')"
