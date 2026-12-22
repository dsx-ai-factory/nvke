#!/bin/sh
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Break-glass containment for one node: what the node agent's ContainNode RPC does,
# for when the NVKE controller cannot reach the agent. For a leaked cluster CA key.
# It sacrifices availability on purpose: no drain, no graceful shutdown.
#
#   1. Mask the kubelet, so a reboot or any restart of the unit cannot bring it
#      back, then kill it. A kubelet unit that is a regular file in
#      /etc/systemd/system cannot be masked in place, so it is renamed to
#      kubelet.service.nvke-contained first. Recovery is `systemctl unmask kubelet`,
#      renaming the unit back, and `systemctl enable --now kubelet` (masking also
#      removes the boot enablement).
#   2. Kill the kube-apiserver and etcd containers through the CRI with a zero
#      timeout (SIGKILL at once). The kubelet goes first so nothing restarts them.
#
# Every node gets all of it, worker or control plane: killing a container that is
# not there is harmless, and leaving one alive because the role was unreadable is
# not. Each step is judged by the state it leaves, so it is safe to run again.
#
# Run as root, piped to a shell so nothing has to be installed first:
#
#   sudo sh -s < nvke-contain-node.sh
#
# Exit status: 0 when every step was verified, 1 when any was not (the node may
# still be serving; treat it as not contained). Anything else came from the
# transport and means the script did not run to the end.
#
# Test overrides: NVKE_CONTAIN_ATTEMPTS (5), NVKE_CONTAIN_INTERVAL (1, seconds),
# NVKE_CONTAIN_KUBELET_UNIT_FILE.

set -u

attempts=${NVKE_CONTAIN_ATTEMPTS:-5}
interval=${NVKE_CONTAIN_INTERVAL:-1}
kubelet_unit=kubelet
kubelet_unit_file=${NVKE_CONTAIN_KUBELET_UNIT_FILE:-/etc/systemd/system/kubelet.service}

contained=true

report() {
	if [ "$2" = verified ]; then
		printf '%s\t%s\n' "$1" "$2"
	else
		printf '%s\t%s\t%s\n' "$1" "$2" "$3"
		contained=false
	fi
}

# list_container_ids prints the running containers named $1 in kubeadm's control-plane
# static pods: pods in kube-system labeled component=$1 and tier=control-plane. A
# customer pod, or another kube-system pod that merely shares the container's name or
# the pod name's prefix, does not carry both, and containment must not kill it. Fails
# if the runtime cannot be listed.
list_container_ids() {
	pods=$(crictl pods --namespace kube-system --label "component=$1" --label tier=control-plane -q) || return 1
	for pod in $pods; do
		crictl ps --pod "$pod" --name "^$1\$" -q || return 1
	done
}

contain_kubelet() {
	# mask will not replace a regular file, and --force would destroy the only copy.
	# A hard link fails if the backup exists, so an overlapping run cannot overwrite
	# it the way mv would. A backup that is the same file means an earlier run stopped
	# between the link and the remove, so finish the removal; a different file stays.
	if [ -f "$kubelet_unit_file" ] && [ ! -L "$kubelet_unit_file" ]; then
		# shellcheck disable=SC3013 # -ef is in dash, bash and busybox
		if ln "$kubelet_unit_file" "$kubelet_unit_file.nvke-contained" >/dev/null 2>&1; then
			rm -f "$kubelet_unit_file"
		elif [ "$kubelet_unit_file" -ef "$kubelet_unit_file.nvke-contained" ] &&
			[ -f "$kubelet_unit_file" ] && [ ! -L "$kubelet_unit_file" ]; then
			# An overlapping run may have masked the unit since the first look; the
			# re-check keeps this from removing a mask.
			rm -f "$kubelet_unit_file"
		fi
	fi

	enabled=
	active=
	i=1
	while [ "$i" -le "$attempts" ]; do
		# Every attempt, so a mask that failed or went missing is put back.
		systemctl mask "$kubelet_unit" >/dev/null 2>&1 || true
		systemctl kill --kill-whom=all --signal=SIGKILL "$kubelet_unit" >/dev/null 2>&1 || true

		# These exit non-zero for the states looked for, so only the output is read.
		enabled=$(systemctl is-enabled "$kubelet_unit" 2>/dev/null)
		active=$(systemctl is-active "$kubelet_unit" 2>/dev/null)
		case $enabled in
		masked*)
			case $active in
			inactive | failed)
				report kubelet verified
				return
				;;
			esac
			;;
		esac
		i=$((i + 1))
		sleep "$interval"
	done
	report kubelet FAILED "unit is '$enabled' and '$active', want masked and not running"
}

contain_container() {
	name=$1
	if ! command -v crictl >/dev/null 2>&1; then
		report "$name" FAILED "crictl is not installed, so the container cannot be listed"
		return
	fi

	ids=
	listed=false
	i=1
	while [ "$i" -le "$attempts" ]; do
		# A failed listing is not an empty one.
		if ! ids=$(list_container_ids "$name" 2>/dev/null); then
			ids=
			listed=false
		else
			listed=true
			if [ -z "$ids" ]; then
				report "$name" verified
				return
			fi
			for id in $ids; do
				crictl stop --timeout 0 "$id" >/dev/null 2>&1 || true
			done
		fi
		i=$((i + 1))
		sleep "$interval"
	done

	# The last attempt ends in a kill, so look once more.
	if ids=$(list_container_ids "$name" 2>/dev/null) && [ -z "$ids" ]; then
		report "$name" verified
		return
	fi
	if [ "$listed" = false ]; then
		report "$name" FAILED "could not list $name containers; is containerd running?"
	else
		report "$name" FAILED "$name container(s) still running after $attempts attempts"
	fi
}

contain_kubelet
contain_container kube-apiserver
contain_container etcd

printf 'contained=%s\n' "$contained"
if [ "$contained" = true ]; then
	exit 0
fi
exit 1
