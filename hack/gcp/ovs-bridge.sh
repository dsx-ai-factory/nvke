#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Move a Compute Engine VM's network interface onto an Open vSwitch bridge
# before the VM becomes an NVKE node on OVN-Kubernetes.
#
# The node agent builds this bridge itself when exactly one netplan file
# describes the interface. Ubuntu's Compute Engine image ships more than one,
# and cloud-init writes its own back at every boot, so the agent refuses. When
# the default route is already on a br* bridge, the agent records the uplink
# and leaves the network alone. Compute Engine also drops frames from any MAC
# address but the interface's, so the bridge takes that address.
#
#   sudo hack/gcp/ovs-bridge.sh apply      start the move in the background
#   sudo hack/gcp/ovs-bridge.sh status     the log of the move and the state now
#   sudo hack/gcp/ovs-bridge.sh rollback   put the original netplan files back
#
# The move takes a few seconds and can interrupt every connection, SSH
# included. So apply returns at once and runs the move itself, the run
# subcommand, detached, with its output in /var/log/nvke-gcp-ovs-bridge.log;
# run status afterwards, reconnecting first if the session stopped. Unless the
# bridge carries the default route with the interface's MAC address and
# reaches the metadata server within two minutes, the script puts the
# original netplan files back by itself. It keeps them in
# /var/lib/nvke-gcp-ovs-bridge. The interface, its MAC address and its MTU are
# read from the machine. docs/get-started/gcp-capg-install.md is the page.
#
# Ubuntu on Compute Engine, as root, with openvswitch-switch installed.
set -Eeuo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

STATE=/var/lib/nvke-gcp-ovs-bridge
LOG=/var/log/nvke-gcp-ovs-bridge.log
NETPLAN=/etc/netplan/60-nvke-gcp-ovs-bridge.yaml
CLOUD_INIT_NETWORK=/etc/cloud/cloud.cfg.d/99-nvke-gcp-disable-network-config.cfg

log() { echo "$(date -u +%H:%M:%SZ) $*"; }
die() { printf 'ovs-bridge: %s\n' "$*" >&2; exit 1; }
default_dev() { ip -o route show default | awk '{for (i = 1; i < NF; i++) if ($i == "dev") {print $(i + 1); exit}}'; }
metadata() {
	curl -fsS --max-time 3 -H 'Metadata-Flavor: Google' \
		http://169.254.169.254/computeMetadata/v1/instance/name
}

preflight() {
	[[ $EUID -eq 0 ]] || die "run as root"
	local cmd
	for cmd in ovs-vsctl netplan ip curl awk; do
		command -v "$cmd" >/dev/null || die "$cmd is not installed"
	done
}

on_bridge() {
	local dev
	dev="$(default_dev)"
	[[ $dev == br* ]] && ovs-vsctl br-exists "$dev"
}

can_move() {
	local nic
	nic="$(default_dev)"
	[[ -n $nic ]] || die "no default route"
	((${#nic} <= 13)) || die "the interface name $nic is too long to prefix with br"
	[[ -d /etc/cloud/cloud.cfg.d ]] || die "/etc/cloud/cloud.cfg.d is missing; this image does not use cloud-init"
	metadata >/dev/null 2>&1 || die "the metadata server does not answer; this needs a Compute Engine VM with a working network"
	if compgen -G "$STATE/*.yaml" >/dev/null || [[ -e $STATE/bridge ]]; then
		die "$STATE holds files from an earlier move; run rollback first"
	fi
}

state() {
	echo "default route: $(ip -o route show default)"
	echo "ovs bridges: $(ovs-vsctl list-br | xargs)"
	local dev
	for dev in $(ip -o link show | awk -F': ' '$2 ~ /^(en|br)/ {print $2}'); do
		echo "$dev: mac $(cat "/sys/class/net/$dev/address"), mtu $(cat "/sys/class/net/$dev/mtu"), addresses $(ip -o -4 addr show dev "$dev" | awk '{print $4}' | xargs)"
	done
	echo "netplan files: $(cd /etc/netplan && echo *.yaml)"
	echo "metadata server: $(metadata 2>/dev/null || echo unreachable)"
}

rollback() {
	compgen -G "$STATE/*.yaml" >/dev/null || [[ -s $STATE/bridge ]] ||
		die "nothing saved in $STATE; nothing to roll back"
	local rc=0 bridge
	log "putting the original netplan files back"
	if compgen -G "$STATE/*.yaml" >/dev/null && ! mv "$STATE"/*.yaml /etc/netplan/; then
		log "could not move the saved netplan files back; nothing else changed"
		return 1
	fi
	rm -f "$NETPLAN" "$CLOUD_INIT_NETWORK"
	netplan generate || { log "netplan generate failed"; rc=1; }
	netplan apply || { log "netplan apply failed"; rc=1; }
	if [[ -s $STATE/bridge ]]; then
		bridge="$(cat "$STATE/bridge")"
		if ovs-vsctl --if-exists del-br "$bridge"; then
			rm -f "$STATE/bridge"
		else
			log "ovs-vsctl could not delete $bridge"
			rc=1
		fi
	fi
	netplan apply || { log "netplan apply failed after the bridge was deleted"; rc=1; }
	sleep 5
	state || rc=1
	return "$rc"
}

run() {
	local nic mac mtu bridge f
	nic="$(default_dev)"
	mac="$(cat "/sys/class/net/$nic/address")"
	mtu="$(cat "/sys/class/net/$nic/mtu")"
	bridge="br$nic"
	log "before: interface $nic, mac $mac, mtu $mtu, bridge to make $bridge"
	state

	install -d -m 0700 "$STATE"
	echo "$bridge" >"$STATE/bridge"
	echo 'network: {config: disabled}' >"$CLOUD_INIT_NETWORK"
	for f in /etc/netplan/*.yaml; do
		[[ $f == "$NETPLAN" ]] || mv "$f" "$STATE/"
	done
	cat >"$NETPLAN" <<PLAN
network:
  version: 2
  renderer: networkd
  ethernets:
    $nic:
      match:
        macaddress: "$mac"
      set-name: $nic
      mtu: $mtu
  bridges:
    $bridge:
      interfaces: [$nic]
      macaddress: "$mac"
      dhcp4: true
      mtu: $mtu
      openvswitch:
        other-config:
          hwaddr: "$mac"
PLAN
	chmod 600 "$NETPLAN"

	log "applying"
	local deadline=$((SECONDS + 120)) ok=no
	if ! { netplan generate && netplan apply; }; then
		log "netplan did not apply the bridge configuration"
		deadline=0
	elif [[ $(cat "/sys/class/net/$bridge/address" 2>/dev/null) != "$mac" ]]; then
		log "$bridge does not have $mac after netplan apply; setting it with ovs-vsctl"
		ovs-vsctl set bridge "$bridge" "other-config:hwaddr=$mac" || log "ovs-vsctl could not set it"
	fi
	while ((SECONDS < deadline)); do
		if [[ $(default_dev) == "$bridge" ]] &&
			[[ $(cat "/sys/class/net/$bridge/address" 2>/dev/null) == "$mac" ]] &&
			metadata >/dev/null 2>&1; then
			ok=yes
			break
		fi
		sleep 1
	done
	if [[ $ok == yes ]]; then
		log "after: the default route is on $bridge, with the interface's MAC address, and the metadata server answers"
		state
		log "DONE"
	else
		((deadline == 0)) || log "the bridge did not carry the default route within two minutes"
		state
		if rollback; then
			log "ROLLED BACK"
		else
			log "ROLLBACK INCOMPLETE"
		fi
		return 1
	fi
}

case "${1:-}" in
apply | run)
	preflight
	if on_bridge; then
		echo "the default route is already on bridge $(default_dev); nothing to do"
		exit 0
	fi
	can_move
	if [[ $1 == run ]]; then
		run
	else
		nohup setsid bash "$0" run >"$LOG" 2>&1 </dev/null &
		echo "started; the move can interrupt this session for a few seconds. Then run: $0 status"
	fi
	;;
status)
	preflight
	cat "$LOG" 2>/dev/null || echo "no log yet"
	echo "== now"
	state
	;;
rollback)
	preflight
	rollback
	;;
*)
	echo "usage: $0 apply|status|rollback" >&2
	exit 2
	;;
esac
