#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Run a command, retrying it with a linear backoff when it fails.
#
#   hack/retry.sh go list -deps -test ./... >/dev/null
#
# The CI lanes the merge gate requires use it to download Go modules before the
# step that needs them, so a transient proxy.golang.org error (an HTTP/2 stream
# reset mid-zip) costs a retry rather than a red main (#2428). Every failure is
# retried: a real resolution error, such as a missing version or a go.sum
# mismatch, fails every attempt and still exits non-zero.
#
#   RETRY_ATTEMPTS  total attempts                   (default 3)
#   RETRY_DELAY     seconds before the first retry;  (default 10)
#                   attempt N waits N * RETRY_DELAY
#
# Diagnostics go to stderr, so a caller can discard the command's stdout.
set -euo pipefail

attempts="${RETRY_ATTEMPTS:-3}"
delay="${RETRY_DELAY:-10}"

[[ $# -gt 0 ]] || { echo "usage: $0 <command> [args...]" >&2; exit 2; }
[[ "${attempts}" =~ ^[1-9][0-9]*$ ]] || { echo "RETRY_ATTEMPTS must be a positive integer, got '${attempts}'" >&2; exit 2; }
[[ "${delay}" =~ ^[0-9]+$ ]] || { echo "RETRY_DELAY must be a non-negative integer, got '${delay}'" >&2; exit 2; }

attempt=1
while true; do
	status=0
	"$@" || status=$?
	[[ ${status} -eq 0 ]] && exit 0
	if [[ ${attempt} -ge ${attempts} ]]; then
		echo "retry: '$*' failed ${attempts} time(s); giving up (exit ${status})" >&2
		exit "${status}"
	fi
	wait_for=$((attempt * delay))
	# A ::warning:: annotation surfaces a retried flake on the run summary,
	# where a passing lane would otherwise hide it.
	if [[ -n "${GITHUB_ACTIONS:-}" ]]; then
		echo "::warning::'$*' failed (attempt ${attempt}/${attempts}, exit ${status}); retrying in ${wait_for}s" >&2
	else
		echo "retry: '$*' failed (attempt ${attempt}/${attempts}, exit ${status}); retrying in ${wait_for}s" >&2
	fi
	sleep "${wait_for}"
	attempt=$((attempt + 1))
done
