#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# Run from your own machine: contain many nodes over ssh by running
# nvke-contain-node.sh on each of them, for a leaked cluster CA key when the NVKE
# controller cannot reach the node agents, and on workers it does not manage. All
# nodes in parallel, no batching, no health gate: speed is the point. The node
# script is piped to a root shell, so nothing has to be installed first.
#
#   nvke-contain-remote.sh ssh    [--login USER] [--jump HOST] HOST [HOST...]
#   nvke-contain-remote.sh docker CONTAINER [CONTAINER...]
#
#   ssh     --jump is passed to ssh -J. The login needs passwordless sudo.
#   docker  CONTAINER is a container name; used for CAPD nodes in CI.
#
# Exit status: 0 when every node reported itself contained; 1 when any did not, was
# unreachable or timed out; 2 on a usage error, including no nodes. A node that is
# unreachable or timed out is named, never skipped: it may still be serving, so deal
# with it by hand (console, power off, network quarantine). Each node gets
# NVKE_CONTAIN_TIMEOUT seconds (default 60).

set -u

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
node_script=${NVKE_CONTAIN_NODE_SCRIPT:-$script_dir/nvke-contain-node.sh}

usage() {
	cat >&2 <<'EOF'
usage:
  nvke-contain-remote.sh ssh    [--login USER] [--jump HOST] HOST [HOST...]
  nvke-contain-remote.sh docker CONTAINER [CONTAINER...]
EOF
	exit 2
}

[ $# -ge 1 ] || usage
transport=$1
shift

login=
jump=
while [ $# -gt 0 ]; do
	case $1 in
	--login)
		[ $# -ge 2 ] || usage
		login=$2
		shift 2
		;;
	--jump)
		[ $# -ge 2 ] || usage
		jump=$2
		shift 2
		;;
	--)
		shift
		break
		;;
	-*) usage ;;
	*) break ;;
	esac
done

[ -r "$node_script" ] || {
	echo "error: cannot read $node_script" >&2
	exit 2
}

targets=()
case $transport in
ssh | docker)
	[ $# -ge 1 ] || usage
	targets=("$@")
	;;
*) usage ;;
esac

timeout=${NVKE_CONTAIN_TIMEOUT:-60}

results=$(mktemp -d)
trap 'rm -rf "$results"' EXIT

# Each target runs in a wrapper that records its transport's pid and, when the
# transport exits, its status. A target with no status file is still running.
wrappers=()
for i in "${!targets[@]}"; do
	target=${targets[$i]}
	(
		case $transport in
		ssh)
			dest=$target
			[ -n "$login" ] && dest=$login@$target
			jump_args=()
			[ -n "$jump" ] && jump_args=(-J "$jump")
			# The "+" form keeps an empty array from tripping set -u on bash 3.2 (macOS).
			cmd=(ssh -o BatchMode=yes -o ConnectTimeout=10 ${jump_args[@]+"${jump_args[@]}"} "$dest" sudo sh -s)
			;;
		docker)
			cmd=(docker exec -i "$target" sh -s)
			;;
		esac
		"${cmd[@]}" <"$node_script" >"$results/$i.out" 2>&1 &
		echo $! >"$results/$i.pid"
		wait $!
		echo $? >"$results/$i.rc"
	) &
	wrappers+=($!)
done

# A node that connects and then hangs must not hold back the other results, and its
# exit status cannot be trusted: some transports exit 0 when they are terminated. So
# a target still running at the deadline is marked timed out, whatever status it ends
# with, and a transport that ignores SIGTERM is killed after a short grace period.
(
	sleep "$timeout"
	for i in "${!targets[@]}"; do
		if [ ! -e "$results/$i.rc" ]; then
			touch "$results/$i.timed-out"
			kill "$(cat "$results/$i.pid" 2>/dev/null)" 2>/dev/null
		fi
	done
	sleep 2
	for i in "${!targets[@]}"; do
		if [ -e "$results/$i.timed-out" ]; then
			kill -9 "$(cat "$results/$i.pid" 2>/dev/null)" 2>/dev/null
		fi
	done
) >/dev/null 2>&1 &
watchdog=$!

wait "${wrappers[@]}"
kill "$watchdog" 2>/dev/null

failed=0
for i in "${!targets[@]}"; do
	rc=$(cat "$results/$i.rc" 2>/dev/null || echo "?")
	if [ -e "$results/$i.timed-out" ]; then
		state="TIMED OUT after ${timeout}s (not confirmed)"
		rc=timed-out
	else
		case $rc in
		0) state="contained" ;;
		1) state="NOT CONTAINED" ;;
		*) state="UNREACHABLE (exit $rc)" ;;
		esac
	fi
	[ "$rc" = 0 ] || failed=$((failed + 1))
	printf '%-40s %s\n' "${targets[$i]}" "$state"
	if [ "$rc" != 0 ]; then
		sed 's/^/    /' "$results/$i.out"
	fi
done

if [ "$failed" -ne 0 ]; then
	echo "$failed of ${#targets[@]} node(s) are NOT confirmed contained" >&2
	exit 1
fi
echo "all ${#targets[@]} node(s) contained"
